package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/propelgrid/safebridge-mcp/internal/mcp2026"
	"github.com/propelgrid/safebridge-mcp/internal/model"
	"github.com/propelgrid/safebridge-mcp/internal/parsers"
)

const listTTLMs = 300_000

// addInputs lets specs be given with -i (repeatable) or as plain arguments.
func addInputs(c *cobra.Command) func(args []string) ([]parsers.Spec, error) {
	var inputs []string
	c.Flags().StringArrayVarP(&inputs, "input", "i", nil, "Swagger 2.0, OpenAPI 3.x or WSDL file (repeatable)")
	return func(args []string) ([]parsers.Spec, error) {
		all := append(slices.Clone(inputs), args...)
		if len(all) == 0 {
			return nil, errors.New("give at least one spec file with -i")
		}
		return parsers.ParseFiles(all)
	}
}

func inspectCmd() *cobra.Command {
	c := &cobra.Command{Use: "inspect -i SPEC...", Short: "Show what each spec would expose, without writing anything"}
	load := addInputs(c)
	c.RunE = func(c *cobra.Command, args []string) error {
		specs, err := load(args)
		if err != nil {
			return err
		}
		out := c.OutOrStdout()
		for _, s := range specs {
			fmt.Fprintf(out, "%s: %s\n", s.File, s.Format)
			if base := s.Tools[0].BaseURL; !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
				fmt.Fprintf(out, "  warning: no usable server address (%q); set upstreams.%q.base_url in safebridge.yaml\n", base, s.File)
			}
			printTools(out, "Read Operations", s.Tools, true)
			printTools(out, "Write Operations", s.Tools, false)
			printNotes(out, "  ", s.Notes)
			if len(s.Setup) > 0 {
				fmt.Fprintf(out, "  Credentials, under upstreams.%q in safebridge.yaml:\n", s.File)
				for _, c := range s.Setup {
					fmt.Fprintf(out, "    %s: %s\n", c.In, c.Name)
				}
			}
			fmt.Fprintln(out)
		}
		return nil
	}
	return c
}

func printNotes(out io.Writer, indent string, notes []string) {
	if len(notes) == 0 {
		return
	}
	fmt.Fprintf(out, "%sLeft out (%d)\n", indent, len(notes))
	for _, n := range notes {
		fmt.Fprintf(out, "%s  %s\n", indent, n)
	}
}

func printTools(out io.Writer, title string, tools []model.ToolDef, readOnly bool) {
	var pick []model.ToolDef
	for _, t := range tools {
		if t.ReadOnly == readOnly {
			pick = append(pick, t)
		}
	}
	fmt.Fprintf(out, "  %s (%d)\n", title, len(pick))
	for _, t := range pick {
		fmt.Fprintf(out, "    %s  [%s]\n", t.Name, t.Operation())
		if !readOnly {
			fmt.Fprintf(out, "      snapshot: %s\n      rollback: %s\n", cmp.Or(t.SuggestedSnapshot.Text(), "none found"), cmp.Or(t.SuggestedRollback.Text(), "none found"))
		}
		for _, w := range t.Warnings {
			fmt.Fprintf(out, "      warning: %s\n", w)
		}
	}
}

func compileCmd() *cobra.Command {
	var mode, dir, config string
	c := &cobra.Command{Use: "compile -i SPEC... -o DIR", Short: "Write the tool catalog that serve loads"}
	load := addInputs(c)
	c.Flags().StringVar(&mode, "mode", "readonly", "readonly or full")
	c.Flags().StringVarP(&dir, "output", "o", "./dist", "output directory")
	c.Flags().StringVar(&config, "config", "", "safebridge.yaml whose overrides correct the read/write guesses")
	c.RunE = func(c *cobra.Command, args []string) error {
		if mode != "readonly" && mode != "full" {
			return fmt.Errorf("--mode must be readonly or full, not %q", mode)
		}
		specs, err := load(args)
		if err != nil {
			return err
		}
		var sources []string
		var infos []model.SpecInfo
		leftOut := 0
		for _, s := range specs {
			sources = append(sources, s.File)
			infos = append(infos, model.SpecInfo{File: s.File, Format: s.Format, LeftOut: s.Notes, Credentials: s.Setup})
			leftOut += len(s.Notes)
		}
		cfg, err := loadConfig(config)
		if err != nil {
			return err
		}
		if cfg != nil {
			var tools []model.ToolDef
			for _, s := range specs {
				tools = append(tools, s.Tools...)
			}
			unknown, err := parsers.ApplyOverrides(tools, cfg.Overrides)
			if err != nil {
				return fmt.Errorf("%s: %w", config, err)
			}
			if len(unknown) > 0 {
				return fmt.Errorf("%s: overrides names tools these specs do not have: %s", config, strings.Join(unknown, ", "))
			}
			specs = []parsers.Spec{{Tools: tools}}
		}
		cat := model.CompiledCatalog{CatalogVersion: 1, ProtocolVersion: mcp2026.ProtocolVersion, Mode: mode, TTLMs: listTTLMs, Tools: []model.ToolDef{}, Sources: sources, Specs: infos}
		var firstWrite *model.ToolDef
		reads := 0
		for _, s := range specs {
			for _, t := range s.Tools {
				if t.ReadOnly {
					reads++
				} else if mode == "readonly" {
					continue
				} else if firstWrite == nil {
					firstWrite = &t
				}
				cat.Tools = append(cat.Tools, t)
			}
		}
		slices.SortFunc(cat.Tools, func(a, b model.ToolDef) int { return strings.Compare(a.Name, b.Name) })
		data, err := json.MarshalIndent(cat, "", "  ")
		if err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		path := filepath.Join(dir, "catalog.json")
		if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
			return err
		}
		out := c.OutOrStdout()
		fmt.Fprintf(out, "Wrote %s: %d read tools, %d write tools\n", path, reads, len(cat.Tools)-reads)
		if leftOut > 0 {
			fmt.Fprintf(out, "%d operations could not be used; inspect says why\n", leftOut)
		}
		if firstWrite != nil {
			fmt.Fprintf(out, "Preview a write without sending it:\n  safebridge dry-run --catalog %s --tool %s --args '%s'\n", path, firstWrite.Name, exampleArgs(*firstWrite))
		} else {
			fmt.Fprintf(out, "Next:\n  safebridge serve --catalog %s\n", path)
		}
		return nil
	}
	return c
}

// exampleArgs fills the required arguments with placeholders of the right type.
func exampleArgs(t model.ToolDef) string {
	args := map[string]any{}
	props, _ := t.InputSchema["properties"].(map[string]any)
	var required []string
	switch r := t.InputSchema["required"].(type) {
	case []string:
		required = r
	case []any:
		for _, v := range r {
			required = append(required, fmt.Sprint(v))
		}
	}
	for _, name := range required {
		p, _ := props[name].(map[string]any)
		switch p["type"] {
		case "integer", "number":
			args[name] = 1
		case "boolean":
			args[name] = true
		case "array":
			args[name] = []any{}
		case "object":
			args[name] = map[string]any{}
		default:
			args[name] = "example"
			if e, ok := p["enum"].([]any); ok && len(e) > 0 {
				args[name] = e[0]
			}
		}
	}
	b, _ := json.Marshal(args)
	return string(b)
}

const configHeader = `# SafeBridge write contract. Review every entry: the snapshot and rollback are guesses from your spec.
# A write runs only when its entry says "approved: true" and serve has --enable-writes and a licence.
# With "pre_snapshot: null" it also needs "allow_without_snapshot: true", because nothing would record the state before it.
# A write never sends an empty ID, list or object, unless you name it: "allow_empty: [invoiceNumber]".
# One that names no record, such as a PUT that creates one, needs "allow_without_id: true".
`

const upstreamHelp = `# Optional: where each spec's calls go, and the credentials to send. ${NAME} reads an environment variable.
# upstreams:
#   %s:
#     base_url: https://api.internal.example.com/v1
#     headers:
#       Authorization: Bearer ${API_TOKEN}
#     query:                                  # only for systems that want the key in the address
#       api_key: ${API_KEY}
#     servers:                                # only for operations that have their own server in the spec
#       https://files.example.com: https://files.internal.example.com
`

func initWritesCmd() *cobra.Command {
	var path string
	var force bool
	c := &cobra.Command{Use: "init-writes -i SPEC... -o FILE", Short: "Draft the snapshot and rollback contract for every write"}
	load := addInputs(c)
	c.Flags().StringVarP(&path, "output", "o", "safebridge.yaml", "file to write")
	c.Flags().BoolVar(&force, "force", false, "replace an existing file that differs")
	c.RunE = func(c *cobra.Command, args []string) error {
		specs, err := load(args)
		if err != nil {
			return err
		}
		cfg := model.SafeWriteConfig{Version: 1, Writes: map[string]model.WritePolicy{}}
		for _, s := range specs {
			for _, t := range s.Tools {
				if !t.ReadOnly {
					cfg.Writes[t.Name] = model.WritePolicy{Safety: t.Safety, PreSnapshot: t.SuggestedSnapshot, Rollback: t.SuggestedRollback}
				}
			}
		}
		var b bytes.Buffer
		b.WriteString(configHeader)
		fmt.Fprintf(&b, upstreamHelp, specs[0].File)
		enc := yaml.NewEncoder(&b)
		enc.SetIndent(2)
		if err := enc.Encode(cfg); err != nil {
			return err
		}
		if old, err := os.ReadFile(path); err == nil && !bytes.Equal(old, b.Bytes()) && !force {
			return fmt.Errorf("%s already exists and differs, so it may hold your reviewed approvals; use --force to replace it", path)
		}
		if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(c.OutOrStdout(), "Wrote %s: %d writes, none approved yet\n", path, len(cfg.Writes))
		return nil
	}
	return c
}

func loadCatalog(path string) (*model.CompiledCatalog, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cat model.CompiledCatalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return nil, fmt.Errorf("%s is not a SafeBridge catalog: %w", path, err)
	}
	return &cat, nil
}

// loadConfig reads safebridge.yaml. Unknown keys are errors, so a typo cannot silently drop a safeguard.
func loadConfig(path string) (*model.SafeWriteConfig, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg model.SafeWriteConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}
