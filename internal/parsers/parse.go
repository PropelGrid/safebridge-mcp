package parsers

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/propelgrid/safebridge-mcp/internal/model"
)

// Spec is one parsed input file.
type Spec struct {
	File   string
	Format string
	Tools  []model.ToolDef
	Notes  []string           // operations left out, and why
	Setup  []model.Credential // secrets the spec asks for
}

func (s *Spec) note(format string, args ...any) {
	s.Notes = append(s.Notes, fmt.Sprintf(format, args...))
}

// Input is one spec to parse. Name is its file name.
type Input struct {
	Name string
	Data []byte
}

// ParseFiles reads the files and parses them.
func ParseFiles(files []string) ([]Spec, error) {
	var inputs []Input
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, Input{filepath.Base(f), data})
	}
	return Parse(inputs)
}

// Parse detects each input's format, parses it, and rejects ambiguous results.
func Parse(inputs []Input) ([]Spec, error) {
	var specs []Spec
	toolSource := map[string]string{}
	fileSeen := map[string]bool{}
	for _, in := range inputs {
		base := in.Name
		if fileSeen[base] {
			return nil, fmt.Errorf("two inputs are named %s; rename one, because safebridge.yaml refers to specs by file name", base)
		}
		fileSeen[base] = true

		parse := parseOpenAPI
		if bytes.HasPrefix(bytes.TrimSpace(bytes.TrimPrefix(in.Data, []byte("\xef\xbb\xbf"))), []byte("<")) {
			parse = parseWSDL
		}
		spec, err := parse(base, in.Data)
		if err != nil {
			return nil, err
		}
		if len(spec.Tools) == 0 {
			return nil, fmt.Errorf("%s has no operations that can be served. %s", base, strings.Join(spec.Notes[:min(3, len(spec.Notes))], ". "))
		}
		for _, t := range spec.Tools {
			if t.Name == "" {
				return nil, fmt.Errorf("%s: %s %s has no usable name; give it an ASCII operationId", base, t.Method, t.Path)
			}
			if prev, dup := toolSource[t.Name]; dup {
				return nil, fmt.Errorf("tool name %q comes from both %s and %s; make the operation names distinct", t.Name, prev, base)
			}
			toolSource[t.Name] = base
		}
		specs = append(specs, *spec)
	}
	return specs, nil
}
