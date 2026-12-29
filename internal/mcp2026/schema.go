package mcp2026

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// compileSchema prepares a tool's input schema. Tool schemas are self-contained; nothing is fetched.
func compileSchema(name string, schema map[string]any) (*jsonschema.Schema, error) {
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.UseLoader(noLoader{})
	url := "mem:///" + name + ".json"
	if err := c.AddResource(url, doc); err != nil {
		return nil, err
	}
	return c.Compile(url)
}

type noLoader struct{}

func (noLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("external schema %s is not loaded", url)
}

// decodeArgs keeps numbers as written, so 75.10 or a 20-digit ID reaches the upstream unchanged.
func decodeArgs(raw json.RawMessage) (map[string]any, error) {
	args := map[string]any{}
	if len(raw) == 0 {
		return args, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&args); err != nil || args == nil {
		return nil, errors.New("arguments must be a JSON object")
	}
	if err := checkNumbers(args); err != nil {
		return nil, err
	}
	if budget := maxExpanded; !fits(args, 0, 0, &budget) {
		return nil, errors.New("arguments are nested too deeply, or their names are too long")
	}
	return args, nil
}

const (
	maxDepth    = 64
	maxExpanded = 8 << 20
)

// fits bounds what arguments grow to when every value is written with its full path, as filter[a][b]=1 and error
// messages do. Without it, one request of 1 MB could take gigabytes.
func fits(v any, depth, path int, budget *int) bool {
	if depth > maxDepth {
		return false
	}
	*budget -= path
	if *budget < 0 {
		return false
	}
	switch x := v.(type) {
	case map[string]any:
		for k, item := range x {
			if !fits(item, depth+1, path+len(k)+2, budget) {
				return false
			}
		}
	case []any:
		for _, item := range x {
			if !fits(item, depth+1, path+8, budget) {
				return false
			}
		}
	}
	return true
}

// checkNumbers refuses numbers like 1e999999: nine bytes that take the schema validator milliseconds each.
func checkNumbers(v any) error {
	switch x := v.(type) {
	case json.Number:
		s := x.String()
		if i := strings.IndexAny(s, "eE"); i >= 0 {
			if exp, err := strconv.Atoi(s[i+1:]); err != nil || exp > 400 || exp < -400 {
				return fmt.Errorf("number %.40s is out of range", s)
			}
		}
		if len(s) > 400 {
			return fmt.Errorf("number %.40s... is too long", s)
		}
	case map[string]any:
		for _, item := range x {
			if err := checkNumbers(item); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range x {
			if err := checkNumbers(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// validating lets two large calls at a time check their arguments. A list of 200,000 wrong values needs over 100 MB for
// its errors, so many of those at once would use up the memory.
var validating = make(chan struct{}, 2)

const largeArgs = 64 << 10

func validateInTurn(s *jsonschema.Schema, args map[string]any, size int) error {
	if size > largeArgs {
		validating <- struct{}{}
		defer func() { <-validating }()
	}
	return validateArgs(s, args)
}

func validateArgs(s *jsonschema.Schema, args map[string]any) error {
	err := s.Validate(args)
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return err
	}
	all := strings.Split(ve.Error(), "\n")[1:]
	var lines []string
	for _, l := range all[:min(10, len(all))] { // a long list of wrong items would come back several times its size
		lines = append(lines, fmt.Sprintf("%.300s", strings.TrimLeft(l, " -")))
	}
	if more := len(all) - len(lines); more > 0 {
		lines = append(lines, fmt.Sprintf("and %d more", more))
	}
	return errors.New("invalid arguments: " + strings.Join(lines, "; "))
}
