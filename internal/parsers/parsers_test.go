package parsers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/propelgrid/safebridge-mcp/internal/model"
)

func parse(t *testing.T, name, content string) (map[string]model.ToolDef, error) {
	t.Helper()
	f := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	specs, err := ParseFiles([]string{f})
	if err != nil {
		return nil, err
	}
	out := map[string]model.ToolDef{}
	for _, tool := range specs[0].Tools {
		out[tool.Name] = tool
	}
	return out, nil
}

func TestExamplePairs(t *testing.T) {
	specs, err := ParseFiles([]string{"../../examples/billing-swagger2.json", "../../examples/claims.wsdl"})
	if err != nil {
		t.Fatal(err)
	}
	if specs[0].Format != "Swagger 2.0" || specs[1].Format != "WSDL 1.1 (SOAP 1.2)" {
		t.Errorf("formats: %q, %q", specs[0].Format, specs[1].Format)
	}
	tools := map[string]model.ToolDef{}
	for _, s := range specs {
		for _, tool := range s.Tools {
			tools[tool.Name] = tool
		}
	}
	put := tools["updatepaymentextension"]
	if put.SuggestedSnapshot.ToolName != "getaccountledger" || !put.SuggestedRollback.RestoreFromSnap {
		t.Errorf("PUT pairing: %+v %+v", put.SuggestedSnapshot, put.SuggestedRollback)
	}
	submit := tools["soap_submitclaimadjustment"]
	if submit.SuggestedSnapshot.ToolName != "soap_getclaimledger" || submit.SuggestedRollback.MethodOrOperation != "VoidClaimAdjustment" {
		t.Errorf("SOAP pairing: %+v %+v", submit.SuggestedSnapshot, submit.SuggestedRollback)
	}
	if del := tools["cancelpaymentplan"]; del.SuggestedRollback != nil {
		t.Error("a DELETE with no snapshot must not promise a rollback")
	}
}

func TestOutputIsDeterministic(t *testing.T) {
	var first string
	for range 20 {
		specs, err := ParseFiles([]string{"../../examples/billing-swagger2.json", "../../examples/claims.wsdl"})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(specs)
		if first == "" {
			first = string(b)
		} else if string(b) != first {
			t.Fatal("two runs produced different tools")
		}
	}
}

func TestReadClassification(t *testing.T) {
	for name, want := range map[string]bool{
		"GetClaim": true, "ListItems": true, "QueryStatus": true, "GetRefundStatus": true, "getHTTPLog": true,
		"GetOrCreateAccount": false, "GetAndLockRow": false, "GetAndIncrementCounter": false, "GetNextInvoiceNumber": false, "SubmitClaim": false, "Getaway": false, "FetchIt": false,
		"ListMemberDelete": false, "ListMemberAdd": false, "GetAndMarkAsPaid": false, "GetClaimThenVoid": false, "GetChargeDetails": true,
	} {
		if got := isReadOperation(name); got != want {
			t.Errorf("isReadOperation(%s) = %v", name, got)
		}
	}
}

const openapi3 = `
openapi: 3.0.3
servers: [{url: https://api.example.com/v2/}]
paths:
  /orders/{id}:
    parameters: [{name: id, in: path, required: true, schema: {type: string}}]
    get: {operationId: getOrder, responses: {200: {description: ok}}}
    patch:
      operationId: patchOrder
      parameters: [{name: Authorization, in: header, schema: {type: string}}]
      requestBody:
        required: true
        content: {application/json: {schema: {$ref: '#/components/schemas/Order'}}}
  /orders:
    post:
      operationId: bulkCreate
      requestBody: {required: true, content: {application/json: {schema: {type: array, items: {type: string}}}}}
  /legacy/deleteUser:
    get: {operationId: deleteUser}
components:
  schemas:
    Base: {type: object, required: [id, status], properties: {id: {type: string, readOnly: true}, status: {type: string, enum: [open, closed]}}}
    Order:
      allOf:
        - $ref: '#/components/schemas/Base'
        - type: object
          properties:
            note: {type: string, nullable: true}
            total: {type: number, minimum: 0, exclusiveMinimum: true}
            lines: {type: array, items: {$ref: '#/components/schemas/Line'}}
    Line: {type: object, properties: {sku: {type: string}, parent: {$ref: '#/components/schemas/Line'}}}
`

func TestOpenAPI3Schemas(t *testing.T) {
	tools, err := parse(t, "o.yaml", openapi3)
	if err != nil {
		t.Fatal(err)
	}
	patch := tools["patchorder"]
	props := patch.InputSchema["properties"].(map[string]any)
	if props["Authorization"] != nil {
		t.Error("credential headers must not become arguments")
	}
	if got := props["status"].(map[string]any)["enum"]; !reflect.DeepEqual(got, []any{"open", "closed"}) {
		t.Errorf("enum lost: %v", got)
	}
	if got := props["note"].(map[string]any)["type"]; !reflect.DeepEqual(got, []any{"string", "null"}) {
		t.Errorf("nullable: %v", got)
	}
	if total := props["total"].(map[string]any); total["exclusiveMinimum"] != json.Number("0") || total["minimum"] != nil {
		t.Errorf("exclusiveMinimum: %v", total)
	}
	line := props["lines"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	if line["sku"] == nil || line["parent"] == nil {
		t.Errorf("nested or recursive item schema lost: %v", line)
	}
	if got := patch.InputSchema["required"]; !reflect.DeepEqual(got, []string{"id", "status"}) {
		t.Errorf("required: %v", got)
	}
	if b := tools["bulkcreate"]; b.Params[0].Location != "rawbody" {
		t.Errorf("array body: %+v", b.Params)
	}
	if d := tools["deleteuser"]; d.ReadOnly || len(d.Warnings) == 0 {
		t.Error("GET deleteUser must be treated as a write")
	}
	if tools["getorder"].BaseURL != "https://api.example.com/v2" {
		t.Error(tools["getorder"].BaseURL)
	}
}

func TestGETsThatChangeData(t *testing.T) {
	for _, tc := range []struct {
		id, path string
		want     bool
	}{
		{"", "/legacy/deleteUser", true},
		{"", "/cache/clear", true},
		{"", "/accounts/{id}", false},
		{"deleteUser", "/x", true},
		{"getOrCreateCart", "/cart", true},
		{"getIssue", "/issue/{id}", false},
		{"getTagsAndCategories", "/tags", false},
		{"legacyHook", "/hooks/runJob", true},
		{"userDelete", "/user", true},
		{"toggleFeature", "/f", true}, {"acceptInvite", "/i", true}, {"disconnectUser", "/u", true}, {"rotateKey", "/k", true}, {"regenerateKey", "/k", true},
		{"pauseJob", "/j", true}, {"blockCard", "/c", true}, {"signOut", "/s", true}, {"orderRefund", "/o", true}, {"invoicePay", "/i", true}, {"addMember", "/m", true},
		{"killSession", "/s", true}, {"logOff", "/l", true}, {"switchPlan", "/p", true}, {"subscribe", "/s", true}, {"grantAccess", "/a", true}, {"bumpCounter", "/c", true},
		{"capturePayment", "/p", true}, {"creditAccount", "/a", true}, {"debitAccount", "/a", true}, {"recordPayment", "/p", true}, {"settleInvoice", "/i", true}, {"getRecord", "/r", false}, {"getCredit", "/c", false},
		{"getRefund", "/r", false}, {"getBlogPost", "/b", false}, {"listReleases", "/r", false}, {"getBlock", "/b", false}, {"getSchedule", "/s", false},
		{"repos/get-latest-release", "/releases/latest", false}, {"watchAppsV1StatefulSet", "/watch", false}, {"connectPodProxy", "/pods/{name}/proxy", true},
		{"paymentsVoid", "/payments", true},
		{"logoutuser", "/user/session", true},
		{"Users_Remove", "/users/remove", true},
		{"connectCoreV1GetNamespacedPodExec", "/pods/{name}/exec", true},
		{"getUser", "/user/delete", true},
		{"GetCharges", "/v1/charges", false},
		{"GetApplePayDomains", "/v1/apple_pay/domains", false},
	} {
		if got := getChangesData(tc.id, tc.path); got != tc.want {
			t.Errorf("getChangesData(%q, %q) = %v", tc.id, tc.path, got)
		}
	}
}

func TestOverrides(t *testing.T) {
	mk := func() []model.ToolDef {
		return []model.ToolDef{
			{Name: "a", Method: "GET", Protocol: model.ProtocolREST, ReadOnly: true},
			{Name: "b", Method: "POST", Protocol: model.ProtocolREST},
			{Name: "c", Method: "GetTermsAndConditions", Protocol: model.ProtocolSOAP},
			{Name: "d", Method: "SubmitClaim", Protocol: model.ProtocolSOAP},
		}
	}
	tools := mk()
	unknown, err := ApplyOverrides(tools, map[string]string{"a": "write", "c": "read", "zz": "read"})
	if err != nil || tools[0].ReadOnly || !tools[2].ReadOnly || !reflect.DeepEqual(unknown, []string{"zz"}) {
		t.Errorf("%+v %v %v", tools, unknown, err)
	}
	for _, bad := range []map[string]string{{"b": "read"}, {"d": "read"}, {"a": "maybe"}} {
		if _, err := ApplyOverrides(mk(), bad); err == nil {
			t.Errorf("%v must not get past the licence and snapshot rules", bad)
		}
	}
}

func TestServersCredentialsAndLists(t *testing.T) {
	tools, err := parse(t, "s.yaml", `
swagger: "2.0"
host: api.example.com
schemes: [http, https]
securityDefinitions: {k: {type: apiKey, in: query, name: Sig}}
paths:
  /orders:
    get:
      operationId: listOrders
      parameters:
        - {name: ids, in: query, type: array, items: {type: string}}
        - {name: tags, in: query, type: array, items: {type: string}, collectionFormat: multi}
        - {name: X-API-Key, in: header, type: string}
        - {name: sig, in: query, type: string}
    post: {operationId: createOrder}
`)
	if err != nil {
		t.Fatal(err)
	}
	list := tools["listorders"]
	if list.BaseURL != "https://api.example.com" {
		t.Errorf("https must win over http: %s", list.BaseURL)
	}
	if len(list.Params) != 2 || list.Params[0].Join != "," || list.Params[1].Join != "" {
		t.Errorf("params: %+v", list.Params)
	}
	if tools["createorder"].SuggestedSnapshot != nil {
		t.Error("the whole collection is no snapshot for one new item")
	}
	v3, err := parse(t, "v.yaml", `{openapi: 3.0.0, servers: [{url: "https://{env}.example.com", variables: {env: {default: prod}}}], paths: {/a: {get: {operationId: getA, parameters: [{name: x, in: query, explode: false, schema: {type: array}}, {name: y, in: query, schema: {type: array}}]}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if a := v3["geta"]; a.BaseURL != "https://prod.example.com" || a.Params[0].Join != "," || a.Params[1].Join != "" {
		t.Errorf("%+v", a)
	}
	none, _ := parse(t, "n.yaml", `{swagger: "2.0", paths: {/a: {get: {operationId: getA}}}}`)
	if none["geta"].BaseURL != "" {
		t.Error("a missing host must not be guessed")
	}
}

func TestModelsCannotSetRoutingOrCredentialHeaders(t *testing.T) {
	var params []string
	for _, h := range []string{"Host", "Cookie", "Authorization", "X-HTTP-Method-Override", "X-HTTP-Method", "X-Forwarded-Host", "X-Original-URL", "X-Api-Key", "Content-Length", "X-Fine"} {
		params = append(params, "{name: "+h+", in: header, schema: {type: string}}")
	}
	tools, err := parse(t, "h.yaml", `{openapi: 3.0.0, paths: {/a: {get: {operationId: getA, parameters: [`+strings.Join(params, ",")+`]}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if p := tools["geta"].Params; len(p) != 1 || p[0].Name != "X-Fine" {
		t.Errorf("%+v", p)
	}
}

func TestLoadingKeepsEveryValue(t *testing.T) {
	root, err := loadDocument([]byte(`
swagger: 2.0
base: &b {x: 1, y: 2}
merged: {<<: *b, y: 3}
enum: [2022-11-28, yes, 007, 1.50]
404: gone
`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(root)
	want := `{"404":"gone","base":{"x":1,"y":2},"enum":["2022-11-28","yes",7,1.50],"merged":{"x":1,"y":3},"swagger":2.0}`
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
	// Both are valid JSON that a YAML parser refuses.
	for _, s := range []string{`{"a":"\ud83d\udc4d"}`, "{\"a\":\"\u0085\"}"} {
		if _, err := loadDocument([]byte(s)); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	if _, err := loadDocument([]byte("paths:\n  /a: 1\n  /a: 2\n")); err == nil || !strings.Contains(err.Error(), "line 3") {
		t.Errorf("a repeated key would lose the first one: %v", err)
	}
	if _, err := loadDocument([]byte("a: &a [*a]")); err == nil {
		t.Error("an anchor inside itself")
	}
}

func TestUnusableOperationsAreLeftOutWithAReason(t *testing.T) {
	f := filepath.Join(t.TempDir(), "u.yaml")
	os.WriteFile(f, []byte(`
openapi: 3.0.0
servers: [{url: https://a.example.com}]
paths:
  /xml: {put: {operationId: putXml, requestBody: {content: {application/xml: {schema: {type: object}}}}}}
  /upload: {post: {operationId: upload, requestBody: {content: {multipart/form-data: {schema: {type: object}}}}}}
  /ext: {get: {operationId: getExt, parameters: [{$ref: "common.yaml#/Tenant"}]}}
  /far: {$ref: "other.yaml#/far"}
  /ok/{id}:
    parameters: [{name: id, in: path, required: true, schema: {type: string}}]
    get: {operationId: getOk}
    patch: {operationId: patchOk, requestBody: {content: {application/merge-patch+json: {schema: {type: object, properties: {id: {type: integer}, name: {type: string}}}}}}}
  /ref: {get: {operationId: getRef, servers: [{url: https://b.example.com/}], parameters: [{$ref: "#/paths/~1ok~1%7Bid%7D/parameters/0"}]}}
  /form: {post: {operationId: postForm, requestBody: {required: true, content: {application/x-www-form-urlencoded: {encoding: {tags: {style: deepObject}}, schema: {type: object, required: [n], properties: {n: {type: string}, card: {type: object}, tags: {type: array}, ids: {type: array}}}}}}}}
`), 0o600)
	specs, err := ParseFiles([]string{f})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Join(specs[0].Notes, "\n"); len(specs[0].Notes) != 4 || !strings.Contains(n, "PUT /xml") || !strings.Contains(n, "multipart") || !strings.Contains(n, "common.yaml") || !strings.Contains(n, "other.yaml") {
		t.Errorf("notes: %s", n)
	}
	tools := map[string]model.ToolDef{}
	for _, x := range specs[0].Tools {
		tools[x.Name] = x
	}
	if len(tools) != 4 || tools["getref"].OwnServer != "https://b.example.com" || tools["getref"].BaseURL != "https://a.example.com" || len(tools["getref"].Params) != 1 {
		t.Errorf("%+v", tools)
	}
	patch := tools["patchok"]
	if patch.ContentType != "application/merge-patch+json" || patch.Params[1].Name != "body_id" || patch.Params[1].Wire != "id" {
		t.Errorf("path and body id differ in type, so they need two arguments: %+v", patch)
	}
	joins := map[string]string{}
	for _, p := range tools["postform"].Params {
		joins[p.Name] = p.Join
	}
	if !reflect.DeepEqual(joins, map[string]string{"n": model.JoinDeep, "card": model.JoinDeep, "tags": model.JoinDeep, "ids": ""}) {
		t.Errorf("form encoding: %v", joins)
	}
}

func TestRollbackPairsOnlyWithTheItemItself(t *testing.T) {
	tools, err := parse(t, "r.yaml", `{openapi: 3.0.0, paths: {
/orders: {post: {operationId: createOrder}},
"/orders/{id}/items": {delete: {operationId: clearItems}},
/carts: {post: {operationId: createCart}},
"/carts/{id}": {delete: {operationId: deleteCart}, get: {operationId: getCart}},
"/carts/{id}/limit": {put: {operationId: setLimit}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if r := tools["createorder"].SuggestedRollback; r.MethodOrOperation == "DELETE" {
		t.Errorf("clearing the items does not undo the order: %+v", r)
	}
	if r := tools["createcart"].SuggestedRollback; r.Path != "/carts/{id}" || !strings.HasPrefix(r.Notes, "TODO") {
		t.Errorf("%+v", r)
	}
	if s := tools["setlimit"].SuggestedSnapshot; s.ToolName != "getcart" || s.ConcurrencyHeader != "" {
		t.Errorf("a parent's ETag does not match its child: %+v", s)
	}
}

func TestHugeSchemasStayBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{openapi: 3.0.0, paths: {/a: {post: {operationId: a, requestBody: {content: {application/json: {schema: {$ref: "#/components/schemas/S0"}}}}}}}, components: {schemas: {`)
	for i := range 30 {
		fmt.Fprintf(&b, `S%d: {type: object, properties: {l: {$ref: "#/components/schemas/S%d"}, r: {$ref: "#/components/schemas/S%d"}}}, `, i, i+1, i+1)
	}
	b.WriteString(`S30: {type: string}}}}`)
	started := time.Now()
	tools, err := parse(t, "h.yaml", b.String())
	if err != nil || len(tools["a"].Warnings) == 0 || time.Since(started) > 5*time.Second {
		t.Errorf("%v, %v, %s", err, tools["a"].Warnings, time.Since(started))
	}
}

func TestCuttingASchemaNeverLosesAField(t *testing.T) {
	var huge strings.Builder
	for i := range 30 {
		fmt.Fprintf(&huge, `S%d: {type: object, properties: {l: {$ref: "#/components/schemas/S%d"}, r: {$ref: "#/components/schemas/S%d"}}}, `, i, i+1, i+1)
	}
	doc := `{openapi: 3.0.0, paths: {/a: {put: {operationId: a, requestBody: {content: {application/json: {schema: {allOf: [{$ref: "#/components/schemas/S0"}, {required: [amount], properties: {amount: {type: integer}}}]}}}}}}}, components: {schemas: {` + huge.String() + `S30: {type: string}}}}`
	tools, err := parse(t, "c.yaml", doc)
	if err != nil {
		t.Fatal(err)
	}
	a := tools["a"]
	if props := asMap(a.InputSchema["properties"]); len(props) != 3 || asMap(props["amount"])["type"] != "integer" || len(a.Warnings) != 1 {
		t.Errorf("%v %v", props, a.Warnings)
	}

	var wide strings.Builder
	for i := range 600 {
		fmt.Fprintf(&wide, `f%d: {type: object, properties: {`, i)
		for j := range 20 {
			fmt.Fprintf(&wide, `g%d: {type: string}, `, j)
		}
		wide.WriteString(`}}, `)
	}
	tools, err = parse(t, "w.yaml", `{openapi: 3.0.0, paths: {/a: {put: {operationId: a, requestBody: {content: {application/json: {schema: {properties: {`+wide.String()+`}}}}}}}}}`)
	if err != nil || len(asMap(tools["a"].InputSchema["properties"])) != 600 {
		t.Errorf("a wide body was left out: %v", err)
	}

	// A field whose types inherit from each other nine ways, eight levels deep.
	var family strings.Builder
	for i := range 8 {
		fmt.Fprintf(&family, `T%d: {allOf: [`, i)
		for range 9 {
			fmt.Fprintf(&family, `{$ref: "#/components/schemas/T%d"}, `, i+1)
		}
		family.WriteString(`]}, `)
	}
	tools, err = parse(t, "f.yaml", `{openapi: 3.0.0, components: {schemas: {`+family.String()+`T8: {properties: {x: {type: string}}}}}, paths: {/a: {put: {operationId: a, requestBody: {content: {application/json: {schema: {properties: {f: {$ref: "#/components/schemas/T0"}, g: {type: string}}}}}}}}}}`)
	if err != nil || len(asMap(tools["a"].InputSchema["properties"])) != 2 {
		t.Errorf("one field's inheritance dropped the operation: %v", err)
	}

	// Three levels of inheritance below a field, in a body too large to keep whole.
	big := `{openapi: 3.0.0, components: {schemas: {A: {allOf: [{$ref: "#/components/schemas/B"}], additionalProperties: false}, B: {allOf: [{$ref: "#/components/schemas/C"}]}, C: {allOf: [{properties: {claimId: {type: string}}}]}}}, paths: {/a: {put: {operationId: a, requestBody: {content: {application/json: {schema: {properties: {claim: {$ref: "#/components/schemas/A"}, ` + wide.String() + `}}}}}}}}}`
	tools, err = parse(t, "b.yaml", big)
	claim := asMap(asMap(tools["a"].InputSchema["properties"])["claim"])
	if err != nil || (asMap(claim["properties"])["claimId"] == nil && claim["additionalProperties"] != nil) {
		t.Errorf("claimId was cut, but unknown fields are refused: %v %v", claim, err)
	}

	for name, want := range map[string]bool{"CreateInvoice": true, "createinvoice": true, "SubmitOrder": true, "UpdateClaim": false, "DeleteOrder": false, "": false} {
		if Creates(name) != want {
			t.Errorf("Creates(%q) is %v", name, !want)
		}
	}
	tools, err = parse(t, "e.yaml", `{openapi: 3.0.0, paths: {/a: {get: {operationId: a, parameters: [{name: q, in: query, required: true, allowEmptyValue: true, schema: {type: string}}, {name: s, in: query, schema: {type: string, enum: ["", open]}}, {name: t, in: query, schema: {type: string}}]}}}}`)
	if p := tools["a"].Params; err != nil || len(p) != 3 || !p[0].AllowEmpty || !p[1].AllowEmpty || p[2].AllowEmpty {
		t.Errorf("empty values: %+v %v", p, err)
	}

	// 9^8 copies of one word through nested aliases, in a keyword that is copied as it is.
	bomb := "x0: &x0 [lol,lol,lol,lol,lol,lol,lol,lol,lol]\n"
	for i := 1; i < 9; i++ {
		bomb += fmt.Sprintf("x%d: &x%d [%s]\n", i, i, strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*x%d,", i-1), 9), ","))
	}
	bomb += "openapi: 3.0.0\npaths:\n  /ok: {get: {operationId: ok}}\n  /b: {get: {operationId: b, parameters: [{name: q, in: query, schema: {default: *x8}}]}}\n"
	tools, err = parse(t, "b.yaml", bomb)
	if err != nil || len(tools) != 1 {
		t.Errorf("%d tools, %v", len(tools), err)
	}
}

func TestPathParametersKeepTheirNames(t *testing.T) {
	tools, err := parse(t, "p.yaml", `{swagger: "2.0", paths: {"/a/{id}": {
get: {operationId: getA, parameters: [{name: id, in: path, required: true, type: integer}]},
put: {operationId: putA, parameters: [{name: b, in: body, schema: {properties: {id: {type: string}, n: {type: string}}}}, {name: id, in: path, required: true, type: integer}]}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if p := tools["puta"].Params; p[0].Name != "id" || p[0].Location != "path" || p[1].Name != "body_id" {
		t.Errorf("%+v", p)
	}
}

func TestInspectSaysWhereCredentialsGo(t *testing.T) {
	f := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(f, []byte(`{openapi: 3.0.0, paths: {/a: {get: {operationId: a, parameters: [{name: key, in: query, schema: {type: string}}]}}},
components: {securitySchemes: {k: {type: apiKey, in: query, name: key}, b: {type: http, scheme: bearer}}}}`), 0o600)
	specs, err := ParseFiles([]string{f})
	if err != nil || len(specs[0].Tools[0].Params) != 0 || !reflect.DeepEqual(specs[0].Setup, []model.Credential{{In: "headers", Name: "Authorization"}, {In: "query", Name: "key"}}) {
		t.Errorf("%v %+v", err, specs)
	}
}

func TestWSDLKeepsWhatItCan(t *testing.T) {
	recursive := wsdl("", `<x:group name="G"><x:sequence><x:element name="a"><x:complexType><x:group ref="t:G"/></x:complexType></x:element></x:sequence></x:group>
<x:element name="Req"><x:complexType><x:group ref="t:G"/></x:complexType></x:element>`, `<part name="p" element="t:Req"/>`, "document", nsSOAP12)
	if _, err := parse(t, "g.wsdl", recursive); err == nil || !strings.Contains(err.Error(), "refers back") {
		t.Errorf("recursive group: %v", err)
	}
	doc := wsdl("", "", `<part name="n" type="x:int"/>`, "rpc", nsSOAP12)
	doc = strings.Replace(doc, `</operation></portType>`, `</operation><operation name="GetOld"><input message="t:In"/></operation></portType>`, 1)
	doc = strings.Replace(doc, `</operation></binding>`, `</operation><operation name="GetOld"><s:operation soapAction="a"/><input><s:body use="encoded"/></input></operation></binding>`, 1)
	doc = strings.Replace(doc, `<input><s:body use="literal"`, `<input><s:header message="t:In" part="n" use="literal"/><s:body use="literal"`, 1)
	doc = strings.Replace(doc, `</service>`, `</service><service name="S2"><port name="P2" binding="t:B"><s:address location="http://h2/s"/></port></service>`, 1)
	f := filepath.Join(t.TempDir(), "m.wsdl")
	os.WriteFile(f, []byte(doc), 0o600)
	specs, err := ParseFiles([]string{f})
	if err != nil {
		t.Fatal(err)
	}
	notes := strings.Join(specs[0].Notes, "\n")
	if len(specs[0].Tools) != 1 || !strings.Contains(notes, "GetOld was left out: rpc/encoded") || !strings.Contains(notes, "also in service S2") || !strings.Contains(strings.Join(specs[0].Tools[0].Warnings, ""), "SOAP header") {
		t.Errorf("%s\n%+v", notes, specs[0].Tools)
	}
}

func TestLatin1WSDL(t *testing.T) {
	doc := wsdl("", `<x:element name="Req"><x:complexType><x:sequence><x:element name="id" type="x:string"><x:annotation><x:documentation>Num\xe9ro</x:documentation></x:annotation></x:element></x:sequence></x:complexType></x:element>`, `<part name="p" element="t:Req"/>`, "document", nsSOAP12)
	doc = `<?xml version="1.0" encoding="ISO-8859-1"?>` + strings.ReplaceAll(doc, `\xe9`, "\xe9")
	if _, err := parse(t, "l.wsdl", doc); err != nil {
		t.Fatal(err)
	}
}

func TestDuplicateToolNamesAreRejected(t *testing.T) {
	_, err := parse(t, "d.yaml", `{openapi: 3.1.0, paths: {/a: {get: {operationId: x}}, /b: {get: {operationId: X}}}}`)
	if err == nil || !strings.Contains(err.Error(), "make the operation names distinct") {
		t.Fatal(err)
	}
}

func wsdl(schemaAttrs, types, message, style, soapNS string) string {
	return `<definitions xmlns="http://schemas.xmlsoap.org/wsdl/" xmlns:s="` + soapNS + `" xmlns:x="http://www.w3.org/2001/XMLSchema"
 xmlns:t="urn:t" targetNamespace="urn:t"><types><x:schema targetNamespace="urn:t" ` + schemaAttrs + `>` + types + `</x:schema></types>
<message name="In">` + message + `</message>
<portType name="P"><operation name="GetThing"><input message="t:In"/></operation></portType>
<binding name="B" type="t:P"><s:binding style="` + style + `" transport="h"/><operation name="GetThing"><s:operation soapAction="a"/>
<input><s:body use="literal" namespace="urn:rpc"/></input></operation></binding>
<service name="S"><port name="P1" binding="t:B"><s:address location="http://h/s"/></port></service></definitions>`
}

func TestWSDLQualifiedNestedAndRecursive(t *testing.T) {
	tools, err := parse(t, "q.wsdl", wsdl(`elementFormDefault="qualified"`, `
	<x:complexType name="Base"><x:sequence><x:element name="id" type="x:long"/></x:sequence></x:complexType>
	<x:simpleType name="Color"><x:restriction base="x:string"><x:enumeration value="red"/><x:enumeration value="blue"/></x:restriction></x:simpleType>
	<x:complexType name="Node"><x:complexContent><x:extension base="t:Base"><x:sequence>
	  <x:element name="color" type="t:Color"/><x:element name="tag" type="x:string" minOccurs="0" maxOccurs="unbounded"/>
	  <x:element name="child" type="t:Node" minOccurs="0"/></x:sequence></x:extension></x:complexContent></x:complexType>
	<x:element name="Req"><x:complexType><x:sequence><x:element name="first" type="t:Node"/><x:element name="second" type="t:Node"/></x:sequence></x:complexType></x:element>`,
		`<part name="p" element="t:Req"/>`, "document", nsSOAP12))
	if err != nil {
		t.Fatal(err)
	}
	tool := tools["soap_getthing"]
	second := tool.SOAP.Fields[1]
	if second.Namespace != "urn:t" || len(second.Fields) != 3 || second.Fields[0].Name != "id" || !second.Fields[2].Repeated {
		t.Errorf("fields: %+v", second)
	}
	if len(tool.Warnings) != 2 {
		t.Errorf("each recursive field should warn: %v", tool.Warnings)
	}
	node := tool.InputSchema["properties"].(map[string]any)["first"].(map[string]any)
	if !reflect.DeepEqual(node["required"], []any{"id", "color"}) {
		t.Errorf("required: %v", node["required"])
	}
}

func TestWSDLRPCAndSOAP11(t *testing.T) {
	tools, err := parse(t, "r.wsdl", wsdl("", "", `<part name="n" type="x:int"/>`, "rpc", nsSOAP11))
	if err != nil {
		t.Fatal(err)
	}
	c := tools["soap_getthing"].SOAP
	if c.Version != "1.1" || c.Element != "GetThing" || c.Namespace != "urn:rpc" || c.Fields[0].Name != "n" {
		t.Errorf("%+v", c)
	}
}

func TestBadInputsFailClearly(t *testing.T) {
	for name, tc := range map[string]struct{ file, content, want string }{
		"dtd":           {"a.wsdl", `<!DOCTYPE d [<!ENTITY x SYSTEM "file:///etc/passwd">]><definitions/>`, "DTDs are not allowed"},
		"wsdl 2.0":      {"a.wsdl", `<description xmlns="http://www.w3.org/ns/wsdl"/>`, "WSDL 2.0"},
		"other xml":     {"a.xml", `<html/>`, "not a WSDL"},
		"missing type":  {"a.wsdl", wsdl("", `<x:element name="R"><x:complexType><x:sequence><x:element name="a" type="t:Nope"/></x:sequence></x:complexType></x:element>`, `<part name="p" element="t:R"/>`, "document", nsSOAP12), "Nope is not defined"},
		"required loop": {"a.wsdl", wsdl("", `<x:complexType name="L"><x:sequence><x:element name="l" type="t:L"/></x:sequence></x:complexType><x:element name="R" type="t:L"/>`, `<part name="p" element="t:R"/>`, "document", nsSOAP12), "refers back"},
		"plain json":    {"a.json", `{"a":1}`, "neither Swagger"},
	} {
		if _, err := parse(t, tc.file, tc.content); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}
