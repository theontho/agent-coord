package prcoord

// Launch configured implementers: tmux on POSIX hosts, WMI-detached wrappers
// on Windows (remote_agents_win.go).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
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

// Seams the tests replace.
var (
	// remoteAgentsRemote runs argv on a POSIX host with the invocation's
	// output and returns its exit status.
	remoteAgentsRemote = func(ctx context.Context, host string, argv []string, o CmdOpts) (int, error) {
		return onHost(ctx, host, argv, "", o, app.Stdout, app.Stderr)
	}
	// remoteAgentsStdinIsTTY reports whether stdin is a terminal.
	remoteAgentsStdinIsTTY = func() bool {
		f, ok := app.Stdin.(*os.File)
		if !ok {
			return false
		}
		fi, err := f.Stat()
		return err == nil && fi.Mode()&os.ModeCharDevice != 0
	}
)

func init() {
	registerCommand("remote-agent", func(args []string) int { return remoteAgentsMain("remote-agent", args) })
	registerCommand("agent-env", func(args []string) int { return remoteAgentsMain("agent-env", args) })
}

// readUTF8 reads a UTF-8 text file with universal newlines, without a
// leading byte order mark when stripBOM is set.
func readUTF8(path string, stripBOM bool) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("%s: not valid UTF-8 text", path)
	}
	text := string(data)
	if stripBOM {
		text = strings.TrimPrefix(text, "\ufeff")
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n"), nil
}

// posixBase is the last element of a slash-separated path.
func posixBase(value string) string {
	value = strings.TrimRight(value, "/")
	if i := strings.LastIndex(value, "/"); i >= 0 {
		value = value[i+1:]
	}
	if value == "." {
		return ""
	}
	return value
}

// recordAgent records an agent's status on the dashboard; an empty task
// or machine keeps the recorded one.
func recordAgent(name, status, task, machine string) {
	u := agentUpdate{Name: name, Status: status}
	if task != "" {
		u.Task = &task
	}
	if machine != "" {
		u.Machine = &machine
	}
	recordState(func(s *state.State) { applyAgent(s, u) })
}

// remoteAgentArgs are the remote-agent and agent-env arguments.
type remoteAgentArgs struct {
	host, name, prompt string
	hasPrompt          bool
	list, log, stop    bool
	lines              optionalInt
}

func remoteAgentsMain(command string, argv []string) int {
	synopsis := "HOST"
	if command == "remote-agent" {
		synopsis = "HOST [NAME [PROMPT_FILE]]"
	}
	cl := newCommandLine(command, synopsis, localDesc(command))
	var args remoteAgentArgs
	if command == "remote-agent" {
		cl.BoolVar(&args.list, "list", false, "Windows: list agents and their state")
		cl.BoolVar(&args.log, "log", false, "Windows: print the end of NAME's log")
		cl.Var(&args.lines, "lines", "Windows: `lines` for --log (default 40)")
		cl.BoolVar(&args.stop, "stop", false, "Windows: stop NAME's process tree")
	} else {
		cl.BoolVar(&args.stop, "stop", false, "Windows: stop the environment holder")
	}
	rest, err := cl.Parse(argv)
	if err == nil {
		max := 1
		if command == "remote-agent" {
			max = 3
		}
		err = wantArgs(rest, 1, max, synopsis)
	}
	if err == nil {
		err = checkChoice("host", rest[0], P.HostKeys())
	}
	if err != nil {
		return cl.Fail(err)
	}
	args.host = rest[0]
	if len(rest) > 1 {
		args.name = rest[1]
	}
	if len(rest) > 2 {
		args.prompt, args.hasPrompt = rest[2], true
	}
	ctx, stop := signalContext()
	defer stop()
	host, _ := P.Host(args.host)
	if host.SSH != "" && host.Windows && host.RemoteAgents {
		err = remoteAgentsWindowsMain(ctx, command, args)
	} else {
		var code int
		code, err = remoteAgentsPosix(ctx, command, args)
		if err == nil {
			return code
		}
	}
	var usage *usageError
	var refused *windowsAgentError
	if errors.As(err, &usage) || errors.As(err, &refused) {
		return cl.Fail(err)
	}
	if err != nil {
		return commandFailed(ctx, err)
	}
	return 0
}

// remoteAgentsPosix launches an agent in tmux on a POSIX host, or starts
// the host's environment session (agent-env).
func remoteAgentsPosix(ctx context.Context, command string, args remoteAgentArgs) (int, error) {
	hostKey := args.host
	host, _ := P.Host(hostKey)
	if host.SSH == "" || host.Windows || !host.RemoteAgents {
		return 2, usagef("this host is not configured for remote agents")
	}
	if args.stop || args.list || args.log || args.lines.set {
		return 2, usagef("--list, --log, --lines and --stop are for Windows hosts; use tmux on POSIX")
	}
	name := args.name
	if command == "remote-agent" && (name == "" || !args.hasPrompt) {
		return 2, usagef("provide NAME and PROMPT_FILE")
	}
	session := host.AgentEnvSession
	if session != "" && !remoteAgentsSessionRe.MatchString(session) {
		return 2, usagef("invalid tmux environment session name")
	}
	if command == "agent-env" {
		if session == "" || remoteAgentsStdinIsTTY() {
			return 2, usagef("configure agent_env_session and provide credential input on stdin")
		}
		// The credential reaches the host's script on standard input.
		return remoteAgentsRemote(ctx, hostKey, []string{"bash", "-c", remoteAgentsEnvSession, "agent-env", session},
			CmdOpts{Stdin: app.Stdin, Timeout: 30 * time.Second})
	}
	if !slugRe.MatchString(name) {
		return 2, usagef("invalid agent name")
	}
	values := map[string]string{"host": hostKey, "name": name}
	agent := P.Expand(P.Cfg.RemoteAgents.Command, values)
	reporter := P.Expand(P.Cfg.RemoteAgents.Report, values)
	if len(agent) == 0 || len(reporter) == 0 || host.Checkout == "" {
		return 2, usagef("configure host checkout, remote_agents.command and remote_agents.report")
	}
	prompt, err := readUTF8(args.prompt, false)
	if err != nil {
		return 1, err
	}
	files := map[string]string{"prompt.md": prompt}
	if runbook := P.Cfg.RemoteAgents.Runbook; runbook != "" {
		base := posixBase(runbook)
		if base == "prompt.md" || base == "run.sh" {
			return 2, usagef("runbook filename conflicts with launch files")
		}
		if files[base], err = readUTF8(expandUser(runbook), false); err != nil {
			return 1, err
		}
	}
	report := ShlexJoin(append(append([]string{}, reporter...), "agent", "--task"))
	working := ShlexJoin(append(append([]string{}, reporter...),
		"agent", "--machine", hostKey, "--task", "started", name, "working"))
	files["run.sh"] = "#!/bin/bash\n" + host.ShellPrefix + `
dir="$(cd -- "$(dirname -- "$0")" && pwd)" || exit 1
cd "$dir/../../.." || exit 1
umask 077
` + working + ` || true
` + ShlexJoin(agent) + ` -p "$(cat "$dir/prompt.md")" > "$dir/output.log" 2>&1
rc=$?
printf 'EXIT %s\\n' "$rc" >> "$dir/output.log"
` + report + ` "remote agent exited $rc; log $dir/output.log on $(hostname)" ` + ShlexJoin([]string{name, "done"}) + ` || true
exit "$rc"
`
	input, err := state.Marshal(files)
	if err != nil {
		return 1, err
	}
	recordAgent(name, "starting", "launching", hostKey)
	launch := []string{"bash", "-c", remoteAgentsStart, "remote-agent", host.Checkout, name, session}
	code, err := remoteAgentsRemote(ctx, hostKey, launch, CmdOpts{Input: string(input), Timeout: 60 * time.Second})
	if err == nil && code != 0 {
		err = fmt.Errorf("launching agent-%s on %s: exit status %d", name, hostKey, code)
	}
	if err != nil {
		recordAgent(name, "error", "remote launch failed", "")
		return 1, err
	}
	recordAgentLaunch(name, hostKey)
	fmt.Fprintf(app.Stdout, "started agent-%s on %s\n", name, hostKey)
	return 0, nil
}
