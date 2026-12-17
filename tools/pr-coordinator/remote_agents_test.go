package prcoord

// Remote implementers (test_remote_agents.py): Windows command construction,
// validation, state and stop safety, with the SSH transport replaced; POSIX
// launch kept unchanged. No test can reach SSH or a real kill: the transport
// and kill_tree are replaced.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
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

// agentsOk is the host's success line carrying the JSON text reply.
func agentsOk(reply string) string {
	return "PRCOORD-OK " + base64.StdEncoding.EncodeToString([]byte(reply)) + "\n"
}

func agentsError(message string) string {
	return "PRCOORD-ERROR " + base64.StdEncoding.EncodeToString([]byte(message)) + "\n"
}

// agentsDecode decodes a host's agent record.
func agentsDecode(t *testing.T, rec map[string]any) windowsAgent {
	t.Helper()
	return decodeJSON[windowsAgent](t, mustJSON(t, rec))
}

// agentsRunning is a verified running record with overrides (alternating
// keys and values). Records are free-form: the tests feed the host's loose
// JSON types (strings for numbers, null, ...) on purpose.
func agentsRunning(name string, overrides ...any) map[string]any {
	rec := map[string]any{
		"name": name, "pid": 4242, "created": agentsCreated, "live_created": agentsCreated,
		"cmdline_match": true, "owner_match": true, "rc": nil, "stopped": false, "failed": nil,
		"started": "2026-01-01T00:00:00Z",
	}
	for i := 0; i+1 < len(overrides); i += 2 {
		rec[overrides[i].(string)] = overrides[i+1]
	}
	return rec
}

// agentsList is the list script's reply text.
func agentsList(t *testing.T, env string, agents ...any) string {
	t.Helper()
	if agents == nil {
		agents = []any{}
	}
	return mustJSON(t, map[string]any{"agents": agents, "env": env})
}

// agentsRequest is a decoded request header: the script and its arguments
// as sent.
type agentsRequest struct {
	Script string          `json:"script"`
	Args   json.RawMessage `json:"args"`
}

// agentsDecodeHeader decodes a base64 request header line.
func agentsDecodeHeader(t *testing.T, line string) agentsRequest {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(line)
	if err != nil {
		t.Fatal(err)
	}
	return decodeJSON[agentsRequest](t, string(raw))
}

type agentsCall struct {
	host, script string
	args         json.RawMessage
	passthrough  bool
}

// agentsFakeTransport stands in for the SSH transport: decodes each header,
// records the script and its arguments, and answers by script.
type agentsFakeTransport struct {
	t       *testing.T
	calls   []agentsCall
	replies map[string]any // script -> reply text or error
}

func newAgentsFakeTransport(t *testing.T, replies map[string]any) *agentsFakeTransport {
	if replies == nil {
		replies = map[string]any{}
	}
	return &agentsFakeTransport{t: t, replies: replies}
}

func (f *agentsFakeTransport) call(_ context.Context, host, line string, passthrough bool, _ time.Duration) (*Proc, error) {
	head := agentsDecodeHeader(f.t, line)
	if head.Script == remoteAgentsWindowsKill {
		f.t.Fatal("a remote kill was attempted outside kill_tree")
	}
	f.calls = append(f.calls, agentsCall{host, head.Script, head.Args, passthrough})
	reply, ok := f.replies[head.Script]
	if !ok {
		reply = agentsOk(`{}`)
	}
	if err, isErr := reply.(error); isErr {
		return nil, err
	}
	return &Proc{Stdout: reply.(string)}, nil
}

func (f *agentsFakeTransport) args(script string) []json.RawMessage {
	var out []json.RawMessage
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
	prompt  string
}

func newAgentsEnv(t *testing.T) *agentsEnv {
	root := t.TempDir()
	e := &agentsEnv{t: t, root: root}
	e.project = WithProject(t, agentsConfig, root)
	// Nothing here may reach the real SSH runners.
	Patch(t, &remoteAgentsWindowsTransport, func(context.Context, string, string, bool, time.Duration) (*Proc, error) {
		t.Fatal("unmocked SSH call")
		return nil, nil
	})
	Patch(t, &remoteAgentsRemote, func(context.Context, string, []string, CmdOpts) (int, error) {
		t.Fatal("unmocked SSH call")
		return 0, nil
	})
	Patch(t, &remoteAgentsStdinIsTTY, func() bool { return false })
	patchStdin(t, agentsNoRead{t})
	e.prompt = filepath.Join(root, "prompt.md")
	if err := os.WriteFile(e.prompt, []byte("\ufeffFix \"it\" & $(rm) %PATH% — café\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

// agentStatus is the agent's status on the dashboard ("" when unrecorded).
func (e *agentsEnv) agentStatus(name string) string {
	e.t.Helper()
	s, err := loadState()
	if err != nil {
		e.t.Fatal(err)
	}
	for _, a := range s.Agents {
		if a.Name == name {
			return a.Status
		}
	}
	return ""
}

// agentsNoRead fails the test if stdin is read.
type agentsNoRead struct{ t *testing.T }

func (r agentsNoRead) Read([]byte) (int, error) {
	r.t.Error("stdin was read")
	return 0, io.EOF
}

type agentsRunOpts struct {
	transport *agentsFakeTransport
	kill      func(ctx context.Context, host, root, kind, name string, pid, created int64) error
	tty       bool
}

type agentsKill struct {
	host, root, kind, name string
	pid, created           int64
}

// agentsResult is a command's exit status, output and remote calls.
type agentsResult struct {
	code           int
	stdout, stderr string
	transport      *agentsFakeTransport
	kills          []agentsKill
}

// run runs the command in-process with the transport and kill replaced.
func (e *agentsEnv) run(command string, o agentsRunOpts, argv ...string) agentsResult {
	t := e.t
	t.Helper()
	if o.transport == nil {
		o.transport = newAgentsFakeTransport(t, nil)
	}
	r := agentsResult{transport: o.transport}
	kill := o.kill
	if kill == nil {
		kill = func(_ context.Context, host, root, kind, name string, pid, created int64) error {
			r.kills = append(r.kills, agentsKill{host, root, kind, name, pid, created})
			return nil
		}
	}
	oldT, oldK, oldTTY := remoteAgentsWindowsTransport, remoteAgentsWindowsKillTree, remoteAgentsStdinIsTTY
	remoteAgentsWindowsTransport, remoteAgentsWindowsKillTree = o.transport.call, kill
	remoteAgentsStdinIsTTY = func() bool { return o.tty }
	defer func() {
		remoteAgentsWindowsTransport, remoteAgentsWindowsKillTree, remoteAgentsStdinIsTTY = oldT, oldK, oldTTY
	}()
	var stdout, stderr strings.Builder
	a := *app
	a.Stdout, a.Stderr = &stdout, &stderr
	saved := app
	app = &a
	defer func() { app = saved }()
	r.code = remoteAgentsMain(command, argv)
	r.stdout, r.stderr = stdout.String(), stderr.String()
	return r
}

// agentsAssertUsage asserts the command was refused as a usage error.
func agentsAssertUsage(t *testing.T, r agentsResult, what string) {
	t.Helper()
	if r.code != 2 {
		t.Fatalf("%s: expected a usage error, got exit %d: %s", what, r.code, r.stderr)
	}
}

// agentsCall runs fn, which must fail with the host's refusal.
func agentsRefused(t *testing.T, err error, what string) {
	t.Helper()
	var refused *windowsAgentError
	if !errors.As(err, &refused) {
		t.Errorf("%s: expected a refusal, got %v", what, err)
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
		agentsAssertUsage(t, e.run("remote-agent", agentsRunOpts{transport: transport}, "win", bad, e.prompt), bad)
		if len(transport.calls) != 0 {
			t.Errorf("%q reached the host", bad)
		}
	}
}

func TestRootsAndCheckoutsAreConservativeAsciiPaths(t *testing.T) {
	e := newAgentsEnv(t)
	root := func(host string) string {
		got, err := remoteAgentsWindowsAgentRoot(host)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := root("win"); got != `D:\src\project\out\agents` {
		t.Fatal(got)
	}
	if got := root("winenv"); got != `~\agents` {
		t.Fatal(got)
	}
	win := e.project.HostSpec("win")
	win.AgentRoot = `D:\dev\scratch\a b-1_x.y`
	if got := root("win"); got != `D:\dev\scratch\a b-1_x.y` {
		t.Fatal(got)
	}
	for _, bad := range []string{
		"D:\\a\u2019; Stop-Computer; #", // the reviewer's example
		"D:\\a\u2018b", `D:\a'b`, `D:\a;b`, `D:\a#b`, `D:\a$b`, "D:\\caf\u00e9", "agents", `D:\a\..\b`,
		`D:\a&b`, `D:\a"b`, `D:\%x%`, `\\server\share`, "D:\\a\nb",
	} {
		win.AgentRoot = bad
		_, err := remoteAgentsWindowsAgentRoot("win")
		agentsRefused(t, err, bad)
	}
	win.AgentRoot = ""
	win.Checkout = "D:\\src\u2019; Stop-Computer; #"
	_, err := remoteAgentsWindowsAgentRoot("win")
	agentsRefused(t, err, win.Checkout)
}

func TestValuesTravelAsDataNotScriptText(t *testing.T) {
	e := newAgentsEnv(t)
	transport := newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsStart: agentsOk(`{"pid": 1}`)})
	e.project.HostSpec("win").AgentRoot = `D:\dev\agents`
	if r := e.run("remote-agent", agentsRunOpts{transport: transport}, "win", "a1", e.prompt); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if len(transport.calls) != 1 {
		t.Fatal(transport.calls)
	}
	call := transport.calls[0]
	if call.script != remoteAgentsWindowsStart { // the fixed script, nothing spliced in
		t.Fatal("script differs")
	}
	if args := decodeJSON[windowsStartArgs](t, string(call.args)); args.Root != `D:\dev\agents` || strings.Contains(call.script, `D:\dev\agents`) {
		t.Fatal(string(call.args))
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

// Commands

func TestAgentAndReporterArgvRejectCmdMetacharacters(t *testing.T) {
	e := newAgentsEnv(t)
	argv := func(host string) []string {
		got, err := remoteAgentsWindowsAgentArgv(host, "a1")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := argv("win"); !slices.Equal(got, []string{"claude", "--model", "m", "-p"}) {
		t.Fatal(got)
	}
	if got := argv("winenv"); !slices.Equal(got, []string{`C:\Tools\copilot.cmd`, "--prompt-file", "{prompt_file}"}) {
		t.Fatal(got)
	}
	settings := &e.project.Cfg.RemoteAgents
	for _, bad := range []string{"a&b", "50%", "x|y", `q"`, "a>b", "!x", "^x"} {
		settings.Command = config.Command{"claude", bad}
		_, err := remoteAgentsWindowsAgentArgv("win", "a1")
		agentsRefused(t, err, bad)
		settings.Report = config.Command{"report.cmd", bad}
		_, err = remoteAgentsWindowsReporterArgv("win", "a1")
		agentsRefused(t, err, bad)
	}
}

func TestStartSendsPromptOnlyAsAFileWithoutBom(t *testing.T) {
	e := newAgentsEnv(t)
	transport := newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsStart: agentsOk(`{"pid": 77, "created": 5}`)})
	r := e.run("remote-agent", agentsRunOpts{transport: transport}, "win", "a1", e.prompt)
	if r.code != 0 || !strings.Contains(r.stdout, "pid 77") {
		t.Fatal(r.code, r.stdout, r.stderr)
	}
	if len(transport.calls) != 1 {
		t.Fatal(transport.calls)
	}
	call := transport.calls[0]
	if call.host != "win" || call.script != remoteAgentsWindowsStart || call.passthrough {
		t.Fatal(call.host, call.passthrough)
	}
	args := decodeJSON[struct {
		Root    *string           `json:"root"`
		Name    *string           `json:"name"`
		Session *string           `json:"session"`
		Files   map[string]string `json:"files"`
	}](t, string(call.args))
	if args.Root == nil || *args.Root != `D:\src\project\out\agents` || args.Name == nil || *args.Name != "a1" ||
		args.Session == nil || *args.Session != "" {
		t.Fatal(string(call.args))
	}
	files := args.Files
	if files["prompt.md"] != "Fix \"it\" & $(rm) %PATH% — café\n" {
		t.Fatalf("%q", files["prompt.md"])
	}
	if files["run.ps1"] != remoteAgentsWindowsRun {
		t.Fatal("run.ps1 differs")
	}
	launch := decodeJSON[windowsLaunch](t, files["launch.json"])
	if launch.Cwd != `D:\src\project` ||
		!slices.Equal(launch.Command, []string{"claude", "--model", "m", "-p"}) ||
		!slices.Equal(launch.Working, []string{"report.exe", "--project", "p", "agent", "--machine", "win", "--task", "started", "a1", "working"}) ||
		!slices.Equal(launch.Done, []string{"report.exe", "--project", "p", "agent", "--task"}) ||
		!slices.Equal(launch.DoneArgs, []string{"a1", "done"}) {
		t.Fatal(files["launch.json"])
	}
	if got := e.agentStatus("a1"); got != "starting" {
		t.Fatal(got)
	}
}

func TestRunbookNameMayNotReplaceLaunchOrStateFiles(t *testing.T) {
	e := newAgentsEnv(t)
	for _, name := range []string{"run.ps1", "launch.json", "exit.code", "pid.json", "run.lock", "output.1.log"} {
		runbook := filepath.Join(e.root, name)
		os.WriteFile(runbook, []byte("x"), 0o644)
		e.project.Cfg.RemoteAgents.Runbook = runbook
		transport := newAgentsFakeTransport(t, nil)
		agentsAssertUsage(t, e.run("remote-agent", agentsRunOpts{transport: transport}, "win", "a1", e.prompt), name)
		if len(transport.calls) != 0 {
			t.Fatal(name)
		}
	}
}

func TestFailedLaunchIsRecordedAndHostErrorsAreShown(t *testing.T) {
	e := newAgentsEnv(t)
	transport := newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsStart: agentsError("agent is already running")})
	r := e.run("remote-agent", agentsRunOpts{transport: transport}, "win", "a1", e.prompt)
	agentsAssertUsage(t, r, "host error")
	if !strings.Contains(r.stderr, "pr-coord remote-agent: agent is already running") {
		t.Fatal(r.stderr)
	}
	if got := e.agentStatus("a1"); got != "error" {
		t.Fatal(got)
	}
	timeout := &TimeoutError{Argv: []string{"ssh"}, Timeout: 90 * time.Second}
	transport = newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsStart: timeout})
	r = e.run("remote-agent", agentsRunOpts{transport: transport}, "win", "a2", e.prompt)
	if r.code != 1 || !strings.Contains(r.stderr, "pr-coord: ssh: timed out after 1m30s") {
		t.Fatal(r.code, r.stderr)
	}
	if got := e.agentStatus("a2"); got != "error" {
		t.Fatal(got)
	}
}

func TestRepliesAreParsedFromTheMarkedLine(t *testing.T) {
	newAgentsEnv(t)
	answer := func(stdout, stderr string) func(context.Context, string, string, bool, time.Duration) (*Proc, error) {
		return func(context.Context, string, string, bool, time.Duration) (*Proc, error) {
			return &Proc{Code: 1, Stdout: stdout, Stderr: stderr}, nil
		}
	}
	call := func() (map[string]any, error) {
		var reply map[string]any
		err := remoteAgentsWindowsCall(context.Background(), "win", remoteAgentsWindowsList, false, time.Minute, nil, &reply)
		return reply, err
	}
	Patch(t, &remoteAgentsWindowsTransport, answer("noise\n"+agentsOk(`{"x": "caf\u00e9"}`), ""))
	if reply, err := call(); err != nil || reply["x"] != "caf\u00e9" {
		t.Fatal(reply, err)
	}
	remoteAgentsWindowsTransport = answer(agentsError("refusing to stop"), "")
	if _, err := call(); !strings.Contains(fmt.Sprint(err), "refusing to stop") {
		t.Fatal(err)
	} else {
		agentsRefused(t, err, "error line")
	}
	clixml := "#< CLIXML\r\n<Objs><S S=\"Error\">boom_x000D__x000A_</S></Objs>"
	remoteAgentsWindowsTransport = answer("", "** banner\n"+clixml)
	if _, err := call(); !strings.Contains(fmt.Sprint(err), "boom") {
		t.Fatal(err)
	} else {
		agentsRefused(t, err, "stderr")
	}
	remoteAgentsWindowsTransport = answer("PRCOORD-OK not-base64\n", "")
	_, err := call()
	agentsRefused(t, err, "bad payload")
	// The header carries the script and its arguments as data, nothing else.
	header, err := remoteAgentsWindowsHeader("S", nil)
	if raw, _ := base64.StdEncoding.DecodeString(header); err != nil || string(raw) != `{"script":"S","args":{}}` {
		t.Fatal(string(raw), err)
	}
}

// State

func TestStateIsDerivedFromRecordedFacts(t *testing.T) {
	cases := []struct {
		rec  map[string]any
		want string
	}{
		{agentsRunning("a1", "rc", 0), "exited 0"},
		{agentsRunning("a1", "pid", "x"), "starting"},
		{agentsRunning("a1"), "running"},
		{agentsRunning("a1", "rc", "3"), "exited 3"},
		{agentsRunning("a1", "stopped", true), "stopped"},
		{agentsRunning("a1", "live_created", 0), "lost"},
		{agentsRunning("a1", "owner_match", false), "lost"},
		{agentsRunning("a1", "pid", 0, "created", 0, "live_created", 0), "starting"},
		{agentsRunning("a1", "pid", 0, "created", 0, "live_created", 0, "failed", "did not start"), "failed"},
		{map[string]any{"name": "x", "untrusted": "is a junction or link"}, "untrusted (is a junction or link)"},
		{map[string]any{"name": "x"}, "starting"},
	}
	for _, c := range cases {
		if got := agentsDecode(t, c.rec).State(); got != c.want {
			t.Errorf("%s: got %q want %q", mustJSON(t, c.rec), got, c.want)
		}
	}
}

func TestListPrintsEachAgentAndTheEnvironmentSession(t *testing.T) {
	e := newAgentsEnv(t)
	reply := agentsOk(agentsList(t, "running",
		agentsRunning("a1"), agentsRunning("a2", "rc", "0"),
		map[string]any{"name": "evil", "untrusted": "is owned by another account"},
	))
	r := e.run("remote-agent",
		agentsRunOpts{transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsList: reply})}, "--list", "winenv")
	out, transport := r.stdout, r.transport
	want := []string{
		"a1\trunning\t2026-01-01T00:00:00Z",
		"a2\texited 0\t2026-01-01T00:00:00Z",
		"evil\tuntrusted (is owned by another account)\t-",
		"environment session coordenv: running",
	}
	if got := splitLines(out); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q", got)
	}
	assertJSONEqual(t, transport.args(remoteAgentsWindowsList), `[{"root": "~\\agents", "session": "coordenv"}]`)
	// PowerShell serializes a one-element array as an object.
	out = e.run("remote-agent", agentsRunOpts{transport: newAgentsFakeTransport(t, map[string]any{
		remoteAgentsWindowsList: agentsOk(mustJSON(t, map[string]any{"agents": agentsRunning("solo"), "env": ""})),
	})}, "--list", "win").stdout
	if strings.Split(out, "\t")[0] != "solo" {
		t.Fatalf("%q", out)
	}
}

func TestLogDecodesUtf8AndBoundsLines(t *testing.T) {
	e := newAgentsEnv(t)
	reply := agentsOk(`{"text": "café — ok\nEXIT 0"}`)
	r := e.run("remote-agent",
		agentsRunOpts{transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsTail: reply})},
		"--log", "--lines", "5", "win", "a1")
	if r.stdout != "café — ok\nEXIT 0\n" {
		t.Fatalf("%q", r.stdout)
	}
	if args := decodeJSON[windowsTailArgs](t, string(r.transport.args(remoteAgentsWindowsTail)[0])); args.Lines != 5 {
		t.Fatal(args.Lines)
	}
	for _, lines := range []string{"0", "10001"} {
		agentsAssertUsage(t, e.run("remote-agent", agentsRunOpts{}, "--log", "--lines", lines, "win", "a1"), lines)
	}
}

// Stop safety

func TestVerificationRefusesMissingZeroReusedForeignOrOtherUsersPids(t *testing.T) {
	if !agentsDecode(t, agentsRunning("a1")).verified() {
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
		if agentsDecode(t, agentsRunning("a1", kv...)).verified() {
			t.Errorf("verified with %v", kv)
		}
	}
	if agentsDecode(t, map[string]any{"name": "a1"}).verified() {
		t.Fatal("empty record verified")
	}
}

func TestStopKillsOnlyAVerifiedRunningAgent(t *testing.T) {
	e := newAgentsEnv(t)
	reply := agentsOk(agentsList(t, "", agentsRunning("a1"), agentsRunning("a2", "pid", 99)))
	r := e.run("remote-agent",
		agentsRunOpts{transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsList: reply})}, "--stop", "win", "a2")
	if r.code != 0 {
		t.Fatal(r.code, r.stderr)
	}
	want := []agentsKill{{"win", `D:\src\project\out\agents`, "agent", "a2", 99, agentsCreated}}
	if fmt.Sprint(r.kills) != fmt.Sprint(want) {
		t.Fatal(r.kills)
	}
	if got := e.agentStatus("a2"); got != "done" {
		t.Fatal(got)
	}
}

func TestStopNeverKillsAnUnverifiedFinishedOrUntrustedAgent(t *testing.T) {
	e := newAgentsEnv(t)
	for _, rec := range []map[string]any{
		agentsRunning("a1", "pid", 0, "created", 0, "live_created", 0),
		agentsRunning("a1", "live_created", 0),
		agentsRunning("a1", "live_created", 1),
		agentsRunning("a1", "cmdline_match", false),
		agentsRunning("a1", "owner_match", false),
		agentsRunning("a1", "rc", "3"),
		agentsRunning("a1", "stopped", true),
		{"name": "a1", "untrusted": "is a junction or link"},
	} {
		r := e.run("remote-agent", agentsRunOpts{
			transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsList: agentsOk(agentsList(t, "", rec))}),
			kill: func(context.Context, string, string, string, string, int64, int64) error {
				t.Fatalf("kill_tree called for %s", mustJSON(t, rec))
				return nil
			},
		}, "--stop", "win", "a1")
		agentsAssertUsage(t, r, mustJSON(t, rec))
	}
	r := e.run("remote-agent", agentsRunOpts{
		transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsList: agentsOk(agentsList(t, ""))}),
		kill: func(context.Context, string, string, string, string, int64, int64) error {
			t.Fatal("kill_tree called for a missing agent")
			return nil
		},
	}, "--stop", "win", "nobody")
	agentsAssertUsage(t, r, "nobody")
}

func TestKillTreeSendsTheVerifiedIdentityAsData(t *testing.T) {
	newAgentsEnv(t)
	var seen []agentsRequest
	Patch(t, &remoteAgentsWindowsTransport, func(_ context.Context, host, line string, passthrough bool, timeout time.Duration) (*Proc, error) {
		seen = append(seen, agentsDecodeHeader(t, line))
		return &Proc{Stdout: agentsOk(`{"killed": 9}`)}, nil
	})
	if err := remoteAgentsWindowsKillTreeImpl(context.Background(), "win", `D:\r`, "agent", "a1", 9, 123); err != nil {
		t.Fatal(err)
	}
	if seen[0].Script != remoteAgentsWindowsKill {
		t.Fatal("not the kill script")
	}
	// The identity travels as data, in this order.
	if got := string(seen[0].Args); got != `{"root":"D:\\r","kind":"agent","name":"a1","pid":9,"created":123}` {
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
		remoteAgentsWindowsEnvPrepare: agentsOk(`{"running": false}`),
		remoteAgentsWindowsEnv:        agentsOk(`"environment session started"`),
	})
	r := e.run("agent-env", agentsRunOpts{transport: transport}, "winenv")
	if r.code != 0 || strings.TrimSpace(r.stdout) != "environment session started" {
		t.Fatal(r.code, r.stdout, r.stderr)
	}
	if len(transport.calls) != 2 {
		t.Fatal(transport.calls)
	}
	c1, c2 := transport.calls[0], transport.calls[1]
	if c1.script != remoteAgentsWindowsEnvPrepare || c1.passthrough {
		t.Fatal("first call")
	}
	if decodeJSON[windowsEnvPrepareArgs](t, string(c1.args)).Holder != remoteAgentsWindowsHolder {
		t.Fatal("holder script differs")
	}
	if c2.script != remoteAgentsWindowsEnv || !c2.passthrough {
		t.Fatal("second call")
	}
	assertJSONEqual(t, c2.args, `{"root": "~\\agents", "session": "coordenv"}`)
	// agentsNoRead fails the test if this process's stdin was read here.
}

func TestTransportAppendsOnlyTheFirstStdinLineForPassthrough(t *testing.T) {
	newAgentsEnv(t)
	type run struct {
		argv []string
		data string
	}
	var runs []run
	runner := NewFakeRunner()
	runner.Handle("ssh", func(inv *Invocation) int {
		runs = append(runs, run{inv.Args, inv.Input()})
		return 0
	})
	a := *app
	a.Runner = runner
	Patch(t, &app, &a)
	stdin := bytes.NewBufferString("tok3n_value\nextra\n")
	patchStdin(t, stdin)
	ctx := context.Background()
	for _, passthrough := range []bool{true, false} {
		if _, err := remoteAgentsWindowsTransportImpl(ctx, "winenv", "HEADER", passthrough, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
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
	transport := newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsEnvPrepare: agentsOk(`{"running": true}`)})
	r := e.run("agent-env", agentsRunOpts{transport: transport}, "winenv")
	out, transport := r.stdout, r.transport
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
		agentsAssertUsage(t, e.run("agent-env", agentsRunOpts{transport: transport, tty: c.tty}, c.host), c.host)
		if len(transport.calls) != 0 {
			t.Fatal(c.host)
		}
	}
}

func TestAgentEnvStopKillsOnlyTheVerifiedHolder(t *testing.T) {
	e := newAgentsEnv(t)
	kills := e.run("agent-env", agentsRunOpts{
		transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsHolderFacts: agentsOk(mustJSON(t, agentsRunning("holder")))}),
	}, "--stop", "winenv").kills
	if fmt.Sprint(kills) != fmt.Sprint([]agentsKill{{"winenv", `~\agents`, "holder", "coordenv", 4242, agentsCreated}}) {
		t.Fatal(kills)
	}
	for _, facts := range []map[string]any{agentsRunning("holder", "cmdline_match", false), agentsRunning("holder", "owner_match", false), {"pid": 0}} {
		r := e.run("agent-env", agentsRunOpts{
			transport: newAgentsFakeTransport(t, map[string]any{remoteAgentsWindowsHolderFacts: agentsOk(mustJSON(t, facts))}),
		}, "--stop", "winenv")
		if len(r.kills) != 0 || !strings.Contains(r.stdout, "not running") {
			t.Fatal(r.kills, r.stdout)
		}
	}
}

// POSIX

func TestPosixHostsKeepTheTmuxLaunch(t *testing.T) {
	e := newAgentsEnv(t)
	type call struct {
		host string
		argv []string
		o    CmdOpts
	}
	var calls []call
	exit := 0
	Patch(t, &remoteAgentsRemote, func(_ context.Context, host string, argv []string, o CmdOpts) (int, error) {
		calls = append(calls, call{host, argv, o})
		return exit, nil
	})
	r := e.run("remote-agent", agentsRunOpts{}, "posix", "a1", e.prompt)
	if r.code != 0 || strings.TrimSpace(r.stdout) != "started agent-a1 on posix" {
		t.Fatal(r.code, r.stdout, r.stderr)
	}
	if len(r.transport.calls) != 0 || len(calls) != 1 {
		t.Fatal(r.transport.calls, calls)
	}
	if want := []string{"bash", "-c", remoteAgentsStart, "remote-agent", "~/src/project", "a1", ""}; !slices.Equal(calls[0].argv, want) {
		t.Fatalf("%q", calls[0].argv)
	}
	files := decodeJSON[map[string]string](t, calls[0].o.Input)
	if !strings.Contains(files["run.sh"], `claude --model m -p "$(cat "$dir/prompt.md")"`) {
		t.Fatal(files["run.sh"])
	}
	if files["prompt.md"] != "\ufeffFix \"it\" & $(rm) %PATH% — café\n" {
		t.Fatalf("%q", files["prompt.md"])
	}
	if got := e.agentStatus("a1"); got != "starting" {
		t.Fatal(got)
	}
	// A launch the host refuses is recorded and fails the command.
	exit = 1
	if r := e.run("remote-agent", agentsRunOpts{}, "posix", "a2", e.prompt); r.code != 1 || !strings.Contains(r.stderr, "exit status 1") {
		t.Fatal(r.code, r.stderr)
	}
	if got := e.agentStatus("a2"); got != "error" {
		t.Fatal(got)
	}
	for _, flags := range [][]string{{"--list"}, {"--stop"}, {"--lines", "5"}} {
		agentsAssertUsage(t, e.run("remote-agent", agentsRunOpts{}, append(flags, "posix", "a1")...), strings.Join(flags, " "))
	}
}

// agent-env on a POSIX host passes the credential on stdin.
func TestPosixAgentEnvPassesTheCredentialOnStdin(t *testing.T) {
	e := newAgentsEnv(t)
	posix, _ := e.project.Host("posix")
	posix.AgentEnvSession = "coordenv"
	stdin := strings.NewReader("tok3n\n")
	patchStdin(t, stdin)
	var got CmdOpts
	Patch(t, &remoteAgentsRemote, func(_ context.Context, host string, argv []string, o CmdOpts) (int, error) {
		if host != "posix" || argv[len(argv)-1] != "coordenv" || slices.Contains(argv, "tok3n") {
			t.Fatal(host, argv)
		}
		got = o
		return 3, nil
	})
	if r := e.run("agent-env", agentsRunOpts{}, "posix"); r.code != 3 || got.Stdin != io.Reader(stdin) {
		t.Fatal(r.code, r.stderr, got)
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
	// ssh records its argv and stdin and answers from reply files.
	c.Handle("ssh", func(inv *Invocation) int {
		os.MkdirAll(calls, 0o755)
		entries, _ := os.ReadDir(calls)
		n := 1
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "argv") {
				n++
			}
		}
		os.WriteFile(filepath.Join(calls, fmt.Sprintf("argv.%d", n)), []byte(strings.Join(inv.Args[1:], "\n")+"\n"), 0o644)
		os.WriteFile(filepath.Join(calls, fmt.Sprintf("stdin.%d", n)), []byte(inv.Input()), 0o644)
		reply, err := os.ReadFile(filepath.Join(calls, fmt.Sprintf("reply.%d", n)))
		if err != nil {
			reply, _ = os.ReadFile(filepath.Join(calls, "reply"))
		}
		inv.Stdout.Write(reply)
		if stderr, err := os.ReadFile(filepath.Join(calls, "stderr")); err == nil {
			inv.Stderr.Write(stderr)
		}
		return 1
	})
	reply := func(name, text string) { c.WriteFile(filepath.Join(calls, name), text) }
	reset := func() {
		os.RemoveAll(calls)
		os.MkdirAll(calls, 0o755)
	}
	header := func(n int) (agentsRequest, string) {
		stdin := c.ReadFile(filepath.Join(calls, fmt.Sprintf("stdin.%d", n)))
		line, rest, _ := strings.Cut(stdin, "\n")
		return agentsDecodeHeader(t, line), rest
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
		if r := c.Invoke(args...); r.Code != 2 {
			t.Fatalf("%v: %+v", args, r)
		}
		if entries, _ := os.ReadDir(calls); len(entries) != 0 {
			t.Fatalf("%v reached ssh", args)
		}
	}

	reset()
	reply("reply", "banner\n"+agentsOk(agentsList(t, "running",
		agentsRunning("a1"), agentsRunning("a2", "rc", 0), map[string]any{"name": "evil", "untrusted": "is owned by another account"},
	)))
	r := c.Command("remote-agent", "--list", "winenv")
	want := "a1\trunning\t2026-01-01T00:00:00Z\na2\texited 0\t2026-01-01T00:00:00Z\n" +
		"evil\tuntrusted (is owned by another account)\t-\nenvironment session coordenv: running\n"
	if r.Stdout != want {
		t.Fatalf("%q", r.Stdout)
	}
	argv := splitLines(c.ReadFile(filepath.Join(calls, "argv.1")))
	if want := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4", "winenv-alias",
		"powershell", "-NoProfile", "-NonInteractive", "-EncodedCommand", remoteAgentsWindowsBootEncoded}; !slices.Equal(argv, want) {
		t.Fatalf("%q", argv)
	}
	head, rest := header(1)
	if head.Script != remoteAgentsWindowsList || rest != "" {
		t.Fatal("list header")
	}
	assertJSONEqual(t, head.Args, `{"root": "~\\agents", "session": "coordenv"}`)

	reset()
	reply("reply", agentsOk(`{"text": "café — ok\nEXIT 0"}`))
	if r := c.Command("remote-agent", "--log", "--lines", "3", "win", "a1"); r.Stdout != "café — ok\nEXIT 0\n" {
		t.Fatalf("%q", r.Stdout)
	}
	head, _ = header(1)
	assertJSONEqual(t, head.Args, `{"root": "D:\\src\\project\\out\\agents", "name": "a1", "lines": 3}`)

	reset()
	reply("reply", agentsError("no agents on this host"))
	if r := c.Invoke("remote-agent", "--list", "win"); r.Code != 2 || !strings.Contains(r.Stderr, "pr-coord remote-agent: no agents on this host") {
		t.Fatalf("%+v", r)
	}
	reset()
	reply("reply", "")
	c.WriteFile(filepath.Join(calls, "stderr"), "** banner\n#< CLIXML\r\n<Objs><S S=\"Error\">a &lt;b&gt;_x000D__x000A_</S><S S=\"Error\">c_x000A_</S></Objs>")
	if r := c.Invoke("remote-agent", "--list", "win"); r.Code != 2 || !strings.Contains(r.Stderr, "pr-coord remote-agent: a <b>; c\n") {
		t.Fatalf("%+v", r)
	}
	reset()
	reply("reply", "")
	if r := c.Invoke("remote-agent", "--stop", "win", "a1"); r.Code != 2 || !strings.Contains(r.Stderr, "pr-coord remote-agent: no reply from win\n") {
		t.Fatalf("%+v", r)
	}

	reset()
	reply("reply", agentsOk(`{"pid": 0}`))
	if r := c.Command("agent-env", "--stop", "winenv"); r.Stdout != "environment session is not running\n" {
		t.Fatalf("%q", r.Stdout)
	}
	head, _ = header(1)
	if head.Script != remoteAgentsWindowsHolderFacts {
		t.Fatal("holder facts header")
	}

	// The credential travels only on the second call's stdin, after the header.
	reset()
	reply("reply.1", agentsOk(`{"running": false}`))
	reply("reply.2", agentsOk(`"environment session started"`))
	r = c.Run(Opts{Check: true, Stdin: "tok3n_value\nmore\n"}, "agent-env", "winenv")
	if r.Stdout != "environment session started\n" {
		t.Fatalf("%q", r.Stdout)
	}
	head, rest = header(1)
	if head.Script != remoteAgentsWindowsEnvPrepare || rest != "" ||
		decodeJSON[windowsEnvPrepareArgs](t, string(head.Args)).Holder != remoteAgentsWindowsHolder {
		t.Fatal("prepare call")
	}
	head, rest = header(2)
	if head.Script != remoteAgentsWindowsEnv || rest != "tok3n_value\n" {
		t.Fatalf("env call stdin %q", rest)
	}
	for _, n := range []int{1, 2} {
		if strings.Contains(c.ReadFile(filepath.Join(calls, fmt.Sprintf("argv.%d", n))), "tok3n") {
			t.Fatal("credential in argv")
		}
	}
	reset()
	reply("reply", agentsOk(`{"running": true}`))
	if r := c.Run(Opts{Check: true, Stdin: "tok\n"}, "agent-env", "winenv"); !strings.Contains(r.Stdout, "already running") {
		t.Fatalf("%q", r.Stdout)
	}
	if _, err := os.Stat(filepath.Join(calls, "argv.2")); err == nil {
		t.Fatal("second call after a running holder")
	}
}
