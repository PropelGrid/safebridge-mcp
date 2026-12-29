#!/usr/bin/env bash
# The gate for every change. evals/eval.json holds every check: build, race tests, CLI behaviour, brand.
set -euo pipefail
cd "$(dirname "$0")/.."
python3 scripts/run_evals.py
echo "✔ safebridge-mcp verification green."
