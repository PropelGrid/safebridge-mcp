package mcp2026

import (
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/propelgrid/safebridge-mcp/internal/model"
	"github.com/propelgrid/safebridge-mcp/internal/parsers"
)

// Many services read an empty ID or list in a write as "all". So a write never sends one, and must name a record,
// unless the person who approved it listed the argument under allow_empty. This runs before the request is built.

// part is one argument, or something inside one, as the spec describes it.
type part struct {
	location   string // as in ParamMapping, or "soap"
	id         bool
	required   bool
	allowEmpty bool // by the spec
	nested     bool
	list       bool
	open       bool // takes more than its parts
	loose      bool // an ID only together with its siblings
	holds      idKind
	parts      map[string]part // anyKey describes those that the spec does not name
}

const anyKey = "*"

// idKind says what is the ID inside an argument named like one.
type idKind int

const (
	notAnID   idKind = iota
	idInValue        // claimId: {value, scheme}
	idByName         // claimIds: {customerId, note}
	idInAny          // reference: {type, text}: at least one must be filled
)

var valueNames = map[string]bool{"value": true, "val": true, "text": true, "content": true}

func kindOf(isID bool, names []string) idKind {
	switch {
	case !isID:
		return notAnID
	case slices.ContainsFunc(names, isValueName):
		return idInValue
	case slices.ContainsFunc(names, parsers.LooksLikeID):
		return idByName
	}
	return idInAny
}

func isValueName(name string) bool { return valueNames[strings.ToLower(strings.Trim(name, "_$#@"))] }

// inner says whether something inside an argument of this kind is an ID. A list always is: .NET writes claimIds as
// {"string": [...]}.
func (k idKind) inner(name string, list bool) (id, loose bool) {
	switch k {
	case idInValue:
		return list || isValueName(name), false
	case idInAny:
		return true, !list
	}
	return parsers.LooksLikeID(name) || (k == idByName && list), false
}

func partsOf(t model.ToolDef) map[string]part {
	out := map[string]part{}
	if t.Protocol == model.ProtocolSOAP {
		return soapParts(t.SOAP.Fields, notAnID)
	}
	props, _ := t.InputSchema["properties"].(map[string]any)
	for _, p := range t.Params {
		location := p.Location
		if location == "rawbody" {
			location = "body"
		}
		part := schemaPart(p.WireName(), location, []any{props[p.Name]}, notAnID, p.AllowEmpty)
		part.required, part.nested = p.Required, false
		if p.Location == "rawbody" && part.list && len(part.parts) == 0 {
			part.id = true // a body that is only a list of plain values, such as [17, 18], says which records
		}
		out[p.Name] = part
	}
	return out
}

func soapParts(fields []model.SOAPField, in idKind) map[string]part {
	out := map[string]part{}
	for _, f := range fields {
		p := part{location: "soap", nested: true}
		p.id, p.loose = in.inner(f.Name, f.Repeated)
		names := make([]string, len(f.Fields))
		for i, inner := range f.Fields {
			names[i] = inner.Name
		}
		p.holds = kindOf(p.id, names)
		p.parts = soapParts(f.Fields, p.holds)
		out[f.Name] = p
	}
	return out
}

// schemaPart reads every schema that the value may follow: the choices of an anyOf count as one.
func schemaPart(name, location string, schemas []any, in idKind, allowEmpty bool) part {
	p := part{location: location, allowEmpty: allowEmpty, nested: true, parts: map[string]part{}}
	props := map[string][]any{}
	var rest []any
	var read func(schemas []any)
	read = func(schemas []any) {
		for _, s := range schemas {
			schema, _ := s.(map[string]any)
			inner, _ := schema["properties"].(map[string]any)
			for k, v := range inner {
				props[k] = append(props[k], v)
			}
			more, given := schema["additionalProperties"]
			if more != false && (given || len(inner) > 0) {
				p.open = true
			}
			if m, ok := more.(map[string]any); ok && len(m) > 0 {
				rest = append(rest, m)
			}
			if items, ok := schema["items"]; ok {
				p.list = true
				read([]any{items})
			}
			for _, k := range []string{"anyOf", "oneOf", "allOf"} {
				choices, _ := schema[k].([]any)
				read(choices)
			}
		}
	}
	read(schemas)
	p.id, p.loose = in.inner(name, p.list)
	p.holds = kindOf(p.id, slices.Collect(maps.Keys(props)))
	for k, v := range props {
		p.parts[k] = schemaPart(k, location, v, p.holds, allowEmpty)
	}
	if rest != nil {
		p.parts[anyKey] = schemaPart(anyKey, location, rest, p.holds, allowEmpty)
	}
	return p
}

// inside finds the part for one argument inside p, and what to call it in messages.
func (p part) inside(name string, v any) (part, string) {
	if inner, ok := p.parts[name]; ok {
		return inner, name
	}
	_, isList := v.([]any)
	id, loose := p.holds.inner(name, isList)
	inner, ok := p.parts[anyKey]
	if !ok {
		return part{location: p.location, id: id, loose: loose, holds: kindOf(id, nil), allowEmpty: p.allowEmpty, nested: true}, name
	}
	if id && !inner.id {
		inner.id, inner.loose, inner.holds = true, loose, kindOf(true, slices.Collect(maps.Keys(inner.parts)))
	}
	return inner, anyKey
}

type emptyCheck struct {
	tool  model.ToolDef
	named bool // some ID has a value
	err   error
}

func checkEmpty(t model.ToolDef, args map[string]any) error {
	c := &emptyCheck{tool: t}
	parts := partsOf(t)
	for _, name := range slices.Sorted(maps.Keys(args)) {
		if p, ok := parts[name]; ok && p.location != "path" { // a path is never built with an empty part
			c.walk(p, name, args[name])
		}
	}
	if c.err != nil || t.ReadOnly || c.named || t.MayLackID || namesRecordOtherwise(t) {
		return c.err
	}
	var ids []string
	findIDs(parts, "", func(path string) {
		if !slices.Contains(t.MayBeEmpty, path) {
			ids = append(ids, path)
		}
	})
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	list := strings.Join(ids[:min(5, len(ids))], ", ")
	if more := len(ids) - 5; more > 0 {
		list += fmt.Sprintf(" (and %d more)", more)
	}
	return fmt.Errorf("the call does not say which record to change: give one of %s. If this write needs none, set allow_without_id: true under writes.%s in safebridge.yaml", list, t.Name)
}

// namesRecordOtherwise covers writes that say what they change in the path, or that make something new.
func namesRecordOtherwise(t model.ToolDef) bool {
	if t.Protocol == model.ProtocolSOAP {
		return parsers.Creates(t.Method)
	}
	return t.Method == http.MethodPost || slices.ContainsFunc(t.Params, func(p model.ParamMapping) bool { return p.Location == "path" })
}

func findIDs(parts map[string]part, prefix string, found func(string)) {
	for name, p := range parts {
		if p.location == "header" || p.location == "cookie" { // X-Request-Id is not a record
			continue
		}
		if len(p.parts) > 0 {
			findIDs(p.parts, prefix+name+".", found)
		} else if p.id {
			found(prefix + name)
		}
	}
}

func isBlank(v any) bool {
	m, isMap := v.(map[string]any)
	return v == nil || v == "" || (isMap && !slices.ContainsFunc(slices.Collect(maps.Values(m)), func(v any) bool { return v != nil }))
}

func (c *emptyCheck) walk(p part, path string, v any) {
	write := !c.tool.ReadOnly
	inAddress := p.location == "query" || p.location == "header" || p.location == "cookie"
	vanishes := p.location != "body" // only JSON can say "an empty list"; elsewhere it looks like nothing was given
	switch x := v.(type) {
	case nil:
		return
	case string:
		if x == "" || (write && p.id && strings.TrimSpace(x) == "") {
			c.refuseIf((write && p.id && !p.loose) || (inAddress && !(p.allowEmpty && !write) && (p.required || p.nested)), path, p)
			return
		}
	case []any:
		if !slices.ContainsFunc(x, func(item any) bool { return !isBlank(item) }) {
			c.refuseIf((write && (p.id || vanishes)) || (len(x) == 0 && vanishes) || (inAddress && !p.allowEmpty), path, p)
			return
		}
		for _, item := range x {
			if isBlank(item) {
				c.refuseIf(write && (p.id || (vanishes && item != "")), path, p) // one empty line of an address is fine
			} else {
				c.walk(p, path, item)
			}
		}
		return
	case map[string]any:
		if isBlank(x) {
			c.refuseIf((write && (p.id || vanishes)) || inAddress, path, p)
			return
		}
		empty := p.holds == idInAny
		for _, k := range slices.Sorted(maps.Keys(x)) {
			inner, called := p.inside(k, x[k])
			c.walk(inner, path+"."+called, x[k])
			s, isText := x[k].(string)
			empty = empty && (x[k] == nil || (isText && strings.TrimSpace(s) == ""))
		}
		c.refuseIf(write && empty, path, p)
		return
	}
	if p.id && p.location != "header" && p.location != "cookie" {
		c.named = true
	}
}

func (c *emptyCheck) refuseIf(bad bool, path string, p part) {
	switch {
	case !bad || c.err != nil || slices.Contains(c.tool.MayBeEmpty, path):
	case !c.tool.ReadOnly:
		c.err = fmt.Errorf("argument %q must not be empty, because some services read that as \"all\"; if this one does not, add it to writes.%s.allow_empty in safebridge.yaml", path, c.tool.Name)
	case p.required:
		c.err = fmt.Errorf("argument %q must not be empty", path)
	default:
		c.err = fmt.Errorf("argument %q must not be empty; leave it out instead", path)
	}
}

// checkAllowEmpty catches misspelled entries, which would otherwise only show up as refused calls.
func checkAllowEmpty(t model.ToolDef, allowed []string) error {
	const no, maybe, yes = 0, 1, 2
	var known func(parts map[string]part, path string) int
	known = func(parts map[string]part, path string) int {
		best := no
		for name, p := range parts {
			if p.location == "path" {
				continue
			}
			if path == name {
				return yes
			}
			if rest, inside := strings.CutPrefix(path, name+"."); inside {
				best = max(best, known(p.parts, rest))
				if p.open || (len(p.parts) == 0 && p.location != "soap") {
					best = max(best, maybe)
				}
			}
		}
		return best
	}
	parts := partsOf(t)
	for _, path := range allowed {
		switch known(parts, path) {
		case no:
			return fmt.Errorf("safebridge.yaml: writes.%s.allow_empty has %q, which is not an argument that can be empty; write nested ones as outer.inner", t.Name, path)
		case maybe:
			log.Printf("warning: writes.%s.allow_empty has %q, which the spec does not mention; check the spelling", t.Name, path)
		}
	}
	return nil
}
