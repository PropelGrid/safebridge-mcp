//go:build js && wasm

// Command try is the parser behind propelgrid.io/try. It runs in the visitor's browser and has no way to send anything.
package main

import (
	"encoding/json"
	"syscall/js"

	"github.com/propelgrid/safebridge-mcp/internal/model"
	"github.com/propelgrid/safebridge-mcp/internal/parsers"
)

type tool struct {
	Name     string   `json:"name"`
	Op       string   `json:"op"`
	Read     bool     `json:"read"`
	Snapshot string   `json:"snapshot,omitempty"`
	Rollback string   `json:"rollback,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

type result struct {
	Error       string             `json:"error,omitempty"`
	Format      string             `json:"format,omitempty"`
	Tools       []tool             `json:"tools,omitempty"`
	LeftOut     []string           `json:"leftOut,omitempty"`
	Credentials []model.Credential `json:"credentials,omitempty"`
}

func inspect(name string, data []byte) result {
	specs, err := parsers.Parse([]parsers.Input{{Name: name, Data: data}})
	if err != nil {
		return result{Error: err.Error()}
	}
	s := specs[0]
	r := result{Format: s.Format, LeftOut: s.Notes, Credentials: s.Setup}
	for _, t := range s.Tools {
		r.Tools = append(r.Tools, tool{t.Name, t.Operation(), t.ReadOnly, t.SuggestedSnapshot.Text(), t.SuggestedRollback.Text(), t.Warnings})
	}
	return r
}

func main() {
	js.Global().Set("safebridgeInspect", js.FuncOf(func(_ js.Value, args []js.Value) any {
		data := make([]byte, args[1].Get("length").Int())
		js.CopyBytesToGo(data, args[1])
		out, err := json.Marshal(inspect(args[0].String(), data))
		if err != nil {
			return `{"error":"The result could not be shown."}`
		}
		return string(out)
	}))
	select {}
}
