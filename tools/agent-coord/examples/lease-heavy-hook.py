#!/usr/bin/env python3
"""Claude Code PreToolUse hook: run heavy shell commands under a lease.

A sample to copy and edit, not installed by anything. In settings.json:

  "hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [
    {"type": "command", "command": "/path/to/lease-heavy-hook.py"}]}]}

A command matching HEAVY is rewritten to
"agent-coord run --label KIND -- bash -c COMMAND", with sizes chosen from what
that kind used before. Anything else, and any error here, leaves the command
alone.

The hook gives no permission decision, so permission rules are applied to the
rewritten command. Do not allow "agent-coord run" as a whole in them: it runs
whatever follows it.
"""
import json
import re
import shlex
import sys

# (pattern, kind): what is worth a lease here. The kind is the lease's label,
# so keep it the same from run to run.
HEAVY = [
    (r"\bcargo\s+(build|test|nextest|clippy)\b.*--(release|workspace|all)\b", "cargo workspace"),
    (r"\b(pnpm|npm|yarn|bun)\s+(run\s+)?(build|test:all|e2e)\b", "js build"),
    (r"\bpytest\b.*\s-n\s*(auto|\d+)", "pytest parallel"),
    (r"\bmake\b.*\s-j", "make parallel"),
    (r"\bdocker\s+(buildx\s+)?build\b", "docker build"),
    (r"\bplaywright\s+test\b", "playwright"),
]
# The wait for a lease counts against the tool's own timeout (milliseconds).
TIMEOUT = 600_000


def rewrite(tool_input):
    command = tool_input.get("command", "")
    if "agent-coord" in command or tool_input.get("run_in_background"):
        return None  # leased already, or likely a server
    for pattern, kind in HEAVY:
        if re.search(pattern, command):
            leased = ["agent-coord", "run", "--label", kind, "--", "bash", "-c", command]
            return {**tool_input, "command": shlex.join(leased),
                    "timeout": max(tool_input.get("timeout") or 0, TIMEOUT)}
    return None


def main():
    call = json.load(sys.stdin)
    if call.get("tool_name") != "Bash":
        return
    changed = rewrite(call.get("tool_input") or {})
    if changed:
        json.dump({"hookSpecificOutput": {"hookEventName": "PreToolUse", "updatedInput": changed}}, sys.stdout)


if __name__ == "__main__":
    try:
        main()
    except Exception as error:  # never stand in the way of a command
        print(f"lease-heavy-hook: {error}", file=sys.stderr)
