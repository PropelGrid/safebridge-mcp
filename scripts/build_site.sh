#!/usr/bin/env bash
# Builds propelgrid.io into dist-site/: the landing page, /try, and SafeBridge's own parser compiled for the browser.
set -euo pipefail
cd "$(dirname "$0")/.."
rm -rf dist-site
cp -r site dist-site
cp examples/billing-swagger2.json examples/claims.wsdl "$(go env GOROOT)/lib/wasm/wasm_exec.js" dist-site/try/
GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o dist-site/try/try.wasm ./cmd/try
echo "✔ site built in dist-site"
