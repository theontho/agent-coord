package main

// Remote implementers (test_remote_agents.py): Windows command construction,
// validation, state and stop safety, with the SSH transport replaced; POSIX
// launch kept unchanged. No test can reach SSH or a real kill: the transport
// and kill_tree are replaced.

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const agentsConfig = `
[github]
repo = "example/project"
owner = "owner"
[remote_agents]
command = ["claude", "--model", "m"]
report = ["report.exe", "--project", "p"]
[hosts.win]
ssh = "win-alias"
windows = true
remote_agents = true
checkout = 'D:\src\project'
[hosts.winenv]
ssh = "winenv-alias"
windows = true
remote_agents = true
checkout = 'D:\src\project'
agent_root = '~\agents'
agent_env_session = "coordenv"
agent_command = ["C:\\Tools\\copilot.cmd", "--prompt-file", "{prompt_file}"]
[hosts.posix]
ssh = "posix-alias"
remote_agents = true
checkout = "~/src/project"
`

const agentsCreated = 133800000000000000

func agentsOk(value any) string {
	return "PRCOORD-OK " + base64.StdEncoding.EncodeToString([]byte(JSONCompact(value))) + "\n"
}

func agentsError(message string) string {
	return "PRCOORD-ERROR " + base64.StdEncoding.EncodeToString([]byte(message)) + "\n"
}

// agentsRunning is a verified running record with overrides.
func agentsRunning(name string, extra ...any) *Map {
	rec := NewMap(
		"name", name, "pid", 4242, "created", agentsCreated, "live_created", agentsCreated,
		"cmdline_match", true, "owner_match", true, "rc", nil, "stopped", false, "failed", nil,
		"started", "2026-01-01T00:00:00Z",
	)
	rec.UpdateKV(extra...)
	return rec
}

type agentsCall struct {
	host, script string
	args         *Map
	passthrough  bool
}

// agentsFakeTransport stands in for the SSH transport: decodes each header,
// records the script and its arguments, and answers by script.
type agentsFakeTransport struct {
	t       *testing.T
	calls   []agentsCall
	replies map[string]any // script -> reply text or *PyErr
}

func newAgentsFakeTransport(t *testing.T, replies map[string]any) *agentsFakeTransport {
	if replies == nil {
		replies = map[string]any{}
	}
	return &agentsFakeTransport{t: t, replies: replies}
}

func (f *agentsFakeTransport) call(host, line string, passthrough bool, timeout float64) *Proc {
	raw, err := base64.StdEncoding.DecodeString(line)
	if err != nil {
		f.t.Fatal(err)
	}
	head := Must(string(raw)).(*Map)
	script := head.Str("script")
	if script == remoteAgentsWindowsKill {
		panic(&PyErr{Type: "AssertionError", Msg: "a remote kill was attempted outside kill_tree"})
	}
	f.calls = append(f.calls, agentsCall{host, script, head.Map("args"), passthrough})
	reply, ok := f.replies[script]
	if !ok {
		reply = agentsOk(NewMap())
	}
	if e, isErr := reply.(*PyErr); isErr {
		panic(e)
	}
	return &Proc{Stdout: reply.(string)}
}

func (f *agentsFakeTransport) args(script string) []any {
	var out []any
	for _, c := range f.calls {
		if c.script == script {
			out = append(out, c.args)
		}
	}
	return out
}

type agentsEnv struct {
	t       *testing.T
	root    string
	project *Project
	records [][]string
	prompt  string
}

func newAgentsEnv(t *testing.T) *agentsEnv {
	root := t.TempDir()
	e := &agentsEnv{t: t, root: root}
	e.project = WithProject(t, agentsConfig, root)
	Patch(t, &remoteAgentsRecord, func(args ...string) { e.records = append(e.records, args) })
	// Nothing here may reach the real SSH runners.
	Patch(t, &remoteAgentsWindowsTransport, func(string, string, bool, float64) *Proc {
		panic(&PyErr{Type: "AssertionError", Msg: "unmocked SSH call"})
	})
	Patch(t, &remoteAgentsRemote, func(string, []string, RunOpts) *Proc {
		panic(&PyErr{Type: "AssertionError", Msg: "unmocked SSH call"})
	})
	Patch(t, &remoteAgentsStdinIsTTY, func() bool { return false })
	Patch[io.Reader](t, &remoteAgentsStdin, agentsNoRead{t})
	e.prompt = filepath.Join(root, "prompt.md")
	if err := os.WriteFile(e.prompt, []byte("\ufeffFix \"it\" & $(rm) %PATH% — café\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

// agentsNoRead fails the test if stdin is read (stdin.read/readline not called).
type agentsNoRead struct{ t *testing.T }

func (r agentsNoRead) Read([]byte) (int, error) {
	r.t.Error("stdin was read")
	return 0, io.EOF
}

type agentsRunOpts struct {
	transport *agentsFakeTransport
	kill      func(host, root, kind, name string, pid, created int) any
	tty       bool
}

type agentsKill struct {
	host, root, kind, name string
	pid, created           int
}

// agentsCaptureStdout runs fn with os.Stdout redirected.
func agentsCaptureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old, oldErr := os.Stdout, os.Stderr
	devnull, _ := os.Open(os.DevNull)
	os.Stdout, os.Stderr = w, devnull
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() {
		os.Stdout, os.Stderr = old, oldErr
		w.Close()
		devnull.Close()
	}()
	fn()
	os.Stdout, os.Stderr = old, oldErr
	w.Close()
	return <-done
}

// run is run_main: it returns the exit code, stdout, the transport, the
// recorded kills and the raised exception (SystemExit for parser errors).
func (e *agentsEnv) run(command string, o agentsRunOpts, argv ...string) (int, string, *agentsFakeTransport, []agentsKill, *PyErr) {
	t := e.t
	if o.transport == nil {
		o.transport = newAgentsFakeTransport(t, nil)
	}
	var kills []agentsKill
	kill := o.kill
	if kill == nil {
		kill = func(host, root, kind, name string, pid, created int) any {
			kills = append(kills, agentsKill{host, root, kind, name, pid, created})
			return NewMap("killed", pid)
		}
	}
	oldT, oldK, oldTTY := remoteAgentsWindowsTransport, remoteAgentsWindowsKillTree, remoteAgentsStdinIsTTY
	remoteAgentsWindowsTransport, remoteAgentsWindowsKillTree = o.transport.call, kill
	remoteAgentsStdinIsTTY = func() bool { return o.tty }
	defer func() {
		remoteAgentsWindowsTransport, remoteAgentsWindowsKillTree, remoteAgentsStdinIsTTY = oldT, oldK, oldTTY
	}()
	code := 0
	var exc *PyErr
	out := agentsCaptureStdout(t, func() {
		exc = Raises(func() { code = remoteAgentsMain(command, argv) })
	})
	if exc != nil && exc.Type == "AssertionError" {
		t.Fatal(exc.Msg)
	}
	return code, out, o.transport, kills, exc
}

func agentsAssertExit(t *testing.T, exc *PyErr, what string) {
	t.Helper()
	if exc == nil || exc.Type != "SystemExit" {
		t.Fatalf("%s: expected SystemExit, got %v", what, exc)
	}
}

// Names and paths

func TestNamesAreRestrictedToSafeCharacters(t *testing.T) {
	for _, good := range []string{"a1", "issue-12", "A_b-3", strings.Repeat("x", 64)} {
		if !remoteAgentsWindowsValidName(good) {
			t.Error(good)
		}
	}
	for _, bad := range []string{"", "-a", ".a", "a.b", "a b", "a;b", "a'b", `a"b`, "a$b", "..", "a/b", `a\b`,
		"CON", "nul", "com1", strings.Repeat("x", 65), "a\nb", "a1\n", "a\u2019b"} {
		if remoteAgentsWindowsValidName(bad) {
			t.Errorf("%q", bad)
		}
	}
}

func TestBadNamesNeverReachTheHost(t *testing.T) {
	e := newAgentsEnv(t)
	for _, bad := range []string{"a;b", "CON", "x'y", `..\x`, "a\u2019b"} {
		transport := newAgentsFakeTransport(t, nil)
		_, _, _, _, exc := e.run("remote-agent", agentsRunOpts{transport: transport}, "win", bad, e.prompt)
		agentsAssertExit(t, exc, bad)
		if len(transport.calls) != 0 {
			t.Errorf("%q reached the host", bad)
		}
	}
}

func TestRootsAndCheckoutsAreConservativeAsciiPaths(t *testing.T) {
	e := newAgentsEnv(t)
	if got := remoteAgentsWindowsAgentRoot("win"); got != `D:\src\project\out\agents` {
		t.Fatal(got)
	}
	if got := remoteAgentsWindowsAgentRoot("winenv"); got != `~\agents` {
		t.Fatal(got)
	}
	win := e.project.Hosts.Map("win")
	win.Set("agent_root", `D:\dev\scratch\a b-1_x.y`)
	if got := remoteAgentsWindowsAgentRoot("win"); got != `D:\dev\scratch\a b-1_x.y` {
		t.Fatal(got)
	}
	for _, bad := range []string{
		"D:\\a\u2019; Stop-Computer; #", // the reviewer's example
		"D:\\a\u2018b", `D:\a'b`, `D:\a;b`, `D:\a#b`, `D:\a$b`, "D:\\caf\u00e9", "agents", `D:\a\..\b`,
		`D:\a&b`, `D:\a"b`, `D:\%x%`, `\\server\share`, "D:\\a\nb",
	} {
		win.Set("agent_root", bad)
		if exc := Raises(func() { remoteAgentsWindowsAgentRoot("win") }); exc == nil || exc.Type != "WindowsAgentError" {
			t.Errorf("%q: %v", bad, exc)
		}
	}
	win.Delete("agent_root")
	win.Set("checkout", "D:\\src\u2019; Stop-Computer; #")
	if exc := Raises(func() { remoteAgentsWindowsAgentRoot("win") }); exc == nil || exc.Type != "WindowsAgentError" {
		t.Fatal(exc)
	}
}

func TestValuesTravelAsDataNotScriptText(t *testing.T) {
	e := newAgentsEnv(t)
	transport := newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsStart: agentsOk(NewMap("pid", 1))})
	e.project.Hosts.Map("win").Set("agent_root", `D:\dev\agents`)
	e.run("remote-agent", agentsRunOpts{transport: transport}, "win", "a1", e.prompt)
	if len(transport.calls) != 1 {
		t.Fatal(transport.calls)
	}
	call := transport.calls[0]
	if call.script != remoteAgentsWindowsStart { // the fixed script, nothing spliced in
		t.Fatal("script differs")
	}
	if call.args.Str("root") != `D:\dev\agents` || strings.Contains(call.script, `D:\dev\agents`) {
		t.Fatal(call.args)
	}
	// The SSH command line is the fixed bootstrap only.
	if len(remoteAgentsWindowsBootEncoded) >= 3000 {
		t.Fatal(len(remoteAgentsWindowsBootEncoded))
	}
	for _, script := range []string{remoteAgentsWindowsStart, remoteAgentsWindowsList, remoteAgentsWindowsTail,
		remoteAgentsWindowsKill, remoteAgentsWindowsEnv, remoteAgentsWindowsEnvPrepare, remoteAgentsWindowsHolderFacts,
		remoteAgentsWindowsRun, remoteAgentsWindowsHolder} {
		if strings.Contains(script, "Invoke-Expression") || strings.Contains(script, "iex ") {
			t.Fatal("script evaluates text")
		}
		// Host-side patterns anchor with \z, never $ (which allows a final newline).
		for _, pattern := range []string{"[A-Za-z0-9_-]{0,63}$'", "+$'"} {
			if strings.Contains(script, pattern) {
				t.Fatal(pattern)
			}
		}
	}
}

func TestRemotePsQuotingDoublesUnicodeSingleQuotes(t *testing.T) {
	t.Skip("needs remote (remote.remote's PowerShell quoting is ported by the cert group)")
}

// Commands

func TestAgentAndReporterArgvRejectCmdMetacharacters(t *testing.T) {
	e := newAgentsEnv(t)
	AssertEqualJSON(t, ToAny(remoteAgentsWindowsAgentArgv("win", "a1")), Must(`["claude", "--model", "m", "-p"]`))
	AssertEqualJSON(t, ToAny(remoteAgentsWindowsAgentArgv("winenv", "a1")),
		[]any{`C:\Tools\copilot.cmd`, "--prompt-file", "{prompt_file}"})
	settings := e.project.Settings.Map("remote_agents")
	for _, bad := range []string{"a&b", "50%", "x|y", `q"`, "a>b", "!x", "^x"} {
		settings.Set("command", []any{"claude", bad})
		if exc := Raises(func() { remoteAgentsWindowsAgentArgv("win", "a1") }); exc == nil || exc.Type != "WindowsAgentError" {
			t.Errorf("%q: %v", bad, exc)
		}
		settings.Set("report", []any{"report.cmd", bad})
		if exc := Raises(func() { remoteAgentsWindowsReporterArgv("win", "a1") }); exc == nil || exc.Type != "WindowsAgentError" {
			t.Errorf("%q: %v", bad, exc)
		}
	}
}

func TestStartSendsPromptOnlyAsAFileWithoutBom(t *testing.T) {
	e := newAgentsEnv(t)
	transport := newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsStart: agentsOk(NewMap("pid", 77, "created", 5))})
	code, out, transport, _, exc := e.run("remote-agent", agentsRunOpts{transport: transport}, "win", "a1", e.prompt)
	if exc != nil || code != 0 || !strings.Contains(out, "pid 77") {
		t.Fatal(code, out, exc)
	}
	if len(transport.calls) != 1 {
		t.Fatal(transport.calls)
	}
	call := transport.calls[0]
	if call.host != "win" || call.script != remoteAgentsWindowsStart || call.passthrough {
		t.Fatal(call.host, call.passthrough)
	}
	args := call.args
	AssertEqualJSON(t, NewMap("root", args.Get("root"), "name", args.Get("name"), "session", args.Get("session")),
		NewMap("root", `D:\src\project\out\agents`, "name", "a1", "session", ""))
	files := args.Map("files")
	if files.Str("prompt.md") != "Fix \"it\" & $(rm) %PATH% — café\n" {
		t.Fatalf("%q", files.Str("prompt.md"))
	}
	if files.Str("run.ps1") != remoteAgentsWindowsRun {
		t.Fatal("run.ps1 differs")
	}
	launch := Must(files.Str("launch.json")).(*Map)
	if launch.Str("cwd") != `D:\src\project` {
		t.Fatal(launch)
	}
	AssertEqualJSON(t, launch.Get("command"), Must(`["claude", "--model", "m", "-p"]`))
	AssertEqualJSON(t, launch.List("working")[:5], Must(`["report.exe", "--project", "p", "agent", "a1"]`))
	AssertEqualJSON(t, launch.Get("done"), Must(`["report.exe", "--project", "p", "agent", "a1", "done", "--task"]`))
	if got := e.records[0][:3]; strings.Join(got, " ") != "agent a1 starting" {
		t.Fatal(got)
	}
}

func TestRunbookNameMayNotReplaceLaunchOrStateFiles(t *testing.T) {
	e := newAgentsEnv(t)
	for _, name := range []string{"run.ps1", "launch.json", "exit.code", "pid.json", "run.lock", "output.1.log"} {
		runbook := filepath.Join(e.root, name)
		os.WriteFile(runbook, []byte("x"), 0o644)
		e.project.Settings.Map("remote_agents").Set("runbook", runbook)
		transport := newAgentsFakeTransport(t, nil)
		_, _, _, _, exc := e.run("remote-agent", agentsRunOpts{transport: transport}, "win", "a1", e.prompt)
		agentsAssertExit(t, exc, name)
		if len(transport.calls) != 0 {
			t.Fatal(name)
		}
	}
}

func TestFailedLaunchIsRecordedAndHostErrorsAreShown(t *testing.T) {
	e := newAgentsEnv(t)
	transport := newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsStart: agentsError("agent is already running")})
	_, _, _, _, exc := e.run("remote-agent", agentsRunOpts{transport: transport}, "win", "a1", e.prompt)
	agentsAssertExit(t, exc, "host error")
	if got := e.records[len(e.records)-1][:3]; strings.Join(got, " ") != "agent a1 error" {
		t.Fatal(got)
	}
	timeout := &PyErr{Type: "TimeoutExpired", Msg: "Command 'ssh' timed out after 90 seconds"}
	transport = newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsStart: timeout})
	_, _, _, _, exc = e.run("remote-agent", agentsRunOpts{transport: transport}, "win", "a2", e.prompt)
	if exc == nil || exc.Type != "TimeoutExpired" {
		t.Fatal(exc)
	}
}

func TestRepliesAreParsedFromTheMarkedLine(t *testing.T) {
	newAgentsEnv(t)
	answer := func(stdout, stderr string) func(string, string, bool, float64) *Proc {
		return func(string, string, bool, float64) *Proc { return &Proc{Code: 1, Stdout: stdout, Stderr: stderr} }
	}
	Patch(t, &remoteAgentsWindowsTransport, answer("noise\n"+agentsOk(NewMap("x", "caf\u00e9")), ""))
	AssertEqualJSON(t, remoteAgentsWindowsCall("win", remoteAgentsWindowsList, false, 60, nil), NewMap("x", "caf\u00e9"))
	remoteAgentsWindowsTransport = answer(agentsError("refusing to stop"), "")
	if exc := Raises(func() { remoteAgentsWindowsCall("win", remoteAgentsWindowsList, false, 60, nil) }); exc == nil ||
		exc.Type != "WindowsAgentError" || !strings.Contains(exc.Msg, "refusing to stop") {
		t.Fatal(exc)
	}
	clixml := "#< CLIXML\r\n<Objs><S S=\"Error\">boom_x000D__x000A_</S></Objs>"
	remoteAgentsWindowsTransport = answer("", "** banner\n"+clixml)
	if exc := Raises(func() { remoteAgentsWindowsCall("win", remoteAgentsWindowsList, false, 60, nil) }); exc == nil ||
		exc.Type != "WindowsAgentError" || !strings.Contains(exc.Msg, "boom") {
		t.Fatal(exc)
	}
	remoteAgentsWindowsTransport = answer("PRCOORD-OK not-base64\n", "")
	if exc := Raises(func() { remoteAgentsWindowsCall("win", remoteAgentsWindowsList, false, 60, nil) }); exc == nil ||
		exc.Type != "WindowsAgentError" {
		t.Fatal(exc)
	}
}

// State

func TestStateIsDerivedFromRecordedFacts(t *testing.T) {
	cases := []struct {
		rec  *Map
		want string
	}{
		{agentsRunning("a1"), "running"},
		{agentsRunning("a1", "rc", "3"), "exited 3"},
		{agentsRunning("a1", "stopped", true), "stopped"},
		{agentsRunning("a1", "live_created", 0), "lost"},
		{agentsRunning("a1", "owner_match", false), "lost"},
		{agentsRunning("a1", "pid", 0, "created", 0, "live_created", 0), "starting"},
		{agentsRunning("a1", "pid", 0, "created", 0, "live_created", 0, "failed", "did not start"), "failed"},
		{NewMap("name", "x", "untrusted", "is a junction or link"), "untrusted (is a junction or link)"},
		{NewMap("name", "x"), "starting"},
	}
	for _, c := range cases {
		if got := remoteAgentsWindowsState(c.rec); got != c.want {
			t.Errorf("%s: got %q want %q", JSONCompact(c.rec), got, c.want)
		}
	}
}

func TestListPrintsEachAgentAndTheEnvironmentSession(t *testing.T) {
	e := newAgentsEnv(t)
	reply := agentsOk(NewMap("agents", []any{
		agentsRunning("a1"), agentsRunning("a2", "rc", "0"),
		NewMap("name", "evil", "untrusted", "is owned by another account"),
	}, "env", "running"))
	_, out, transport, _, _ := e.run("remote-agent",
		agentsRunOpts{transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsList: reply})}, "winenv", "--list")
	want := []string{
		"a1\trunning\t2026-01-01T00:00:00Z",
		"a2\texited 0\t2026-01-01T00:00:00Z",
		"evil\tuntrusted (is owned by another account)\t-",
		"environment session coordenv: running",
	}
	if got := splitLines(out); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q", got)
	}
	AssertEqualJSON(t, transport.args(remoteAgentsWindowsList), []any{NewMap("root", `~\agents`, "session", "coordenv")})
	// PowerShell serializes a one-element array as an object.
	_, out, _, _, _ = e.run("remote-agent", agentsRunOpts{transport: newAgentsFakeTransport(t, map[string]any{
		remoteAgentsWindowsList: agentsOk(NewMap("agents", agentsRunning("solo"), "env", "")),
	})}, "win", "--list")
	if strings.Split(out, "\t")[0] != "solo" {
		t.Fatalf("%q", out)
	}
}

func TestLogDecodesUtf8AndBoundsLines(t *testing.T) {
	e := newAgentsEnv(t)
	reply := agentsOk(NewMap("text", "café — ok\nEXIT 0"))
	_, out, transport, _, _ := e.run("remote-agent",
		agentsRunOpts{transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsTail: reply})},
		"win", "a1", "--log", "--lines", "5")
	if out != "café — ok\nEXIT 0\n" {
		t.Fatalf("%q", out)
	}
	if n := transport.args(remoteAgentsWindowsTail)[0].(*Map).Get("lines"); !PyEqual(n, 5) {
		t.Fatal(n)
	}
	for _, lines := range []string{"0", "10001"} {
		_, _, _, _, exc := e.run("remote-agent", agentsRunOpts{}, "win", "a1", "--log", "--lines", lines)
		agentsAssertExit(t, exc, lines)
	}
}

// Stop safety

func TestVerificationRefusesMissingZeroReusedForeignOrOtherUsersPids(t *testing.T) {
	if !remoteAgentsWindowsVerified(agentsRunning("a1")) {
		t.Fatal("running record not verified")
	}
	bad := [][]any{
		{"pid", 0}, {"pid", nil}, {"pid", -4}, {"pid", "x"}, {"created", 0}, {"live_created", 0},
		{"live_created", agentsCreated + 1}, // pid reused by a newer process
		{"cmdline_match", false},            // pid now runs something else
		{"cmdline_match", "true"},
		{"owner_match", false}, // another account's process
		{"owner_match", nil},
	}
	for _, kv := range bad {
		if remoteAgentsWindowsVerified(agentsRunning("a1", kv...)) {
			t.Errorf("verified with %v", kv)
		}
	}
	if remoteAgentsWindowsVerified(NewMap("name", "a1")) {
		t.Fatal("empty record verified")
	}
}

func TestStopKillsOnlyAVerifiedRunningAgent(t *testing.T) {
	e := newAgentsEnv(t)
	reply := agentsOk(NewMap("agents", []any{agentsRunning("a1"), agentsRunning("a2", "pid", 99)}, "env", ""))
	code, _, _, kills, exc := e.run("remote-agent",
		agentsRunOpts{transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsList: reply})}, "win", "a2", "--stop")
	if exc != nil || code != 0 {
		t.Fatal(code, exc)
	}
	want := []agentsKill{{"win", `D:\src\project\out\agents`, "agent", "a2", 99, agentsCreated}}
	if fmt.Sprint(kills) != fmt.Sprint(want) {
		t.Fatal(kills)
	}
	if got := e.records[len(e.records)-1][:3]; strings.Join(got, " ") != "agent a2 done" {
		t.Fatal(got)
	}
}

func TestStopNeverKillsAnUnverifiedFinishedOrUntrustedAgent(t *testing.T) {
	e := newAgentsEnv(t)
	for _, rec := range []*Map{
		agentsRunning("a1", "pid", 0, "created", 0, "live_created", 0),
		agentsRunning("a1", "live_created", 0),
		agentsRunning("a1", "live_created", 1),
		agentsRunning("a1", "cmdline_match", false),
		agentsRunning("a1", "owner_match", false),
		agentsRunning("a1", "rc", "3"),
		agentsRunning("a1", "stopped", true),
		NewMap("name", "a1", "untrusted", "is a junction or link"),
	} {
		_, _, _, _, exc := e.run("remote-agent", agentsRunOpts{
			transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsList: agentsOk(NewMap("agents", []any{rec}, "env", ""))}),
			kill: func(string, string, string, string, int, int) any {
				t.Fatalf("kill_tree called for %s", JSONCompact(rec))
				return nil
			},
		}, "win", "a1", "--stop")
		agentsAssertExit(t, exc, JSONCompact(rec))
	}
	_, _, _, _, exc := e.run("remote-agent", agentsRunOpts{
		transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsList: agentsOk(NewMap("agents", []any{}, "env", ""))}),
		kill: func(string, string, string, string, int, int) any {
			t.Fatal("kill_tree called for a missing agent")
			return nil
		},
	}, "win", "nobody", "--stop")
	agentsAssertExit(t, exc, "nobody")
}

func TestKillTreeSendsTheVerifiedIdentityAsData(t *testing.T) {
	newAgentsEnv(t)
	var seen []*Map
	Patch(t, &remoteAgentsWindowsTransport, func(host, line string, passthrough bool, timeout float64) *Proc {
		raw, _ := base64.StdEncoding.DecodeString(line)
		seen = append(seen, Must(string(raw)).(*Map))
		return &Proc{Stdout: agentsOk(NewMap("killed", 9))}
	})
	AssertEqualJSON(t, remoteAgentsWindowsKillTreeImpl("win", `D:\r`, "agent", "a1", 9, 123), NewMap("killed", 9))
	if seen[0].Str("script") != remoteAgentsWindowsKill {
		t.Fatal("not the kill script")
	}
	AssertEqualJSON(t, seen[0].Get("args"), NewMap("root", `D:\r`, "kind", "agent", "name", "a1", "pid", 9, "created", 123))
	// The identity travels in this order, exactly as Python's keyword order.
	if got := JSONCompact(seen[0].Get("args")); got != `{"root": "D:\\r", "kind": "agent", "name": "a1", "pid": 9, "created": 123}` {
		t.Fatal(got)
	}
}

func agentsAfter(text, sep string) string {
	_, after, found := strings.Cut(text, sep)
	if !found {
		return text
	}
	return after
}

func agentsIndex(t *testing.T, text, sub string) int {
	t.Helper()
	i := strings.Index(text, sub)
	if i < 0 {
		t.Fatalf("%q not found", sub)
	}
	return i
}

func TestHostKillChecksAndTerminatesThroughOneHandle(t *testing.T) {
	kill := agentsAfter(remoteAgentsWindowsKill, remoteAgentsWindowsHelpers) // the kill script's own body
	for _, want := range []string{"$expectPid -le 0", "[PrCoord.Proc]::Open($expectPid)", "$proc.User() -ne $me"} {
		agentsIndex(t, kill, want)
	}
	// identity checked on the handle, then terminated through that handle
	check := agentsIndex(t, kill, "$proc.Created() -ne $expectCreated")
	if agentsIndex(t, kill, "$proc.Terminate()") <= check {
		t.Fatal("terminate before check")
	}
	for _, forbidden := range []string{"Stop-Process", "taskkill", "Get-Process -Name", "Win32_Process"} {
		if strings.Contains(kill, forbidden) {
			t.Fatal(forbidden)
		}
	}
	// The wrapper contains itself and its tree in a kill-on-close job first.
	if agentsIndex(t, remoteAgentsWindowsRun, "[PrCoord.Job]::ContainSelf()") >= agentsIndex(t, remoteAgentsWindowsRun, "pid.json") {
		t.Fatal("job after pid.json")
	}
	agentsIndex(t, remoteAgentsWindowsNative, "0x2000") // JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
}

func TestOnlyTheKillScriptOpensProcessesWithTerminateRights(t *testing.T) {
	bodies := map[string]string{
		"START": remoteAgentsWindowsStart, "LIST": remoteAgentsWindowsList, "TAIL": remoteAgentsWindowsTail,
		"ENV": remoteAgentsWindowsEnv, "ENV_PREPARE": remoteAgentsWindowsEnvPrepare,
		"HOLDER_FACTS": remoteAgentsWindowsHolderFacts, "KILL": remoteAgentsWindowsKill, "HOLDER": remoteAgentsWindowsHolder,
	}
	for name, script := range bodies {
		body := agentsAfter(script, remoteAgentsWindowsHelpers)
		if name != "KILL" && strings.Contains(body, "[PrCoord.Proc]::Open(") {
			t.Error(name)
		}
	}
	if strings.Contains(remoteAgentsWindowsHelpers, "[PrCoord.Proc]::Open(") {
		t.Fatal("helpers open with terminate rights")
	}
	agentsIndex(t, remoteAgentsWindowsHelpers, "$proc = [PrCoord.Proc]::Query($id)") // Get-Facts
	agentsIndex(t, remoteAgentsWindowsNative,
		"public static Proc Query(int pid) { return OpenWith(pid, 0x1000 | 0x00100000); }")
}

func TestHolderJudgesClientsByTheirTokenNotTheirPid(t *testing.T) {
	holder := agentsAfter(remoteAgentsWindowsHolder, remoteAgentsWindowsHelpers)
	if strings.Contains(holder, "Pipe]::Client(") {
		t.Fatal("pid-based client check")
	}
	agentsIndex(t, holder, "[PrCoord.Pipe]::ClientIs($server.SafePipeHandle, $me, 0x3000)")
	// ImpersonateNamedPipeClient needs a message read first; nothing acts before the check.
	read := agentsIndex(t, holder, "$line = $r.ReadLine()")
	check := agentsIndex(t, holder, "if (-not (Test-Client $server))")
	if !(read < check && check < agentsIndex(t, holder, "SetEnvironmentVariable")) {
		t.Fatal("order")
	}
	agentsIndex(t, remoteAgentsWindowsNative, "RevertToSelf()) Environment.FailFast")
}

func TestRootMayNotSitUnderALink(t *testing.T) {
	helpers := remoteAgentsWindowsHelpers
	agentsIndex(t, helpers, "function Assert-NoLinkAbove")
	root := helpers[agentsIndex(t, helpers, "function Open-Root"):]
	if agentsIndex(t, root, "Assert-NoLinkAbove $root") >= agentsIndex(t, root, "CreateDirectory") {
		t.Fatal("link check after create")
	}
	for _, why := range []string{"is a junction or link", "is owned by another account",
		"grants access to another account", "lacks the High integrity label"} {
		agentsIndex(t, helpers, why)
	}
	agentsIndex(t, remoteAgentsWindowsNative, "S:(ML;OICI;NWNR;;;HI)")
	agentsIndex(t, remoteAgentsWindowsStart, "'start.lock'")
	agentsIndex(t, remoteAgentsWindowsStart, "'run.lock'")
	agentsIndex(t, remoteAgentsWindowsRun, "'run.lock'")
	agentsIndex(t, remoteAgentsWindowsStart, "output.1.log") // previous log kept
	agentsIndex(t, remoteAgentsWindowsHolder, "ClientIs($server.SafePipeHandle, $me, 0x3000)")
	agentsIndex(t, remoteAgentsWindowsHolder, "[PrCoord.Pipe]::Remote(") // SMB clients refused
	agentsIndex(t, helpers, "$server.User() -ne $me")                    // pipe server's user
	agentsIndex(t, remoteAgentsWindowsHolder, "pipe name unavailable")
	agentsIndex(t, remoteAgentsWindowsRun, "Get-Command -CommandType Application")
	// The credential is never a function or cmdlet parameter on the host.
	env := agentsAfter(remoteAgentsWindowsEnv, remoteAgentsWindowsHelpers)
	agentsIndex(t, env, "$w.WriteLine($token)")
	allowed := regexp.MustCompile(`^(\$token = |if \(-not \$token|\$w\.Write)`)
	for _, line := range strings.Split(env, "\n") {
		if strings.Contains(line, "$token") && !allowed.MatchString(strings.TrimSpace(line)) {
			t.Errorf("%q", line)
		}
	}
}

// Credentials

func TestAgentEnvPipesTheCredentialWithoutPuttingItInArgv(t *testing.T) {
	e := newAgentsEnv(t)
	transport := newAgentsFakeTransport(t, map[string]any{
		remoteAgentsWindowsEnvPrepare: agentsOk(NewMap("running", false)),
		remoteAgentsWindowsEnv:        agentsOk("environment session started"),
	})
	code, out, transport, _, exc := e.run("agent-env", agentsRunOpts{transport: transport}, "winenv")
	if exc != nil || code != 0 || strings.TrimSpace(out) != "environment session started" {
		t.Fatal(code, out, exc)
	}
	if len(transport.calls) != 2 {
		t.Fatal(transport.calls)
	}
	c1, c2 := transport.calls[0], transport.calls[1]
	if c1.script != remoteAgentsWindowsEnvPrepare || c1.passthrough {
		t.Fatal("first call")
	}
	if c1.args.Str("holder") != remoteAgentsWindowsHolder {
		t.Fatal("holder script differs")
	}
	if c2.script != remoteAgentsWindowsEnv || !c2.passthrough {
		t.Fatal("second call")
	}
	AssertEqualJSON(t, c2.args, NewMap("root", `~\agents`, "session", "coordenv"))
	// agentsNoRead fails the test if this process's stdin was read here.
}

func TestTransportAppendsOnlyTheFirstStdinLineForPassthrough(t *testing.T) {
	newAgentsEnv(t)
	type run struct {
		argv []string
		data string
	}
	var runs []run
	Patch(t, &remoteAgentsWindowsRunner, func(argv []string, o RunOpts) *Proc {
		runs = append(runs, run{argv, *o.Input})
		return &Proc{Args: argv}
	})
	stdin := bytes.NewBufferString("tok3n_value\nextra\n")
	Patch[io.Reader](t, &remoteAgentsStdin, stdin)
	remoteAgentsWindowsTransportImpl("winenv", "HEADER", true, 60)
	remoteAgentsWindowsTransportImpl("winenv", "HEADER", false, 60)
	if runs[0].data != "HEADER\ntok3n_value\n" || runs[1].data != "HEADER\n" {
		t.Fatalf("%q %q", runs[0].data, runs[1].data)
	}
	if stdin.String() != "extra\n" {
		t.Fatalf("read past the first line: %q left", stdin.String())
	}
	argv := runs[0].argv
	if strings.Join(argv[:3], " ") != "ssh -o BatchMode=yes" || strings.Contains(strings.Join(argv, " "), "tok3n_value") {
		t.Fatal(argv)
	}
	if argv[len(argv)-2] != "-EncodedCommand" || argv[len(argv)-1] != remoteAgentsWindowsBootEncoded {
		t.Fatal(argv)
	}
}

func TestSecondAgentEnvSaysTheHolderIsAlreadyRunning(t *testing.T) {
	e := newAgentsEnv(t)
	transport := newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsEnvPrepare: agentsOk(NewMap("running", true))})
	_, out, transport, _, _ := e.run("agent-env", agentsRunOpts{transport: transport}, "winenv")
	if !strings.Contains(out, "already running") || !strings.Contains(out, "--stop") {
		t.Fatal(out)
	}
	if len(transport.calls) != 1 || transport.calls[0].script != remoteAgentsWindowsEnvPrepare {
		t.Fatal(transport.calls)
	}
}

func TestAgentEnvRequiresASessionAndPipedInput(t *testing.T) {
	e := newAgentsEnv(t)
	for _, c := range []struct {
		host string
		tty  bool
	}{{"winenv", true}, {"win", false}} {
		transport := newAgentsFakeTransport(t, nil)
		_, _, _, _, exc := e.run("agent-env", agentsRunOpts{transport: transport, tty: c.tty}, c.host)
		agentsAssertExit(t, exc, c.host)
		if len(transport.calls) != 0 {
			t.Fatal(c.host)
		}
	}
}

func TestAgentEnvStopKillsOnlyTheVerifiedHolder(t *testing.T) {
	e := newAgentsEnv(t)
	_, _, _, kills, _ := e.run("agent-env", agentsRunOpts{
		transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsHolderFacts: agentsOk(agentsRunning("holder"))}),
	}, "winenv", "--stop")
	if fmt.Sprint(kills) != fmt.Sprint([]agentsKill{{"winenv", `~\agents`, "holder", "coordenv", 4242, agentsCreated}}) {
		t.Fatal(kills)
	}
	for _, facts := range []*Map{agentsRunning("holder", "cmdline_match", false), agentsRunning("holder", "owner_match", false), NewMap("pid", 0)} {
		_, out, _, kills, _ := e.run("agent-env", agentsRunOpts{
			transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsHolderFacts: agentsOk(facts)}),
		}, "winenv", "--stop")
		if len(kills) != 0 || !strings.Contains(out, "not running") {
			t.Fatal(kills, out)
		}
	}
}

// POSIX

func TestPosixHostsKeepTheTmuxLaunch(t *testing.T) {
	e := newAgentsEnv(t)
	type call struct {
		host string
		argv []string
		o    RunOpts
	}
	var calls []call
	Patch(t, &remoteAgentsRemote, func(host string, argv []string, o RunOpts) *Proc {
		calls = append(calls, call{host, argv, o})
		return &Proc{Args: argv}
	})
	code, out, transport, _, exc := e.run("remote-agent", agentsRunOpts{}, "posix", "a1", e.prompt)
	if exc != nil || code != 0 || strings.TrimSpace(out) != "started agent-a1 on posix" {
		t.Fatal(code, out, exc)
	}
	if len(transport.calls) != 0 || len(calls) != 1 {
		t.Fatal(transport.calls, calls)
	}
	AssertEqualJSON(t, ToAny(calls[0].argv), []any{"bash", "-c", remoteAgentsStart, "remote-agent", "~/src/project", "a1", ""})
	files := Must(*calls[0].o.Input).(*Map)
	if !strings.Contains(files.Str("run.sh"), `claude --model m -p "$(cat "$dir/prompt.md")"`) {
		t.Fatal(files.Str("run.sh"))
	}
	for _, flags := range [][]string{{"--list"}, {"--stop"}, {"--lines", "5"}} {
		_, _, _, _, exc := e.run("remote-agent", agentsRunOpts{}, append([]string{"posix", "a1"}, flags...)...)
		agentsAssertExit(t, exc, strings.Join(flags, " "))
	}
}

// The remote scripts and the POSIX launch text are byte-identical to the
// Python module's (the hosts run exactly what they ran before).
func TestRemoteAgentScriptsMatchPython(t *testing.T) {
	if _, err := os.Stat(filepath.Join(toolDir(), "remote_agents_windows.py")); err != nil {
		t.Skip("Python reference removed")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	script := `import json, remote_agents as r, remote_agents_windows as w
print(json.dumps({k: getattr(w, k) for k in ("NATIVE", "HELPERS", "BOOT", "BOOT_ENCODED", "RUN", "HOLDER",
    "START", "LIST", "TAIL", "KILL", "ENV_PREPARE", "ENV", "HOLDER_FACTS")} | {"POSIX_START": r.START, "ENV_SESSION": r.ENV_SESSION}))`
	cmd := exec.Command("python3", "-c", script)
	cmd.Dir = toolDir()
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	want := Must(string(out)).(*Map)
	got := map[string]string{
		"NATIVE": remoteAgentsWindowsNative, "HELPERS": remoteAgentsWindowsHelpers, "BOOT": remoteAgentsWindowsBoot,
		"BOOT_ENCODED": remoteAgentsWindowsBootEncoded, "RUN": remoteAgentsWindowsRun, "HOLDER": remoteAgentsWindowsHolder,
		"START": remoteAgentsWindowsStart, "LIST": remoteAgentsWindowsList, "TAIL": remoteAgentsWindowsTail,
		"KILL": remoteAgentsWindowsKill, "ENV_PREPARE": remoteAgentsWindowsEnvPrepare, "ENV": remoteAgentsWindowsEnv,
		"HOLDER_FACTS": remoteAgentsWindowsHolderFacts, "POSIX_START": remoteAgentsStart, "ENV_SESSION": remoteAgentsEnvSession,
	}
	for _, k := range want.Keys() {
		if got[k] != want.Str(k) {
			t.Errorf("%s differs from the Python module", k)
		}
	}
}

// The CLI drives a Windows host through a fake ssh that records its argv and
// stdin and answers from reply files, against either implementation.
func TestRemoteAgentCLIOverFakeSSH(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig(`
[hosts.win]
ssh = "win-alias"
windows = true
remote_agents = true
checkout = 'D:\src\project'
[hosts.winenv]
ssh = "winenv-alias"
windows = true
remote_agents = true
agent_root = '~\agents'
agent_env_session = "coordenv"
[hosts.posix]
ssh = "posix-alias"
remote_agents = true
checkout = "~/src/project"
[hosts.local]
remote_agents = true
`)
	calls := filepath.Join(c.Root, "ssh-calls")
	c.WriteExecutable(filepath.Join(c.Root, "ssh"), `#!/bin/sh
dir="$(dirname "$0")/ssh-calls"
mkdir -p "$dir"
n=$(ls "$dir" | grep -c '^argv' || true)
n=$((n + 1))
printf '%s\n' "$@" > "$dir/argv.$n"
cat > "$dir/stdin.$n"
if [ -f "$dir/reply.$n" ]; then cat "$dir/reply.$n"; else cat "$dir/reply"; fi
if [ -f "$dir/stderr" ]; then cat "$dir/stderr" >&2; fi
exit 1
`)
	c.SetEnv("PATH", c.Root+string(os.PathListSeparator)+c.Getenv("PATH"))
	reply := func(name, text string) { c.WriteFile(filepath.Join(calls, name), text) }
	reset := func() {
		os.RemoveAll(calls)
		os.MkdirAll(calls, 0o755)
	}
	header := func(n int) (*Map, string) {
		stdin := c.ReadFile(filepath.Join(calls, fmt.Sprintf("stdin.%d", n)))
		line, rest, _ := strings.Cut(stdin, "\n")
		raw, err := base64.StdEncoding.DecodeString(line)
		if err != nil {
			t.Fatal(err)
		}
		return Must(string(raw)).(*Map), rest
	}
	prompt := filepath.Join(c.Root, "prompt.md")
	c.WriteFile(prompt, "fix it\n")

	for _, args := range [][]string{
		{"remote-agent", "local", "a1", prompt},
		{"remote-agent", "posix", "a1", "--list"},
		{"remote-agent", "posix", "a1"},
		{"remote-agent", "win", "a;b", prompt},
		{"remote-agent", "win", "a1", "--log", "--lines", "0"},
		{"remote-agent", "win", "a1"},
		{"agent-env", "win"},
		{"remote-agent", "nowhere"},
	} {
		reset()
		if r := c.Try(args...); r.Code != 2 {
			t.Fatalf("%v: %+v", args, r)
		}
		if entries, _ := os.ReadDir(calls); len(entries) != 0 {
			t.Fatalf("%v reached ssh", args)
		}
	}

	reset()
	reply("reply", "banner\n"+agentsOk(NewMap("agents", []any{
		agentsRunning("a1"), agentsRunning("a2", "rc", 0), NewMap("name", "evil", "untrusted", "is owned by another account"),
	}, "env", "running")))
	r := c.Command("remote-agent", "winenv", "--list")
	want := "a1\trunning\t2026-01-01T00:00:00Z\na2\texited 0\t2026-01-01T00:00:00Z\n" +
		"evil\tuntrusted (is owned by another account)\t-\nenvironment session coordenv: running\n"
	if r.Stdout != want {
		t.Fatalf("%q", r.Stdout)
	}
	argv := splitLines(c.ReadFile(filepath.Join(calls, "argv.1")))
	AssertEqualJSON(t, ToAny(argv), ToAny([]string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "winenv-alias",
		"powershell", "-NoProfile", "-NonInteractive", "-EncodedCommand", remoteAgentsWindowsBootEncoded}))
	head, rest := header(1)
	if head.Str("script") != remoteAgentsWindowsList || rest != "" {
		t.Fatal("list header")
	}
	AssertEqualJSON(t, head.Get("args"), NewMap("root", `~\agents`, "session", "coordenv"))

	reset()
	reply("reply", agentsOk(NewMap("text", "café — ok\nEXIT 0")))
	if r := c.Command("remote-agent", "win", "a1", "--log", "--lines", "3"); r.Stdout != "café — ok\nEXIT 0\n" {
		t.Fatalf("%q", r.Stdout)
	}
	head, _ = header(1)
	AssertEqualJSON(t, head.Get("args"), NewMap("root", `D:\src\project\out\agents`, "name", "a1", "lines", 3))

	reset()
	reply("reply", agentsError("no agents on this host"))
	if r := c.Try("remote-agent", "win", "--list"); r.Code != 2 || !strings.Contains(r.Stderr, "error: no agents on this host") {
		t.Fatalf("%+v", r)
	}
	reset()
	reply("reply", "")
	c.WriteFile(filepath.Join(calls, "stderr"), "** banner\n#< CLIXML\r\n<Objs><S S=\"Error\">a &lt;b&gt;_x000D__x000A_</S><S S=\"Error\">c_x000A_</S></Objs>")
	if r := c.Try("remote-agent", "win", "--list"); r.Code != 2 || !strings.Contains(r.Stderr, "error: a <b>; c\n") {
		t.Fatalf("%+v", r)
	}
	reset()
	reply("reply", "")
	if r := c.Try("remote-agent", "win", "a1", "--stop"); r.Code != 2 || !strings.Contains(r.Stderr, "error: no reply from win\n") {
		t.Fatalf("%+v", r)
	}

	reset()
	reply("reply", agentsOk(NewMap("pid", 0)))
	if r := c.Command("agent-env", "winenv", "--stop"); r.Stdout != "environment session is not running\n" {
		t.Fatalf("%q", r.Stdout)
	}
	head, _ = header(1)
	if head.Str("script") != remoteAgentsWindowsHolderFacts {
		t.Fatal("holder facts header")
	}

	// The credential travels only on the second call's stdin, after the header.
	reset()
	reply("reply.1", agentsOk(NewMap("running", false)))
	reply("reply.2", agentsOk("environment session started"))
	r = c.Run(Opts{Check: true, Stdin: "tok3n_value\nmore\n"}, "agent-env", "winenv")
	if r.Stdout != "environment session started\n" {
		t.Fatalf("%q", r.Stdout)
	}
	head, rest = header(1)
	if head.Str("script") != remoteAgentsWindowsEnvPrepare || rest != "" || head.Map("args").Str("holder") != remoteAgentsWindowsHolder {
		t.Fatal("prepare call")
	}
	head, rest = header(2)
	if head.Str("script") != remoteAgentsWindowsEnv || rest != "tok3n_value\n" {
		t.Fatalf("env call stdin %q", rest)
	}
	for _, n := range []int{1, 2} {
		if strings.Contains(c.ReadFile(filepath.Join(calls, fmt.Sprintf("argv.%d", n))), "tok3n") {
			t.Fatal("credential in argv")
		}
	}
	reset()
	reply("reply", agentsOk(NewMap("running", true)))
	if r := c.Run(Opts{Check: true, Stdin: "tok\n"}, "agent-env", "winenv"); !strings.Contains(r.Stdout, "already running") {
		t.Fatalf("%q", r.Stdout)
	}
	if _, err := os.Stat(filepath.Join(calls, "argv.2")); err == nil {
		t.Fatal("second call after a running holder")
	}
}
