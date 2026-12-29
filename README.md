# SafeBridge

SafeBridge turns the REST and SOAP APIs you already have into tools an AI agent can call safely. Give it a Swagger 2.0, OpenAPI 3.x or WSDL 1.1 file, and it serves a stateless [MCP `2026-07-28`](https://modelcontextprotocol.io/specification/2026-07-28) server. It is one static Go binary, and the first component of [PropelGrid](https://github.com/PropelGrid).

Reads work out of the box. Writes stay off until you review them.

## Try it

Check an API file in your browser at [propelgrid.io/try](https://propelgrid.io/try/). The file is not uploaded.

Or install it. On Windows, get the zip from [the releases page](https://github.com/PropelGrid/safebridge-mcp/releases).

```bash
curl -fsSL https://propelgrid.io/install.sh | sh                                 # Linux and macOS
go install github.com/propelgrid/safebridge-mcp/cmd/safebridge@latest            # or with Go
```

Then, in a copy of this repository:

```bash
# What would each spec expose?
safebridge inspect -i examples/billing-swagger2.json -i examples/claims.wsdl

# Compile and serve the read-only tools
safebridge compile -i examples/billing-swagger2.json -i examples/claims.wsdl -o dist-ro
safebridge serve --catalog dist-ro/catalog.json --port 8080
```

```bash
curl -s http://localhost:8080/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "MCP-Protocol-Version: 2026-07-28" \
  -H "Mcp-Method: tools/list" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{
        "io.modelcontextprotocol/protocolVersion":"2026-07-28",
        "io.modelcontextprotocol/clientCapabilities":{}}}}'
```

MCP requires those headers and `_meta` fields, and MCP clients send them for you. For quick tests by hand, `--strict-headers=false` lets you leave them out.

## Preview a write

```bash
safebridge compile -i examples/billing-swagger2.json -i examples/claims.wsdl --mode full -o dist-full
safebridge init-writes -i examples/billing-swagger2.json -i examples/claims.wsdl -o safebridge.yaml

safebridge dry-run --catalog dist-full/catalog.json --config safebridge.yaml \
  --tool updatepaymentextension \
  --args '{"accountId":"ACC-9001","extensionDays":30,"reasonCode":"STORM_HEFPA"}'
```

`dry-run` shows the snapshot, the exact request and the way back, and sends nothing. `init-writes` drafts that plan for every write by matching names in your spec. The matches are guesses, so read them before you set `approved: true`.

Early releases cannot run writes yet. If you want to, [ask for a trial](https://github.com/PropelGrid/safebridge-mcp/issues/new?title=Trial+of+approved+writes). Running writes needs a SafeBridge Enterprise licence in `SAFEBRIDGE_LICENSE_KEY` and `serve --enable-writes`. Each write then:

1. Takes its snapshot. If that fails or comes back empty, the write is not sent. A write with no matching read, or an empty one, runs only if you set `allow_without_snapshot: true` for it.
2. Records the arguments, snapshot and rollback plan in the write log (`--write-log`, default `safebridge-writes.jsonl`). If that fails, the write is not sent.
3. Goes out, with `If-Match` when your API returned an ETag for the same resource.
4. Has its outcome added to the log, and returns the snapshot with the result.

A write that sends an empty ID, list or object, or names no record, is refused, because some services read that as "all". If yours expects it, such as an invoice number that the server assigns, allow it for that write: `allow_empty: [invoiceNumber]`, or `[invoice.number]` for a nested one. A write that needs no ID, such as a `PUT` that creates a record, needs `allow_without_id: true`. SafeBridge knows IDs by their names, so this is a safety net, not a guarantee. It does not catch a call that names only something broader, such as a company, or a `POST` that gives no ID. Empty lists and objects in JSON bodies are sent, unless they are IDs.

SafeBridge does not undo writes itself. The log holds what you need to do it. It also holds business data, so protect and back it up like the system it came from.

| | Open source (MIT) | Enterprise |
|---|---|---|
| Inspect, compile, dry-run | Yes | Yes |
| Serve read tools | Yes | Yes |
| Serve approved writes with snapshots | | Yes |
| [Start a 30-day trial](https://github.com/PropelGrid/safebridge-mcp/issues/new?title=Trial+of+approved+writes) | | |

## Point it at your real API

Add this to `safebridge.yaml` and pass `--config safebridge.yaml` to `serve`:

```yaml
version: 1
upstreams:
  billing-swagger2.json:            # the spec's file name
    base_url: https://billing.internal.example.com/v1
    headers:
      Authorization: Bearer ${BILLING_TOKEN}
    query:                          # only if the system wants its key in the address
      api_key: ${BILLING_KEY}
    servers:                        # only for operations that have their own server in the spec
      https://files.example.com: https://files.internal.example.com
overrides:                          # optional: correct a wrong read/write guess
  getnextinvoicenumber: write
writes: {}
```

SafeBridge guesses which operations only read, from the HTTP method and the operation's name. Check the "Read Operations" that `inspect` lists before you serve them: they run without approval. `inspect` also lists where each credential goes. If you use `overrides`, pass the file to `compile --config` too.

## What it protects against

- Path traversal, SOAP and header injection through tool arguments. Arguments are also checked against the spec.
- Requests whose headers say one thing and body another, which could slip past a gateway.
- Redirects to other hosts, responses over 2 MB, XML with DTDs, and calls from unknown web origins.

By default SafeBridge listens on `127.0.0.1` with no login. Before you expose it, set `SAFEBRIDGE_AUTH_TOKEN` (clients then send it as a bearer token) or put it behind an authenticating proxy. It will not serve writes to other machines without one of the two.

If other people choose the API files or addresses, add `--public-upstreams-only`. SafeBridge then refuses to call private networks and cloud metadata services, ignores `HTTPS_PROXY`, and only fills in variables whose names start with `UPSTREAM_`.

## Limits

- Calls slower than 5 seconds become MCP tasks for clients that support them. Tasks live in one process: a restart loses them, and another replica does not know them. Run one replica if your clients use tasks. Finished results share 64 MB, so on a busy server the oldest can go before their time; the write log still has every snapshot.
- On `SIGTERM`, SafeBridge waits for writes in progress, for up to twice `--upstream-timeout` plus 15 seconds. Give your container at least that long to stop.
- WSDL files must contain their schemas. WSDL 2.0, rpc/encoded, SOAP headers and XML attributes in requests are not supported.
- An operation that needs a file upload, or a body that is neither JSON nor a plain form, is left out whole. `inspect` lists each one and why.
- An empty list in a path, query, form or header is refused, because leaving it out could widen the call to every record.
- `$ref`s to other files are not followed. Bundle the spec into one file first.

## Docker

```bash
docker build -t safebridge .
docker run --rm -p 127.0.0.1:8080:8080 -e SAFEBRIDGE_AUTH_TOKEN -v "$PWD/dist-ro:/catalog:ro" safebridge \
  serve --catalog /catalog/catalog.json --host 0.0.0.0
```

To serve writes from a container, mount a volume that user 65532 can write to and point `--write-log` at it.

## Telemetry

None by default. If you set `PROPELGRID_TELEMETRY_URL`, SafeBridge sends its version, OS and architecture there when `--enable-writes` is blocked.

## Development

`./scripts/verify_all.sh` runs the build, race tests and every check in `evals/eval.json`. `./scripts/build_site.sh` builds propelgrid.io from `site/` into `dist-site/`. `contact/` is the small Cloudflare Worker behind its contact form.
