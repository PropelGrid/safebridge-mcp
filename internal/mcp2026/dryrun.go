package mcp2026

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/propelgrid/safebridge-mcp/internal/model"
	"github.com/propelgrid/safebridge-mcp/internal/parsers"
)

// DryRun validates a call and describes the snapshot, the request and the rollback. It makes no network calls.
func DryRun(cat *model.CompiledCatalog, cfg *model.SafeWriteConfig, name, rawArgs string) (string, error) {
	if cfg == nil {
		cfg = &model.SafeWriteConfig{}
	}
	if _, err := parsers.ApplyOverrides(cat.Tools, cfg.Overrides); err != nil {
		return "", err
	}
	if err := checkCatalog(cat); err != nil {
		return "", err
	}
	tools := map[string]model.ToolDef{}
	for _, t := range cat.Tools {
		tools[t.Name] = t
	}
	tool, ok := tools[name]
	if !ok {
		return "", fmt.Errorf("no tool %q in this catalog", name)
	}
	args, err := decodeArgs(json.RawMessage(rawArgs))
	if err != nil {
		return "", err
	}
	schema, err := compileSchema(name, tool.InputSchema)
	if err != nil {
		return "", err
	}
	if err := validateArgs(schema, args); err != nil {
		return "", err
	}
	tool.MayBeEmpty, tool.MayLackID = cfg.Writes[name].AllowEmpty, cfg.Writes[name].NoIDOK
	if err := checkAllowEmpty(tool, tool.MayBeEmpty); err != nil {
		return "", err
	}
	exec, err := NewExecutor(cfg.Upstreams, time.Second, 1)
	if err != nil {
		return "", err
	}
	describe := func(t model.ToolDef, a map[string]any) (string, error) {
		req, err := exec.Build(context.Background(), t, a)
		if err != nil {
			return "", err
		}
		return "   " + strings.ReplaceAll(strings.TrimRight(exec.Describe(req, t), "\n"), "\n", "\n   ") + "\n", nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "DRY RUN of %s: nothing was sent.\n\n", name)
	request, err := describe(tool, args)
	if err != nil {
		return "", err
	}
	if tool.ReadOnly {
		fmt.Fprintf(&b, "Request\n%s", request)
		return b.String(), nil
	}

	policy, reviewed := cfg.Writes[name]
	if !reviewed {
		policy = model.WritePolicy{PreSnapshot: tool.SuggestedSnapshot, Rollback: tool.SuggestedRollback}
	}
	b.WriteString("1. Snapshot the current state\n")
	if ref := policy.PreSnapshot; ref == nil {
		b.WriteString("   None: this write has no matching read.\n")
	} else {
		snap, ok := tools[ref.ToolName]
		if !ok {
			return "", fmt.Errorf("snapshot tool %q is not in this catalog", ref.ToolName)
		}
		snapArgs, err := SnapshotArgs(tool, snap, args)
		if err != nil {
			return "", fmt.Errorf("snapshot: %w", err)
		}
		text, err := describe(snap, snapArgs)
		if err != nil {
			return "", fmt.Errorf("snapshot: %w", err)
		}
		b.WriteString(text)
	}
	b.WriteString("\n2. Send the write\n" + request)
	if policy.PreSnapshot != nil && policy.PreSnapshot.ConcurrencyHeader != "" {
		fmt.Fprintf(&b, "   plus %s: the snapshot's ETag, if the upstream sends one\n", policy.PreSnapshot.ConcurrencyHeader)
	}
	b.WriteString("\n3. If it has to be undone\n")
	if r := policy.Rollback; r == nil {
		b.WriteString("   No rollback is known. Treat this write as permanent.\n")
	} else {
		fmt.Fprintf(&b, "   %s\n", strings.TrimSpace(r.MethodOrOperation+" "+r.Path))
		if r.Notes != "" {
			fmt.Fprintf(&b, "   %s\n", r.Notes)
		}
	}
	status := "not approved in safebridge.yaml"
	if policy.Approved {
		status = "approved in safebridge.yaml"
	}
	fmt.Fprintf(&b, "\nStatus: %s. Running it also needs serve --enable-writes and a licence.\n", status)
	return b.String(), nil
}
