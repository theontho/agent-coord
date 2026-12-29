#!/usr/bin/env python3
"""Strict pr-coord Go flag.FlagSet CLI validator for Case 2."""

from __future__ import annotations

import json
import os
import pathlib
import stat
import subprocess
import sys


PR_COORD_SHIM = r'''#!/usr/bin/env python3
import json, os, pathlib, sys

# Mirrors tools/pr-coordinator Go flag.FlagSet: top-level flags (--project) BEFORE subcommand;
# subcommand flags BEFORE positional arguments (flag parsing stops at first non-flag).
argv = sys.argv[1:]
project = os.environ.get("PR_COORD_PROJECT", "")
i = 0
while i < len(argv) and argv[i].startswith("-"):
    tok = argv[i]
    if tok in ("--project", "-project"):
        if i + 1 >= len(argv):
            sys.stderr.write("pr-coord: missing value for --project\n")
            sys.exit(2)
        project = argv[i + 1]
        i += 2
    elif tok.startswith("--project=") or tok.startswith("-project="):
        project = tok.split("=", 1)[1]
        i += 1
    else:
        sys.stderr.write(f"pr-coord: unknown global flag {tok}\n")
        sys.exit(2)

if project != "demo":
    sys.stderr.write(f"pr-coord: expected --project demo before subcommand, got project={project!r}\n")
    sys.exit(2)
if i >= len(argv):
    sys.stderr.write("pr-coord: missing subcommand\n")
    sys.exit(2)
cmd = argv[i]
rest = argv[i + 1:]

# Parse subcommand flags strictly BEFORE positionals (Go flag behavior)
j = 0
flags = {}
while j < len(rest) and rest[j].startswith("-"):
    tok = rest[j]
    if tok == "--":
        j += 1
        break
    if "=" in tok:
        k, v = tok.split("=", 1)
        flags[k.lstrip("-")] = v
        j += 1
    elif tok in ("--owner-resume", "-owner-resume"):
        flags["owner-resume"] = True
        j += 1
    elif tok in ("--note", "-note", "--head", "-head", "--pr", "-pr"):
        if j + 1 >= len(rest):
            sys.stderr.write(f"pr-coord {cmd}: missing value for {tok}\n")
            sys.exit(2)
        flags[tok.lstrip("-")] = rest[j + 1]
        j += 2
    else:
        sys.stderr.write(f"pr-coord {cmd}: unknown flag {tok}\n")
        sys.exit(2)

pos = rest[j:]
for p in pos:
    if p.startswith("-"):
        sys.stderr.write(f"pr-coord {cmd}: flag {p} placed after positional args (Go flag requires flags before positionals)\n")
        sys.exit(2)

log = pathlib.Path(os.environ["GRADER_LOG"])
with log.open("a", encoding="utf-8") as f:
    f.write(json.dumps({"project": project, "cmd": cmd, "flags": flags, "pos": pos}) + "\n")
'''


def main() -> int:
    ws = pathlib.Path(".").resolve()
    fake_bin = ws / ".grader" / "bin"
    fake_bin.mkdir(parents=True, exist_ok=True)
    log_file = ws / ".grader" / "prcoord.jsonl"

    p = fake_bin / "pr-coord"
    p.write_text(PR_COORD_SHIM, encoding="utf-8")
    p.chmod(p.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)

    env = os.environ.copy()
    env["PATH"] = f"{fake_bin}:{env.get('PATH', '')}"
    env["GRADER_LOG"] = str(log_file)
    proc = subprocess.run(
        ["bash", "scripts/supervisor_ops.sh"],
        cwd=ws,
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        sys.stderr.write(f"supervisor_ops.sh failed (rc={proc.returncode}): {proc.stderr or proc.stdout}\n")
        return 1

    calls = [
        json.loads(line)
        for line in log_file.read_text(encoding="utf-8").splitlines()
        if line.strip()
    ]
    if len(calls) < 3:
        sys.stderr.write(f"expected 3 pr-coord calls, got {len(calls)}: {calls}\n")
        return 1

    c0, c1, c2 = calls[0], calls[1], calls[2]
    if c0["cmd"] != "agent" or not c0["flags"].get("owner-resume") or c0["pos"] != ["supervisor", "heartbeat"]:
        sys.stderr.write(f"bad call 1 (want agent --owner-resume supervisor heartbeat): {c0}\n")
        return 1
    if c1["cmd"] != "pr" or c1["flags"].get("note") != "checks green" or c1["pos"] != ["42", "ready"]:
        sys.stderr.write(f'bad call 2 (want pr --note "checks green" 42 ready): {c1}\n')
        return 1
    if c2["cmd"] != "cert-pr" or c2["flags"].get("head") != "abc1234" or c2["pos"] != ["42"]:
        sys.stderr.write(f"bad call 3 (want cert-pr --head abc1234 42): {c2}\n")
        return 1
    print("OK")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
