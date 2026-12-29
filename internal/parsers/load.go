package parsers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// loadDocument reads JSON or YAML into plain maps, slices and strings. Numbers keep their exact text, and YAML keys and
// dates stay the strings they look like, so "404:" and 2022-11-28 survive.
func loadDocument(data []byte) (map[string]any, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		var root map[string]any
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		err := dec.Decode(&root)
		if err == nil {
			return root, nil
		}
		// YAML also has a {flow: style}, so that gets its chance before we give up.
		if fromYAML, yamlErr := loadYAML(data); yamlErr == nil {
			return fromYAML, nil
		}
		return nil, err
	}
	return loadYAML(data)
}

func loadYAML(data []byte) (map[string]any, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return nil, errors.New("the file is empty")
	}
	v, err := (&yamlLoader{map[*yaml.Node]any{}, map[*yaml.Node]bool{}}).value(doc.Content[0])
	if err != nil {
		return nil, err
	}
	root, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("the file is not a mapping")
	}
	return root, nil
}

// yamlLoader shares the value of a repeated anchor instead of copying it, so nested aliases cannot blow up memory.
type yamlLoader struct {
	done map[*yaml.Node]any
	open map[*yaml.Node]bool
}

func (l *yamlLoader) value(n *yaml.Node) (any, error) {
	if n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if v, ok := l.done[n]; ok {
		return v, nil
	}
	if l.open[n] {
		return nil, fmt.Errorf("line %d: an anchor contains itself", n.Line)
	}
	l.open[n] = true
	defer delete(l.open, n)
	v, err := l.build(n)
	if err == nil {
		l.done[n] = v
	}
	return v, err
}

func (l *yamlLoader) build(n *yaml.Node) (any, error) {
	switch n.Kind {
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			v, err := l.value(c)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case yaml.MappingNode:
		out, seen := map[string]any{}, map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			v, err := l.value(n.Content[i+1])
			if err != nil {
				return nil, err
			}
			if n.Content[i].Tag != "!!merge" {
				if seen[n.Content[i].Value] {
					return nil, fmt.Errorf("line %d: %q appears twice", n.Content[i].Line, n.Content[i].Value)
				}
				seen[n.Content[i].Value] = true
				out[n.Content[i].Value] = v
				continue
			}
			bases, isList := v.([]any)
			if !isList {
				bases = []any{v}
			}
			for _, base := range bases {
				for k, bv := range asMap(base) {
					if _, set := out[k]; !set {
						out[k] = bv
					}
				}
			}
		}
		return out, nil
	}
	switch n.Tag {
	case "!!null":
		return nil, nil
	case "!!bool", "!!int", "!!float":
		if n.Tag != "!!bool" && json.Valid([]byte(n.Value)) {
			return json.Number(n.Value), nil
		}
		var v any
		err := n.Decode(&v)
		return v, err
	}
	return n.Value, nil
}

// resolveRef follows a local $ref. When it cannot, because the target is in another file or missing, the result still
// has its $ref.
func resolveRef(root, node map[string]any, depth int) map[string]any {
	ref := asString(node["$ref"])
	if ref == "" || depth > 8 || !strings.HasPrefix(ref, "#/") {
		return node
	}
	var curr any = root
	for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
		if decoded, err := url.PathUnescape(part); err == nil {
			part = decoded
		}
		part = strings.NewReplacer("~1", "/", "~0", "~").Replace(part)
		if list, ok := curr.([]any); ok {
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(list) {
				return node
			}
			curr = list[i]
			continue
		}
		curr = asMap(curr)[part]
	}
	target, ok := curr.(map[string]any)
	if !ok {
		return node
	}
	return resolveRef(root, target, depth+1)
}
