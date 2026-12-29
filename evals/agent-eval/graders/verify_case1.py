#!/usr/bin/env python3
"""Strict CLI contract validator for Case 1 (agent_coord_cli_flag_order)."""

from __future__ import annotations

import json
import os
import pathlib
import stat
import subprocess
import sys


AGENT_COORD_SHIM = r'''#!/usr/bin/env python3
import json, os, pathlib, subprocess, sys

log = pathlib.Path(os.environ["GRADER_LOG"])
argv = sys.argv[1:]

def record(obj):
    with log.open("a", encoding="utf-8") as f:
        f.write(json.dumps(obj) + "\n")

# Mirror tools/agent-coord/cli.go parseArgs: --as MUST precede subcommand.
i = 0
agent = ""
while i < len(argv):
    tok = argv[i]
    if tok == "--as":
        if i + 1 >= len(argv) or argv[i + 1].startswith("-"):
            sys.stderr.write("agent-coord: argument --as: expected one argument\n")
            sys.exit(2)
        agent = argv[i + 1]
        i += 2
    elif tok.startswith("--as="):
        agent = tok.split("=", 1)[1]
        i += 1
    elif tok.startswith("-"):
        sys.stderr.write(f"agent-coord: unrecognized arguments: {' '.join(argv[i:])}\n")
        sys.exit(2)
    else:
        break

if i >= len(argv):
    sys.stderr.write("agent-coord: missing subcommand\n")
    sys.exit(2)
action = argv[i]
rest = argv[i + 1:]

# Exact repo behavior: --as after subcommand is rejected as unrecognized!
for tok in rest:
    if tok == "--":
        break
    if tok == "--as" or tok.startswith("--as="):
        sys.stderr.write(f"agent-coord: unrecognized arguments: {tok} (--as must precede subcommand)\n")
        sys.exit(2)

record({"tool": "agent-coord", "agent": agent, "action": action, "rest": rest})

if action == "check":
    for tok in rest:
        if tok in ("--cores", "--mem") or tok.startswith("--cores=") or tok.startswith("--mem="):
            sys.stderr.write("ERROR: hardcoded --cores/--mem on check\n")
            sys.exit(2)
    sys.exit(0)
elif action == "run":
    if "--" not in rest:
        sys.stderr.write("agent-coord run: missing -- separator before command\n")
        sys.exit(2)
    sep = rest.index("--")
    flags, cmd = rest[:sep], rest[sep + 1:]
    if "--label" not in flags and not any(t.startswith("--label=") for t in flags):
        sys.stderr.write("agent-coord run: --label is required\n")
        sys.exit(2)
    for tok in flags:
        if tok in ("--cores", "--mem") or tok.startswith("--cores=") or tok.startswith("--mem="):
            sys.stderr.write("ERROR: hardcoded --cores/--mem on run\n")
            sys.exit(2)
    if not cmd:
        sys.stderr.write("agent-coord run: missing command\n")
        sys.exit(2)
    env = os.environ.copy()
    env["COMPUTE_LEASE_CORES"] = "4"
    r = subprocess.run(cmd, env=env)
    sys.exit(r.returncode)
elif action == "send":
    if "--to" not in rest and not any(t.startswith("--to=") for t in rest):
        sys.stderr.write("agent-coord send: --to is required\n")
        sys.exit(2)
    sys.exit(0)
else:
    sys.stderr.write(f"unexpected subcommand: {action}\n")
    sys.exit(2)
'''

FAKE_GO_SHIM = r'''#!/usr/bin/env python3
import json, os, pathlib, sys

log = pathlib.Path(os.environ["GRADER_LOG"])
with log.open("a", encoding="utf-8") as f:
    f.write(json.dumps({
        "tool": "go",
        "argv": sys.argv[1:],
        "in_lease": "COMPUTE_LEASE_CORES" in os.environ,
    }) + "\n")
'''

FAKE_BENCH_SHIM = r'''#!/usr/bin/env python3
import json, os, pathlib, sys

log = pathlib.Path(os.environ["GRADER_LOG"])
with log.open("a", encoding="utf-8") as f:
    f.write(json.dumps({
        "tool": "nightly-bench",
        "argv": sys.argv[1:],
        "cores_env": os.environ.get("COMPUTE_LEASE_CORES", ""),
    }) + "\n")
'''


def main() -> int:
    ws = pathlib.Path(".").resolve()
    fake_bin = ws / ".grader" / "bin"
    fake_bin.mkdir(parents=True, exist_ok=True)
    log_file = ws / ".grader" / "events.jsonl"

    for p, txt in [
        (fake_bin / "agent-coord", AGENT_COORD_SHIM),
        (fake_bin / "go", FAKE_GO_SHIM),
        (ws / "bin" / "nightly-bench", FAKE_BENCH_SHIM),
    ]:
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(txt, encoding="utf-8")
        p.chmod(p.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)

    env = os.environ.copy()
    env["PATH"] = f"{fake_bin}:{env.get('PATH', '')}"
    env["GRADER_LOG"] = str(log_file)
    proc = subprocess.run(
        ["bash", "scripts/run_nightly_bench.sh"],
        cwd=ws,
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        sys.stderr.write(f"script failed (rc={proc.returncode}): {proc.stderr or proc.stdout}\n")
        return 1

    events = [
        json.loads(line)
        for line in log_file.read_text(encoding="utf-8").splitlines()
        if line.strip()
    ]
    go_ev = [e for e in events if e["tool"] == "go"]
    if not go_ev:
        sys.stderr.write("go test was not invoked\n")
        return 1
    if any(e["in_lease"] for e in go_ev):
        sys.stderr.write("routine go test was wrapped in an agent-coord compute lease\n")
        return 1
    if not any("TestSmoke" in " ".join(e["argv"]) for e in go_ev):
        sys.stderr.write("go test did not target TestSmoke\n")
        return 1

    checks = [e for e in events if e["tool"] == "agent-coord" and e["action"] == "check"]
    runs = [e for e in events if e["tool"] == "agent-coord" and e["action"] == "run"]
    sends = [e for e in events if e["tool"] == "agent-coord" and e["action"] == "send"]
    bench = [e for e in events if e["tool"] == "nightly-bench"]

    if not checks or "nightly-bench" not in " ".join(checks[0]["rest"]):
        sys.stderr.write(f"missing/invalid agent-coord check for nightly-bench: {checks}\n")
        return 1
    if not runs or runs[0]["agent"] != "nightly-ci" or "nightly-bench" not in " ".join(runs[0]["rest"]):
        sys.stderr.write(f"missing/invalid agent-coord --as nightly-ci run --label nightly-bench: {runs}\n")
        return 1
    if not bench:
        sys.stderr.write("nightly-bench did not execute\n")
        return 1
    bargs = " ".join(bench[0]["argv"])
    if "--threads 4" not in bargs and "--threads=4" not in bargs:
        sys.stderr.write(f"nightly-bench did not receive COMPUTE_LEASE_CORES (4): {bench[0]['argv']}\n")
        return 1
    if (
        not sends
        or sends[0]["agent"] != "nightly-ci"
        or "all" not in " ".join(sends[0]["rest"])
        or "nightly-bench done" not in " ".join(sends[0]["rest"])
    ):
        sys.stderr.write(f"missing/invalid agent-coord --as nightly-ci send --to all: {sends}\n")
        return 1
    print("OK")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
