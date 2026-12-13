package main

// Launch configured implementers: tmux on POSIX hosts, WMI-detached wrappers
// on Windows (remote_agents.py).

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"
)

const remoteAgentsStart = `
set -eu
root=$1 name=$2 session=$3
if [ -n "$session" ]; then
    tmux has-session -t "=$session" ||
        { echo "required tmux environment session is not running" >&2; exit 1; }
    if tmux list-windows -t "=$session" -F '#{window_name}' | grep -Fxq "agent-$name"; then
        echo "agent window already exists" >&2; exit 1
    fi
elif tmux has-session -t "=agent-$name" 2>/dev/null; then
    echo "agent session already exists" >&2; exit 1
fi
case "$root" in "~/"*) root=$HOME/${root#??} ;; esac
dir=$root/out/agents/$name
umask 077
mkdir -p "$dir"
python3 -c 'import json,sys; from pathlib import Path
dest=Path(sys.argv[1])
for name, text in json.load(sys.stdin).items():
    (dest / name).write_text(text)' "$dir"
command="$(python3 -c 'import shlex,sys; print(shlex.join(sys.argv[1:]))' bash "$dir/run.sh")"
if [ -n "$session" ]; then
    tmux new-window -d -t "=$session:" -n "agent-$name" "$command"
else
    tmux new-session -d -s "agent-$name" "$command"
fi
`

const remoteAgentsEnvSession = `
set -eu
session=$1
if tmux has-session -t "=$session" 2>/dev/null; then
    echo "environment session already running"
    exit
fi
IFS= read -r token
case "$token" in ""|*[!A-Za-z0-9_-]*) echo "invalid credential input" >&2; exit 1 ;; esac
tmux new-session -d -s "$session" 'while :; do sleep 86400; done'
# Use stdin rather than exposing the credential in tmux or SSH command arguments.
{
    printf 'set-environment -t %s GH_TOKEN %s\n' "$session" "$token"
    printf 'set-environment -t %s COPILOT_GITHUB_TOKEN %s\n' "$session" "$token"
} | tmux source-file -
echo "environment session started"
`

var remoteAgentsSessionRe = regexp.MustCompile(`\A[A-Za-z0-9_-]+\z`)

// Seams the tests replace (mock.patch of remote_agents.record/remote, the
// Windows module's record, and sys.stdin).
var (
	remoteAgentsRecord = func(args ...string) { remoteRecord(ToAny(args)...) }
	remoteAgentsRemote = func(host string, argv []string, o RunOpts) *Proc { return remoteRemote(host, argv, o.Cwd, o) }
	// remoteAgentsStdin is this process's stdin; the credential is read from
	// it only by the Windows transport, as raw bytes, never decoded or shown.
	remoteAgentsStdin io.Reader = os.Stdin
	// remoteAgentsStdinIsTTY is sys.stdin.isatty().
	remoteAgentsStdinIsTTY = func() bool {
		fi, err := os.Stdin.Stat()
		return err == nil && fi.Mode()&os.ModeCharDevice != 0
	}
)

func init() {
	registerCommand("remote-agent", func(args []string) int { return remoteAgentsMain("remote-agent", args) })
	registerCommand("agent-env", func(args []string) int { return remoteAgentsMain("agent-env", args) })
}

// remoteAgentsReadText is Path.read_text(encoding=...) for "utf-8" and
// "utf-8-sig": strict decoding and universal newlines.
func remoteAgentsReadText(path, encoding string) string {
	text := ReadText(path)
	if !utf8.ValidString(text) {
		for i := 0; i < len(text); {
			r, size := utf8.DecodeRuneInString(text[i:])
			if r == utf8.RuneError && size <= 1 {
				reason := "invalid start byte"
				if text[i] >= 0xc2 && text[i] <= 0xf4 {
					reason = "invalid continuation byte"
					if i+size >= len(text) || len(text)-i < 2 {
						reason = "unexpected end of data"
					}
				}
				panic(&PyErr{Type: "UnicodeDecodeError", Msg: fmt.Sprintf(
					"'%s' codec can't decode byte 0x%02x in position %d: %s",
					strings.ReplaceAll(encoding, "-sig", "_sig"), text[i], i, reason)})
			}
			i += size
		}
	}
	if encoding == "utf-8-sig" {
		text = strings.TrimPrefix(text, "\ufeff")
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n")
}

// remoteAgentsPathName is pathlib.PurePosixPath(value).name.
func remoteAgentsPathName(value string) string {
	value = strings.TrimRight(value, "/")
	if i := strings.LastIndex(value, "/"); i >= 0 {
		value = value[i+1:]
	}
	if value == "." {
		return ""
	}
	return value
}

func remoteAgentsMain(command string, argv []string) int {
	parser := NewParser("")
	parser.Add("host").SetChoices(P.Hosts.Keys())
	if command == "remote-agent" {
		parser.Add("name").SetNargs("?")
		parser.Add("prompt").SetNargs("?")
		windows := parser.AddGroup("Windows hosts only")
		windows.Add("--list").SetAction("store_true").SetHelp("list agents and their state")
		windows.Add("--log").SetAction("store_true").SetHelp("print the end of NAME's log")
		windows.Add("--lines").SetType("int").SetHelp("lines for --log (40)")
		windows.Add("--stop").SetAction("store_true").SetHelp("stop NAME's process tree")
	} else {
		parser.Add("--stop").SetAction("store_true").SetHelp("Windows: stop the environment holder")
	}
	args := parser.Parse(argv)
	hostKey := args.Str("host")
	host := IdxMap(P.Hosts, hostKey)
	ssh := P.SSH(hostKey)
	if len(ssh) > 0 && host.Truthy("windows") && host.Truthy("remote_agents") {
		return remoteAgentsWindowsMain(command, args, parser)
	}
	if len(ssh) == 0 || host.Truthy("windows") || !host.Truthy("remote_agents") {
		parser.Error("this host is not configured for remote agents")
	}
	if args.Bool("stop") || args.Bool("list") || args.Bool("log") || args["lines"] != nil {
		parser.Error("--list, --log, --lines and --stop are for Windows hosts; use tmux on POSIX")
	}
	name := args.Str("name")
	if command == "remote-agent" && (name == "" || args["prompt"] == nil) {
		parser.Error("provide NAME and PROMPT_FILE")
	}
	session := PyStr(host.GetOr("agent_env_session", ""))
	if session != "" && !remoteAgentsSessionRe.MatchString(session) {
		parser.Error("invalid tmux environment session name")
	}
	if command == "agent-env" {
		if session == "" || remoteAgentsStdinIsTTY() {
			parser.Error("configure agent_env_session and provide credential input on stdin")
		}
		return remoteAgentsRemote(hostKey, []string{"bash", "-c", remoteAgentsEnvSession, "agent-env", session},
			RunOpts{Timeout: 30}).Code
	}
	if !slugRe.MatchString(name) {
		parser.Error("invalid agent name")
	}
	values := map[string]any{"host": hostKey, "name": name}
	agent := P.Command("remote_agents", "command", nil, values)
	reporter := P.Command("remote_agents", "report", nil, values)
	if len(agent) == 0 || len(reporter) == 0 || !host.Truthy("checkout") {
		parser.Error("configure host checkout, remote_agents.command and remote_agents.report")
	}
	files := NewMap("prompt.md", remoteAgentsReadText(args.Str("prompt"), "utf-8"))
	if runbook := P.Get("remote_agents", "runbook", nil); Truthy(runbook) {
		base := remoteAgentsPathName(PyStr(runbook))
		if base == "prompt.md" || base == "run.sh" {
			parser.Error("runbook filename conflicts with launch files")
		}
		files.Set(base, remoteAgentsReadText(expandUser(PyStr(runbook)), "utf-8"))
	}
	report := ShlexJoin(append(append([]string{}, reporter...), "agent", name, "done", "--task"))
	working := ShlexJoin(append(append([]string{}, reporter...),
		"agent", name, "working", "--machine", hostKey, "--task", "started"))
	files.Set("run.sh", "#!/bin/bash\n"+PyStr(host.GetOr("shell_prefix", ""))+`
dir="$(cd -- "$(dirname -- "$0")" && pwd)" || exit 1
cd "$dir/../../.." || exit 1
umask 077
`+working+` || true
`+ShlexJoin(agent)+` -p "$(cat "$dir/prompt.md")" > "$dir/output.log" 2>&1
rc=$?
printf 'EXIT %s\\n' "$rc" >> "$dir/output.log"
`+report+` "remote agent exited $rc; log $dir/output.log on $(hostname)" || true
exit "$rc"
`)
	remoteAgentsRecord("agent", name, "starting", "--machine", hostKey, "--task", "launching")
	input := JSONCompact(files)
	err := Try(func() {
		remoteAgentsRemote(hostKey,
			[]string{"bash", "-c", remoteAgentsStart, "remote-agent", PyStr(host.Get("checkout")), name, session},
			RunOpts{Input: &input, Timeout: 60})
	}, "OSError", "RuntimeError", "ValueError", "SubprocessError")
	if err != nil {
		remoteAgentsRecord("agent", name, "error", "--task", "remote launch failed")
		panic(err)
	}
	fmt.Printf("started agent-%s on %s\n", name, hostKey)
	return 0
}
