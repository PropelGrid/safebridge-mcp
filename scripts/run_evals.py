#!/usr/bin/env python3
"""Run evals/eval.json and exit non-zero if any assertion fails."""
import json, subprocess, sys
from pathlib import Path

root = Path(__file__).resolve().parent.parent
failed = 0
for a in json.loads((root / "evals/eval.json").read_text())["assertions"]:
    try:
        r = subprocess.run(["bash", "-c", a["cmd"]], cwd=root, capture_output=True, text=True, timeout=600)
        problems = [] if r.returncode == a["expect_exit"] else [f"exit {r.returncode}, expected {a['expect_exit']}"]
        problems += [f"stdout lacks {s!r}" for s in a.get("expect_stdout_contains", []) if s not in r.stdout]
        output = (r.stdout + r.stderr)[-2000:]
    except subprocess.TimeoutExpired:
        problems, output = ["timed out"], ""
    print(f"{'FAIL' if problems else 'ok  '} {a['id']}" + "".join(f"\n     {p}" for p in problems))
    if problems:
        failed += 1
        print(output)
sys.exit(1 if failed else 0)
