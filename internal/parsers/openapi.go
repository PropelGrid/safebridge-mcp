package parsers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/propelgrid/safebridge-mcp/internal/model"
)

const overrideHint = `may change data, so it is treated as a write; if it only reads, add "overrides: {TOOL: read}" to safebridge.yaml`

var nonIdentRe = regexp.MustCompile(`[^a-zA-Z0-9_]+`)

func sanitizeToolName(s string) string {
	clean := nonIdentRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "_")
	clean = strings.Trim(clean, "_")
	if len(clean) > 64 {
		// Keep long names distinct after cutting.
		sum := sha256.Sum256([]byte(clean))
		clean = clean[:55] + "_" + hex.EncodeToString(sum[:4])
	}
	return clean
}

// parseOpenAPI turns each operation into a tool. Operations it cannot call faithfully are left out, with a note.
func parseOpenAPI(base string, data []byte) (*Spec, error) {
	root, err := loadDocument(data)
	if err != nil {
		return nil, fmt.Errorf("%s is not valid JSON or YAML: %w", base, err)
	}
	spec := &Spec{File: base}

	isSwagger2 := strings.HasPrefix(versionText(root["swagger"]), "2")
	if isSwagger2 {
		spec.Format = "Swagger 2.0"
	} else if v := versionText(root["openapi"]); strings.HasPrefix(v, "3") {
		spec.Format = "OpenAPI " + v
	} else {
		return nil, fmt.Errorf("%s is neither Swagger 2.0 nor OpenAPI 3.x", base)
	}

	baseURL := extractBaseURL(root, isSwagger2)
	credentials := apiKeyParams(root)
	spec.Setup = credentialSetup(root)
	pathsMap := asMap(root["paths"])
	if len(pathsMap) == 0 {
		return nil, fmt.Errorf("%s has no paths", base)
	}

	// Sort paths for deterministic compiler output
	pathKeys := make([]string, 0, len(pathsMap))
	for k := range pathsMap {
		pathKeys = append(pathKeys, k)
	}
	sort.Strings(pathKeys)

	getByPath := map[string]string{}
	deleteByPrefix := map[string]*model.RollbackRef{}
	var tools []model.ToolDef

	httpMethods := []string{"get", "post", "put", "patch", "delete"}

	for _, p := range pathKeys {
		pathItem := resolveRef(root, asMap(pathsMap[p]), 0)
		if ref := asString(pathItem["$ref"]); ref != "" {
			spec.note("%s was left out: it is defined in %s, which could not be followed", p, ref)
			continue
		}
		pathParams := asSlice(pathItem["parameters"])

		for _, m := range httpMethods {
			op := asMap(pathItem[m])
			if len(op) == 0 {
				continue
			}

			methodUpper := strings.ToUpper(m)
			opID := asString(op["operationId"])
			if opID == "" {
				opID = methodUpper + "_" + p
			}
			toolName := sanitizeToolName(opID)

			desc := asString(op["summary"])
			if desc == "" {
				desc = asString(op["description"])
			}
			if desc == "" {
				desc = fmt.Sprintf("%s %s", methodUpper, p)
			}

			skip := func(why string) { spec.note("%s %s was left out: %s", methodUpper, p, why) }
			norm := &normalizer{root: root}
			props := map[string]any{}
			var required, warnings []string
			var mappings []model.ParamMapping

			// An operation parameter replaces a path-level one with the same name and location.
			var order []string
			unresolved := ""
			effective := map[string]map[string]any{}
			for _, rawP := range append(append([]any{}, pathParams...), asSlice(op["parameters"])...) {
				pm := resolveRef(root, asMap(rawP), 0)
				if ref := asString(pm["$ref"]); ref != "" {
					unresolved = ref
				}
				key := asString(pm["in"]) + ":" + asString(pm["name"])
				if _, seen := effective[key]; !seen {
					order = append(order, key)
				}
				effective[key] = pm
			}

			// Path parameters keep their own names when a body field shares one, because they say which record is meant.
			slices.SortStableFunc(order, func(a, b string) int { return locationRank(a) - locationRank(b) })
			if unresolved != "" {
				skip("its parameter " + unresolved + " could not be followed")
				continue
			}
			consumes := asSlice(op["consumes"])
			if consumes == nil {
				consumes = asSlice(root["consumes"])
			}
			contentType, problem := "", ""

			for _, key := range order {
				pm := effective[key]
				pName := asString(pm["name"])
				pIn := asString(pm["in"])
				pReq, _ := pm["required"].(bool)
				if pName == "" || pIn == "" {
					continue
				}

				// Swagger 2.0 in: body parameter
				if isSwagger2 && pIn == "body" {
					var ok bool
					if contentType, ok = pickJSON(consumes); !ok && len(consumes) > 0 {
						problem = fmt.Sprintf("its request body must be %v, which is not supported", consumes[0])
						break
					}
					mergeBodySchema(norm.expand(asMap(pm["schema"])), "body", nil, pReq, props, &required, &mappings)
					continue
				}
				if isSwagger2 && pIn == "formData" {
					pIn = "form"
					if asString(pm["type"]) == "file" || (len(consumes) > 0 && !slices.Contains(consumes, any(formType))) {
						problem = "it needs a multipart form or file upload, which is not supported"
						break
					}
				}
				// Credentials belong in safebridge.yaml upstreams, never in a model's arguments.
				if (pIn == "header" && reservedHeaders[strings.ToLower(pName)]) || credentials[pIn+":"+strings.ToLower(pName)] {
					continue
				}

				var propEntry map[string]any
				if sc := asMap(pm["schema"]); len(sc) > 0 {
					propEntry = norm.expand(sc)
				} else {
					propEntry = norm.expand(pm) // Swagger 2.0 keeps type, enum, items on the parameter
				}
				pType := asString(propEntry["type"])
				if pType == "" && propEntry["type"] == nil && propEntry["anyOf"] == nil && propEntry["oneOf"] == nil {
					pType = "string"
					propEntry["type"] = pType
				}
				if d := asString(pm["description"]); d != "" {
					propEntry["description"] = d
				}
				arg := addArgument(props, pIn, pName, propEntry)
				if pReq || pIn == "path" {
					required = appendUnique(required, arg)
				}
				allowEmpty, _ := pm["allowEmptyValue"].(bool)
				mappings = append(mappings, model.ParamMapping{
					AllowEmpty: allowEmpty || slices.Contains(asSlice(propEntry["enum"]), any("")),
					Name:       arg,
					Wire:       wireName(arg, pName),
					Location:   pIn,
					Required:   pReq || pIn == "path",
					Type:       pType,
					Join:       listSeparator(pm, pIn, isSwagger2),
				})
				if pType == "object" && mappings[len(mappings)-1].Join != model.JoinDeep {
					warnings = append(warnings, fmt.Sprintf("%s parameter %q is an object, which is not supported; calls that set it fail", pIn, pName))
				}
			}

			// OpenAPI 3.x requestBody
			if !isSwagger2 {
				reqBody := resolveRef(root, asMap(op["requestBody"]), 0)
				if ref := asString(reqBody["$ref"]); ref != "" {
					problem = "its request body " + ref + " could not be followed"
				}
				content := asMap(reqBody["content"])
				bodyReq, _ := reqBody["required"].(bool)
				types := make([]any, 0, len(content))
				for _, k := range sortedKeys(content) {
					types = append(types, k)
				}
				if ct, ok := pickJSON(types); ok {
					contentType = ct
					media := asMap(content[ct])
					if ct == "*/*" || ct == "application/*" {
						contentType = "application/json"
					}
					mergeBodySchema(norm.expand(asMap(media["schema"])), "body", nil, bodyReq, props, &required, &mappings)
				} else if media := asMap(content[formType]); content[formType] != nil {
					form := norm.expand(asMap(media["schema"]))
					if len(asMap(form["properties"])) > 0 {
						mergeBodySchema(form, "form", asMap(media["encoding"]), bodyReq, props, &required, &mappings)
					} else if bodyReq {
						problem = "its form body has no described fields"
					}
				} else if len(types) > 0 {
					problem = fmt.Sprintf("its request body must be %v, which is not supported", types[0])
				}
			}
			// A write sent without its body could blank a record, so the operation goes, not just the body.
			if problem != "" {
				skip(problem)
				continue
			}
			if norm.tooBig {
				skip("its input schema is too large")
				continue
			}
			if norm.cut {
				warnings = append(warnings, "the input schema is very large, so its deepest parts are not checked")
			}
			if norm.external {
				warnings = append(warnings, "part of the input schema is in another file, so it is not checked")
			}

			inputSchema := map[string]any{
				"$schema":              "https://json-schema.org/draft/2020-12/schema",
				"type":                 "object",
				"properties":           props,
				"additionalProperties": false,
			}
			if len(required) > 0 {
				inputSchema["required"] = required
			}

			safety := model.SafetyRead
			readOnly := true
			switch methodUpper {
			case "PUT", "PATCH":
				safety = model.SafetyUpdate
				readOnly = false
			case "POST", "DELETE":
				safety = model.SafetyCreateDelete
				readOnly = false
			case "GET":
				if getChangesData(asString(op["operationId"]), p) {
					safety = model.SafetyCreateDelete
					readOnly = false
					warnings = append(warnings, overrideHint)
				} else {
					getByPath[p] = toolName
				}
			}

			if methodUpper == "DELETE" {
				if parent := parentCollectionPath(p); parent != "" {
					deleteByPrefix[parent] = &model.RollbackRef{
						ToolName:          toolName,
						MethodOrOperation: "DELETE",
						Path:              p,
						Notes:             "TODO: Verify. Deletes the new item, using the ID in the POST response",
					}
				}
			}

			asyncFlag, _ := op["x-safebridge-async"].(bool)

			tools = append(tools, model.ToolDef{
				Name:        toolName,
				SourceSpec:  base,
				Description: desc,
				Protocol:    model.ProtocolREST,
				Safety:      safety,
				ReadOnly:    readOnly,
				AsyncTask:   asyncFlag,
				Method:      methodUpper,
				BaseURL:     baseURL,
				OwnServer:   operationServer(baseURL, op, pathItem),
				ContentType: contentType,
				Path:        p,
				Params:      mappings,
				InputSchema: inputSchema,
				Warnings:    warnings,
			})
		}
	}

	// Second pass: Auto-pair REST mutations with pre-snapshots & compensating rollbacks
	for i := range tools {
		t := &tools[i]
		if t.ReadOnly {
			continue
		}
		// Match exact GET path or parent resource GET path (e.g. PUT /accounts/{id}/limit -> GET /accounts/{id})
		var candidatePaths []string
		// GET on a collection lists everything in it, which says nothing about the item a POST is about to create.
		if t.Method != "POST" || strings.HasSuffix(t.Path, "}") {
			candidatePaths = append(candidatePaths, t.Path)
		}
		if idx := strings.LastIndex(t.Path, "/"); idx > 0 {
			parent := t.Path[:idx]
			if strings.Contains(parent, "{") {
				candidatePaths = append(candidatePaths, parent)
			}
		}
		for _, cp := range candidatePaths {
			if getTool, ok := getByPath[cp]; ok {
				t.SuggestedSnapshot = &model.SnapshotRef{
					ToolName:          getTool,
					MethodOrOperation: "GET",
					Path:              cp,
				}
				if cp == t.Path {
					t.SuggestedSnapshot.ConcurrencyHeader = "If-Match" // an ETag only speaks for its own resource
				}
				break
			}
		}

		switch t.Method {
		case "PUT", "PATCH":
			if t.SuggestedSnapshot == nil {
				break // nothing to restore from
			}
			t.SuggestedRollback = &model.RollbackRef{
				ToolName:          t.Name,
				MethodOrOperation: t.Method,
				Path:              t.Path,
				RestoreFromSnap:   true,
				Notes:             "Re-applies pre-mutation JSON fields captured by pre_snapshot GET",
			}
		case "POST":
			if del, ok := deleteByPrefix[t.Path]; ok {
				t.SuggestedRollback = del
			} else {
				t.SuggestedRollback = &model.RollbackRef{
					MethodOrOperation: "POST",
					Path:              t.Path + "/cancel",
					Notes:             "TODO: Verify compensating cancellation endpoint",
				}
			}
		case "DELETE":
			parent := parentCollectionPath(t.Path)
			if t.SuggestedSnapshot == nil || parent == "" {
				break
			}
			t.SuggestedRollback = &model.RollbackRef{
				MethodOrOperation: "POST",
				Path:              parent,
				RestoreFromSnap:   true,
				Notes:             "TODO: Verify. Re-creates the entity from the snapshot; it may get a new ID",
			}
		}
	}

	spec.Tools = tools
	return spec, nil
}

func locationRank(key string) int {
	switch in, _, _ := strings.Cut(key, ":"); in {
	case "path":
		return 0
	case "body", "formData":
		return 2
	}
	return 1
}

const formType = "application/x-www-form-urlencoded"

// pickJSON finds a content type we can send JSON as, such as application/json; charset=utf-8 or application/vnd.api+json.
func pickJSON(types []any) (string, bool) {
	for _, exact := range []bool{true, false} {
		for _, raw := range types {
			full := asString(raw)
			kind, _, _ := strings.Cut(strings.ToLower(full), ";")
			kind = strings.TrimSpace(kind)
			if kind == "application/json" || (!exact && (strings.HasSuffix(kind, "+json") || kind == "*/*" || kind == "application/*")) {
				return full, true
			}
		}
	}
	return "", false
}

func versionText(v any) string {
	if n, ok := v.(json.Number); ok { // unquoted in YAML
		return n.String()
	}
	return asString(v)
}

// addArgument adds one tool argument and returns its name. Two inputs of the same name and type share it, as an ID in
// both path and body usually should. When their types differ, the later one gets its own name.
func addArgument(props map[string]any, location, name string, schema map[string]any) string {
	arg := name
	for props[arg] != nil {
		if arg == name && reflect.DeepEqual(asMap(props[name])["type"], schema["type"]) {
			return name
		}
		arg = location + "_" + arg
	}
	props[arg] = schema
	return arg
}

func wireName(arg, name string) string {
	if arg == name {
		return ""
	}
	return name
}

// operationServer finds an OpenAPI 3 server set on the operation or its path, if it differs from the document's.
func operationServer(base string, op, pathItem map[string]any) string {
	for _, level := range []map[string]any{op, pathItem} {
		if u := serverURL(level); u != "" {
			if u == base {
				return ""
			}
			return u
		}
	}
	return ""
}

func serverURL(level map[string]any) string {
	servers := asSlice(level["servers"])
	if len(servers) == 0 {
		return ""
	}
	srv := asMap(servers[0])
	u := asString(srv["url"])
	for name, v := range asMap(srv["variables"]) {
		u = strings.ReplaceAll(u, "{"+name+"}", versionText(asMap(v)["default"]))
	}
	if trimmed := strings.TrimRight(u, "/"); trimmed != "" || u == "" {
		return trimmed
	}
	return "/"
}

// parentCollectionPath turns /orders/{id} into /orders. A path that does not end in one item's ID has none:
// DELETE /orders/{id}/items does not undo POST /orders.
func parentCollectionPath(p string) string {
	if idx := strings.LastIndex(p, "/"); idx > 0 && strings.HasPrefix(p[idx:], "/{") && strings.HasSuffix(p, "}") {
		return p[:idx]
	}
	return ""
}

func extractBaseURL(root map[string]any, isSwagger2 bool) string {
	if isSwagger2 {
		host := asString(root["host"])
		if host == "" {
			return "" // serve asks for upstreams.<spec>.base_url
		}
		scheme := "https"
		if schemes := asSlice(root["schemes"]); len(schemes) > 0 && !slices.Contains(schemes, any("https")) {
			scheme = asString(schemes[0])
		}
		basePath := strings.TrimRight(asString(root["basePath"]), "/")
		return fmt.Sprintf("%s://%s%s", scheme, host, basePath)
	}
	return serverURL(root)
}

// apiKeyParams lists the "in:name" pairs a spec's security schemes use, so they never become model arguments.
func apiKeyParams(root map[string]any) map[string]bool {
	out := map[string]bool{}
	for _, schemes := range []map[string]any{asMap(root["securityDefinitions"]), asMap(asMap(root["components"])["securitySchemes"])} {
		for _, raw := range schemes {
			if s := resolveRef(root, asMap(raw), 0); asString(s["type"]) == "apiKey" {
				out[asString(s["in"])+":"+strings.ToLower(asString(s["name"]))] = true
			}
		}
	}
	return out
}

// credentialSetup lists the secrets the spec's security schemes ask for.
func credentialSetup(root map[string]any) []model.Credential {
	var out []model.Credential
	for _, schemes := range []map[string]any{asMap(root["securityDefinitions"]), asMap(asMap(root["components"])["securitySchemes"])} {
		for _, k := range sortedKeys(schemes) {
			s := resolveRef(root, asMap(schemes[k]), 0)
			c := model.Credential{In: "headers", Name: "Authorization"}
			if asString(s["type"]) == "apiKey" {
				switch asString(s["in"]) {
				case "query":
					c = model.Credential{In: "query", Name: asString(s["name"])}
				case "cookie":
					c.Name = "Cookie"
				default:
					c.Name = asString(s["name"])
				}
			}
			if !slices.Contains(out, c) {
				out = append(out, c)
			}
		}
	}
	return out
}

// listSeparator says how an array is written: joined by a separator, or "" for a repeated key.
func listSeparator(pm map[string]any, in string, isSwagger2 bool) string {
	style := asString(pm["style"])
	if isSwagger2 {
		style = asString(pm["collectionFormat"])
	}
	explode, set := pm["explode"].(bool)
	switch {
	case in == "path" || in == "header" || in == "cookie":
		return ","
	case style == "deepObject":
		return model.JoinDeep
	case style == "multi", !isSwagger2 && (explode || (!set && (style == "" || style == "form"))):
		return ""
	case style == "ssv" || style == "spaceDelimited":
		return " "
	case style == "tsv":
		return "\t"
	case style == "pipes" || style == "pipeDelimited":
		return "|"
	}
	return ","
}

// mergeBodySchema lifts an object body's fields to top-level arguments. Any other body becomes one "body" argument.
// location is "body" for JSON or "form"; encoding is OpenAPI's per-field form encoding.
func mergeBodySchema(schema map[string]any, location string, encoding map[string]any, bodyRequired bool, props map[string]any, required *[]string, mappings *[]model.ParamMapping) {
	bProps := asMap(schema["properties"])
	if len(bProps) == 0 {
		arg := addArgument(props, "request", "body", schema)
		if bodyRequired {
			*required = appendUnique(*required, arg)
		}
		*mappings = append(*mappings, model.ParamMapping{Name: arg, Location: "rawbody", Required: bodyRequired, Type: asString(schema["type"])})
		return
	}
	reqSet := map[string]bool{}
	for _, r := range asSlice(schema["required"]) {
		reqSet[asString(r)] = bodyRequired || location == "body"
	}
	for _, k := range sortedKeys(bProps) {
		field := asMap(bProps[k])
		arg := addArgument(props, location, k, field)
		if reqSet[k] {
			*required = appendUnique(*required, arg)
		}
		m := model.ParamMapping{Name: arg, Wire: wireName(arg, k), Location: location, Required: reqSet[k], Type: asString(field["type"])}
		if location == "form" {
			m.Join = listSeparator(asMap(encoding[k]), "form", false)
			if m.Type != "array" {
				m.Join = model.JoinDeep // key[sub]=value; plain values are unaffected
			}
		}
		*mappings = append(*mappings, m)
	}
}

var reservedHeaders = map[string]bool{
	"accept": true, "authorization": true, "connection": true, "content-length": true, "content-type": true,
	"cookie": true, "host": true, "proxy-authorization": true, "transfer-encoding": true,
	"x-http-method": true, "x-http-method-override": true, "x-method-override": true, // would turn a read into a write
	"x-forwarded-for": true, "x-forwarded-host": true, "x-original-url": true, "x-rewrite-url": true,
	"api-key": true, "apikey": true, "x-access-token": true, "x-api-key": true, "x-auth-token": true,
}

// JSON Schema 2020-12 keywords that carry over from OpenAPI unchanged.
var copiedKeywords = []string{
	"type", "description", "enum", "const", "default", "format", "minLength", "maxLength", "minItems", "maxItems",
	"uniqueItems", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minProperties", "maxProperties",
}

// maxSchemaNodes bounds one operation's inlined schema. Twenty small types that each use the next one twice would
// otherwise become a million nodes.
const maxSchemaNodes = 5000

// maxSchemaBytes bounds the text in it: defaults, enums and descriptions, which YAML aliases can also multiply.
const maxSchemaBytes = 2 << 20

// normalizer inlines $refs and rewrites OpenAPI's schema dialect as JSON Schema 2020-12, for one operation.
type normalizer struct {
	root     map[string]any
	nodes    int
	bytes    int
	maxDepth int
	external bool // met a $ref we cannot follow
	cut      bool // left out the deepest levels
	tooBig   bool // does not fit even with one level
	merging  bool // converting a part of an allOf
}

// expand converts one schema within the budget. If all of it does not fit, whole levels go, deepest first, so that a
// field is never lost: at worst its contents are not described.
func (n *normalizer) expand(schema map[string]any) map[string]any {
	nodes, size, cut := n.nodes, n.bytes, n.cut
	for _, depth := range []int{50, 6, 4, 2, 1} {
		n.nodes, n.bytes, n.cut, n.maxDepth = nodes, size, cut, depth
		if out := n.schema(schema, nil, 0); !n.over() {
			return out
		}
	}
	n.tooBig = true
	return map[string]any{}
}

func (n *normalizer) over() bool { return n.nodes > maxSchemaNodes || n.bytes > maxSchemaBytes }

// size adds up a value as it will be written, and stops as soon as the budget is gone.
func (n *normalizer) size(v any) {
	if n.bytes += 8; n.over() {
		return
	}
	switch x := v.(type) {
	case string:
		n.bytes += len(x)
	case []any:
		for _, item := range x {
			if n.size(item); n.over() {
				return
			}
		}
	case map[string]any:
		for k, item := range x {
			n.bytes += len(k)
			if n.size(item); n.over() {
				return
			}
		}
	}
}

// schema converts one schema. refs holds the $refs being expanded; a recursive type becomes an unconstrained value.
func (n *normalizer) schema(schema map[string]any, refs []string, depth int) map[string]any {
	if depth > n.maxDepth {
		n.cut = true
		return map[string]any{}
	}
	if n.nodes++; n.over() {
		return map[string]any{}
	}
	if ref := asString(schema["$ref"]); ref != "" {
		for _, r := range refs {
			if r == ref {
				return map[string]any{}
			}
		}
		target := resolveRef(n.root, map[string]any{"$ref": ref}, 0)
		if asString(target["$ref"]) != "" {
			n.external = true
			return map[string]any{}
		}
		return n.schema(target, append(append([]string{}, refs...), ref), depth)
	}

	nested := n.merging && depth > 0 // allOf inside allOf counts as a level, except where it would lose the body's fields
	n.merging = false
	cutBefore := n.cut
	n.cut = false
	out := map[string]any{}
	for _, k := range copiedKeywords {
		if v, ok := schema[k]; ok {
			out[k] = v
			n.size(v)
		}
	}
	// Go's regexp has no lookaround; a pattern we cannot check is left to the upstream.
	if p := asString(schema["pattern"]); p != "" {
		if _, err := regexp.Compile(p); err == nil {
			out["pattern"] = p
		}
	}
	// OpenAPI 3.0 writes exclusive bounds as booleans.
	for excl, bound := range map[string]string{"exclusiveMinimum": "minimum", "exclusiveMaximum": "maximum"} {
		if b, isBool := out[excl].(bool); isBool {
			delete(out, excl)
			if b && out[bound] != nil {
				out[excl] = out[bound]
				delete(out, bound)
			}
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		out["items"] = n.schema(items, refs, depth+1)
	}
	switch ap := schema["additionalProperties"].(type) {
	case bool:
		out["additionalProperties"] = ap
	case map[string]any:
		out["additionalProperties"] = n.schema(ap, refs, depth+1)
	}
	props := map[string]any{}
	required := []any{}
	declared := asMap(schema["properties"])
	for _, k := range sortedKeys(declared) { // in order, so running out of budget always cuts at the same place
		v := declared[k]
		if ro, _ := asMap(v)["readOnly"].(bool); ro {
			continue
		}
		props[k] = n.schema(asMap(v), refs, depth+1)
	}
	// "required: true" on a Swagger 2.0 parameter is not a schema keyword; asSlice ignores it.
	for _, r := range asSlice(schema["required"]) {
		if props[asString(r)] != nil || len(props) == 0 {
			required = append(required, r)
		}
	}
	for _, sub := range asSlice(schema["allOf"]) {
		level := depth
		if nested {
			level++
		}
		n.merging = true
		merged := n.schema(asMap(sub), refs, level)
		n.merging = false
		for k, v := range asMap(merged["properties"]) {
			props[k] = v
		}
		required = append(required, asSlice(merged["required"])...)
		for k, v := range merged {
			if _, set := out[k]; !set && k != "properties" && k != "required" {
				out[k] = v
			}
		}
	}
	// oneOf becomes anyOf: where a recursive, external or cut part turned into "anything", two choices could match and
	// oneOf would refuse a good call. The upstream still checks.
	for _, k := range []string{"oneOf", "anyOf"} {
		if subs := asSlice(schema[k]); len(subs) > 0 {
			list := make([]any, 0, len(subs))
			for _, sub := range subs {
				list = append(list, n.schema(asMap(sub), refs, depth+1))
			}
			out["anyOf"] = list
		}
	}
	if n.cut && out["additionalProperties"] == false {
		delete(out, "additionalProperties") // a field that was cut would be refused as unknown
	}
	n.cut = n.cut || cutBefore
	if len(props) > 0 {
		out["properties"] = props
		if out["type"] == nil {
			out["type"] = "object"
		}
	}
	if len(required) > 0 {
		out["required"] = uniqueStrings(required)
	}
	if nullable, _ := schema["nullable"].(bool); nullable {
		if t := asString(out["type"]); t != "" {
			out["type"] = []any{t, "null"}
		}
		if e := asSlice(out["enum"]); len(e) > 0 {
			out["enum"] = append(append([]any{}, e...), nil)
		}
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	return slices.Sorted(maps.Keys(m))
}

func uniqueStrings(in []any) []any {
	seen := map[string]bool{}
	var out []any
	for _, v := range in {
		if s := asString(v); s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func asSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func appendUnique(slice []string, item string) []string {
	for _, s := range slice {
		if s == item {
			return slice
		}
	}
	return append(slice, item)
}
