// Package mcp2026 serves a compiled catalog over stateless MCP 2026-07-28 Streamable HTTP.
package mcp2026

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/propelgrid/safebridge-mcp/internal/model"
	"github.com/propelgrid/safebridge-mcp/internal/parsers"
)

const (
	codeParse              = -32700
	codeInvalidRequest     = -32600
	codeMethodNotFound     = -32601
	codeInvalidParams      = -32602
	codeHeaderMismatch     = -32020
	codeMissingCapability  = -32021
	codeUnsupportedVersion = -32022

	maxRequestBody = 1 << 20
)

type Options struct {
	PublicOnly     bool // refuse upstreams on private networks
	Version        string
	PublicURL      string
	StrictHeaders  bool
	EnableWrites   bool // the caller must have checked the licence
	AllowedOrigins []string
	TaskAfter      time.Duration // calls slower than this become tasks, for clients that support them
	Timeout        time.Duration
	MaxConcurrency int       // per upstream, so one slow system cannot starve the others
	AuthToken      string    // when set, every request except /healthz needs it as a bearer token
	WriteLog       *WriteLog // required with EnableWrites
}

type boundTool struct {
	def    model.ToolDef
	schema *jsonschema.Schema
	policy *model.WritePolicy
}

type Server struct {
	opts    Options
	ttlMs   int
	exec    *Executor
	tools   map[string]*boundTool // callable
	hidden  map[string]bool       // in the catalog but not callable
	listing []map[string]any
	tasks   *taskStore
	slots   map[string]chan struct{} // by source spec

	writes    sync.WaitGroup // writes in progress; shutdown waits for them
	reads     context.Context
	stopReads context.CancelFunc
}

// checkCatalog catches a damaged or hand-edited catalog at start rather than in the middle of a call.
func checkCatalog(cat *model.CompiledCatalog) error {
	seen := map[string]bool{}
	for _, t := range cat.Tools {
		switch {
		case t.Name == "" || seen[t.Name]:
			return fmt.Errorf("the catalog has a missing or repeated tool name %q; run compile again", t.Name)
		case t.Protocol == model.ProtocolSOAP && t.SOAP == nil, t.Protocol != model.ProtocolSOAP && t.Protocol != model.ProtocolREST, t.Method == "":
			return fmt.Errorf("tool %s is incomplete in the catalog; run compile again", t.Name)
		}
		seen[t.Name] = true
	}
	return nil
}

func NewServer(cat *model.CompiledCatalog, cfg *model.SafeWriteConfig, opts Options) (*Server, error) {
	if cat.ProtocolVersion != ProtocolVersion {
		return nil, fmt.Errorf("the catalog targets MCP %q but this build serves %s; run compile again", cat.ProtocolVersion, ProtocolVersion)
	}
	if cfg == nil {
		cfg = &model.SafeWriteConfig{}
	}
	if err := checkCatalog(cat); err != nil {
		return nil, err
	}
	if opts.EnableWrites && opts.WriteLog == nil {
		return nil, errors.New("writes need a write log")
	}
	unknown, err := parsers.ApplyOverrides(cat.Tools, cfg.Overrides)
	if err != nil {
		return nil, fmt.Errorf("safebridge.yaml: %w", err)
	}
	if len(unknown) > 0 {
		log.Printf("warning: safebridge.yaml overrides tools that are not in this catalog: %s", strings.Join(unknown, ", "))
	}
	opts.MaxConcurrency = max(1, opts.MaxConcurrency)
	if opts.PublicOnly {
		if err := onlyUpstreamVariables(cfg.Upstreams); err != nil {
			return nil, fmt.Errorf("safebridge.yaml: %w", err)
		}
	}
	exec, err := NewExecutor(cfg.Upstreams, opts.Timeout, opts.MaxConcurrency)
	if err != nil {
		return nil, err
	}
	if opts.PublicOnly {
		exec.PublicOnly()
	}
	s := &Server{
		opts: opts, ttlMs: cat.TTLMs, exec: exec,
		tasks: newTaskStore(2*opts.Timeout + 10*time.Minute), // a write is at most two upstream calls
		tools: map[string]*boundTool{}, hidden: map[string]bool{}, listing: []map[string]any{},
		slots: map[string]chan struct{}{},
	}
	s.reads, s.stopReads = context.WithCancel(context.Background())
	for _, def := range cat.Tools {
		b := &boundTool{def: def}
		if !def.ReadOnly {
			policy, ok := cfg.Writes[def.Name]
			if !opts.EnableWrites || !ok || !policy.Approved {
				s.hidden[def.Name] = true
				continue
			}
			if policy.PreSnapshot == nil && !policy.NoSnapshotOK {
				return nil, fmt.Errorf("safebridge.yaml: writes.%s is approved but has no pre_snapshot; add one, or set allow_without_snapshot: true", def.Name)
			}
			b.policy = &policy
			b.def.MayBeEmpty, b.def.MayLackID = policy.AllowEmpty, policy.NoIDOK
			if err := checkAllowEmpty(def, policy.AllowEmpty); err != nil {
				return nil, err
			}
		}
		if b.schema, err = compileSchema(def.Name, def.InputSchema); err != nil {
			return nil, fmt.Errorf("tool %s has an unusable input schema: %w", def.Name, err)
		}
		if _, err := exec.BaseURL(def); err != nil {
			return nil, err
		}
		s.tools[def.Name] = b
		if s.slots[def.SourceSpec] == nil {
			s.slots[def.SourceSpec] = make(chan struct{}, opts.MaxConcurrency)
		}
	}
	// A misspelled key would silently drop a credential or an approval, so it is an error.
	for source := range cfg.Upstreams {
		if !slices.Contains(cat.Sources, source) && !slices.ContainsFunc(cat.Tools, func(t model.ToolDef) bool { return t.SourceSpec == source }) {
			return nil, fmt.Errorf("safebridge.yaml: upstreams.%q matches no spec in this catalog; use the spec's exact file name", source)
		}
	}
	for source, up := range cfg.Upstreams {
		for own := range up.Servers {
			if slices.ContainsFunc(cat.Tools, func(t model.ToolDef) bool { return t.SourceSpec == source && t.OwnServer == own }) {
				continue
			}
			if cat.Mode != "readonly" {
				return nil, fmt.Errorf("safebridge.yaml: upstreams.%q.servers.%q matches no operation in this catalog", source, own)
			}
			log.Printf("warning: no operation in this read-only catalog uses upstreams.%q.servers.%q", source, own)
		}
	}
	for name, policy := range cfg.Writes {
		if opts.EnableWrites && policy.Approved && s.tools[name] == nil {
			return nil, fmt.Errorf("safebridge.yaml: writes.%s is approved but is not a write tool in this catalog; compile with --mode full", name)
		}
	}
	for name, b := range s.tools {
		if b.policy != nil && b.policy.PreSnapshot != nil {
			snap := s.tools[b.policy.PreSnapshot.ToolName]
			if snap == nil || !snap.def.ReadOnly {
				return nil, fmt.Errorf("safebridge.yaml: writes.%s.pre_snapshot.tool %q is not a read tool in this catalog", name, b.policy.PreSnapshot.ToolName)
			}
		}
		s.listing = append(s.listing, map[string]any{
			"name":        name,
			"description": b.def.Description,
			"inputSchema": b.def.InputSchema,
			"annotations": map[string]any{
				"readOnlyHint":    b.def.ReadOnly,
				"destructiveHint": !b.def.ReadOnly,
				"idempotentHint":  b.def.ReadOnly || b.def.Method == "PUT" || b.def.Method == "DELETE",
			},
		})
	}
	sort.Slice(s.listing, func(i, j int) bool { return s.listing[i]["name"].(string) < s.listing[j]["name"].(string) })
	return s, nil
}

// ToolNames lists the callable tools.
func (s *Server) ToolNames() []string {
	names := make([]string, len(s.listing))
	for i, t := range s.listing {
		names[i] = t["name"].(string)
	}
	return names
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", s.authorized(s.handleMCP))
	mux.HandleFunc("GET /.well-known/agent-card.json", s.authorized(s.handleCard))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	return mux
}

func (s *Server) authorized(next http.HandlerFunc) http.HandlerFunc {
	if s.opts.AuthToken == "" {
		return next
	}
	want := sha256.Sum256([]byte(s.opts.AuthToken))
	return func(w http.ResponseWriter, r *http.Request) {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		got := sha256.Sum256([]byte(token))
		if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// StopReads cancels reads in progress. Writes always run to completion.
func (s *Server) StopReads() { s.stopReads() }

// WaitForWrites blocks until no write is in progress, or ctx ends. Stop accepting requests first.
func (s *Server) WaitForWrites(ctx context.Context) error {
	done := make(chan struct{})
	go func() { s.writes.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errors.New("stopped while a write was still in progress; its snapshot is in the write log")
	}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
	status  int    // HTTP status; 0 means 200
}

func invalidParams(format string, a ...any) *rpcError {
	return &rpcError{Code: codeInvalidParams, Message: "Invalid params: " + fmt.Sprintf(format, a...), status: http.StatusBadRequest}
}

// request is decoded through raw maps because encoding/json matches struct fields case-insensitively:
// {"method":"tools/list","METHOD":"tools/call"} must not slip past a gateway that reads "method".
type request struct {
	id          json.RawMessage // nil for a notification
	method      string
	params      map[string]json.RawMessage
	meta        map[string]json.RawMessage
	clientTasks bool
}

func (r *request) str(key string) string {
	var s string
	json.Unmarshal(r.params[key], &s)
	return s
}

func parseRequest(body []byte) (*request, *rpcError) {
	bad := func(code int, msg string) *rpcError {
		return &rpcError{Code: code, Message: msg, status: http.StatusBadRequest}
	}
	if !json.Valid(body) {
		return nil, bad(codeParse, "Parse error")
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil || top == nil {
		return nil, bad(codeInvalidRequest, "Invalid request: the body must be a single JSON-RPC object")
	}
	r := &request{}
	if id, ok := top["id"]; ok {
		var v any
		json.Unmarshal(id, &v)
		switch v.(type) {
		case string, float64:
			r.id = id
		default:
			return nil, bad(codeInvalidRequest, "Invalid request: id must be a string or number")
		}
	}
	var version string
	if json.Unmarshal(top["jsonrpc"], &version); version != "2.0" {
		return r, bad(codeInvalidRequest, `Invalid request: jsonrpc must be "2.0"`)
	}
	if json.Unmarshal(top["method"], &r.method); r.method == "" {
		return r, bad(codeInvalidRequest, "Invalid request: method is required")
	}
	if p, ok := top["params"]; ok {
		if json.Unmarshal(p, &r.params) != nil || r.params == nil {
			return r, invalidParams("params must be an object")
		}
	}
	if m, ok := r.params["_meta"]; ok {
		if json.Unmarshal(m, &r.meta) != nil || r.meta == nil {
			return r, invalidParams("_meta must be an object")
		}
	}
	return r, nil
}

func (s *Server) handleMCP(w http.ResponseWriter, req *http.Request) {
	if !s.originAllowed(req) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxRequestBody))
	if err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	r, rerr := parseRequest(body)
	if rerr == nil {
		if r.id == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		rerr = checkHeaders(req.Header, r, s.opts.StrictHeaders)
	}
	var result map[string]any
	if rerr == nil {
		result, rerr = s.dispatch(req.Context(), r)
	}

	msg := map[string]any{"jsonrpc": "2.0"}
	if r != nil && r.id != nil {
		msg["id"] = r.id
	}
	status := http.StatusOK
	if rerr != nil {
		msg["error"] = rerr
		if rerr.status != 0 {
			status = rerr.status
		}
	} else {
		if result["resultType"] == nil {
			result["resultType"] = "complete"
		}
		meta, _ := result["_meta"].(map[string]any)
		if meta == nil {
			meta = map[string]any{}
			result["_meta"] = meta
		}
		meta[metaServerInfo] = map[string]any{"name": "safebridge", "version": s.opts.Version}
		msg["result"] = result
	}
	writeJSON(w, status, msg)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(b.Bytes())
}

// originAllowed blocks DNS rebinding: a web page may only call us from a listed or loopback origin.
func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" || slices.Contains(s.opts.AllowedOrigins, origin) {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
}

// cacheScope lets caches share the tool list only when anyone may read it.
func (s *Server) cacheScope() string {
	if s.opts.AuthToken != "" {
		return "private"
	}
	return "public"
}

func (s *Server) dispatch(ctx context.Context, r *request) (map[string]any, *rpcError) {
	switch r.method {
	case "server/discover":
		return map[string]any{
			"supportedVersions": []string{ProtocolVersion},
			"capabilities": map[string]any{
				"tools":      map[string]any{},
				"extensions": map[string]any{extTasks: map[string]any{}},
			},
			"instructions": "Tools compiled by SafeBridge from existing REST and SOAP APIs.",
			"ttlMs":        s.ttlMs,
			"cacheScope":   s.cacheScope(),
		}, nil
	case "tools/list":
		if r.str("cursor") != "" {
			return nil, invalidParams("unknown cursor; this list has one page")
		}
		return map[string]any{"tools": s.listing, "ttlMs": s.ttlMs, "cacheScope": s.cacheScope()}, nil
	case "tools/call":
		return s.callTool(ctx, r)
	case "tasks/get", "tasks/update", "tasks/cancel":
		return s.taskRequest(r)
	}
	return nil, &rpcError{Code: codeMethodNotFound, Message: "Method not found: " + r.method, status: http.StatusNotFound}
}

func (s *Server) taskRequest(r *request) (map[string]any, *rpcError) {
	if !r.clientTasks {
		return nil, &rpcError{Code: codeMissingCapability, Message: "Missing required client capability", status: http.StatusBadRequest,
			Data: map[string]any{"requiredCapabilities": map[string]any{"extensions": map[string]any{extTasks: map[string]any{}}}}}
	}
	id := r.str("taskId")
	view, ok := s.tasks.get(id)
	if ok && r.method == "tasks/cancel" {
		ok = s.tasks.requestCancel(id)
	}
	if !ok {
		return nil, &rpcError{Code: codeInvalidParams, Message: "Task not found or expired"}
	}
	if r.method == "tasks/get" {
		return view, nil
	}
	return map[string]any{}, nil // update has nothing to answer: these tasks never ask for input
}

func (s *Server) callTool(ctx context.Context, r *request) (map[string]any, *rpcError) {
	name := r.str("name")
	tool := s.tools[name]
	if tool == nil {
		msg := "Unknown tool: " + name
		if s.hidden[name] {
			msg = "Tool " + name + " changes data and is not enabled on this server"
		}
		return nil, &rpcError{Code: codeInvalidParams, Message: msg}
	}
	args, err := decodeArgs(r.params["arguments"])
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "Invalid params: " + err.Error()}
	}
	slots := s.slots[tool.def.SourceSpec]
	select {
	case slots <- struct{}{}:
	default:
		return toolError("Too many calls to this system are in progress. Try again in a few seconds."), nil
	}
	// Validation costs CPU, so it needs a slot too.
	if err := validateInTurn(tool.schema, args, len(r.params["arguments"])); err != nil {
		<-slots
		return toolError(err.Error()), nil
	}

	// The call outlives this request if it becomes a task, so it gets its own context.
	callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var abandon context.CancelFunc // nil for a write: stopped halfway, its outcome would be unknown
	stop := func() bool { return true }
	if tool.def.ReadOnly {
		abandon = cancel
		stop = context.AfterFunc(s.reads, cancel)
	} else {
		s.writes.Add(1)
	}
	done := make(chan map[string]any, 1)
	go func() {
		if !tool.def.ReadOnly {
			defer s.writes.Done()
		}
		defer func() { <-slots }()
		defer cancel()
		defer stop() // or the server would remember every finished read
		start := time.Now()
		res := s.safeExecute(callCtx, tool, args)
		log.Printf("tool=%s error=%v duration=%s", name, res["isError"] == true, time.Since(start).Round(time.Millisecond))
		done <- res
	}()

	var promote <-chan time.Time
	if r.clientTasks {
		wait := s.opts.TaskAfter
		if tool.def.AsyncTask {
			wait = 0
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		promote = timer.C
	}
	for {
		select {
		case res := <-done:
			return res, nil
		case <-ctx.Done():
			if abandon != nil {
				abandon()
			}
			return toolError("cancelled"), nil
		case <-promote:
			view, id, err := s.tasks.create(abandon)
			if err != nil {
				promote = nil // no room for a task; keep waiting
				continue
			}
			go func() {
				res := <-done
				res["resultType"] = "complete"
				s.tasks.finish(id, res)
			}()
			view["resultType"] = "task"
			return view, nil
		}
	}
}

func toolError(msg string) map[string]any {
	return map[string]any{"content": []any{textBlock(msg)}, "isError": true}
}

func textBlock(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

func toolResult(r *Response) map[string]any {
	text := r.Text
	if text == "" {
		text = fmt.Sprintf("HTTP %d with no content", r.Status)
	} else if r.Failed {
		text = fmt.Sprintf("The upstream returned an error (HTTP %d): %s", r.Status, text)
	}
	out := map[string]any{"content": []any{textBlock(text)}, "isError": r.Failed}
	if r.Data != nil {
		out["structuredContent"] = r.Data
	}
	return out
}

// safeExecute keeps one bad call from taking the whole server down: net/http only recovers in its own goroutines.
func (s *Server) safeExecute(ctx context.Context, tool *boundTool, args map[string]any) (res map[string]any) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("tool=%s panic: %v\n%s", tool.def.Name, p, debug.Stack())
			msg := "SafeBridge failed on this call."
			if !tool.def.ReadOnly {
				msg += " The write may or may not have been applied. Check the current state before retrying."
			}
			res = toolError(msg)
		}
	}()
	return s.execute(ctx, tool, args)
}

func (s *Server) execute(ctx context.Context, tool *boundTool, args map[string]any) map[string]any {
	req, err := s.exec.Build(ctx, tool.def, args)
	if err != nil {
		return toolError(err.Error())
	}
	if tool.policy != nil {
		return s.executeWrite(ctx, tool, args, req)
	}
	resp, err := s.exec.Do(req, tool.def)
	if err != nil {
		return toolError(err.Error())
	}
	return toolResult(resp)
}

// executeWrite reads the current state first, and hands it back with the result so the write can be undone.
func (s *Server) executeWrite(ctx context.Context, tool *boundTool, args map[string]any, req *http.Request) map[string]any {
	id := newWriteID()
	record := map[string]any{"writeId": id, "rollback": tool.policy.Rollback}
	if ref := tool.policy.PreSnapshot; ref != nil {
		snap := s.tools[ref.ToolName].def
		resp, err := s.snapshot(ctx, tool.def, snap, args)
		if err != nil {
			return toolError("The write was not sent, because the snapshot before it failed: " + err.Error())
		}
		record["snapshot"] = resp.Data
		if isEmpty(resp.Data) {
			if !tool.policy.NoSnapshotOK {
				return toolError(fmt.Sprintf("The write was not sent, because the snapshot before it came back empty or unreadable (HTTP %d).", resp.Status))
			}
			record["warning"] = "The snapshot was empty, so nothing records the state before this write"
		}
		if ref.ConcurrencyHeader != "" {
			if resp.ETag != "" {
				req.Header.Set(ref.ConcurrencyHeader, resp.ETag)
			} else {
				record["warning"] = "The upstream sent no ETag, so a change by someone else since the snapshot would not be noticed"
			}
		}
	}
	entry := maps.Clone(record)
	entry["tool"], entry["arguments"] = tool.def.Name, args
	if err := s.opts.WriteLog.append("sending", id, entry); err != nil {
		log.Printf("write log: %v", err)
		return toolError("The write was not sent, because it could not be recorded in the write log.")
	}
	resp, err := s.exec.Do(req, tool.def)
	outcome := map[string]any{"tool": tool.def.Name}
	if err != nil {
		outcome["outcome"], outcome["error"] = "unknown", err.Error()
	} else {
		outcome["outcome"], outcome["httpStatus"] = "applied", resp.Status
		if resp.Failed {
			outcome["outcome"] = "failed"
			if resp.Status < 400 || resp.Status >= 500 {
				outcome["outcome"] = "unknown"
			}
		}
	}
	if err := s.opts.WriteLog.append("finished", id, outcome); err != nil {
		log.Printf("write log: could not record the outcome of %s: %v", id, err)
	}
	var out map[string]any
	if err != nil {
		out = toolError("The write may or may not have been applied: " + err.Error() + ". Check the current state before retrying.")
	} else {
		if resp.Status >= 500 {
			resp.Text = strings.TrimSpace(resp.Text + "\nThe write may still have been applied. Check the current state before retrying.")
		}
		out = toolResult(resp)
	}
	out["_meta"] = map[string]any{"io.propelgrid/safe-write": record}
	return out
}

func (s *Server) snapshot(ctx context.Context, write, snap model.ToolDef, args map[string]any) (*Response, error) {
	snapArgs, err := SnapshotArgs(write, snap, args)
	if err != nil {
		return nil, err
	}
	req, err := s.exec.Build(ctx, snap, snapArgs)
	if err != nil {
		return nil, err
	}
	resp, err := s.exec.Do(req, snap)
	if err != nil {
		return nil, err
	}
	if resp.Failed {
		return nil, errors.New(strings.TrimSpace(fmt.Sprintf("HTTP %d %.200s", resp.Status, resp.Text)))
	}
	return resp, nil
}

// isEmpty reports whether a snapshot holds no value at all, such as {} or a SOAP answer with only empty elements.
func isEmpty(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case []any:
		return !slices.ContainsFunc(x, func(item any) bool { return !isEmpty(item) })
	case map[string]any:
		for _, item := range x {
			if !isEmpty(item) {
				return false
			}
		}
		return true
	}
	return false
}

type input struct {
	arg, wire, location string
	required            bool
}

// newValue reports whether the input carries what the write will change, rather than which record it changes.
// In SOAP both sit side by side, so there it is always possible.
func (i input) newValue() bool {
	return i.location == "body" || i.location == "form" || i.location == "rawbody" || i.location == "soap"
}

func inputs(t model.ToolDef) []input {
	var out []input
	for _, p := range t.Params {
		out = append(out, input{p.Name, p.WireName(), p.Location, p.Required})
	}
	if t.Protocol != model.ProtocolSOAP {
		return out
	}
	required, _ := t.InputSchema["required"].([]any)
	for _, f := range t.SOAP.Fields {
		out = append(out, input{f.Name, f.Name, "soap", slices.Contains(required, any(f.Name))})
	}
	return out
}

// sameField ignores spelling differences between two operations: ClaimID, claimId and claim_id.
func sameField(a, b string) bool {
	fold := func(s string) string { return strings.NewReplacer("_", "", "-", "").Replace(s) }
	return strings.EqualFold(fold(a), fold(b))
}

// SnapshotArgs picks the write's arguments that say which record the snapshot must read. They are matched by the
// upstream's name for them, because the two tools can name an argument differently. Every ID that matches is passed on,
// even one that may be a new value: too many IDs find nothing, and then the write is refused, but one too few can find
// another record. Other new values are left out unless the read requires them, because as filters they would hide the
// record that is about to change. When nothing the read takes identifies the record, that is an error.
func SnapshotArgs(write, snap model.ToolDef, args map[string]any) (map[string]any, error) {
	wants := inputs(snap)
	out := map[string]any{}
	takesID, hasID := false, false
	for _, want := range wants {
		best, bestRank := input{}, 0
		for _, have := range inputs(write) {
			if v := args[have.arg]; v == nil || v == "" || !sameField(have.wire, want.wire) {
				continue
			}
			rank := 1
			if !have.newValue() {
				rank = 2
				if have.location == want.location {
					rank = 3
				}
			}
			if rank > bestRank {
				best, bestRank = have, rank
			}
		}
		isID := want.location == "path" || (want.location != "header" && want.location != "cookie" && parsers.LooksLikeID(want.wire))
		takesID = takesID || isID
		if bestRank > 1 || (bestRank == 1 && (want.required || isID)) {
			out[want.arg] = args[best.arg]
			hasID = hasID || isID
		}
	}
	if len(wants) == 0 || hasID {
		return out, nil
	}
	writeHasID := slices.ContainsFunc(inputs(write), func(i input) bool { return i.newValue() && parsers.LooksLikeID(i.wire) })
	if takesID || writeHasID || (write.Protocol == model.ProtocolSOAP && len(out) == 0) {
		return nil, fmt.Errorf("%s would not be told which record to read; choose another pre_snapshot, or set it to null with allow_without_snapshot: true", snap.Name)
	}
	return out, nil // one of a kind, such as PUT /settings
}

// handleCard describes the server for the PropelGrid registry, in A2A agent card form.
func (s *Server) handleCard(w http.ResponseWriter, _ *http.Request) {
	skills := []map[string]any{}
	tier := "read-only"
	for _, name := range s.ToolNames() {
		def := s.tools[name].def
		skills = append(skills, map[string]any{
			"id": name, "name": name, "description": def.Description,
			"tags": []string{string(def.Protocol), string(def.Safety)},
		})
		if !def.ReadOnly {
			tier = "snapshot-before-write"
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":        "SafeBridge",
		"description": "Existing REST and SOAP APIs served as stateless MCP tools.",
		"version":     s.opts.Version,
		"supportedInterfaces": []any{map[string]any{
			"url": strings.TrimRight(s.opts.PublicURL, "/") + "/mcp", "protocolBinding": "MCP", "protocolVersion": ProtocolVersion,
		}},
		"provider": map[string]any{"organization": "PropelGrid", "url": "https://github.com/PropelGrid"},
		"capabilities": map[string]any{"extensions": []any{map[string]any{
			"uri": "https://github.com/PropelGrid/safebridge-mcp#preview-a-write", "description": "Write safety tier", "required": false,
			"params": map[string]any{"tier": tier},
		}}},
		"defaultInputModes":  []string{"application/json"},
		"defaultOutputModes": []string{"application/json", "text/plain"},
		"skills":             skills,
	})
}
