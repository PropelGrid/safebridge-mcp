package mcp2026

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/propelgrid/safebridge-mcp/internal/model"
	"github.com/propelgrid/safebridge-mcp/internal/parsers"
)

func exampleCatalog(t *testing.T) *model.CompiledCatalog {
	t.Helper()
	specs, err := parsers.ParseFiles([]string{"../../examples/billing-swagger2.json", "../../examples/claims.wsdl"})
	if err != nil {
		t.Fatal(err)
	}
	cat := model.CompiledCatalog{ProtocolVersion: ProtocolVersion, TTLMs: 300000}
	for _, s := range specs {
		cat.Tools = append(cat.Tools, s.Tools...)
	}
	b, _ := json.Marshal(cat) // same round trip as compile and serve
	var out model.CompiledCatalog
	json.Unmarshal(b, &out)
	return &out
}

// start serves the example catalog in front of the given upstream.
func start(t *testing.T, upstream http.HandlerFunc, cfg *model.SafeWriteConfig, change func(*Options)) string {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	if cfg == nil {
		cfg = &model.SafeWriteConfig{}
	}
	cfg.Upstreams = map[string]model.Upstream{
		"billing-swagger2.json": {BaseURL: up.URL + "/v1", Headers: map[string]string{"Authorization": "Bearer s3cret"}},
		"claims.wsdl":           {BaseURL: up.URL + "/soap"},
	}
	opts := Options{Version: "test", StrictHeaders: true, TaskAfter: 5 * time.Second, Timeout: 5 * time.Second, MaxConcurrency: 4}
	if change != nil {
		change(&opts)
	}
	if opts.EnableWrites && opts.WriteLog == nil {
		opts.WriteLog = openLog(t, filepath.Join(t.TempDir(), "w.jsonl"))
	}
	s, err := NewServer(exampleCatalog(t), cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	lastServer = s
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv.URL
}

var lastServer *Server // the one start made last

func openLog(t *testing.T, path string) *WriteLog {
	t.Helper()
	l, err := OpenWriteLog(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func readLog(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m != nil {
			out = append(out, m)
		}
	}
	return out
}

func approve(tool string) *model.SafeWriteConfig {
	return &model.SafeWriteConfig{Writes: map[string]model.WritePolicy{tool: {Approved: true,
		PreSnapshot: &model.SnapshotRef{ToolName: "getaccountledger", ConcurrencyHeader: "If-Match"},
		Rollback:    &model.RollbackRef{MethodOrOperation: "PUT", RestoreFromSnap: true}}}}
}

const writeArgs = `{"accountId":"A","extensionDays":30,"reasonCode":"NEW"}`

type reply struct {
	Status int
	Result map[string]any
	Error  *rpcError
}

func (r reply) text() string {
	c, _ := r.Result["content"].([]any)
	if len(c) == 0 {
		return ""
	}
	return c[0].(map[string]any)["text"].(string)
}

func post(t *testing.T, url, body string, headers map[string]string) reply {
	t.Helper()
	req, _ := http.NewRequest("POST", url+"/mcp", strings.NewReader(body))
	for k, v := range headers {
		req.Header.Add(strings.TrimPrefix(k, "+"), v) // "+" repeats a header
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	r := reply{Status: resp.StatusCode}
	json.Unmarshal(b, &r)
	return r
}

const (
	meta      = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
	metaTasks = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{"extensions":{"io.modelcontextprotocol/tasks":{}}}}`
)

func rpc(t *testing.T, url, method, name, params, m string) reply {
	t.Helper()
	h := map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Mcp-Method": method}
	if name != "" {
		h["Mcp-Name"] = name
	}
	if params != "" {
		params += ","
	}
	return post(t, url, `{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":{`+params+m+`}}`, h)
}

func call(t *testing.T, url, tool, args string) reply {
	return rpc(t, url, "tools/call", tool, `"name":"`+tool+`","arguments":`+args, meta)
}

func noUpstream(t *testing.T) http.HandlerFunc {
	return func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected upstream call: %s %s", r.Method, r.URL)
	}
}

func TestListShowsOnlyReads(t *testing.T) {
	url := start(t, noUpstream(t), nil, nil)
	r := rpc(t, url, "tools/list", "", "", meta)
	tools := r.Result["tools"].([]any)
	if len(tools) != 2 || r.Result["ttlMs"] != 300000.0 || r.Result["resultType"] != "complete" {
		t.Errorf("%+v", r)
	}
	if r := call(t, url, "updatepaymentextension", `{"accountId":"A","extensionDays":1,"reasonCode":"x"}`); r.Error == nil || !strings.Contains(r.Error.Message, "not enabled") {
		t.Errorf("write ran while disabled: %+v", r)
	}
}

func TestHeaderGuard(t *testing.T) {
	url := start(t, noUpstream(t), nil, nil)
	lenient := start(t, noUpstream(t), nil, func(o *Options) { o.StrictHeaders = false })
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + meta + `}}`
	bare := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	callBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nope",` + meta + `}}`
	v := map[string]string{"MCP-Protocol-Version": ProtocolVersion}
	with := func(kv ...string) map[string]string {
		h := map[string]string{"MCP-Protocol-Version": v["MCP-Protocol-Version"]}
		for i := 0; i < len(kv); i += 2 {
			h[kv[i]] = kv[i+1]
		}
		return h
	}
	b64 := "=?base64?" + base64.StdEncoding.EncodeToString([]byte("nope")) + "?="
	for _, tc := range []struct {
		name, url, body string
		h               map[string]string
		status, code    int
	}{
		{"valid", url, list, with("Mcp-Method", "tools/list"), 200, 0},
		{"no version header", url, list, map[string]string{"Mcp-Method": "tools/list"}, 400, codeHeaderMismatch},
		{"no method header", url, list, v, 400, codeHeaderMismatch},
		{"method mismatch", url, callBody, with("Mcp-Method", "tools/list"), 400, codeHeaderMismatch},
		{"name mismatch", url, callBody, with("Mcp-Method", "tools/call", "Mcp-Name", "other"), 400, codeHeaderMismatch},
		{"name missing", url, callBody, with("Mcp-Method", "tools/call"), 400, codeHeaderMismatch},
		{"name in base64", url, callBody, with("Mcp-Method", "tools/call", "Mcp-Name", b64), 200, codeInvalidParams},
		{"no _meta", url, bare, with("Mcp-Method", "tools/list"), 400, codeInvalidParams},
		{"old version", url, strings.ReplaceAll(list, ProtocolVersion, "2025-11-25"), map[string]string{"MCP-Protocol-Version": "2025-11-25", "Mcp-Method": "tools/list"}, 400, codeUnsupportedVersion},
		{"version mismatch", url, list, map[string]string{"MCP-Protocol-Version": "2025-11-25", "Mcp-Method": "tools/list"}, 400, codeHeaderMismatch},
		{"unknown method", url, strings.ReplaceAll(list, "tools/list", "prompts/list"), with("Mcp-Method", "prompts/list"), 404, codeMethodNotFound},
		{"case-variant key is not a second method", url, `{"jsonrpc":"2.0","id":1,"method":"tools/list","METHOD":"tools/call","params":{` + meta + `}}`, with("Mcp-Method", "tools/list"), 200, 0},
		{"batch", url, "[" + list + "]", with("Mcp-Method", "tools/list"), 400, codeInvalidRequest},
		{"bad json", url, "{", with("Mcp-Method", "tools/list"), 400, codeParse},
		{"null id", url, strings.Replace(list, `"id":1`, `"id":null`, 1), with("Mcp-Method", "tools/list"), 400, codeInvalidRequest},
		{"notification", url, strings.Replace(list, `"id":1,`, ``, 1), v, 202, 0},
		{"lenient accepts missing", lenient, bare, map[string]string{"Mcp-Method": "tools/list"}, 200, 0},
		{"lenient still rejects mismatch", lenient, callBody, map[string]string{"Mcp-Method": "tools/list"}, 400, codeHeaderMismatch},
		{"repeated header", url, list, with("Mcp-Method", "tools/list", "+Mcp-Method", "tools/list"), 400, codeHeaderMismatch},
		{"task name mismatch", url, `{"jsonrpc":"2.0","id":1,"method":"tasks/get","params":{"taskId":"a",` + metaTasks + `}}`, with("Mcp-Method", "tasks/get", "Mcp-Name", "b"), 400, codeHeaderMismatch},
		{"foreign origin", url, list, with("Mcp-Method", "tools/list", "Origin", "https://evil.example"), 403, 0},
		{"local origin", url, list, with("Mcp-Method", "tools/list", "Origin", "http://localhost:3000"), 200, 0},
	} {
		r := post(t, tc.url, tc.body, tc.h)
		code := 0
		if r.Error != nil {
			code = r.Error.Code
		}
		if r.Status != tc.status || code != tc.code {
			t.Errorf("%s: got HTTP %d code %d, want %d %d", tc.name, r.Status, code, tc.status, tc.code)
		}
	}
	if resp, _ := http.Get(url + "/mcp"); resp.StatusCode != 405 {
		t.Errorf("GET /mcp: %d", resp.StatusCode)
	}
}

func TestHostileArguments(t *testing.T) {
	var path, body atomic.Value
	url := start(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path.Store(r.URL.EscapedPath())
		body.Store(string(b))
		if strings.HasPrefix(r.URL.Path, "/soap") {
			io.WriteString(w, `<e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope"><e:Body><R><id>7</id><id>8</id></R></e:Body></e:Envelope>`)
			return
		}
		io.WriteString(w, `{"big":12345678901234567890}`)
	}, nil, nil)

	for _, bad := range []string{"..", "../../admin", `..\\admin`, "a/../b", ".", ""} {
		if r := call(t, url, "getaccountledger", `{"accountId":"`+bad+`"}`); r.Result["isError"] != true {
			t.Errorf("path value %q was accepted", bad)
		}
	}
	if path.Load() != nil {
		t.Fatalf("a traversal reached the upstream: %v", path.Load())
	}
	call(t, url, "getaccountledger", `{"accountId":"a/b?x=1#y"}`)
	if got := path.Load(); got != "/v1/accounts/a%2Fb%3Fx=1%23y" {
		t.Errorf("escaped path: %v", got)
	}
	r := call(t, url, "soap_getclaimledger", `{"claimId":"</claimId><admin>1</admin>&x;"}`)
	if got := body.Load().(string); strings.Contains(got, "<admin>") || !strings.Contains(got, `<claimId xmlns="">&lt;/claimId&gt;`) {
		t.Errorf("SOAP body: %s", got)
	}
	if got := r.text(); got != `{"R":{"id":["7","8"]}}` {
		t.Errorf("SOAP result: %s", got)
	}
	for _, args := range []string{`{}`, `{"accountId":5}`, `{"accountId":"a","extra":1}`} {
		if r := call(t, url, "getaccountledger", args); r.Result["isError"] != true || !strings.Contains(r.text(), "invalid arguments") {
			t.Errorf("args %s: %+v", args, r)
		}
	}
}

func TestUpstreamFailures(t *testing.T) {
	var redirected atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Store(true) }))
	defer other.Close()
	url := start(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/accounts/big":
			io.WriteString(w, strings.Repeat("x", maxUpstreamBody+1))
		case "/v1/accounts/redirect":
			http.Redirect(w, r, other.URL, 302)
		case "/v1/accounts/missing":
			http.Error(w, "no such account", 404)
		default:
			io.WriteString(w, `<Envelope><Body><Fault><Reason>bad</Reason></Fault></Body></Envelope>`)
		}
	}, nil, nil)
	for id, want := range map[string]string{"big": "larger than 2 MB", "redirect": "HTTP 302", "missing": "no such account"} {
		if r := call(t, url, "getaccountledger", `{"accountId":"`+id+`"}`); r.Result["isError"] != true || !strings.Contains(r.text(), want) {
			t.Errorf("%s: %+v", id, r)
		}
	}
	if redirected.Load() {
		t.Error("followed a redirect to another host")
	}
	if r := call(t, url, "soap_getclaimledger", `{"claimId":"1"}`); r.Result["isError"] != true {
		t.Error("a SOAP fault with HTTP 200 must be an error")
	}
}

func TestSlowCallsBecomeTasks(t *testing.T) {
	release := make(chan struct{})
	url := start(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/slow") {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		} else {
			time.Sleep(100 * time.Millisecond)
		}
		io.WriteString(w, `{"ok":true}`)
	}, nil, func(o *Options) { o.TaskAfter = 30 * time.Millisecond })

	// A client that did not opt in must wait for the real answer.
	if r := call(t, url, "getaccountledger", `{"accountId":"a"}`); r.Result["resultType"] != "complete" || r.text() != `{"ok":true}` {
		t.Errorf("no opt-in: %+v", r)
	}
	slow := func() string {
		r := rpc(t, url, "tools/call", "getaccountledger", `"name":"getaccountledger","arguments":{"accountId":"slow"}`, metaTasks)
		if r.Result["resultType"] != "task" || r.Result["status"] != "working" {
			t.Fatalf("not a task: %+v", r)
		}
		return r.Result["taskId"].(string)
	}
	id, cancelled := slow(), slow()
	task := func(method, id, m string) reply { return rpc(t, url, method, id, `"taskId":"`+id+`"`, m) }

	if r := task("tasks/cancel", cancelled, metaTasks); r.Error != nil {
		t.Errorf("cancel: %+v", r.Error)
	}
	if r := task("tasks/get", cancelled, metaTasks); r.Result["status"] != "cancelled" {
		t.Errorf("after cancel: %+v", r)
	}
	if r := task("tasks/get", id, meta); r.Error == nil || r.Error.Code != codeMissingCapability {
		t.Errorf("tasks/get without opt-in: %+v", r)
	}
	if r := task("tasks/get", "guess", metaTasks); r.Error == nil || r.Error.Code != codeInvalidParams {
		t.Errorf("unknown task: %+v", r)
	}
	close(release)
	var r reply
	for range 100 {
		if r = task("tasks/get", id, metaTasks); r.Result["status"] == "completed" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if res, _ := r.Result["result"].(map[string]any); r.Result["resultType"] != "complete" || res["isError"] != false {
		t.Errorf("finished task: %+v", r)
	}
}

func TestLicensedWrite(t *testing.T) {
	var sent atomic.Int32
	var ifMatch, body atomic.Value
	snapStatus := 200
	upstream := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.Header().Set("ETag", `"v7"`)
			w.WriteHeader(snapStatus)
			io.WriteString(w, `{"extensionDays":10,"reasonCode":"OLD"}`)
			return
		}
		sent.Add(1)
		b, _ := io.ReadAll(r.Body)
		body.Store(string(b))
		ifMatch.Store(r.Header.Get("If-Match"))
		w.WriteHeader(204)
	}
	policy := model.WritePolicy{Approved: true,
		PreSnapshot: &model.SnapshotRef{ToolName: "getaccountledger", ConcurrencyHeader: "If-Match"},
		Rollback:    &model.RollbackRef{MethodOrOperation: "PUT", RestoreFromSnap: true}}
	cfg := &model.SafeWriteConfig{Writes: map[string]model.WritePolicy{"updatepaymentextension": policy, "createpaymentplan": {}}}
	url := start(t, upstream, cfg, func(o *Options) { o.EnableWrites = true })
	args := `{"accountId":"A","extensionDays":30,"reasonCode":"NEW"}`

	r := call(t, url, "updatepaymentextension", args)
	record, _ := r.Result["_meta"].(map[string]any)["io.propelgrid/safe-write"].(map[string]any)
	if r.Result["isError"] != false || body.Load() != `{"extensionDays":30,"reasonCode":"NEW"}` || record["rollback"] == nil || record["warning"] != nil || ifMatch.Load() != `"v7"` || record["snapshot"].(map[string]any)["reasonCode"] != "OLD" {
		t.Errorf("write: %+v, If-Match %v", r, ifMatch.Load())
	}
	snapStatus = 500
	if r := call(t, url, "updatepaymentextension", args); r.Result["isError"] != true || sent.Load() != 1 {
		t.Errorf("a write went out without its snapshot: %+v, sent %d", r, sent.Load())
	}
	if r := call(t, url, "createpaymentplan", `{"accountId":"A","monthlyAmount":5}`); r.Error == nil {
		t.Error("an unapproved write was callable")
	}
}

func TestWritesAreLoggedBeforeTheyAreSent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writes.jsonl")
	var atSend []map[string]any
	status := 204
	url := start(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			io.WriteString(w, `{"extensionDays":10}`)
			return
		}
		atSend = readLog(t, path)
		w.WriteHeader(status)
	}, approve("updatepaymentextension"), func(o *Options) { o.EnableWrites, o.WriteLog = true, openLog(t, path) })
	call(t, url, "updatepaymentextension", writeArgs)
	if len(atSend) != 1 || atSend[0]["event"] != "sending" || atSend[0]["snapshot"].(map[string]any)["extensionDays"] != 10.0 {
		t.Fatalf("log when the write went out: %v", atSend)
	}
	for code, want := range map[int]string{400: "failed", 303: "unknown", 502: "unknown"} {
		status = code
		call(t, url, "updatepaymentextension", writeArgs)
		log := readLog(t, path)
		if last := log[len(log)-1]; last["event"] != "finished" || last["outcome"] != want || last["writeId"] != log[len(log)-2]["writeId"] {
			t.Errorf("HTTP %d: %v", code, last)
		}
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("log mode %v", info.Mode())
	}

	// No record, no write.
	atSend = nil
	lastServer.opts.WriteLog.Close()
	if r := call(t, url, "updatepaymentextension", writeArgs); r.Result["isError"] != true || atSend != nil {
		t.Errorf("a write went out unrecorded: %+v", r)
	}
	if _, err := NewServer(exampleCatalog(t), nil, Options{EnableWrites: true}); err == nil {
		t.Error("writes must need a log")
	}
}

func TestShutdownWaitsForWrites(t *testing.T) {
	inPut, release := make(chan struct{}, 2), make(chan struct{})
	path := filepath.Join(t.TempDir(), "writes.jsonl")
	url := start(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			io.WriteString(w, `{"a":1}`)
			return
		}
		inPut <- struct{}{}
		<-release
	}, approve("updatepaymentextension"), func(o *Options) {
		o.EnableWrites, o.WriteLog, o.TaskAfter = true, openLog(t, path), 20*time.Millisecond
	})
	// One write became a task, and the other lost its client. Neither has an open request to hold the server up.
	r := rpc(t, url, "tools/call", "updatepaymentextension", `"name":"updatepaymentextension","arguments":`+writeArgs, metaTasks)
	id, _ := r.Result["taskId"].(string)
	if id == "" {
		t.Fatalf("not a task: %+v", r)
	}
	ctx, hangUp := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer hangUp()
	req, _ := http.NewRequestWithContext(ctx, "POST", url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"updatepaymentextension","arguments":`+writeArgs+`,`+meta+`}}`))
	req.Header = http.Header{"Mcp-Protocol-Version": {ProtocolVersion}, "Mcp-Method": {"tools/call"}, "Mcp-Name": {"updatepaymentextension"}}
	if _, err := http.DefaultClient.Do(req); err == nil {
		t.Fatal("expected the client to give up")
	}
	<-inPut
	<-inPut

	if r := rpc(t, url, "tasks/cancel", id, `"taskId":"`+id+`"`, metaTasks); r.Error != nil {
		t.Errorf("cancel: %+v", r.Error)
	}
	if r := rpc(t, url, "tasks/get", id, `"taskId":"`+id+`"`, metaTasks); r.Result["status"] != "working" || !strings.Contains(r.Result["statusMessage"].(string), "cannot be cancelled") {
		t.Errorf("a write must say it cannot be cancelled: %+v", r.Result)
	}
	lastServer.StopReads()
	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if lastServer.WaitForWrites(short) == nil {
		t.Error("shutdown did not notice the writes")
	}
	close(release)
	if err := lastServer.WaitForWrites(context.Background()); err != nil {
		t.Error(err)
	}
	finished := 0
	for _, e := range readLog(t, path) {
		if e["event"] == "finished" && e["outcome"] == "applied" {
			finished++
		}
	}
	if finished != 2 {
		t.Errorf("%d writes recorded as applied, want 2", finished)
	}
}

func TestTasksOutliveTheLongestCall(t *testing.T) {
	s := newTaskStore(2*8*time.Minute + 10*time.Minute)
	now := time.Now()
	s.now = func() time.Time { return now }
	_, id, _ := s.create(nil)
	now = now.Add(16 * time.Minute)
	s.create(nil) // purges
	s.finish(id, map[string]any{"ok": true})
	if v, ok := s.get(id); !ok || v["status"] != "completed" {
		t.Errorf("lost a write that took 16 minutes: %v", v)
	}
	now = now.Add(11 * time.Minute)
	if _, ok := s.get(id); ok {
		t.Error("tasks must expire")
	}
}

func TestOneSlowSystemDoesNotBlockAnother(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	url := start(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/soap") {
			io.WriteString(w, `<Envelope><Body><R>1</R></Body></Envelope>`)
			return
		}
		entered <- struct{}{}
		<-release
	}, nil, func(o *Options) { o.MaxConcurrency = 1 })
	done := make(chan reply)
	go func() { done <- call(t, url, "getaccountledger", `{"accountId":"a"}`) }()
	<-entered
	if r := call(t, url, "getaccountledger", `{"accountId":"b"}`); r.Result["isError"] != true || !strings.Contains(r.text(), "Too many calls") {
		t.Errorf("over the limit: %+v", r)
	}
	if r := call(t, url, "soap_getclaimledger", `{"claimId":"1"}`); r.Result["isError"] != false {
		t.Errorf("the other system was blocked: %+v", r)
	}
	close(release)
	<-done
}

func TestAuthToken(t *testing.T) {
	url := start(t, noUpstream(t), nil, func(o *Options) { o.AuthToken = "sixteen-chars-ok" })
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + meta + `}}`
	for auth, want := range map[string]int{"": 401, "Bearer nope": 401, "Basic sixteen-chars-ok": 401, "bearer sixteen-chars-ok": 200} {
		h := map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Mcp-Method": "tools/list", "Authorization": auth}
		if r := post(t, url, list, h); r.Status != want || (want == 200 && r.Result["cacheScope"] != "private") {
			t.Errorf("%q: %d %v", auth, r.Status, r.Result["cacheScope"])
		}
	}
	for path, want := range map[string]int{"/healthz": 200, "/.well-known/agent-card.json": 401} {
		if resp, _ := http.Get(url + path); resp.StatusCode != want {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
}

func TestPanicsAndBadCatalogs(t *testing.T) {
	url := start(t, noUpstream(t), nil, nil)
	lastServer.tools["soap_getclaimledger"].def.SOAP = nil
	if r := call(t, url, "soap_getclaimledger", `{"claimId":"1"}`); r.Result["isError"] != true || !strings.Contains(r.text(), "SafeBridge failed") {
		t.Errorf("%+v", r)
	}
	if r := rpc(t, url, "tools/list", "", "", meta); r.Status != 200 {
		t.Error("the server did not survive")
	}
	for name, damage := range map[string]func(*model.ToolDef){
		"no soap": func(d *model.ToolDef) { d.SOAP = nil }, "protocol": func(d *model.ToolDef) { d.Protocol = "x" }, "name": func(d *model.ToolDef) { d.Name = "" },
	} {
		cat := exampleCatalog(t)
		for i := range cat.Tools {
			if cat.Tools[i].Protocol == model.ProtocolSOAP {
				damage(&cat.Tools[i])
			}
		}
		if _, err := NewServer(cat, nil, Options{Timeout: time.Second}); err == nil {
			t.Errorf("%s: a damaged catalog was served", name)
		}
	}
}

func TestSnapshotArgsLeaveOutNewValues(t *testing.T) {
	write := model.ToolDef{Params: []model.ParamMapping{{Name: "id", Location: "path"}, {Name: "status", Location: "body"}, {Name: "region", Location: "body"}}}
	snap := model.ToolDef{Params: []model.ParamMapping{{Name: "id", Location: "path", Required: true}, {Name: "status", Location: "query"}, {Name: "region", Location: "query", Required: true}}}
	got, err := SnapshotArgs(write, snap, map[string]any{"id": "1", "status": "closed", "region": "eu"})
	if err != nil || len(got) != 2 || got["status"] != nil {
		t.Errorf("%v %v", got, err)
	}
	// The record is the one in the path, whatever each tool calls it.
	renamed := model.ToolDef{Params: []model.ParamMapping{{Name: "id", Location: "body"}, {Name: "path_id", Wire: "id", Location: "path"}}}
	if got, _ := SnapshotArgs(renamed, snap, map[string]any{"id": 8, "path_id": 7}); got["id"] != 7 {
		t.Errorf("snapshot of the wrong record: %v", got)
	}
	byBody := model.ToolDef{Params: []model.ParamMapping{{Name: "id", Location: "body"}, {Name: "status", Location: "body"}}}
	filter := model.ToolDef{Params: []model.ParamMapping{{Name: "id", Location: "query"}, {Name: "status", Location: "query"}}}
	if got, _ := SnapshotArgs(byBody, filter, map[string]any{"id": 7, "status": "closed"}); len(got) != 1 || got["id"] != 7 {
		t.Errorf("ID in the body: %v", got)
	}

	soap := func(required []any, fields ...string) model.ToolDef {
		d := model.ToolDef{Protocol: model.ProtocolSOAP, SOAP: &model.SOAPCall{}, InputSchema: map[string]any{"required": required}}
		for _, f := range fields {
			d.SOAP.Fields = append(d.SOAP.Fields, model.SOAPField{Name: f})
		}
		return d
	}
	update := soap(nil, "claimId", "region", "status")
	args := map[string]any{"claimId": 7, "region": "eu", "status": "CLOSED"}
	if got, err := SnapshotArgs(update, soap([]any{"region"}, "claimId", "region", "status"), args); err != nil || len(got) != 2 || got["status"] != nil {
		t.Errorf("SOAP: %v %v", got, err)
	}
	for name, c := range map[string]struct {
		snap model.ToolDef
		args map[string]any
	}{
		"only a new value": {soap(nil, "status"), args}, "another name for the ID": {soap(nil, "id"), args}, "only a required new value": {soap([]any{"region"}, "claimId", "region"), map[string]any{"region": "eu"}},
	} {
		if got, err := SnapshotArgs(update, c.snap, c.args); err == nil {
			t.Errorf("%s: snapshot with %v", name, got)
		}
	}
	if got, err := SnapshotArgs(update, soap(nil, "Claim_ID", "policyNumber"), map[string]any{"claimId": 7}); err != nil || got["Claim_ID"] != 7 {
		t.Errorf("spelling: %v %v", got, err)
	}
	if got, err := SnapshotArgs(update, soap(nil, "claimId"), map[string]any{"claimId": ""}); err == nil {
		t.Errorf("an empty ID names no record: %v", got)
	}
	both := soap(nil, "customerId", "claimNumber")
	for name, snap := range map[string]model.ToolDef{"both optional": both, "one required": soap([]any{"customerId"}, "customerId", "claimNumber")} {
		if got, err := SnapshotArgs(both, snap, map[string]any{"customerId": 1, "claimNumber": 7}); err != nil || len(got) != 2 {
			t.Errorf("%s: every ID must reach the snapshot: %v %v", name, got, err)
		}
	}
	inPath := model.ToolDef{Protocol: model.ProtocolREST, Params: []model.ParamMapping{{Name: "tenantId", Location: "path"}, {Name: "claimId", Location: "body"}}}
	list := model.ToolDef{Protocol: model.ProtocolREST, Params: []model.ParamMapping{{Name: "tenantId", Location: "path"}, {Name: "claimId", Location: "query"}}}
	if got, _ := SnapshotArgs(inPath, list, map[string]any{"tenantId": 1, "claimId": 7}); len(got) != 2 {
		t.Errorf("a snapshot of the tenant's whole list: %v", got)
	}

	rest := func(location string, names ...string) model.ToolDef {
		d := model.ToolDef{Protocol: model.ProtocolREST}
		for _, n := range names {
			d.Params = append(d.Params, model.ParamMapping{Name: n, Location: location})
		}
		return d
	}
	if _, err := SnapshotArgs(rest("body", "id", "status"), rest("query", "status"), map[string]any{"id": 7, "status": "x"}); err == nil {
		t.Error("the unfiltered list is not a snapshot of record 7")
	}
	if got, err := SnapshotArgs(rest("body", "theme"), rest("query", "theme"), map[string]any{"theme": "dark"}); err != nil || len(got) != 0 {
		t.Errorf("one of a kind: %v %v", got, err)
	}
	twice := model.ToolDef{Params: []model.ParamMapping{{Name: "query_id", Wire: "id", Location: "query"}, {Name: "id", Location: "path"}}}
	if got, _ := SnapshotArgs(twice, snap, map[string]any{"query_id": 1, "id": 2, "region": "eu"}); got["id"] != 2 {
		t.Errorf("the same place wins: %v", got)
	}
}

func TestListsAndLatin1(t *testing.T) {
	def := model.ToolDef{Protocol: model.ProtocolREST, Method: "GET", BaseURL: "http://h", Path: "/a/{p}", Params: []model.ParamMapping{
		{Name: "p", Location: "path", Join: ","}, {Name: "csv", Location: "query", Join: ","}, {Name: "multi", Location: "query"}}}
	req, err := buildREST(context.Background(), def, "http://h", map[string]any{"p": []any{"1", "2/3"}, "csv": []any{"a", "b"}, "multi": []any{"a", "b"}})
	if err != nil || req.URL.String() != "http://h/a/1,2%2F3?csv=a%2Cb&multi=a&multi=b" {
		t.Errorf("%v %v", req, err)
	}
	if _, err := buildREST(context.Background(), def, "http://h", map[string]any{"p": []any{"1", ".."}}); err == nil {
		t.Error("traversal inside a list")
	}
	data, _, err := decodeSOAP([]byte("<?xml version=\"1.0\" encoding=\"windows-1252\"?><Envelope><Body><R>caf\xe9</R></Body></Envelope>"))
	if err != nil || data.(map[string]any)["R"] != "café" {
		t.Errorf("%v %v", data, err)
	}
}

func TestWriteSafeguards(t *testing.T) {
	snapshot, putStatus, puts := `{"a":1}`, 200, 0
	url := start(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			io.WriteString(w, snapshot)
			return
		}
		puts++
		w.WriteHeader(putStatus)
	}, approve("updatepaymentextension"), func(o *Options) { o.EnableWrites = true })
	r := call(t, url, "updatepaymentextension", writeArgs)
	if rec := r.Result["_meta"].(map[string]any)["io.propelgrid/safe-write"].(map[string]any); !strings.Contains(fmt.Sprint(rec["warning"]), "no ETag") {
		t.Errorf("a missing ETag must be mentioned: %v", rec)
	}
	for _, code := range []int{303, 504} {
		putStatus = code
		if r := call(t, url, "updatepaymentextension", writeArgs); r.Result["isError"] != true || !strings.Contains(r.text(), "applied") {
			t.Errorf("HTTP %d must not invite a blind retry: %s", code, r.text())
		}
	}
	puts = 0
	for _, useless := range []string{"", "<html>Please log in</html>", "{}", "[]", `""`, "null", `{"items":[],"x":{"y":null}}`} {
		snapshot = useless
		if r := call(t, url, "updatepaymentextension", writeArgs); r.Result["isError"] != true || puts != 0 {
			t.Errorf("a write went out on the snapshot %q", useless)
		}
	}

	for _, v := range []any{false, json.Number("0"), map[string]any{"a": []any{"", json.Number("0")}}} {
		if isEmpty(v) {
			t.Errorf("%v is a value", v)
		}
	}

	for name, change := range map[string]func(*model.SafeWriteConfig){
		"misspelled server": func(c *model.SafeWriteConfig) {
			c.Upstreams = map[string]model.Upstream{"billing-swagger2.json": {Servers: map[string]string{"https://x": "https://y"}}}
		},
		"no snapshot": func(c *model.SafeWriteConfig) { c.Writes["createpaymentplan"] = model.WritePolicy{Approved: true} },
		"snapshot with a write": func(c *model.SafeWriteConfig) {
			c.Writes["updatepaymentextension"].PreSnapshot.ToolName = "updatepaymentextension"
		},
		"misspelled write": func(c *model.SafeWriteConfig) {
			c.Writes["updatepayment"] = model.WritePolicy{Approved: true, NoSnapshotOK: true}
		},
		"misspelled empty argument": func(c *model.SafeWriteConfig) {
			c.Writes["createpaymentplan"] = model.WritePolicy{Approved: true, NoSnapshotOK: true, AllowEmpty: []string{"AccountID"}}
		},
		"misspelled upstream": func(c *model.SafeWriteConfig) { c.Upstreams = map[string]model.Upstream{"Billing-swagger2.json": {}} },
	} {
		cfg := approve("updatepaymentextension")
		change(cfg)
		if _, err := NewServer(exampleCatalog(t), cfg, Options{EnableWrites: true, WriteLog: &WriteLog{}, Timeout: time.Second}); err == nil {
			t.Errorf("%s: the server started", name)
		}
	}
	cfg := approve("updatepaymentextension")
	cfg.Writes["createpaymentplan"] = model.WritePolicy{Approved: true, NoSnapshotOK: true}
	if _, err := NewServer(exampleCatalog(t), cfg, Options{EnableWrites: true, WriteLog: &WriteLog{}, Timeout: time.Second}); err != nil {
		t.Error(err)
	}
}

func TestWritesAreNeverResent(t *testing.T) {
	var got atomic.Int32
	first := true
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if first {
			first = false
			return // leaves a connection to reuse
		}
		got.Add(1)
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
	}))
	defer up.Close()
	e, _ := NewExecutor(nil, time.Second, 1)
	for _, method := range []string{"POST", "DELETE", "GET"} { // a GET can be classified as a write
		first = true
		got.Store(0)
		def := model.ToolDef{Protocol: model.ProtocolREST, Method: method, BaseURL: up.URL, Path: "/p", Params: []model.ParamMapping{{Name: "Idempotency-Key", Location: "header"}, {Name: "a", Location: "body"}}}
		args := map[string]any{"Idempotency-Key": "k"}
		if method == "POST" {
			args["a"] = "1"
		}
		for range 2 {
			req, err := e.Build(context.Background(), def, args)
			if err != nil {
				t.Fatal(err)
			}
			e.Do(req, def)
		}
		if got.Load() != 1 {
			t.Errorf("the upstream got the %s %d times", method, got.Load())
		}
	}
}

func TestWritesUseHTTP1OverTLS(t *testing.T) {
	var proto atomic.Value
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proto.Store(r.Proto) }))
	up.EnableHTTP2 = true
	up.StartTLS()
	defer up.Close()
	e, _ := NewExecutor(nil, time.Second, 1)
	e.writes.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: up.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	def := model.ToolDef{Protocol: model.ProtocolREST, Method: "DELETE", BaseURL: up.URL, Path: "/p"}
	req, _ := e.Build(context.Background(), def, nil)
	if _, err := e.Do(req, def); err != nil || proto.Load() != "HTTP/1.1" {
		t.Errorf("%v %v", proto.Load(), err)
	}
}

func TestEmptyListsNeverWidenACall(t *testing.T) {
	e, _ := NewExecutor(nil, time.Second, 1)
	for _, p := range []model.ParamMapping{{Name: "ids", Location: "path"}, {Name: "ids", Location: "query"}, {Name: "ids", Location: "query", Join: ","}, {Name: "ids", Location: "form"},
		{Name: "ids", Location: "query", Join: model.JoinDeep}, {Name: "ids", Location: "header", Join: ","}} {
		def := model.ToolDef{BaseURL: "http://h", Protocol: model.ProtocolREST, Method: "DELETE", Path: "/o", Params: []model.ParamMapping{p}}
		if p.Location == "path" {
			def.Path = "/o/{ids}"
		}
		if req, err := e.Build(context.Background(), def, map[string]any{"ids": []any{}}); err == nil {
			t.Errorf("%+v sent %s %s", p, req.Method, req.URL)
		}
	}
	for _, c := range []struct {
		required bool
		v        any
		ok       bool
	}{{false, []any{""}, false}, {true, []any{"1", ""}, false}, {true, []any{"", ""}, false}, {true, "", false}, {false, "", false}, {false, "7", true}} {
		def := model.ToolDef{BaseURL: "http://h", Protocol: model.ProtocolREST, Method: "DELETE", Path: "/o", Params: []model.ParamMapping{{Name: "id", Location: "query", Join: ",", Required: c.required}}}
		if req, err := e.Build(context.Background(), def, map[string]any{"id": c.v}); (err == nil) != c.ok {
			t.Errorf("%+v: %v %v", c, req, err)
		}
	}
	deep := model.ToolDef{BaseURL: "http://h", Protocol: model.ProtocolREST, Method: "DELETE", Path: "/o", Params: []model.ParamMapping{{Name: "f", Location: "query", Join: model.JoinDeep}, {Name: "h", Location: "header", Join: ","}}}
	for _, args := range []map[string]any{{"f": map[string]any{"id": ""}}, {"h": []any{""}}} {
		if _, err := e.Build(context.Background(), deep, args); err == nil {
			t.Errorf("sent %v", args)
		}
	}

	search := model.ToolDef{BaseURL: "http://h", Protocol: model.ProtocolREST, Method: "GET", ReadOnly: true, Path: "/o", Params: []model.ParamMapping{{Name: "q", Location: "query", Required: true, AllowEmpty: true}}}
	if _, err := e.Build(context.Background(), search, map[string]any{"q": ""}); err != nil {
		t.Errorf("the spec allows an empty value: %v", err)
	}
	search.ReadOnly = false
	if _, err := e.Build(context.Background(), search, map[string]any{"q": ""}); err == nil || strings.Contains(err.Error(), "leave it out") {
		t.Errorf("a write, with a required argument: %v", err)
	}

	options := model.SOAPField{Name: "options", Fields: []model.SOAPField{{Name: "note"}}}
	dotnet := func(name string) model.SOAPField {
		return model.SOAPField{Name: name, Fields: []model.SOAPField{{Name: "string", Repeated: true}}}
	}
	fields := []model.SOAPField{{Name: "ids", Repeated: true}, {Name: "claimId"}, {Name: "managerId"}, {Name: "note"}, {Name: "line", Repeated: true}, options, dotnet("claimIds"), dotnet("notes"),
		{Name: "claims", Repeated: true, Fields: []model.SOAPField{{Name: "claimId"}, {Name: "note"}}}}
	type m = map[string]any
	all := []string{"in.ids", "in.claimId", "in.managerId", "in.claimIds.string", "in.claims.claimId"}
	for _, c := range []struct {
		op      string
		args    m
		allowed []string
		ok      bool
	}{
		{"Delete", m{}, nil, false}, {"Delete", m{"note": "x"}, nil, false}, {"Delete", m{"claimId": "7"}, nil, true}, {"Delete", m{"claimId": ""}, nil, false},
		{"Delete", m{"ids": []any{}}, nil, false}, {"Delete", m{"ids": []any{""}}, nil, false}, {"Delete", m{"ids": []any{"1", ""}}, nil, false}, {"Delete", m{"ids": []any{"1"}}, nil, true},
		{"Delete", m{"claims": []any{m{}}}, nil, false}, {"Delete", m{"claims": []any{m{"claimId": "1"}}}, nil, true}, {"Delete", m{"claims": []any{m{"claimId": "1"}, m{}}}, nil, false},
		// One allowed argument opens nothing else.
		{"Delete", m{"note": "x"}, []string{"in.claimId"}, false}, {"Delete", m{"note": "x"}, all, true}, {"Delete", m{}, all, false}, {"Delete", m{}, append([]string{"in"}, all...), true},
		{"Delete", m{"claimId": ""}, []string{"in.managerId"}, false}, {"Delete", m{"claimId": ""}, []string{"in.claimId"}, false},
		// .NET lists
		{"Delete", m{"claimIds": m{}}, nil, false}, {"Delete", m{"claimIds": m{"string": []any{"1"}}}, nil, true}, {"Delete", m{"claimIds": m{"string": []any{"1", ""}}}, nil, false},
		{"Update", m{"claimId": "7", "notes": m{"string": []any{""}}}, nil, false}, {"Update", m{"claimId": "7", "notes": m{"string": []any{""}}}, []string{"in.notes.string"}, true},
		{"Update", m{"claimId": "7", "claimIds": m{"string": []any{""}}}, []string{"in.notes.string"}, false},
		{"Update", m{"claimId": "7", "managerId": ""}, nil, false}, {"Update", m{"claimId": "7", "managerId": ""}, []string{"in.managerId"}, true},
		{"Update", m{"claimId": "7", "options": m{}}, nil, false}, {"Update", m{"claimId": "7", "options": m{}}, []string{"in.options"}, true},
		{"Update", m{"claimId": "7", "line": []any{}}, nil, false}, {"Update", m{"claimId": "7", "line": []any{}}, []string{"in.line"}, true},
		{"Update", m{"claimId": "7", "line": []any{"1 Main St", "", "London"}, "note": ""}, nil, true},
		{"CreateClaim", m{"note": "x"}, nil, true}, {"CreateClaim", m{"claimId": ""}, nil, false}, {"CreateClaim", m{"claimId": ""}, []string{"in.claimId"}, true}, {"SendReminder", m{"claimId": ""}, nil, false},
	} {
		def := model.ToolDef{Name: "w", BaseURL: "http://h", Protocol: model.ProtocolSOAP, Method: c.op, MayBeEmpty: c.allowed, SOAP: &model.SOAPCall{Element: "Request", Fields: []model.SOAPField{{Name: "in", Fields: fields}}}}
		if err := checkAllowEmpty(def, c.allowed); err != nil {
			t.Error(err)
		}
		_, err := e.Build(context.Background(), def, m{"in": c.args})
		if (err == nil) != c.ok || (err != nil && !strings.Contains(err.Error(), "writes.w")) {
			t.Errorf("SOAP %s %v, allowed %v: %v", c.op, c.args, c.allowed, err)
		}
	}
	read := model.ToolDef{BaseURL: "http://h", Protocol: model.ProtocolSOAP, ReadOnly: true, SOAP: &model.SOAPCall{Element: "Get", Fields: fields}}
	if _, err := e.Build(context.Background(), read, m{"claimId": "", "options": m{}, "claimIds": m{}}); err != nil {
		t.Errorf("a read may leave filters empty: %v", err)
	}
	if _, err := e.Build(context.Background(), read, m{"ids": []any{}}); err == nil || !strings.Contains(err.Error(), "leave it out") {
		t.Errorf("an empty filter list in a read: %v", err)
	}

	rest := func(method string, params ...model.ParamMapping) model.ToolDef {
		object := func(props m) m { return m{"type": "object", "properties": props} }
		return model.ToolDef{Name: "w", BaseURL: "http://h", Protocol: model.ProtocolREST, Method: method, Path: "/s", Params: params, InputSchema: object(m{
			"filter": object(m{"claimIds": m{"type": "array", "items": m{"type": "string"}}, "tags": m{"type": "array", "items": m{"type": "string"}}}),
		})}
	}
	at := func(location string, names ...string) (out []model.ParamMapping) {
		for _, n := range names {
			out = append(out, model.ParamMapping{Name: n, Location: location, Join: model.JoinDeep})
		}
		return out
	}
	for _, location := range []string{"query", "form", "body"} {
		def := rest("DELETE", append(at(location, "id", "tags", "filter"), at("header", "X-Request-Id")...)...)
		for _, args := range []m{{}, {"id": ""}, {"id": []any{}}, {"tags": []any{"x"}}, {"X-Request-Id": "1"}, {"filter": m{"claimIds": []any{}}}, {"filter": m{"claimIds": []any{""}}}, {"id": "7", "filter": m{"claimIds": []any{"1", ""}}}} {
			if req, err := e.Build(context.Background(), def, args); err == nil {
				t.Errorf("%s %v was sent to %s", location, args, req.URL)
			}
		}
		for _, args := range []m{{"id": "7"}, {"filter": m{"claimIds": []any{"1"}}}} {
			if _, err := e.Build(context.Background(), def, args); err != nil {
				t.Errorf("%s %v: %v", location, args, err)
			}
		}
		_, err := e.Build(context.Background(), def, m{"id": "7", "filter": m{"claimIds": []any{"1"}, "tags": []any{}}})
		if (err == nil) != (location == "body") {
			t.Errorf("%s: only JSON can say an empty list: %v", location, err)
		}
		def.MayBeEmpty = []string{"id"}
		if _, err := e.Build(context.Background(), def, m{"id": ""}); err == nil || !strings.Contains(err.Error(), "filter.claimIds") {
			t.Errorf("%s: allowing id must not allow a call without any: %v", location, err)
		}
		def.MayBeEmpty = []string{"id", "filter.claimIds", "filter.tags"}
		if req, err := e.Build(context.Background(), def, m{"id": "", "filter": m{"claimIds": []any{}, "tags": []any{"a"}}}); err != nil || (location == "query" && req.URL.RawQuery != "filter%5Btags%5D%5B0%5D=a&id=") {
			t.Errorf("%s: %v %v", location, req, err)
		}
	}
	inPath := rest("DELETE", at("path", "id")...)
	inPath.Path, inPath.MayBeEmpty = "/s/{id}", []string{"id"}
	if _, err := e.Build(context.Background(), inPath, m{"id": []any{}}); err == nil {
		t.Error("a path is never cut short")
	}
	for entry, ok := range map[string]bool{"id": true, "filter": true, "filter.claimIds": true, "ID": false, "claimIds": false, "tags.x": false} {
		if err := checkAllowEmpty(rest("DELETE", at("query", "id", "filter")...), []string{entry}); (err == nil) != ok {
			t.Errorf("allow_empty: [%s]: %v", entry, err)
		}
	}
}

func TestIDsBehindChoicesAndWrappers(t *testing.T) {
	e, _ := NewExecutor(nil, time.Second, 1)
	type m = map[string]any
	str := m{"type": "string"}
	object := func(props m) m { return m{"type": "object", "properties": props} }
	list := func(items any) m { return m{"type": "array", "items": items} }
	tool := func(location string, schema m) model.ToolDef {
		return model.ToolDef{Name: "w", BaseURL: "http://h", Protocol: model.ProtocolREST, Method: "DELETE", Path: "/s", InputSchema: object(m{"x": schema, "claimId": schema, "claimIds": schema}),
			Params: []model.ParamMapping{{Name: "x", Location: location}, {Name: "claimId", Location: "body"}, {Name: "claimIds", Location: "body"}}}
	}
	byID, byStatus := object(m{"batchId": str}), object(m{"status": str})
	nullable := m{"anyOf": []any{object(m{"batchId": str, "status": str}), m{"type": "null"}}}
	value := object(m{"value": str, "scheme": str})
	for _, c := range []struct {
		schema m
		args   m
		ok     bool
	}{
		{m{"anyOf": []any{byID, byStatus}}, m{"x": m{"status": "a"}}, false},
		{m{"anyOf": []any{byID, byStatus}}, m{"x": m{}}, false},
		{m{"oneOf": []any{byStatus, byID}}, m{"x": m{"batchId": "7"}}, true},
		{nullable, m{"x": m{"status": "a"}}, false}, {nullable, m{"x": m{"batchId": ""}}, false}, {nullable, m{"x": m{"batchId": "7"}}, true},
		{list(m{"anyOf": []any{byID, byStatus}}), m{"x": []any{m{"status": "a"}}}, false},
		{list(list(byID)), m{"x": []any{[]any{m{"batchId": ""}}}}, false}, {list(list(byID)), m{"x": []any{[]any{m{"batchId": "7"}}}}, true},
		{value, m{}, false}, {value, m{"claimId": m{"value": ""}}, false}, {value, m{"claimId": m{"value": "7"}}, true}, {value, m{"x": m{"value": "7"}}, false},
		{list(value), m{"claimIds": []any{m{"value": "7"}, m{"value": ""}}}, false}, {list(value), m{"claimIds": []any{m{"value": "7"}}}, true},
		{str, m{"claimId": " "}, false}, {str, m{"claimIds": []any{"7", " "}}, false}, {str, m{"claimId": "7", "x": " "}, true},
	} {
		if _, err := e.Build(context.Background(), tool("body", c.schema), c.args); (err == nil) != c.ok {
			t.Errorf("%v with %v: %v", c.schema, c.args, err)
		}
	}

	ref := object(m{"type": str, "description": str})
	withID := object(m{"value": str, "schemeId": str})
	anyOfThem := m{"type": "object", "additionalProperties": object(m{"claimId": str, "status": str})}
	labels := m{"type": "object", "additionalProperties": str}
	for _, c := range []struct {
		schema  m
		args    m
		allowed string
		ok      bool
	}{
		// Only the value of a structured ID must be filled.
		{value, m{"claimId": m{"value": "7", "scheme": ""}}, "", true}, {value, m{"claimId": m{"value": "", "scheme": "a"}}, "", false}, {value, m{"claimId": m{"scheme": "a"}}, "", false},
		{withID, m{"claimId": m{"value": "7", "schemeId": ""}}, "", true}, {withID, m{"claimId": m{"value": "7"}}, "", true}, {withID, m{"claimId": m{"value": "", "schemeId": "a"}}, "", false},
		{ref, m{"claimId": m{"type": "PO", "description": ""}}, "", true}, {ref, m{"claimId": m{"type": "", "description": " "}}, "", false}, {ref, m{"claimId": m{"type": ""}, "x": m{}}, "claimId", false},
		{anyOfThem, m{"x": m{"a": m{"status": "s"}}}, "", false}, {anyOfThem, m{"x": m{"a": m{"claimId": ""}}}, "", false}, {anyOfThem, m{"x": m{"a": m{"claimId": "7"}}}, "", true},
		{anyOfThem, m{"x": m{"a": m{"claimId": ""}, "b": m{"claimId": "7"}}}, "x.*.claimId", true},
		{labels, m{"x": m{"color": "red"}, "claimId": m{"a": "7"}}, "", true}, {labels, m{"x": m{"orderId": ""}, "claimId": m{"a": "7"}}, "", false}, {labels, m{"x": m{"orderId": ""}, "claimId": m{"a": "7"}}, "x.*", true},
	} {
		def := tool("body", c.schema)
		if c.allowed != "" {
			def.MayBeEmpty = []string{c.allowed}
			if err := checkAllowEmpty(def, def.MayBeEmpty); err != nil {
				t.Error(err)
			}
		}
		if _, err := e.Build(context.Background(), def, c.args); (err == nil) != c.ok {
			t.Errorf("%v with %v, allowed %q: %v", c.schema, c.args, c.allowed, err)
		}
	}

	ids := tool("rawbody", list(str))
	for _, c := range []struct {
		body []any
		ok   bool
	}{{[]any{}, false}, {[]any{""}, false}, {[]any{"7", ""}, false}, {[]any{"7"}, true}} {
		if _, err := e.Build(context.Background(), ids, m{"x": c.body}); (err == nil) != c.ok {
			t.Errorf("a body of only %q: %v", c.body, err)
		}
	}
	ids.MayBeEmpty, ids.MayLackID = []string{"x"}, true
	if _, err := e.Build(context.Background(), ids, m{"x": []any{}}); err != nil {
		t.Error(err)
	}

	create := tool("body", byID)
	create.Method = "PUT"
	if _, err := e.Build(context.Background(), create, m{}); err == nil || !strings.Contains(err.Error(), "allow_without_id: true") {
		t.Errorf("the message must say how to allow it: %v", err)
	}
	create.MayLackID = true
	if _, err := e.Build(context.Background(), create, m{}); err != nil {
		t.Error(err)
	}
	if _, err := e.Build(context.Background(), create, m{"claimId": ""}); err == nil {
		t.Error("allow_without_id must not allow an empty ID")
	}

	// Whatever the check can refuse, allow_empty can open.
	closed := object(m{"note": str})
	closed["additionalProperties"] = false
	for _, c := range []struct {
		schema m
		entry  string
		ok     bool
	}{{nullable, "x.batchId", true}, {byStatus, "x.batchId", true}, {closed, "x.batchId", false}, {closed, "x.note", true}, {byStatus, "y.batchId", false}} {
		if err := checkAllowEmpty(tool("body", c.schema), []string{c.entry}); (err == nil) != c.ok {
			t.Errorf("allow_empty: [%s] with %v: %v", c.entry, c.schema, err)
		}
	}

	read := tool("query", byStatus)
	read.ReadOnly, read.Method, read.Params = true, "GET", []model.ParamMapping{{Name: "x", Location: "query", Join: model.JoinDeep, Required: true, AllowEmpty: true}}
	if _, err := e.Build(context.Background(), read, m{"x": m{"status": ""}}); err != nil {
		t.Errorf("the spec lets this filter be empty: %v", err)
	}

	field := func(name string, inner ...model.SOAPField) model.SOAPField {
		return model.SOAPField{Name: name, Fields: inner}
	}
	soap := model.ToolDef{Name: "w", BaseURL: "http://h", Protocol: model.ProtocolSOAP, Method: "DeleteClaim", SOAP: &model.SOAPCall{Element: "R", Fields: []model.SOAPField{field("claimId", field("value")), field("customerId"), field("note")}}}
	for _, c := range []struct {
		args m
		ok   bool
	}{{m{}, false}, {m{"note": "x"}, false}, {m{"claimId": m{"value": ""}}, false}, {m{"claimId": m{"value": "7"}}, true}} {
		if _, err := e.Build(context.Background(), soap, c.args); (err == nil) != c.ok {
			t.Errorf("SOAP %v: %v", c.args, err)
		}
	}
}

func TestOwnServersAndQueryCredentials(t *testing.T) {
	base := func(up model.Upstream, own string) (string, error) {
		e, err := NewExecutor(map[string]model.Upstream{"s": up}, time.Second, 1)
		if err != nil {
			t.Fatal(err)
		}
		return e.BaseURL(model.ToolDef{Name: "a", SourceSpec: "s", BaseURL: "https://api.h/v1", OwnServer: own})
	}
	internal := model.Upstream{BaseURL: "https://internal/v1"}
	mapped := model.Upstream{BaseURL: "https://internal/v1", Servers: map[string]string{"https://files.h": "https://files.internal"}}
	for _, c := range []struct {
		up        model.Upstream
		own, want string
	}{{model.Upstream{}, "", "https://api.h/v1"}, {model.Upstream{}, "/v2", "https://api.h/v2"}, {model.Upstream{}, "/", "https://api.h"}, {model.Upstream{}, "//files.h/x", "https://files.h/x"}, {internal, "/v2", "https://internal/v2"},
		{model.Upstream{}, "https://files.h", "https://files.h"}, {mapped, "https://files.h", "https://files.internal"}, {mapped, "", "https://internal/v1"}} {
		if got, err := base(c.up, c.own); err != nil || got != c.want {
			t.Errorf("%+v: %s %v", c, got, err)
		}
	}
	if got, err := base(internal, "https://files.h"); err == nil || !strings.Contains(err.Error(), `servers."https://files.h"`) {
		t.Errorf("a staging override must not leave one operation on production: %s %v", got, err)
	}

	if got, err := base(internal, "//files.h/x"); err == nil {
		t.Errorf("a server without a scheme slipped past base_url: %s", got)
	}

	t.Setenv("K", "s3cret&x")
	e, _ := NewExecutor(map[string]model.Upstream{"s": {Query: map[string]string{"key": "${K}"}}}, time.Second, 1)
	def := model.ToolDef{SourceSpec: "s", Protocol: model.ProtocolREST, Method: "GET", BaseURL: "https://h", Path: "/a", Params: []model.ParamMapping{{Name: "q", Location: "query"}}}
	req, err := e.Build(context.Background(), def, map[string]any{"q": "1"})
	if err != nil || req.URL.RawQuery != "key=s3cret%26x&q=1" {
		t.Errorf("%v %v", req.URL, err)
	}
	if out := e.Describe(req, def); strings.Contains(out, "s3cret") || !strings.Contains(out, "key=HIDDEN&q=1") {
		t.Errorf("dry run: %s", out)
	}
}

func TestPublicOnlyKeepsOutOfPrivateNetworks(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.100.100.200", "0.0.0.0", "168.63.129.16", "255.255.255.255", "224.0.0.1",
		"::1", "::", "fe80::1%eth0", "fd00:ec2::254", "::ffff:10.0.0.1", "::7f00:1", "64:ff9b::a00:1", "2002:a00:1::", "::ffff:0:10.0.0.1", "3fff::1", "5f00::1"} {
		if isPublic(netip.MustParseAddr(s)) {
			t.Errorf("%s counts as public", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "93.184.216.34", "2606:4700:4700::1111", "::ffff:8.8.8.8"} {
		if !isPublic(netip.MustParseAddr(s)) {
			t.Errorf("%s counts as private", s)
		}
	}
	for v, ok := range map[string]bool{"https://a.example/${SAFEBRIDGE_AUTH_TOKEN}": false, "${UPSTREAM_URL}": true, "https://a.example": true} {
		for _, u := range []model.Upstream{{BaseURL: v}, {Headers: map[string]string{"X": v}}, {Servers: map[string]string{"X": v}}, {Query: map[string]string{"X": v}}} {
			if err := onlyUpstreamVariables(map[string]model.Upstream{"s": u}); (err == nil) != ok {
				t.Errorf("%+v: %v", u, err)
			}
		}
	}
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	hit := false
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer up.Close()
	e, _ := NewExecutor(nil, time.Second, 1)
	e.PublicOnly()
	for _, base := range []string{up.URL, strings.Replace(up.URL, "127.0.0.1", "localhost", 1)} {
		for _, def := range []model.ToolDef{{ReadOnly: true, Method: "GET"}, {Method: "DELETE"}} {
			def.Protocol, def.BaseURL, def.Path = model.ProtocolREST, base, "/"
			req, _ := e.Build(context.Background(), def, nil)
			if _, err := e.Do(req, def); hit || err == nil || !strings.Contains(err.Error(), "public internet") || strings.Contains(err.Error(), "127.0.0.1") {
				t.Errorf("%s %s: %v", def.Method, base, err)
			}
		}
	}
}

func TestFinishedReadsAreForgotten(t *testing.T) {
	url := start(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "{}") }, nil, nil)
	heap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapObjects
	}
	read := func(n int) {
		for range n {
			call(t, url, "getaccountledger", `{"accountId":"A"}`)
		}
	}
	read(50)
	before := heap()
	read(1000)
	if grew := int64(heap()) - int64(before); grew > 1000 {
		t.Errorf("1000 finished reads left %d objects behind", grew)
	}
}

func TestLongErrorsAreCut(t *testing.T) {
	s, err := compileSchema("a", map[string]any{"properties": map[string]any{"l": map[string]any{"items": map[string]any{"type": "string"}}}})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := decodeArgs(json.RawMessage(`{"l":[1` + strings.Repeat(",1", 5000) + `]}`))
	if err := validateArgs(s, args); err == nil || len(err.Error()) > 3500 || !strings.Contains(err.Error(), "more") {
		t.Errorf("%.200v", err)
	}
}

func TestArgumentsCannotGrow(t *testing.T) {
	key := strings.Repeat("k", 100)
	leaves := strings.TrimSuffix(strings.Repeat(`"%d":1,`, 50000), ",")
	n := make([]any, 50000)
	for i := range n {
		n[i] = i
	}
	wide := fmt.Sprintf(leaves, n...)
	row := `{"sku":"A-1","quantity":2,"price":{"amount":"10.50","currency":"EUR"}}`
	for name, c := range map[string]struct {
		args string
		ok   bool
	}{
		"deep objects":         {strings.Repeat(`{"`+key+`":`, 9000) + "1" + strings.Repeat("}", 9000), false},
		"deep lists":           {`{"a":` + strings.Repeat("[", 9000) + strings.Repeat("]", 9000) + "}", false},
		"one long name":        {`{"f":{"` + strings.Repeat("k", 400000) + `":{` + wide + `}}}`, false},
		"many fields":          {`{"f":{` + wide + `}}`, true},
		"a deep but fair call": {strings.Repeat(`{"filter":`, 30) + "1" + strings.Repeat("}", 30), true},
		"a large order":        {`{"order":{"lines":[` + strings.TrimSuffix(strings.Repeat(row+",", 14000), ",") + `]}}`, true},
	} {
		if _, err := decodeArgs(json.RawMessage(c.args)); (err == nil) != c.ok {
			t.Errorf("%s, %d KB: %v", name, len(c.args)>>10, err)
		}
	}
}

func TestNumbersCannotBurnCPU(t *testing.T) {
	for _, bad := range []string{`{"a":1e999999}`, `{"a":[{"b":1E-99999}]}`, `{"a":1` + strings.Repeat("0", 500) + `}`, `{"a":1e99999999999999999999}`} {
		if _, err := decodeArgs(json.RawMessage(bad)); err == nil {
			t.Errorf("%.40s was accepted", bad)
		}
	}
	if _, err := decodeArgs(json.RawMessage(`{"a":1.5e300,"b":12345678901234567890.10}`)); err != nil {
		t.Error(err)
	}
}

func TestFinishedTasksStayWithinMemory(t *testing.T) {
	s := newTaskStore(time.Hour)
	big := map[string]any{"x": strings.Repeat("a", maxTaskBytes/3)}
	var ids []string
	for range 4 {
		_, id, _ := s.create(nil)
		s.finish(id, big)
		ids = append(ids, id)
		time.Sleep(time.Millisecond)
	}
	if _, ok := s.get(ids[0]); ok || s.bytes > maxTaskBytes {
		t.Errorf("kept %d bytes", s.bytes)
	}
	if v, ok := s.get(ids[3]); !ok || v["status"] != "completed" {
		t.Error("the newest result was dropped")
	}
	if _, id, _ := s.create(nil); s.bytes > maxTaskBytes || id == "" {
		t.Error("a new task must still fit")
	}
}

func TestRequestShapes(t *testing.T) {
	build := func(def model.ToolDef, args string) (*http.Request, error) {
		a, err := decodeArgs(json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		def.Protocol = model.ProtocolREST
		return buildREST(context.Background(), def, "http://h", a)
	}
	req, err := build(model.ToolDef{Method: "GET", Path: "/rpc?action=get&id={id}", Params: []model.ParamMapping{{Name: "id", Location: "path"}, {Name: "q", Location: "query"}}}, `{"id":"1&action=delete","q":"x"}`)
	if err != nil || req.URL.String() != "http://h/rpc?action=get&id=1%26action%3Ddelete&q=x" {
		t.Errorf("%v %v", req.URL, err)
	}
	req, err = build(model.ToolDef{Method: "POST", Path: "/f", Params: []model.ParamMapping{{Name: "c", Location: "form", Join: model.JoinDeep}}}, `{"c":{"n":1,"l":["a",{"b":"&"}]}}`)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(req.Body)
	if form, _ := url.ParseQuery(string(b)); form.Get("c[n]") != "1" || form.Get("c[l][0]") != "a" || form.Get("c[l][1][b]") != "&" || len(form) != 3 {
		t.Errorf("form: %s", b)
	}
	req, _ = build(model.ToolDef{Method: "PATCH", Path: "/p/{id}", ContentType: "application/merge-patch+json", Params: []model.ParamMapping{{Name: "id", Location: "path"}, {Name: "body_id", Wire: "id", Location: "body"}}}, `{"id":"7","body_id":8}`)
	if b, _ := io.ReadAll(req.Body); string(b) != `{"id":8}` || req.URL.Path != "/p/7" || req.Header.Get("Content-Type") != "application/merge-patch+json" {
		t.Errorf("%s %v", b, req)
	}
	header := model.ToolDef{Method: "GET", Path: "/h", Params: []model.ParamMapping{{Name: "X-Trace", Location: "header"}}}
	if _, err := build(header, `{"X-Trace":"a\r\nX-Admin: 1"}`); err == nil {
		t.Error("line breaks in a header")
	}
}

func TestSOAPDetailsSurvive(t *testing.T) {
	decode := func(body string) (string, error) {
		data, _, err := decodeSOAP([]byte(`<e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope" xmlns:i="http://www.w3.org/2001/XMLSchema-instance"><e:Body>` + body + `</e:Body></e:Envelope>`))
		b, _ := json.Marshal(data)
		return string(b), err
	}
	got, err := decode(`<R xmlns="urn:x"><end i:nil="true"/><empty/><amount currency="USD">5</amount><n/><n>2</n><n i:nil="1"/></R>`)
	if err != nil || got != `{"R":{"amount":{"#text":"5","@currency":"USD"},"empty":"","end":null,"n":["","2",null]}}` {
		t.Errorf("%s %v", got, err)
	}
	if _, _, err := decodeSOAP([]byte(`<!DOCTYPE a><Envelope><Body>x</Body></Envelope>`)); err == nil {
		t.Error("a DTD in a response was accepted")
	}
	e, _ := NewExecutor(nil, time.Second, 1)
	if base, _ := e.BaseURL(model.ToolDef{Protocol: model.ProtocolSOAP, BaseURL: "http://h/service/"}); base != "http://h/service/" {
		t.Errorf("SOAP address changed to %s", base)
	}
}

func TestDryRunHidesCredentials(t *testing.T) {
	cfg := &model.SafeWriteConfig{Upstreams: map[string]model.Upstream{"billing-swagger2.json": {Headers: map[string]string{"Authorization": "Bearer s3cret"}}}}
	out, err := DryRun(exampleCatalog(t), cfg, "updatepaymentextension", `{"accountId":"A","extensionDays":1,"reasonCode":"x"}`)
	if err != nil || strings.Contains(out, "s3cret") || !strings.Contains(out, "[hidden]") {
		t.Errorf("%v\n%s", err, out)
	}
	cfg.Upstreams["billing-swagger2.json"] = model.Upstream{BaseURL: "https://svc:hunter2@h.example", Headers: map[string]string{}}
	if out, _ := DryRun(exampleCatalog(t), cfg, "getaccountledger", `{"accountId":"A"}`); out == "" || strings.Contains(out, "hunter2") {
		t.Errorf("the address shows its password:\n%s", out)
	}
	cfg.Upstreams["billing-swagger2.json"].Headers["Authorization"] = "${SAFEBRIDGE_TEST_UNSET}"
	if _, err := DryRun(exampleCatalog(t), cfg, "getaccountledger", `{"accountId":"A"}`); err == nil {
		t.Error("an unset credential variable must be an error")
	}
}
