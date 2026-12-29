package parsers

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"

	"golang.org/x/text/encoding/htmlindex"

	"github.com/propelgrid/safebridge-mcp/internal/model"
)

const (
	nsWSDL   = "http://schemas.xmlsoap.org/wsdl/"
	nsSOAP11 = "http://schemas.xmlsoap.org/wsdl/soap/"
	nsSOAP12 = "http://schemas.xmlsoap.org/wsdl/soap12/"
	nsXSD    = "http://www.w3.org/2001/XMLSchema"
)

// node is a generic XML element that remembers the namespace prefixes in scope.
type node struct {
	name     xml.Name
	attrs    map[string]string
	ns       map[string]string
	children []*node
	text     strings.Builder
}

func (n *node) attr(name string) string { return n.attrs[name] }

func (n *node) all(space, local string) []*node {
	var out []*node
	for _, c := range n.children {
		if c.name.Space == space && c.name.Local == local {
			out = append(out, c)
		}
	}
	return out
}

func (n *node) first(space, local string) *node {
	if l := n.all(space, local); len(l) > 0 {
		return l[0]
	}
	return nil
}

// qname resolves "tns:Foo" against the prefixes in scope.
func (n *node) qname(v string) xml.Name {
	if prefix, local, ok := strings.Cut(v, ":"); ok {
		return xml.Name{Space: n.ns[prefix], Local: local}
	}
	return xml.Name{Space: n.ns[""], Local: v}
}

// CharsetReader lets encoding/xml read the ISO-8859-1 and windows-1252 files older systems produce.
func CharsetReader(label string, r io.Reader) (io.Reader, error) {
	enc, err := htmlindex.Get(label)
	if err != nil {
		return nil, fmt.Errorf("unsupported XML encoding %q", label)
	}
	return enc.NewDecoder().Reader(r), nil
}

// parseXML builds a node tree. DTDs are refused, which rules out entity tricks and external fetches.
func parseXML(data []byte) (*node, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.CharsetReader = CharsetReader
	var root *node
	var stack []*node
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.Directive:
			return nil, errors.New("DTDs are not allowed")
		case xml.StartElement:
			if len(stack) > 200 {
				return nil, errors.New("nested too deeply")
			}
			n := &node{name: t.Name, attrs: map[string]string{}, ns: map[string]string{}}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, n)
				n.ns = parent.ns
			} else {
				root = n
			}
			copied := false
			for _, a := range t.Attr {
				isDefault := a.Name.Space == "" && a.Name.Local == "xmlns"
				if a.Name.Space != "xmlns" && !isDefault {
					if a.Name.Space == "" {
						n.attrs[a.Name.Local] = a.Value
					}
					continue
				}
				if !copied {
					m := make(map[string]string, len(n.ns)+1)
					for k, v := range n.ns {
						m[k] = v
					}
					n.ns, copied = m, true
				}
				if isDefault {
					n.ns[""] = a.Value
				} else {
					n.ns[a.Name.Local] = a.Value
				}
			}
			stack = append(stack, n)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text.Write(t)
			}
		}
	}
	if root == nil {
		return nil, errors.New("empty document")
	}
	return root, nil
}

type xsdDecl struct {
	node      *node
	targetNS  string
	qualified bool // elementFormDefault="qualified"
}

type wsdlDoc struct {
	elements map[xml.Name]xsdDecl
	types    map[xml.Name]xsdDecl
	groups   map[xml.Name]xsdDecl
}

// parseWSDL reads a WSDL 1.1 document with SOAP 1.1 or 1.2 bindings (document/literal or rpc/literal).
func parseWSDL(base string, data []byte) (*Spec, error) {
	root, err := parseXML(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", base, err)
	}
	if root.name.Space == "http://www.w3.org/ns/wsdl" {
		return nil, fmt.Errorf("%s is WSDL 2.0, which is not supported; export WSDL 1.1", base)
	}
	if root.name.Space != nsWSDL || root.name.Local != "definitions" {
		return nil, fmt.Errorf("%s is XML but not a WSDL document", base)
	}

	doc := &wsdlDoc{map[xml.Name]xsdDecl{}, map[xml.Name]xsdDecl{}, map[xml.Name]xsdDecl{}}
	for _, types := range root.all(nsWSDL, "types") {
		for _, schema := range types.all(nsXSD, "schema") {
			doc.addSchema(schema)
		}
	}
	tns := root.attr("targetNamespace")
	messages, portTypes, bindings := map[xml.Name]*node{}, map[xml.Name]*node{}, map[xml.Name]*node{}
	for _, c := range root.children {
		if c.name.Space != nsWSDL {
			continue
		}
		key := xml.Name{Space: tns, Local: c.attr("name")}
		switch c.name.Local {
		case "message":
			messages[key] = c
		case "portType":
			portTypes[key] = c
		case "binding":
			bindings[key] = c
		}
	}

	spec := &Spec{File: base}
	seen := map[string]string{}  // operation to the service it came from
	failed := map[string]error{} // operation to why it could not be used
	repeated := map[string]bool{}
	versions := map[string]bool{}
	// SOAP 1.2 first: services often publish the same operations over both versions.
	for _, version := range []string{"1.2", "1.1"} {
		soapNS := nsSOAP12
		if version == "1.1" {
			soapNS = nsSOAP11
		}
		for _, svc := range root.all(nsWSDL, "service") {
			for _, port := range svc.all(nsWSDL, "port") {
				addr := port.first(soapNS, "address")
				if addr == nil {
					continue
				}
				binding := bindings[port.qname(port.attr("binding"))]
				if binding == nil {
					return nil, fmt.Errorf("%s: port %s uses an undefined binding", base, port.attr("name"))
				}
				portType := portTypes[binding.qname(binding.attr("type"))]
				if portType == nil {
					return nil, fmt.Errorf("%s: binding %s uses an undefined portType", base, binding.attr("name"))
				}
				versions[version] = true
				bindingStyle := ""
				if b := binding.first(soapNS, "binding"); b != nil {
					bindingStyle = b.attr("style")
				}
				for _, bop := range binding.all(nsWSDL, "operation") {
					opName := bop.attr("name")
					if from, ok := seen[opName]; ok {
						if from != svc.attr("name") && !repeated[opName] {
							repeated[opName] = true
							spec.note("%s is also in service %s; only the one in %s is used", opName, svc.attr("name"), from)
						}
						continue
					}
					var pop *node
					for _, o := range portType.all(nsWSDL, "operation") {
						if o.attr("name") == opName {
							pop = o
						}
					}
					if pop == nil {
						return nil, fmt.Errorf("%s: operation %s is bound but not defined", base, opName)
					}
					tool, err := doc.buildTool(opName, bop, pop, messages, soapNS, version, bindingStyle)
					if err != nil {
						failed[opName] = err // the other SOAP version may still work
						continue
					}
					tool.SourceSpec = base
					tool.BaseURL = addr.attr("location")
					seen[opName] = svc.attr("name")
					spec.Tools = append(spec.Tools, *tool)
				}
			}
		}
	}
	for _, op := range slices.Sorted(maps.Keys(failed)) {
		if _, ok := seen[op]; !ok {
			spec.note("%s was left out: %s", op, failed[op])
		}
	}
	tools := spec.Tools
	for i := range tools { // another service or port can live at another address
		if tools[i].BaseURL != tools[0].BaseURL {
			tools[i].OwnServer = tools[i].BaseURL
		}
	}
	for i := range tools {
		tools[i].BaseURL = tools[0].BaseURL
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	pairSOAP(tools)

	var vs []string
	for v := range versions {
		vs = append(vs, v)
	}
	sort.Strings(vs)
	spec.Format = "WSDL 1.1 (SOAP " + strings.Join(vs, " + ") + ")"
	return spec, nil
}

func (d *wsdlDoc) addSchema(schema *node) {
	decl := func(n *node) xsdDecl {
		return xsdDecl{n, schema.attr("targetNamespace"), schema.attr("elementFormDefault") == "qualified"}
	}
	for _, c := range schema.children {
		if c.name.Space != nsXSD {
			continue
		}
		key := xml.Name{Space: schema.attr("targetNamespace"), Local: c.attr("name")}
		switch c.name.Local {
		case "element":
			d.elements[key] = decl(c)
		case "complexType", "simpleType":
			d.types[key] = decl(c)
		case "group":
			d.groups[key] = decl(c)
		}
	}
}

func (d *wsdlDoc) buildTool(opName string, bop, pop *node, messages map[xml.Name]*node, soapNS, version, style string) (*model.ToolDef, error) {
	call := &model.SOAPCall{Version: version}
	if so := bop.first(soapNS, "operation"); so != nil {
		call.Action = so.attr("soapAction")
		if s := so.attr("style"); s != "" {
			style = s
		}
	}
	bodyNS, needsHeader := "", false
	if in := bop.first(nsWSDL, "input"); in != nil {
		if body := in.first(soapNS, "body"); body != nil {
			if body.attr("use") == "encoded" {
				return nil, errors.New("rpc/encoded is not supported")
			}
			bodyNS = body.attr("namespace")
		}
		needsHeader = in.first(soapNS, "header") != nil
	}

	schema := map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
	b := &fieldBuilder{doc: d}
	if in := pop.first(nsWSDL, "input"); in != nil {
		msg := messages[in.qname(in.attr("message"))]
		if msg == nil {
			return nil, fmt.Errorf("undefined message %s", in.attr("message"))
		}
		parts := msg.all(nsWSDL, "part")
		if style == "rpc" {
			call.Element, call.Namespace = opName, bodyNS
			props := map[string]any{}
			var required []any
			for _, p := range parts {
				if p.attr("type") == "" {
					return nil, fmt.Errorf("rpc part %s has no type", p.attr("name"))
				}
				s, fields, err := b.typeSchema(p.qname(p.attr("type")), nil)
				if err != nil {
					return nil, err
				}
				props[p.attr("name")] = s
				required = append(required, p.attr("name"))
				call.Fields = append(call.Fields, model.SOAPField{Name: p.attr("name"), Fields: fields})
			}
			schema["properties"] = props
			if len(required) > 0 {
				schema["required"] = required
			}
		} else if len(parts) > 0 {
			if len(parts) > 1 {
				return nil, errors.New("document style with several message parts is not supported")
			}
			ref := parts[0].qname(parts[0].attr("element"))
			decl, ok := d.elements[ref]
			if !ok {
				return nil, fmt.Errorf("element %s is not defined in this file; merge imported schemas into the WSDL first", ref.Local)
			}
			call.Element, call.Namespace = ref.Local, ref.Space
			s, fields, err := b.elementContent(decl, nil)
			if err != nil {
				return nil, err
			}
			if s["type"] != "object" {
				return nil, errors.New("the input element holds a plain value instead of fields, which is not supported")
			}
			schema, call.Fields = s, fields
		}
	}
	if needsHeader {
		b.warn("the service declares a SOAP header, which is not sent; it may refuse the call")
	}
	if call.Element == "" {
		return nil, errors.New("it has no input message")
	}
	schema["$schema"] = "https://json-schema.org/draft/2020-12/schema"

	desc := opName
	if doc := pop.first(nsWSDL, "documentation"); doc != nil {
		if t := strings.Join(strings.Fields(doc.text.String()), " "); t != "" {
			desc = t
		}
	}
	tool := &model.ToolDef{
		Name:        "soap_" + sanitizeToolName(opName),
		Description: desc,
		Protocol:    model.ProtocolSOAP,
		Safety:      model.SafetyCreateDelete,
		Method:      opName,
		SOAP:        call,
		InputSchema: schema,
		Warnings:    b.warnings,
	}
	if isReadOperation(opName) {
		tool.Safety, tool.ReadOnly = model.SafetyRead, true
	} else if ws := words(opName); len(ws) > 0 && httpReadWords[ws[0]] {
		tool.Warnings = append(tool.Warnings, overrideHint)
	}
	return tool, nil
}

type fieldBuilder struct {
	doc      *wsdlDoc
	elements int
	warnings []string
}

func (b *fieldBuilder) warn(format string, args ...any) {
	b.warnings = append(b.warnings, fmt.Sprintf(format, args...))
}

// elementContent describes what goes inside an element. path holds the named types being expanded.
func (b *fieldBuilder) elementContent(decl xsdDecl, path []xml.Name) (map[string]any, []model.SOAPField, error) {
	if t := decl.node.attr("type"); t != "" {
		return b.typeSchema(decl.node.qname(t), path)
	}
	if ct := decl.node.first(nsXSD, "complexType"); ct != nil {
		return b.complexType(xsdDecl{ct, decl.targetNS, decl.qualified}, path)
	}
	if st := decl.node.first(nsXSD, "simpleType"); st != nil {
		return b.simpleType(xsdDecl{st, decl.targetNS, decl.qualified}, path)
	}
	return map[string]any{"type": "string"}, nil, nil
}

func (b *fieldBuilder) typeSchema(name xml.Name, path []xml.Name) (map[string]any, []model.SOAPField, error) {
	if name.Space == nsXSD {
		return xsdBuiltin(name.Local), nil, nil
	}
	if slices.Contains(path, name) {
		return nil, nil, errRecursive
	}
	decl, ok := b.doc.types[name]
	if !ok {
		return nil, nil, fmt.Errorf("type %s is not defined in this file; merge imported schemas into the WSDL first", name.Local)
	}
	path = append(slices.Clone(path), name)
	if decl.node.name.Local == "simpleType" {
		return b.simpleType(decl, path)
	}
	return b.complexType(decl, path)
}

var errRecursive = errors.New("a required field refers back to its own type")

func (b *fieldBuilder) simpleType(decl xsdDecl, path []xml.Name) (map[string]any, []model.SOAPField, error) {
	r := decl.node.first(nsXSD, "restriction")
	if r == nil { // list or union
		return map[string]any{"type": "string"}, nil, nil
	}
	s := map[string]any{"type": "string"}
	if base := r.attr("base"); base != "" {
		var err error
		if s, _, err = b.typeSchema(r.qname(base), path); err != nil {
			return nil, nil, err
		}
	}
	if s["type"] == "string" {
		var enum []any
		for _, e := range r.all(nsXSD, "enumeration") {
			enum = append(enum, e.attr("value"))
		}
		if len(enum) > 0 {
			s["enum"] = enum
		}
	}
	return s, nil, nil
}

func (b *fieldBuilder) complexType(decl xsdDecl, path []xml.Name) (map[string]any, []model.SOAPField, error) {
	if sc := decl.node.first(nsXSD, "simpleContent"); sc != nil {
		b.warn("attributes on a text element were left out")
		for _, kind := range []string{"extension", "restriction"} {
			if e := sc.first(nsXSD, kind); e != nil {
				return b.typeSchema(e.qname(e.attr("base")), path)
			}
		}
	}
	props := map[string]any{}
	var required []any
	var fields []model.SOAPField

	body := decl.node
	if cc := body.first(nsXSD, "complexContent"); cc != nil {
		if e := cc.first(nsXSD, "extension"); e != nil {
			s, inherited, err := b.typeSchema(e.qname(e.attr("base")), path)
			if err != nil {
				return nil, nil, err
			}
			for k, v := range asMap(s["properties"]) {
				props[k] = v
			}
			required = append(required, asSlice(s["required"])...)
			fields = append(fields, inherited...)
			body = e
		} else if r := cc.first(nsXSD, "restriction"); r != nil {
			body = r
		}
	}
	if err := b.particles(xsdDecl{body, decl.targetNS, decl.qualified}, false, path, props, &required, &fields); err != nil {
		return nil, nil, err
	}
	out := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		out["required"] = uniqueStrings(required)
	}
	return out, fields, nil
}

func (b *fieldBuilder) particles(parent xsdDecl, optional bool, path []xml.Name, props map[string]any, required *[]any, fields *[]model.SOAPField) error {
	for _, c := range parent.node.children {
		if c.name.Space != nsXSD {
			continue
		}
		inner := xsdDecl{c, parent.targetNS, parent.qualified}
		opt := optional || c.attr("minOccurs") == "0"
		switch c.name.Local {
		case "sequence", "all", "choice":
			if m := c.attr("maxOccurs"); m != "" && m != "1" && m != "0" {
				b.warn("a repeated group of fields can only be sent once")
			}
			if c.name.Local == "choice" {
				opt = true
				b.warn("some fields are alternatives (xsd:choice); send only one of them")
			}
			if err := b.particles(inner, opt, path, props, required, fields); err != nil {
				return err
			}
		case "group":
			q := c.qname(c.attr("ref"))
			g, ok := b.doc.groups[q]
			if !ok {
				return fmt.Errorf("group %s is not defined in this file", c.attr("ref"))
			}
			mark := xml.Name{Space: "group " + q.Space, Local: q.Local}
			if slices.Contains(path, mark) {
				return errRecursive
			}
			if err := b.particles(g, opt, append(slices.Clone(path), mark), props, required, fields); err != nil {
				return err
			}
		case "attribute", "attributeGroup", "anyAttribute":
			b.warn("XML attribute %q was left out", c.attr("name"))
		case "any":
			b.warn("free-form XML (xsd:any) was left out")
		case "element":
			if err := b.element(inner, opt, path, props, required, fields); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *fieldBuilder) element(decl xsdDecl, opt bool, path []xml.Name, props map[string]any, required *[]any, fields *[]model.SOAPField) error {
	if b.elements++; b.elements > maxSchemaNodes {
		return errors.New("its input has too many fields")
	}
	c := decl.node
	field := model.SOAPField{Name: c.attr("name")}
	if form := c.attr("form"); form == "qualified" || (decl.qualified && form != "unqualified") {
		field.Namespace = decl.targetNS
	}
	var s map[string]any
	var err error
	if ref := c.attr("ref"); ref != "" {
		q := c.qname(ref)
		global, ok := b.doc.elements[q]
		if !ok {
			return fmt.Errorf("element %s is not defined in this file; merge imported schemas into the WSDL first", q.Local)
		}
		field.Name, field.Namespace = q.Local, q.Space
		// An element can contain itself by reference, so refs are tracked alongside types.
		mark := xml.Name{Space: "element " + q.Space, Local: q.Local}
		if slices.Contains(path, mark) {
			err = errRecursive
		} else {
			s, field.Fields, err = b.elementContent(global, append(slices.Clone(path), mark))
		}
	} else {
		s, field.Fields, err = b.elementContent(decl, path)
	}
	if errors.Is(err, errRecursive) && opt {
		b.warn("recursive field %q was left out", field.Name)
		return nil
	}
	if err != nil {
		return err
	}
	if m := c.attr("maxOccurs"); m != "" && m != "1" && m != "0" {
		field.Repeated = true
		s = map[string]any{"type": "array", "items": s}
	}
	props[field.Name] = s
	if !opt {
		*required = append(*required, field.Name)
	}
	*fields = append(*fields, field)
	return nil
}

func xsdBuiltin(local string) map[string]any {
	switch local {
	case "boolean":
		return map[string]any{"type": "boolean"}
	case "int", "integer", "long", "short", "byte", "unsignedInt", "unsignedLong", "unsignedShort", "unsignedByte",
		"nonNegativeInteger", "positiveInteger", "negativeInteger", "nonPositiveInteger":
		return map[string]any{"type": "integer"}
	case "decimal", "double", "float":
		return map[string]any{"type": "number"}
	case "date":
		return map[string]any{"type": "string", "format": "date"}
	case "dateTime":
		return map[string]any{"type": "string", "format": "date-time"}
	case "base64Binary":
		return map[string]any{"type": "string", "contentEncoding": "base64"}
	}
	return map[string]any{"type": "string"}
}

// pairSOAP proposes a snapshot read and a compensating operation for each write, by shared nouns.
// A pair is proposed only when the write's own arguments are enough to call the other operation.
func pairSOAP(tools []model.ToolDef) {
	verb := func(t model.ToolDef) string { return append(words(t.Method), "")[0] }
	nouns := func(t model.ToolDef) []string {
		ws := words(t.Method)
		return ws[min(1, len(ws)):]
	}
	callableFrom := func(target, source model.ToolDef) bool {
		have := asMap(source.InputSchema["properties"])
		for _, r := range asSlice(target.InputSchema["required"]) {
			if have[asString(r)] == nil {
				return false
			}
		}
		return true
	}
	for i := range tools {
		w := &tools[i]
		if w.ReadOnly {
			continue
		}
		best := 0
		for _, r := range tools {
			if !r.ReadOnly || !callableFrom(r, *w) {
				continue
			}
			score := 0
			for _, a := range nouns(*w) {
				for _, n := range nouns(r) {
					if a == n {
						score++
					}
				}
			}
			if score > best {
				best = score
				w.SuggestedSnapshot = &model.SnapshotRef{ToolName: r.Name, MethodOrOperation: r.Method}
			}
		}
		if compensatingVerbs[verb(*w)] {
			continue // undoing an undo is a judgement call for a person
		}
		for _, c := range tools {
			if compensatingVerbs[verb(c)] && callableFrom(c, *w) &&
				strings.Join(nouns(c), " ") == strings.Join(nouns(*w), " ") {
				w.SuggestedRollback = &model.RollbackRef{
					ToolName: c.Name, MethodOrOperation: c.Method,
					Notes: "Compensating operation matched by name; confirm it fully reverses the write",
				}
				break
			}
		}
	}
}
