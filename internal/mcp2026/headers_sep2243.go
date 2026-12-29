package mcp2026

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

const (
	ProtocolVersion = "2026-07-28"

	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo   = "io.modelcontextprotocol/serverInfo"
	extTasks         = "io.modelcontextprotocol/tasks"
)

// headerValue reads a single header, decoding the =?base64?...?= form. A repeated header is invalid.
func headerValue(h http.Header, name string) (value string, present bool, err error) {
	vs := h.Values(name)
	if len(vs) == 0 {
		return "", false, nil
	}
	if len(vs) > 1 {
		return "", true, fmt.Errorf("%s was sent more than once", name)
	}
	v := strings.TrimSpace(vs[0])
	if strings.HasPrefix(v, "=?base64?") && strings.HasSuffix(v, "?=") && len(v) >= len("=?base64??=") {
		raw, err := base64.StdEncoding.DecodeString(v[len("=?base64?") : len(v)-len("?=")])
		if err != nil {
			return "", true, fmt.Errorf("%s is not valid base64", name)
		}
		return string(raw), true, nil
	}
	for i := 0; i < len(v); i++ {
		if v[i] != '\t' && (v[i] < 0x20 || v[i] > 0x7e) {
			return "", true, fmt.Errorf("%s contains invalid characters", name)
		}
	}
	return v, true, nil
}

// checkHeaders enforces SEP-2243: a gateway that routes on headers must see what we execute.
// With strict off, headers may be missing, but one that is present must still match.
func checkHeaders(h http.Header, r *request, strict bool) *rpcError {
	mismatch := func(format string, a ...any) *rpcError {
		return &rpcError{Code: codeHeaderMismatch, Message: "Header mismatch: " + fmt.Sprintf(format, a...), status: http.StatusBadRequest}
	}
	compare := func(name, body string) *rpcError {
		v, present, err := headerValue(h, name)
		switch {
		case err != nil:
			return mismatch("%s", err)
		case !present && strict:
			return mismatch("%s header is required (this server speaks MCP %s)", name, ProtocolVersion)
		case present && v != body:
			return mismatch("%s header value %q does not match body value %q", name, v, body)
		}
		return nil
	}

	if err := compare("Mcp-Method", r.method); err != nil {
		return err
	}
	switch r.method {
	case "tools/call":
		if err := compare("Mcp-Name", r.str("name")); err != nil {
			return err
		}
	case "tasks/get", "tasks/update", "tasks/cancel":
		if err := compare("Mcp-Name", r.str("taskId")); err != nil {
			return err
		}
	}

	hv, present, err := headerValue(h, "MCP-Protocol-Version")
	if err != nil {
		return mismatch("%s", err)
	}
	if !present && strict {
		return mismatch("MCP-Protocol-Version header is required (this server speaks MCP %s)", ProtocolVersion)
	}
	bv := ""
	if raw, ok := r.meta[metaVersion]; ok {
		if json.Unmarshal(raw, &bv) != nil {
			return invalidParams("_meta %s must be a string", metaVersion)
		}
	} else if strict {
		return invalidParams("_meta is missing %s", metaVersion)
	}
	if present && bv != "" && hv != bv {
		return mismatch("MCP-Protocol-Version header value %q does not match body value %q", hv, bv)
	}
	if bv == "" {
		bv = hv
	}
	if bv != "" && bv != ProtocolVersion {
		return &rpcError{Code: codeUnsupportedVersion, Message: "Unsupported protocol version", status: http.StatusBadRequest,
			Data: map[string]any{"supported": []string{ProtocolVersion}, "requested": bv}}
	}
	if raw, ok := r.meta[metaCapabilities]; ok {
		var caps struct {
			Extensions map[string]json.RawMessage `json:"extensions"`
		}
		if json.Unmarshal(raw, &caps) != nil || strings.TrimSpace(string(raw)) == "null" {
			return invalidParams("_meta %s must be an object", metaCapabilities)
		}
		_, r.clientTasks = caps.Extensions[extTasks]
	} else if strict {
		return invalidParams("_meta is missing %s", metaCapabilities)
	}
	return nil
}
