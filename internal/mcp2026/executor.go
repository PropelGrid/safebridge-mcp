package mcp2026

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/propelgrid/safebridge-mcp/internal/model"
	"github.com/propelgrid/safebridge-mcp/internal/parsers"
)

const maxUpstreamBody = 2 << 20

// Executor turns validated arguments into upstream requests. Everything from the model is treated as hostile.
type Executor struct {
	client    *http.Client
	writes    *http.Client
	upstreams map[string]model.Upstream
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func expandEnv(s string) (string, error) {
	var missing []string
	out := envRef.ReplaceAllStringFunc(s, func(m string) string {
		v, ok := os.LookupEnv(m[2 : len(m)-1])
		if !ok {
			missing = append(missing, m)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("environment variable not set: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

func transport(maxConns int) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConns, t.MaxIdleConnsPerHost = 0, maxConns // reuse connections under load; the default keeps two
	return t
}

// writeTransport opens a new connection for every write. Go resends a request when a reused connection drops, which
// could apply a write twice, and only a fresh HTTP/1 connection rules that out.
func writeTransport() *http.Transport {
	d := http.DefaultTransport.(*http.Transport)
	return &http.Transport{
		Proxy: d.Proxy, DialContext: d.DialContext, TLSHandshakeTimeout: d.TLSHandshakeTimeout,
		DisableKeepAlives: true, TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
}

func NewExecutor(upstreams map[string]model.Upstream, timeout time.Duration, maxConns int) (*Executor, error) {
	resolved := map[string]model.Upstream{}
	for name, u := range upstreams {
		r := model.Upstream{Headers: map[string]string{}, Servers: map[string]string{}, Query: map[string]string{}}
		var err error
		if r.BaseURL, err = expandEnv(u.BaseURL); err != nil {
			return nil, fmt.Errorf("upstreams.%s.base_url: %w", name, err)
		}
		for _, part := range []struct {
			name     string
			from, to map[string]string
		}{{"headers", u.Headers, r.Headers}, {"servers", u.Servers, r.Servers}, {"query", u.Query, r.Query}} {
			for k, v := range part.from {
				if part.to[k], err = expandEnv(v); err != nil {
					return nil, fmt.Errorf("upstreams.%s.%s.%s: %w", name, part.name, k, err)
				}
			}
		}
		resolved[name] = r
	}
	// A redirect could point the call, and its credentials, at another host.
	stay := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Executor{
		upstreams: resolved,
		client:    &http.Client{Timeout: timeout, CheckRedirect: stay, Transport: transport(maxConns)},
		writes:    &http.Client{Timeout: timeout, CheckRedirect: stay, Transport: writeTransport()},
	}, nil
}

// BaseURL is where a tool's calls go: the safebridge.yaml override, else the spec's server.
func (e *Executor) BaseURL(t model.ToolDef) (string, error) {
	base, up := t.BaseURL, e.upstreams[t.SourceSpec]
	if up.BaseURL != "" {
		base = up.BaseURL
	}
	if own := t.OwnServer; own != "" {
		ref, err := url.Parse(own)
		doc, docErr := url.Parse(base)
		switch {
		case up.Servers[own] != "":
			base = up.Servers[own]
		case err != nil || docErr != nil:
			return "", fmt.Errorf("%s has an unusable server address (%q)", t.Name, own)
		case ref.Host == "":
			base = doc.ResolveReference(ref).String()
		case up.BaseURL != "":
			// Neither guess is safe: base_url may be a different service, and the spec's address may be production.
			return "", fmt.Errorf("%s has its own server, %s, which base_url does not cover; set upstreams.%q.servers.%q in safebridge.yaml", t.Name, own, t.SourceSpec, own)
		default:
			base = doc.ResolveReference(ref).String() // for //files.example.com, the spec's scheme
		}
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s has no usable server address (%q); set upstreams.%q.base_url in safebridge.yaml", t.SourceSpec, base, t.SourceSpec)
	}
	if t.Protocol == model.ProtocolSOAP {
		return base, nil // the exact address; http://host/service/ is not http://host/service
	}
	return strings.TrimRight(base, "/"), nil
}

// Build creates the upstream request without sending it.
func (e *Executor) Build(ctx context.Context, t model.ToolDef, args map[string]any) (*http.Request, error) {
	base, err := e.BaseURL(t)
	if err != nil {
		return nil, err
	}
	if err := checkEmpty(t, args); err != nil {
		return nil, err
	}
	var req *http.Request
	if t.Protocol == model.ProtocolSOAP {
		req, err = buildSOAP(ctx, t, base, args)
	} else {
		req, err = buildREST(ctx, t, base, args)
	}
	if err != nil {
		return nil, err
	}
	for k, v := range e.upstreams[t.SourceSpec].Headers {
		req.Header.Set(k, v)
	}
	if extra := e.upstreams[t.SourceSpec].Query; len(extra) > 0 {
		q := req.URL.Query()
		for k, v := range extra {
			q.Set(k, v)
		}
		req.URL.RawQuery = q.Encode()
	}
	return req, nil
}

func scalar(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case json.Number:
		return x.String(), nil
	case bool:
		return fmt.Sprint(x), nil
	}
	return "", errors.New("must be a string, number or boolean")
}

// inQuery reports whether a path template has the placeholder after its "?".
func inQuery(template, name string) bool {
	_, query, _ := strings.Cut(template, "?")
	return strings.Contains(query, "{"+name+"}")
}

// addDeep writes nested values as key[sub]=value and key[0]=value.
func addDeep(dst url.Values, key string, v any) error {
	switch x := v.(type) {
	case map[string]any:
		for k, item := range x {
			if strings.ContainsAny(k, "[]") {
				return errors.New("must not have brackets in field names")
			}
			if err := addDeep(dst, key+"["+k+"]", item); err != nil {
				return err
			}
		}
		return nil
	case []any:
		for i, item := range x {
			if err := addDeep(dst, fmt.Sprintf("%s[%d]", key, i), item); err != nil {
				return err
			}
		}
		return nil
	}
	s, err := scalar(v)
	if err == nil {
		dst.Add(key, s)
	}
	return err
}

func asList(v any) []any {
	if items, ok := v.([]any); ok {
		return items
	}
	return []any{v}
}

func scalars(v any) ([]string, error) {
	var out []string
	for _, item := range asList(v) {
		s, err := scalar(item)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// pathValue escapes one path parameter. Escaping alone is not enough: url.PathEscape leaves ".." as is,
// and some proxies decode %2F, so any dot segment is refused.
func pathValue(v any) (string, error) {
	s, err := scalar(v)
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", errors.New("must not be empty")
	}
	for _, seg := range strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == "." || seg == ".." {
			return "", errors.New("must not contain path traversal")
		}
	}
	return url.PathEscape(s), nil
}

func buildREST(ctx context.Context, t model.ToolDef, base string, args map[string]any) (*http.Request, error) {
	path := t.Path
	query, form, body, headers := url.Values{}, url.Values{}, map[string]any{}, http.Header{}
	var cookies []*http.Cookie
	var raw any
	for _, p := range t.Params {
		v, ok := args[p.Name]
		if !ok {
			continue
		}
		var err error
		switch p.Location {
		case "path":
			var parts []string
			if len(asList(v)) == 0 {
				err = errors.New("must not be empty")
			}
			for _, item := range asList(v) {
				var s string
				if s, err = pathValue(item); err != nil {
					break
				}
				if inQuery(t.Path, p.WireName()) {
					s, _ = scalar(item)
					s = url.QueryEscape(s) // PathEscape would let & add a parameter
				}
				parts = append(parts, s)
			}
			path = strings.ReplaceAll(path, "{"+p.WireName()+"}", strings.Join(parts, p.Join))
		case "query", "form":
			dst := query
			if p.Location == "form" {
				dst = form
			}
			if p.Join == model.JoinDeep {
				err = addDeep(dst, p.WireName(), v)
				break
			}
			var parts []string
			if parts, err = scalars(v); err != nil || len(parts) == 0 {
				break
			}
			if p.Join != "" {
				parts = []string{strings.Join(parts, p.Join)}
			}
			for _, s := range parts {
				dst.Add(p.WireName(), s)
			}
		case "header", "cookie":
			var parts []string
			if parts, err = scalars(v); err != nil || len(parts) == 0 {
				break
			}
			s := strings.Join(parts, p.Join)
			if strings.ContainsAny(s, "\r\n\x00") {
				err = errors.New("must not contain line breaks")
			} else if p.Location == "header" {
				headers.Set(p.WireName(), s)
			} else {
				cookies = append(cookies, &http.Cookie{Name: p.WireName(), Value: s})
			}
		case "body":
			body[p.WireName()] = v
		case "rawbody":
			raw = v
		default:
			err = fmt.Errorf("has unsupported location %q", p.Location)
		}
		if err != nil {
			return nil, fmt.Errorf("argument %q %w", p.Name, err)
		}
	}
	if strings.ContainsAny(path, "{}") {
		return nil, fmt.Errorf("path %s has an unfilled parameter", t.Path)
	}

	target := base + path
	if len(query) > 0 {
		sep := "?"
		if strings.Contains(path, "?") { // old APIs with keys like /rpc?action=get
			sep = "&"
		}
		target += sep + query.Encode()
	}
	var payload io.Reader
	contentType := ""
	switch {
	case raw != nil || len(body) > 0:
		if raw == nil {
			raw = body
		}
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		payload, contentType = bytes.NewReader(b), cmp.Or(t.ContentType, "application/json")
	case len(form) > 0:
		payload, contentType = strings.NewReader(form.Encode()), "application/x-www-form-urlencoded"
	}
	req, err := http.NewRequestWithContext(ctx, t.Method, target, payload)
	if err != nil {
		return nil, errors.New("could not build the upstream request")
	}
	req.Header = headers
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	return req, nil
}

func buildSOAP(ctx context.Context, t model.ToolDef, base string, args map[string]any) (*http.Request, error) {
	envNS, contentType := "http://www.w3.org/2003/05/soap-envelope", "application/soap+xml; charset=utf-8"
	if t.SOAP.Version == "1.1" {
		envNS, contentType = "http://schemas.xmlsoap.org/soap/envelope/", "text/xml; charset=utf-8"
	} else if t.SOAP.Action != "" {
		contentType += fmt.Sprintf(`; action="%s"`, strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(t.SOAP.Action))
	}
	var b bytes.Buffer
	b.WriteString(xml.Header + `<soap:Envelope xmlns:soap="` + envNS + `"><soap:Body>`)
	root := "m:" + t.SOAP.Element
	b.WriteString("<" + root + ` xmlns:m="`)
	xml.EscapeText(&b, []byte(t.SOAP.Namespace))
	b.WriteString(`">`)
	if err := writeFields(&b, t.SOAP.Fields, args); err != nil {
		return nil, err
	}
	b.WriteString("</" + root + "></soap:Body></soap:Envelope>")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base, bytes.NewReader(b.Bytes()))
	if err != nil {
		return nil, errors.New("could not build the upstream request")
	}
	req.Header.Set("Content-Type", contentType)
	if t.SOAP.Version == "1.1" {
		req.Header.Set("SOAPAction", `"`+t.SOAP.Action+`"`)
	}
	return req, nil
}

// writeFields walks the schema, not the arguments, so order is right and unknown names never reach the XML.
func writeFields(b *bytes.Buffer, fields []model.SOAPField, args map[string]any) error {
	for _, f := range fields {
		v, ok := args[f.Name]
		if !ok || v == nil {
			continue
		}
		items := []any{v}
		if f.Repeated {
			if items, ok = v.([]any); !ok {
				return fmt.Errorf("argument %q must be a list", f.Name)
			}
		}
		for _, item := range items {
			open := "<" + f.Name
			var ns bytes.Buffer
			xml.EscapeText(&ns, []byte(f.Namespace))
			b.WriteString(open + ` xmlns="` + ns.String() + `">`)
			if m, isMap := item.(map[string]any); isMap {
				if len(f.Fields) == 0 && len(m) > 0 {
					return fmt.Errorf("argument %q has parts that the spec does not describe", f.Name)
				}
				if err := writeFields(b, f.Fields, m); err != nil {
					return err
				}
			} else {
				s, err := scalar(item)
				if err != nil {
					return fmt.Errorf("argument %q %w", f.Name, err)
				}
				xml.EscapeText(b, []byte(s))
			}
			b.WriteString("</" + f.Name + ">")
		}
	}
	return nil
}

// Response is an upstream answer. Data is the decoded body when it was JSON or SOAP.
type Response struct {
	Status int
	ETag   string
	Text   string
	Data   any
	Failed bool
}

func (e *Executor) Do(req *http.Request, t model.ToolDef) (*Response, error) {
	client := e.client
	if !t.ReadOnly {
		client = e.writes
	}
	resp, err := client.Do(req)
	if errors.Is(err, errPrivateAddress) {
		return nil, fmt.Errorf("could not reach the upstream: %w", errPrivateAddress) // without the address that a name led to
	}
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			if ue.Timeout() {
				return nil, errors.New("the upstream did not answer in time")
			}
			err = ue.Err // drop the URL, which may carry sensitive query values
		}
		return nil, fmt.Errorf("could not reach the upstream: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody+1))
	if err != nil {
		return nil, errors.New("the upstream response was cut off")
	}
	if len(body) > maxUpstreamBody {
		return nil, errors.New("the upstream response is larger than 2 MB")
	}
	r := &Response{Status: resp.StatusCode, ETag: resp.Header.Get("ETag"), Text: string(body), Failed: resp.StatusCode >= 300}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		r.Text = "it answered with a redirect, which SafeBridge does not follow"
		if !t.ReadOnly {
			r.Text += ". The write may have been applied. Check the current state before retrying"
		}
		return r, nil
	}
	if t.Protocol == model.ProtocolSOAP {
		if len(bytes.TrimSpace(body)) == 0 {
			return r, nil // a one-way operation
		}
		data, fault, err := decodeSOAP(body)
		if err != nil && !r.Failed {
			return nil, fmt.Errorf("the upstream returned unreadable SOAP: %w", err)
		}
		r.Failed = r.Failed || fault
		if err == nil {
			r.Data = data
			text, _ := json.Marshal(data)
			r.Text = string(text)
		}
		return r, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var data any
	if dec.Decode(&data) == nil && !dec.More() {
		r.Data = data
	}
	return r, nil
}

// decodeSOAP turns the envelope body into plain JSON values. Go's decoder never expands external entities.
func decodeSOAP(body []byte) (data any, fault bool, err error) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.CharsetReader = parsers.CharsetReader
	const xsi = "http://www.w3.org/2001/XMLSchema-instance"
	type frame struct {
		name   string
		null   bool
		fields map[string]any
		text   strings.Builder
	}
	var stack []*frame
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil, false, errors.New("no SOAP envelope")
		}
		if err != nil {
			return nil, false, err
		}
		switch t := tok.(type) {
		case xml.Directive:
			return nil, false, errors.New("DTDs are not allowed")
		case xml.StartElement:
			if len(stack) == 0 && t.Name.Local != "Envelope" {
				return nil, false, errors.New("no SOAP envelope")
			}
			if len(stack) > 200 {
				return nil, false, errors.New("nested too deeply")
			}
			f := &frame{name: t.Name.Local, fields: map[string]any{}}
			for _, a := range t.Attr {
				switch {
				case a.Name.Space == xsi:
					f.null = f.null || (a.Name.Local == "nil" && (a.Value == "true" || a.Value == "1"))
				case len(stack) < 2, a.Name.Space == "xmlns", a.Name.Local == "xmlns", strings.HasSuffix(a.Name.Space, "soap-envelope"), strings.HasSuffix(a.Name.Space, "/soap/envelope/"):
				default:
					f.fields["@"+a.Name.Local] = a.Value
				}
			}
			stack = append(stack, f)
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text.Write(t)
			}
		case xml.EndElement:
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			var v any = f.fields
			text := strings.TrimSpace(f.text.String())
			if f.null {
				v = nil
			} else if len(f.fields) == 0 {
				v = text
			} else if text != "" {
				f.fields["#text"] = text
			}
			if len(stack) == 1 && f.name == "Body" {
				_, fault = f.fields["Fault"]
				return v, fault, nil
			}
			if len(stack) == 0 {
				return nil, false, errors.New("the envelope has no body")
			}
			parent := stack[len(stack)-1].fields
			prev, repeated := parent[f.name]
			if list, isList := prev.([]any); isList {
				parent[f.name] = append(list, v)
			} else if repeated {
				parent[f.name] = []any{prev, v}
			} else {
				parent[f.name] = v
			}
		}
	}
}

// Describe prints a request for dry runs. Configured header and query values are hidden.
func (e *Executor) Describe(req *http.Request, t model.ToolDef) string {
	var b strings.Builder
	target := *req.URL
	if extra := e.upstreams[t.SourceSpec].Query; len(extra) > 0 {
		q := target.Query()
		for k := range extra {
			q.Set(k, "HIDDEN")
		}
		target.RawQuery = q.Encode()
	}
	fmt.Fprintf(&b, "%s %s\n", req.Method, target.Redacted())
	secret := map[string]bool{}
	for k := range e.upstreams[t.SourceSpec].Headers {
		secret[http.CanonicalHeaderKey(k)] = true
	}
	names := make([]string, 0, len(req.Header))
	for k := range req.Header {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v := strings.Join(req.Header[k], ", ")
		if secret[k] {
			v = "[hidden]"
		}
		fmt.Fprintf(&b, "%s: %s\n", k, v)
	}
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		fmt.Fprintf(&b, "\n%s\n", body)
	}
	return b.String()
}
