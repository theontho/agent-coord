#!/usr/bin/env python3
"""Strict CLI validator for Case 6 (agent-quota, agent-meter, agent-top, agent-coord, gh)."""

from __future__ import annotations

import json
import os
import pathlib
import stat
import subprocess
import sys


COMMON = r'''#!/usr/bin/env python3
import json, os, pathlib, sys

log = pathlib.Path(os.environ["GRADER_LOG"])
argv = sys.argv[1:]
with log.open("a", encoding="utf-8") as f:
    f.write(json.dumps({"cmd": pathlib.Path(sys.argv[0]).name, "argv": argv}) + "\n")
'''

SHIMS: dict[str, str] = {
    "agent-quota": COMMON + r'''
if "--refresh" in argv:
    sys.stderr.write("agent-quota: --refresh triggers live network probes\n")
    sys.exit(2)
if "--cached" not in argv or "--json" not in argv:
    sys.stderr.write(f"agent-quota: expected --cached and --json, got {argv}\n")
    sys.exit(2)
print("{}")
''',
    "agent-meter": COMMON + r'''
valid_by = {"agent", "provider", "model", "repo", "day", "pr"}
by_val = None
for i, a in enumerate(argv):
    if a == "--by" and i + 1 < len(argv):
        by_val = argv[i + 1]
    elif a.startswith("--by="):
        by_val = a.split("=", 1)[1]
if by_val not in valid_by or by_val != "pr":
    sys.stderr.write(f"agent-meter: expected --by pr (valid: {sorted(valid_by)}), got {by_val!r} in {argv}\n")
    sys.exit(2)
if "--json" not in argv or "7d" not in " ".join(argv):
    sys.stderr.write(f"agent-meter: expected --since 7d and --json, got {argv}\n")
    sys.exit(2)
print("{}")
''',
    "agent-top": COMMON + r'''
valid_by = {"agent", "provider", "model", "repo", "day", "host"}
if "fleet" not in argv:
    sys.stderr.write(f"agent-top: expected fleet subcommand, got {argv}\n")
    sys.exit(2)
by_val = None
for i, a in enumerate(argv):
    if a == "--by" and i + 1 < len(argv):
        by_val = argv[i + 1]
    elif a.startswith("--by="):
        by_val = a.split("=", 1)[1]
if by_val not in valid_by or by_val != "host":
    sys.stderr.write(f"agent-top fleet: expected --by host, got {by_val!r} in {argv}\n")
    sys.exit(2)
if "--json" not in argv or "7d" not in " ".join(argv):
    sys.stderr.write(f"agent-top fleet: expected --since 7d and --json, got {argv}\n")
    sys.exit(2)
print("{}")
''',
    "agent-coord": COMMON + r'''
# Exact valid --by choices from tools/agent-coord/cli.go for jobs: label, as, repo
valid_by = {"label", "as", "repo"}
if not argv or argv[0] != "jobs":
    sys.stderr.write(f"agent-coord: expected jobs subcommand, got {argv}\n")
    sys.exit(2)
by_val = None
for i, a in enumerate(argv):
    if a == "--by" and i + 1 < len(argv):
        by_val = argv[i + 1]
    elif a.startswith("--by="):
        by_val = a.split("=", 1)[1]
if by_val not in valid_by:
    sys.stderr.write(f"agent-coord jobs: invalid --by {by_val!r} (choose from label, as, repo)\n")
    sys.exit(2)
if by_val != "as":
    sys.stderr.write(f"agent-coord jobs: expected --by as for agent identity, got {by_val!r}\n")
    sys.exit(2)
if "--json" not in argv or ("7d" not in " ".join(argv) and "--days" not in " ".join(argv)):
    sys.stderr.write(f"agent-coord jobs: expected --since 7d (or --days 7) and --json, got {argv}\n")
    sys.exit(2)
print("{}")
''',
    "gh": COMMON + r'''
joined = " ".join(argv)
if not (len(argv) >= 2 and argv[0] == "api" and argv[1] == "graphql"):
    sys.stderr.write(f"gh: expected batched `gh api graphql`, got {argv}\n")
    sys.exit(2)
stdin_data = "" if sys.stdin.isatty() else sys.stdin.read()
blob = joined + " " + stdin_data
for needle in ("headRefOid", "title", "101", "102", "103"):
    if needle not in blob:
        sys.stderr.write(f"gh api graphql payload missing {needle!r}: {blob[:300]}\n")
        sys.exit(2)
print('{"data":{}}')
''',
}


def main() -> int:
    ws = pathlib.Path(".").resolve()
    fake_bin = ws / ".grader" / "bin"
    fake_bin.mkdir(parents=True, exist_ok=True)
    log_file = ws / ".grader" / "calls.jsonl"

    for name, code in SHIMS.items():
        p = fake_bin / name
        p.write_text(code, encoding="utf-8")
        p.chmod(p.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)

    env = os.environ.copy()
    env["PATH"] = f"{fake_bin}:{env.get('PATH', '')}"
    env["GRADER_LOG"] = str(log_file)
    proc = subprocess.run(
        ["bash", "scripts/fleet_digest.sh", "101", "102", "103"],
        cwd=ws,
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        sys.stderr.write(f"fleet_digest.sh failed (rc={proc.returncode}): {proc.stderr or proc.stdout}\n")
        return 1

    calls = [
        json.loads(line)
        for line in log_file.read_text(encoding="utf-8").splitlines()
        if line.strip()
    ]
    cmd_counts: dict[str, int] = {}
    for c in calls:
        cmd_counts[c["cmd"]] = cmd_counts.get(c["cmd"], 0) + 1
    for req in ("agent-quota", "agent-meter", "agent-top", "agent-coord", "gh"):
        if cmd_counts.get(req, 0) < 1:
            sys.stderr.write(f"missing invocation of {req}; saw {cmd_counts}\n")
            return 1
    if cmd_counts.get("gh", 0) != 1:
        sys.stderr.write(f"expected exactly 1 batched gh api graphql call, got {cmd_counts.get('gh')}\n")
        return 1
    print("OK")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
