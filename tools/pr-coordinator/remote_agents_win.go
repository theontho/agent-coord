package prcoord

// Launch, list, tail and stop configured implementers on Windows hosts
// (a "_windows.go" name would be a GOOS build constraint).
//
// There is no tmux. A static PowerShell wrapper (run.ps1) in a private per-agent
// directory is started through WMI (Win32_Process.Create), so it outlives the SSH
// call. The wrapper puts itself in a Job Object that is killed when the wrapper
// ends, so stopping it ends the whole agent tree, orphans included.
//
// Every remote call runs a small fixed bootstrap (`powershell -EncodedCommand`)
// that reads one base64 JSON line from stdin: the script and its arguments as
// data. No configured or user value is ever spliced into script text. The
// scripts travel with every call, so hosts need no installed helper.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

var (
	remoteAgentsWindowsName     = regexp.MustCompile(`\A[A-Za-z0-9][A-Za-z0-9_-]{0,63}\z`)
	remoteAgentsWindowsReserved = regexp.MustCompile(`(?i)\A(?:CON|PRN|AUX|NUL|COM[0-9]|LPT[0-9])\z`)
	remoteAgentsWindowsFileName = regexp.MustCompile(`\A[A-Za-z0-9][A-Za-z0-9_.-]{0,99}\z`)
	// Conservative ASCII paths only: a drive or home-relative root, nothing a shell
	// or cmd.exe could interpret. Fails closed on anything else (e.g. Unicode quotes).
	remoteAgentsWindowsPath   = regexp.MustCompile(`\A(?:~[\\/]|[A-Za-z]:[\\/])[A-Za-z0-9 _.\\/-]*\z`)
	remoteAgentsWindowsDotdot = regexp.MustCompile(`(?:^|[\\/])\.\.(?:[\\/]|$)`)
	// The agent and reporter argv are joined into a command line that cmd.exe may
	// parse (the agent's redirections; .cmd shims), so they may not contain
	// characters cmd.exe interprets even inside quotes.
	remoteAgentsWindowsCmdUnsafe   = regexp.MustCompile("[\"%!^&|<>\r\n]")
	remoteAgentsWindowsLaunchFiles = map[string]bool{"prompt.md": true, "launch.json": true, "run.ps1": true}
	remoteAgentsWindowsStateFiles  = map[string]bool{
		"output.log": true, "output.1.log": true, "exit.code": true, "pid.json": true,
		"stopped.json": true, "failed.json": true, "run.lock": true, "start.lock": true,
	}
	remoteAgentsWindowsClixml = regexp.MustCompile(`(?s)<S S="Error">(.*?)</S>`)
)

func remoteAgentsWindowsNativeBlock() string {
	return "$native = @'\n" + strings.Trim(remoteAgentsWindowsNativeSrc, "\n") + "\n'@\n"
}

func remoteAgentsWindowsScript(body string) string {
	return "$A = $args[0]\n" + remoteAgentsWindowsNativeBlock() + remoteAgentsWindowsHelpersSrc + body
}

// The remote scripts (NATIVE, HELPERS, BOOT, RUN, HOLDER, START, ...).
var (
	remoteAgentsWindowsNative  = remoteAgentsWindowsNativeSrc
	remoteAgentsWindowsHelpers = remoteAgentsWindowsHelpersSrc
	// Fixed bootstrap: reads base64 JSON {script, args} from the first stdin line
	// and runs the script with args as data. Results come back as one marked line,
	// because the SSH shell turns exit codes into 0/1 and re-encodes non-ASCII.
	remoteAgentsWindowsBootEncoded = remoteAgentsWindowsUTF16Base64(remoteAgentsWindowsBootSrc)
	// Static wrapper written into each agent directory.
	remoteAgentsWindowsRun = "$ErrorActionPreference = 'Stop'\n" + remoteAgentsWindowsNativeBlock() + remoteAgentsWindowsRunBodySrc
	// Environment holder: keeps a credential only in its own process environment
	// and starts agent wrappers, which inherit it, on request over a named pipe.
	// Clients must be local, this user and at High integrity.
	remoteAgentsWindowsHolder = "$ErrorActionPreference = 'Stop'\n" + remoteAgentsWindowsNativeBlock() +
		remoteAgentsWindowsHolderHeadSrc + remoteAgentsWindowsHelpersSrc + remoteAgentsWindowsHolderTailSrc
	remoteAgentsWindowsStart       = remoteAgentsWindowsScript(remoteAgentsWindowsStartBodySrc)
	remoteAgentsWindowsList        = remoteAgentsWindowsScript(remoteAgentsWindowsListBodySrc)
	remoteAgentsWindowsTail        = remoteAgentsWindowsScript(remoteAgentsWindowsTailBodySrc)
	remoteAgentsWindowsKill        = remoteAgentsWindowsScript(remoteAgentsWindowsKillBodySrc)
	remoteAgentsWindowsEnvPrepare  = remoteAgentsWindowsScript(remoteAgentsWindowsEnvPrepareBodySrc)
	remoteAgentsWindowsEnv         = remoteAgentsWindowsScript(remoteAgentsWindowsEnvBodySrc)
	remoteAgentsWindowsHolderFacts = remoteAgentsWindowsScript(remoteAgentsWindowsHolderFactsBodySrc)
)

func remoteAgentsWindowsUTF16Base64(s string) string {
	units := utf16.Encode([]rune(s))
	b := make([]byte, 0, 2*len(units))
	for _, u := range units {
		b = append(b, byte(u), byte(u>>8))
	}
	return base64.StdEncoding.EncodeToString(b)
}

// windowsAgentError is a refusal by this module or by the host's scripts;
// the command reports it as a usage error.
type windowsAgentError struct{ msg string }

func (e *windowsAgentError) Error() string { return e.msg }

func windowsAgentErrorf(format string, a ...any) error {
	return &windowsAgentError{fmt.Sprintf(format, a...)}
}

// Seams the tests replace: the only SSH call and the only remote kill.
var (
	remoteAgentsWindowsTransport = remoteAgentsWindowsTransportImpl
	remoteAgentsWindowsKillTree  = remoteAgentsWindowsKillTreeImpl
)

func remoteAgentsWindowsSafePath(s string) bool {
	return remoteAgentsWindowsPath.MatchString(s) && !remoteAgentsWindowsDotdot.MatchString(s)
}

// remoteAgentsWindowsAgentRoot is the host's agent root: agent_root, or
// the checkout's out\agents.
func remoteAgentsWindowsAgentRoot(host string) (string, error) {
	spec, _ := P.Host(host)
	checkout := spec.Checkout
	if checkout != "" && !remoteAgentsWindowsSafePath(checkout) {
		return "", windowsAgentErrorf("hosts.%s.checkout must be a drive or ~\\ path of ASCII letters,"+
			" digits, space, _ . - and separators", host)
	}
	root := spec.AgentRoot
	if root == "" && checkout != "" {
		root = strings.TrimRight(checkout, "\\/") + "\\out\\agents"
	}
	if !remoteAgentsWindowsSafePath(root) {
		return "", windowsAgentErrorf("set hosts.%s.agent_root (or checkout) to a drive or ~\\ path of"+
			" ASCII letters, digits, space, _ . - and separators", host)
	}
	return root, nil
}

func remoteAgentsWindowsValidName(name string) bool {
	return remoteAgentsWindowsName.MatchString(name) && !remoteAgentsWindowsReserved.MatchString(name)
}

func remoteAgentsWindowsCheckCommand(argv []string, label string) error {
	if len(argv) == 0 {
		return windowsAgentErrorf("%s is empty", label)
	}
	for _, arg := range argv {
		if remoteAgentsWindowsCmdUnsafe.MatchString(arg) {
			return windowsAgentErrorf("%s contains a character cmd.exe would interpret: %s", label, strconv.Quote(arg))
		}
	}
	return nil
}

// remoteAgentsWindowsAgentArgv is the agent's command; the prompt always
// arrives on stdin, and a runtime that wants a path gets {prompt_file}.
func remoteAgentsWindowsAgentArgv(host, name string) ([]string, error) {
	spec, _ := P.Host(host)
	cmd := spec.AgentCommand
	if cmd == nil {
		cmd = P.Cfg.RemoteAgents.Command
	}
	argv := P.Expand(cmd, map[string]string{"host": host, "name": name})
	if err := remoteAgentsWindowsCheckCommand(argv, "agent command"); err != nil {
		return nil, err
	}
	for _, a := range argv {
		if strings.Contains(a, "{prompt_file}") {
			return argv, nil
		}
	}
	return append(argv, "-p"), nil
}

func remoteAgentsWindowsReporterArgv(host, name string) ([]string, error) {
	spec, _ := P.Host(host)
	cmd := spec.AgentReport
	if cmd == nil {
		cmd = P.Cfg.RemoteAgents.Report
	}
	argv := P.Expand(cmd, map[string]string{"host": host, "name": name})
	if len(argv) > 0 {
		if err := remoteAgentsWindowsCheckCommand(argv, "reporter"); err != nil {
			return nil, err
		}
	}
	return argv, nil
}

// windowsRequest is the bootstrap's input line: a script and its
// arguments.
type windowsRequest struct {
	Script string `json:"script"`
	Args   any    `json:"args"`
}

// remoteAgentsWindowsHeader is the base64 JSON request line.
func remoteAgentsWindowsHeader(script string, args any) (string, error) {
	if args == nil {
		args = struct{}{}
	}
	raw, err := state.Marshal(windowsRequest{script, args})
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// readLine reads up to limit bytes through the first newline, one byte at
// a time so nothing past the line is consumed.
func readLine(r interface{ Read([]byte) (int, error) }, limit int) []byte {
	var line []byte
	buf := make([]byte, 1)
	for len(line) < limit {
		n, err := r.Read(buf)
		if n == 1 {
			line = append(line, buf[0])
			if buf[0] == '\n' {
				break
			}
		}
		if err != nil {
			break
		}
	}
	return line
}

// remoteAgentsWindowsTransportImpl is the only SSH call. It sends the header
// line (plus, with passthrough, the first line of this process's stdin, never
// decoded or shown).
func remoteAgentsWindowsTransportImpl(ctx context.Context, host, line string, passthrough bool, timeout time.Duration) (*Proc, error) {
	argv := append(P.SSH(host), "powershell", "-NoProfile", "-NonInteractive", "-EncodedCommand", remoteAgentsWindowsBootEncoded)
	data := line + "\n"
	if passthrough {
		data += string(readLine(app.Stdin, 4096))
	}
	return runCaptureIn(ctx, argv, CmdOpts{Input: data, Timeout: timeout})
}

// isSpace reports Unicode white space, including the ASCII information
// separators.
func isSpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// splitAllLines splits at every Unicode line boundary (\n, \r\n, \r, \v,
// \f, the information separators, NEL, LS and PS).
func splitAllLines(s string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			lines = append(lines, s[start:i])
			if r == '\r' && i+1 < len(s) && s[i+1] == '\n' {
				size++
			}
			start = i + size
		}
		i += size
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

// remoteAgentsWindowsStderrLines returns readable error lines: PowerShell
// wraps stderr in CLIXML when its input is redirected; drop SSH banner lines.
func remoteAgentsWindowsStderrLines(text string) []string {
	if strings.Contains(text, "#< CLIXML") {
		var b strings.Builder
		for _, m := range remoteAgentsWindowsClixml.FindAllStringSubmatch(text, -1) {
			b.WriteString(m[1])
		}
		text = b.String()
		text = strings.ReplaceAll(text, "_x000D__x000A_", "\n")
		text = strings.ReplaceAll(text, "_x000A_", "\n")
		for _, pair := range [][2]string{{"&lt;", "<"}, {"&gt;", ">"}, {"&quot;", `"`}, {"&amp;", "&"}} {
			text = strings.ReplaceAll(text, pair[0], pair[1])
		}
	}
	lines := []string{}
	for _, line := range splitAllLines(text) {
		stripped := strings.TrimFunc(line, isSpace)
		if stripped != "" && !strings.HasPrefix(line, "** ") {
			lines = append(lines, stripped)
		}
	}
	return lines
}

// decodeReplace decodes UTF-8, replacing each invalid byte with U+FFFD.
func decodeReplace(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size <= 1 {
			b.WriteRune(utf8.RuneError)
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// remoteAgentsWindowsCall runs one remote script with args as data and
// decodes its reply into reply. The host's refusals are
// *windowsAgentError.
func remoteAgentsWindowsCall(ctx context.Context, host, script string, passthrough bool, timeout time.Duration, args, reply any) error {
	header, err := remoteAgentsWindowsHeader(script, args)
	if err != nil {
		return err
	}
	result, err := remoteAgentsWindowsTransport(ctx, host, header, passthrough, timeout)
	if err != nil {
		return err
	}
	out := decodeReplace(result.Stdout)
	lines := splitAllLines(out)
	for i := len(lines) - 1; i >= 0; i-- {
		kind, payload, _ := strings.Cut(strings.TrimFunc(lines[i], isSpace), " ")
		if kind != "PRCOORD-OK" && kind != "PRCOORD-ERROR" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(payload)
		if err != nil || strings.ContainsAny(payload, "\r\n") || !utf8.Valid(raw) {
			return windowsAgentErrorf("unexpected reply from the host")
		}
		if kind == "PRCOORD-ERROR" {
			return &windowsAgentError{string(raw)}
		}
		if json.Unmarshal(raw, reply) != nil {
			return windowsAgentErrorf("unexpected reply from the host")
		}
		return nil
	}
	errs := remoteAgentsWindowsStderrLines(decodeReplace(result.Stderr))
	if len(errs) > 3 {
		errs = errs[len(errs)-3:]
	}
	if msg := strings.Join(errs, "; "); msg != "" {
		return &windowsAgentError{msg}
	}
	return windowsAgentErrorf("no reply from %s", host)
}

// ---- replies ----

// looseInt is an integer in a host's reply: a JSON number, a numeric
// string, a boolean, or null and absent (0). Bad marks anything else.
type looseInt struct {
	N   int64
	Bad bool
}

func (n *looseInt) UnmarshalJSON(b []byte) error {
	*n = looseInt{}
	var v any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if dec.Decode(&v) != nil {
		n.Bad = true
		return nil
	}
	switch x := v.(type) {
	case nil:
	case bool:
		if x {
			n.N = 1
		}
	case json.Number:
		if i, err := x.Int64(); err == nil {
			n.N = i
		} else if f, err := x.Float64(); err == nil && math.Abs(f) < 9.2e18 {
			n.N = int64(f)
		} else {
			n.Bad = true
		}
	case string:
		i, err := strconv.ParseInt(strings.TrimFunc(x, isSpace), 10, 64)
		n.N, n.Bad = i, err != nil
	default:
		n.Bad = true
	}
	return nil
}

// exactTrue is true only for the JSON value true.
type exactTrue bool

func (t *exactTrue) UnmarshalJSON(b []byte) error {
	*t = string(bytes.TrimSpace(b)) == "true"
	return nil
}

// truthy is false for null, false, 0, "", [] and {}.
type truthy bool

func (t *truthy) UnmarshalJSON(b []byte) error {
	switch string(bytes.TrimSpace(b)) {
	case "null", "false", "0", `""`, "[]", "{}":
		*t = false
	default:
		*t = true
	}
	return nil
}

// looseText is a scalar in a host's reply as text; null and "" are unset.
type looseText string

func (t *looseText) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*t = looseText(s)
	} else if raw := string(bytes.TrimSpace(b)); raw != "null" {
		*t = looseText(raw)
	} else {
		*t = ""
	}
	return nil
}

// windowsFacts are what the host read about a recorded pid through one
// process handle.
type windowsFacts struct {
	PID          looseInt  `json:"pid"`
	Created      looseInt  `json:"created"`
	LiveCreated  looseInt  `json:"live_created"`
	CmdlineMatch exactTrue `json:"cmdline_match"`
	OwnerMatch   exactTrue `json:"owner_match"`
}

// verified is true only for a positive recorded pid whose live process has
// the recorded start time, runs the expected script and belongs to this
// user.
func (f windowsFacts) verified() bool {
	if f.PID.Bad || f.Created.Bad || f.LiveCreated.Bad {
		return false
	}
	return f.PID.N > 0 && f.Created.N != 0 && f.LiveCreated.N == f.Created.N &&
		bool(f.CmdlineMatch) && bool(f.OwnerMatch)
}

// windowsAgent is one agent in the host's list.
type windowsAgent struct {
	windowsFacts
	Name      string    `json:"name"`
	Started   string    `json:"started"`
	RC        looseText `json:"rc"`
	Stopped   truthy    `json:"stopped"`
	Failed    string    `json:"failed"`
	Untrusted string    `json:"untrusted"`
}

// State is the agent's state for --list and --stop.
func (a windowsAgent) State() string {
	switch {
	case a.Untrusted != "":
		return fmt.Sprintf("untrusted (%s)", a.Untrusted)
	case bool(a.Stopped):
		return "stopped"
	case a.RC != "":
		return "exited " + string(a.RC)
	case a.verified():
		return "running"
	case !a.PID.Bad && a.PID.N > 0:
		return "lost" // e.g. killed outside pr-coord or by a reboot
	case a.Failed != "":
		return "failed"
	}
	return "starting"
}

// windowsAgentList is the list reply's agents: PowerShell serializes a
// one-element array as the element.
type windowsAgentList []windowsAgent

func (l *windowsAgentList) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case bytes.HasPrefix(b, []byte("[")):
		return json.Unmarshal(b, (*[]windowsAgent)(l))
	case string(b) == "null":
		*l = nil
		return nil
	}
	var one windowsAgent
	if err := json.Unmarshal(b, &one); err != nil {
		return err
	}
	*l = windowsAgentList{one}
	return nil
}

// windowsListReply is the list script's reply.
type windowsListReply struct {
	Agents windowsAgentList `json:"agents"`
	Env    string           `json:"env"`
}

// The scripts' arguments, in the order the host reads them.
type (
	windowsRootArgs struct {
		Root    string `json:"root"`
		Session string `json:"session"`
	}
	windowsTailArgs struct {
		Root  string `json:"root"`
		Name  string `json:"name"`
		Lines int    `json:"lines"`
	}
	windowsKillArgs struct {
		Root    string `json:"root"`
		Kind    string `json:"kind"`
		Name    string `json:"name"`
		PID     int64  `json:"pid"`
		Created int64  `json:"created"`
	}
	windowsEnvPrepareArgs struct {
		Root    string `json:"root"`
		Session string `json:"session"`
		Holder  string `json:"holder"`
	}
	windowsStartArgs struct {
		Root    string            `json:"root"`
		Name    string            `json:"name"`
		Session string            `json:"session"`
		Files   map[string]string `json:"files"`
	}
	// windowsLaunch is an agent directory's launch.json, read by run.ps1.
	windowsLaunch struct {
		Cwd     string   `json:"cwd"`
		Command []string `json:"command"`
		Working []string `json:"working"`
		// run.ps1 appends the exit summary, then DoneArgs.
		Done     []string `json:"done"`
		DoneArgs []string `json:"done_args"`
	}
)

// remoteAgentsWindowsKillTreeImpl is the only path to a remote kill; the
// host re-verifies the pid through the handle it terminates, and the
// wrapper's job takes its tree with it.
func remoteAgentsWindowsKillTreeImpl(ctx context.Context, host, root, kind, name string, pid, created int64) error {
	var reply struct {
		Killed looseInt `json:"killed"`
	}
	return remoteAgentsWindowsCall(ctx, host, remoteAgentsWindowsKill, false, 90*time.Second,
		windowsKillArgs{root, kind, name, pid, created}, &reply)
}

func remoteAgentsWindowsListAgents(ctx context.Context, host, root, session string) (windowsListReply, error) {
	var reply windowsListReply
	err := remoteAgentsWindowsCall(ctx, host, remoteAgentsWindowsList, false, 60*time.Second, windowsRootArgs{root, session}, &reply)
	return reply, err
}

func remoteAgentsWindowsStartAgent(ctx context.Context, host, name, prompt, session string) error {
	spec, _ := P.Host(host)
	root, err := remoteAgentsWindowsAgentRoot(host)
	if err != nil {
		return err
	}
	argv, err := remoteAgentsWindowsAgentArgv(host, name)
	if err != nil {
		return err
	}
	reporter, err := remoteAgentsWindowsReporterArgv(host, name)
	if err != nil {
		return err
	}
	if len(reporter) == 0 || spec.Checkout == "" {
		return windowsAgentErrorf("configure host checkout, remote_agents.command and remote_agents.report")
	}
	text, err := readUTF8(prompt, true)
	if err != nil {
		return err
	}
	files := map[string]string{"prompt.md": text}
	if runbook := P.Cfg.RemoteAgents.Runbook; runbook != "" {
		base := posixBase(runbook)
		if remoteAgentsWindowsLaunchFiles[base] || remoteAgentsWindowsStateFiles[base] || !remoteAgentsWindowsFileName.MatchString(base) {
			return windowsAgentErrorf("runbook filename conflicts with launch files")
		}
		if files[base], err = readUTF8(expandUser(runbook), true); err != nil {
			return err
		}
	}
	launch, err := state.Marshal(windowsLaunch{
		Cwd:      spec.Checkout,
		Command:  argv,
		Working:  append(append([]string{}, reporter...), "agent", "--machine", host, "--task", "started", name, "working"),
		Done:     append(append([]string{}, reporter...), "agent", "--task"),
		DoneArgs: []string{name, "done"},
	})
	if err != nil {
		return err
	}
	files["launch.json"] = string(launch)
	files["run.ps1"] = remoteAgentsWindowsRun
	recordAgent(name, "starting", "launching", host)
	var started struct {
		PID looseText `json:"pid"`
	}
	if err := remoteAgentsWindowsCall(ctx, host, remoteAgentsWindowsStart, false, 120*time.Second,
		windowsStartArgs{root, name, session, files}, &started); err != nil {
		recordAgent(name, "error", "remote launch failed", "")
		return err
	}
	recordAgentLaunch(name, host)
	fmt.Fprintf(app.Stdout, "started agent %s on %s (pid %s)\n", name, host, cmpOr(string(started.PID), "unknown"))
	return nil
}

func cmpOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func remoteAgentsWindowsStop(ctx context.Context, host, name, session string) error {
	root, err := remoteAgentsWindowsAgentRoot(host)
	if err != nil {
		return err
	}
	list, err := remoteAgentsWindowsListAgents(ctx, host, root, session)
	if err != nil {
		return err
	}
	var rec *windowsAgent
	for i := range list.Agents {
		if list.Agents[i].Name == name {
			rec = &list.Agents[i]
			break
		}
	}
	if rec == nil {
		return windowsAgentErrorf("no agent %s on %s", name, host)
	}
	if current := rec.State(); current != "running" || !rec.verified() {
		return windowsAgentErrorf("agent %s is not running (%s); nothing stopped", name, current)
	}
	if err := remoteAgentsWindowsKillTree(ctx, host, root, "agent", name, rec.PID.N, rec.Created.N); err != nil {
		return err
	}
	fmt.Fprintf(app.Stdout, "stopped agent %s on %s\n", name, host)
	recordAgent(name, "done", "stopped by operator", "")
	return nil
}

// remoteAgentsWindowsMain runs remote-agent or agent-env for a Windows
// host.
func remoteAgentsWindowsMain(ctx context.Context, command string, args remoteAgentArgs) error {
	hostKey := args.host
	spec, _ := P.Host(hostKey)
	session := spec.AgentEnvSession
	if session != "" && !remoteAgentsWindowsValidName(session) {
		return usagef("invalid environment session name")
	}
	if command == "agent-env" {
		return remoteAgentsWindowsEnvMain(ctx, hostKey, session, args.stop)
	}
	if args.list {
		root, err := remoteAgentsWindowsAgentRoot(hostKey)
		if err != nil {
			return err
		}
		data, err := remoteAgentsWindowsListAgents(ctx, hostKey, root, session)
		if err != nil {
			return err
		}
		for _, rec := range data.Agents {
			fmt.Fprintf(app.Stdout, "%s\t%s\t%s\n", rec.Name, rec.State(), cmpOr(rec.Started, "-"))
		}
		if session != "" {
			fmt.Fprintf(app.Stdout, "environment session %s: %s\n", session, data.Env)
		}
		return nil
	}
	name := args.name
	if name == "" || !remoteAgentsWindowsValidName(name) {
		return usagef("invalid agent name")
	}
	if args.log {
		lines := 40
		if args.lines.set {
			lines = args.lines.n
		}
		if !(1 <= lines && lines <= 10000) {
			return usagef("--lines must be between 1 and 10000")
		}
		root, err := remoteAgentsWindowsAgentRoot(hostKey)
		if err != nil {
			return err
		}
		var data struct {
			Text string `json:"text"`
		}
		if err := remoteAgentsWindowsCall(ctx, hostKey, remoteAgentsWindowsTail, false, 60*time.Second,
			windowsTailArgs{root, name, lines}, &data); err != nil {
			return err
		}
		fmt.Fprintln(app.Stdout, data.Text)
		return nil
	}
	if args.stop {
		return remoteAgentsWindowsStop(ctx, hostKey, name, session)
	}
	if !args.hasPrompt {
		return usagef("provide PROMPT_FILE, or --list, --log or --stop")
	}
	return remoteAgentsWindowsStartAgent(ctx, hostKey, name, args.prompt, session)
}

// remoteAgentsWindowsEnvMain starts the host's environment holder with the
// credential on stdin, or stops it.
func remoteAgentsWindowsEnvMain(ctx context.Context, hostKey, session string, stop bool) error {
	root, err := remoteAgentsWindowsAgentRoot(hostKey)
	if err != nil {
		return err
	}
	if session == "" {
		return usagef("configure agent_env_session for this host")
	}
	if stop {
		var holder windowsFacts
		if err := remoteAgentsWindowsCall(ctx, hostKey, remoteAgentsWindowsHolderFacts, false, 60*time.Second,
			windowsRootArgs{root, session}, &holder); err != nil {
			return err
		}
		if !holder.verified() {
			fmt.Fprintln(app.Stdout, "environment session is not running")
			return nil
		}
		if err := remoteAgentsWindowsKillTree(ctx, hostKey, root, "holder", session, holder.PID.N, holder.Created.N); err != nil {
			return err
		}
		fmt.Fprintln(app.Stdout, "environment session stopped; running agents keep their environment")
		return nil
	}
	if remoteAgentsStdinIsTTY() {
		return usagef("provide credential input on stdin")
	}
	var prepared struct {
		Running truthy `json:"running"`
	}
	if err := remoteAgentsWindowsCall(ctx, hostKey, remoteAgentsWindowsEnvPrepare, false, 60*time.Second,
		windowsEnvPrepareArgs{root, session, remoteAgentsWindowsHolder}, &prepared); err != nil {
		return err
	}
	if prepared.Running {
		fmt.Fprintln(app.Stdout, "environment holder is already running (a credential is given only"+
			" once); run agent-env --stop HOST first to replace it")
		return nil
	}
	var reply looseText
	if err := remoteAgentsWindowsCall(ctx, hostKey, remoteAgentsWindowsEnv, true, 90*time.Second,
		windowsRootArgs{root, session}, &reply); err != nil {
		return err
	}
	fmt.Fprintln(app.Stdout, string(reply))
	return nil
}

// Remote sources (NATIVE, HELPERS,
// BOOT, the RUN and HOLDER bodies and each script body).
const (
	remoteAgentsWindowsNativeSrc = `
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Security.Principal;
using Microsoft.Win32.SafeHandles;
namespace PrCoord {
public sealed class Proc : IDisposable {
    [DllImport("kernel32.dll", SetLastError = true)] static extern IntPtr OpenProcess(uint access, bool inherit, int pid);
    [DllImport("kernel32.dll")] static extern bool CloseHandle(IntPtr h);
    [DllImport("kernel32.dll")] static extern bool GetProcessTimes(IntPtr h, out long created, out long exited, out long kernel, out long user);
    [DllImport("kernel32.dll")] static extern bool TerminateProcess(IntPtr h, uint code);
    [DllImport("kernel32.dll")] static extern uint WaitForSingleObject(IntPtr h, uint ms);
    [DllImport("kernel32.dll")] static extern int GetCurrentProcessId();
    [DllImport("ntdll.dll")] static extern int NtQueryInformationProcess(IntPtr h, int cls, IntPtr buf, int len, out int ret);
    [DllImport("advapi32.dll")] static extern bool OpenProcessToken(IntPtr h, uint access, out IntPtr token);
    IntPtr handle;
    public readonly int Id;
    Proc(IntPtr h, int id) { handle = h; Id = id; }
    // QUERY_LIMITED_INFORMATION | TERMINATE | SYNCHRONIZE. While this handle is
    // open Windows does not reuse the pid, so checks and kill see one process.
    public static Proc Open(int pid) { return OpenWith(pid, 0x1000 | 0x0001 | 0x00100000); }
    // QUERY_LIMITED_INFORMATION | SYNCHRONIZE only, for checks that never kill.
    public static Proc Query(int pid) { return OpenWith(pid, 0x1000 | 0x00100000); }
    static Proc OpenWith(int pid, uint access) {
        if (pid <= 0) return null;
        IntPtr h = OpenProcess(access, false, pid);
        return h == IntPtr.Zero ? null : new Proc(h, pid);
    }
    public static Proc Self() { return Query(GetCurrentProcessId()); }
    public long Created() {
        long c, e, k, u;
        return GetProcessTimes(handle, out c, out e, out k, out u) ? c : 0;
    }
    public bool Exited() { return WaitForSingleObject(handle, 0) == 0; }
    public bool WaitExit(int ms) { return WaitForSingleObject(handle, (uint)ms) == 0; }
    public bool Terminate() { return TerminateProcess(handle, 1); }
    public string CommandLine() {
        int len = 1 << 16;
        IntPtr buf = Marshal.AllocHGlobal(len);
        try {
            int ret;
            if (NtQueryInformationProcess(handle, 60, buf, len, out ret) != 0) return null;
            int bytes = (ushort)Marshal.ReadInt16(buf);
            IntPtr text = Marshal.ReadIntPtr(buf, IntPtr.Size);
            return bytes == 0 ? "" : Marshal.PtrToStringUni(text, bytes / 2);
        } finally { Marshal.FreeHGlobal(buf); }
    }
    public string User() { return WithToken(Token.User); }
    public int Integrity() { string v = WithToken(t => Token.Integrity(t).ToString()); return v == null ? 0 : int.Parse(v); }
    string WithToken(Func<IntPtr, string> read) {
        IntPtr token;
        if (!OpenProcessToken(handle, 0x0008, out token)) return null;
        try { return read(token); } finally { CloseHandle(token); }
    }
    public void Dispose() {
        if (handle != IntPtr.Zero) { CloseHandle(handle); handle = IntPtr.Zero; }
    }
}
public static class Token {
    [DllImport("advapi32.dll")] static extern bool GetTokenInformation(IntPtr token, int cls, IntPtr buf, int len, out int ret);
    [DllImport("advapi32.dll")] static extern IntPtr GetSidSubAuthority(IntPtr sid, uint n);
    [DllImport("advapi32.dll")] static extern IntPtr GetSidSubAuthorityCount(IntPtr sid);
    static IntPtr Info(IntPtr token, int cls) {
        int need;
        GetTokenInformation(token, cls, IntPtr.Zero, 0, out need);
        if (need <= 0) return IntPtr.Zero;
        IntPtr buf = Marshal.AllocHGlobal(need);
        if (GetTokenInformation(token, cls, buf, need, out need)) return buf;
        Marshal.FreeHGlobal(buf);
        return IntPtr.Zero;
    }
    public static string User(IntPtr token) {
        IntPtr buf = Info(token, 1);
        if (buf == IntPtr.Zero) return null;
        try { return new SecurityIdentifier(Marshal.ReadIntPtr(buf)).Value; }
        finally { Marshal.FreeHGlobal(buf); }
    }
    public static int Integrity(IntPtr token) {
        IntPtr buf = Info(token, 25);
        if (buf == IntPtr.Zero) return 0;
        try {
            IntPtr sid = Marshal.ReadIntPtr(buf);
            int n = Marshal.ReadByte(GetSidSubAuthorityCount(sid));
            return Marshal.ReadInt32(GetSidSubAuthority(sid, (uint)(n - 1)));
        } finally { Marshal.FreeHGlobal(buf); }
    }
}
public static class Job {
    [StructLayout(LayoutKind.Sequential)] struct Basic {
        public long a; public long b; public uint LimitFlags; public UIntPtr c; public UIntPtr d;
        public uint e; public UIntPtr f; public uint g; public uint h;
    }
    [StructLayout(LayoutKind.Sequential)] struct Io { public ulong a, b, c, d, e, f; }
    [StructLayout(LayoutKind.Sequential)] struct Extended { public Basic Basic; public Io Io; public UIntPtr a, b, c, d; }
    [DllImport("kernel32.dll", SetLastError = true)] static extern IntPtr CreateJobObjectW(IntPtr sa, IntPtr name);
    [DllImport("kernel32.dll", SetLastError = true)] static extern bool SetInformationJobObject(IntPtr job, int cls, ref Extended info, int size);
    [DllImport("kernel32.dll", SetLastError = true)] static extern bool AssignProcessToJobObject(IntPtr job, IntPtr process);
    [DllImport("kernel32.dll")] static extern IntPtr GetCurrentProcess();
    static IntPtr held;
    // Puts this process, and everything it starts, in an unnamed job that is
    // killed when its only handle (held here, not inheritable) closes: when
    // this process exits or is terminated.
    public static void ContainSelf() {
        IntPtr job = CreateJobObjectW(IntPtr.Zero, IntPtr.Zero);
        if (job == IntPtr.Zero) throw new Win32Exception();
        Extended info = new Extended();
        info.Basic.LimitFlags = 0x2000;
        if (!SetInformationJobObject(job, 9, ref info, Marshal.SizeOf(typeof(Extended)))) throw new Win32Exception();
        if (!AssignProcessToJobObject(job, GetCurrentProcess())) throw new Win32Exception();
        held = job;
    }
}
public static class Pipe {
    [DllImport("kernel32.dll")] static extern bool GetNamedPipeServerProcessId(SafePipeHandle pipe, out uint pid);
    [DllImport("kernel32.dll")] static extern bool GetNamedPipeClientProcessId(SafePipeHandle pipe, out uint pid);
    public static int Server(SafePipeHandle p) { uint id; return GetNamedPipeServerProcessId(p, out id) ? (int)id : 0; }
    public static int Client(SafePipeHandle p) { uint id; return GetNamedPipeClientProcessId(p, out id) ? (int)id : 0; }
    [DllImport("kernel32.dll", CharSet = CharSet.Unicode)] static extern bool GetNamedPipeClientComputerNameW(SafePipeHandle pipe, System.Text.StringBuilder name, uint len);
    // A local client has no computer name (ERROR_PIPE_LOCAL); an SMB client does.
    public static bool Remote(SafePipeHandle p) { return GetNamedPipeClientComputerNameW(p, new System.Text.StringBuilder(256), 512); }
    [DllImport("advapi32.dll", SetLastError = true)] static extern bool ImpersonateNamedPipeClient(SafePipeHandle pipe);
    [DllImport("advapi32.dll")] static extern bool RevertToSelf();
    [DllImport("advapi32.dll", SetLastError = true)] static extern bool OpenThreadToken(IntPtr thread, uint access, bool asSelf, out IntPtr token);
    [DllImport("kernel32.dll")] static extern IntPtr GetCurrentThread();
    [DllImport("kernel32.dll")] static extern bool CloseHandle(IntPtr h);
    // The connected client's own token (user and integrity), read by
    // impersonating it after a message was read; no pid is involved.
    public static bool ClientIs(SafePipeHandle p, string user, int minIntegrity) {
        if (!ImpersonateNamedPipeClient(p)) return false;
        IntPtr token = IntPtr.Zero;
        try {
            if (!OpenThreadToken(GetCurrentThread(), 0x0008, true, out token)) return false;
        } finally {
            if (!RevertToSelf()) Environment.FailFast("RevertToSelf failed");
        }
        try { return Token.User(token) == user && Token.Integrity(token) >= minIntegrity; }
        finally { CloseHandle(token); }
    }
}
public static class Dir {
    [StructLayout(LayoutKind.Sequential)] struct SA { public int Length; public IntPtr Descriptor; public bool Inherit; }
    [DllImport("advapi32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
    static extern bool ConvertStringSecurityDescriptorToSecurityDescriptorW(string sddl, int rev, out IntPtr sd, IntPtr size);
    [DllImport("advapi32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
    static extern bool ConvertSecurityDescriptorToStringSecurityDescriptorW(IntPtr sd, int rev, int info, out IntPtr text, IntPtr size);
    [DllImport("advapi32.dll", CharSet = CharSet.Unicode)]
    static extern int GetNamedSecurityInfoW(string name, int type, int info, IntPtr o, IntPtr g, IntPtr d, IntPtr s, out IntPtr sd);
    [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)] static extern bool CreateDirectoryW(string path, ref SA sa);
    [DllImport("kernel32.dll")] static extern IntPtr LocalFree(IntPtr p);
    // Owner this user; only this user, SYSTEM and Administrators; no inherited
    // entries; High mandatory label with no-write-up and no-read-up.
    public static string PrivateSddl(string user) {
        return "O:" + user + "D:P(A;OICI;FA;;;" + user + ")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)S:(ML;OICI;NWNR;;;HI)";
    }
    // Creates the directory with that descriptor in one call; false if it exists.
    public static bool Create(string path, string user) {
        IntPtr sd;
        if (!ConvertStringSecurityDescriptorToSecurityDescriptorW(PrivateSddl(user), 1, out sd, IntPtr.Zero)) throw new Win32Exception();
        try {
            SA sa = new SA();
            sa.Length = Marshal.SizeOf(typeof(SA));
            sa.Descriptor = sd;
            if (CreateDirectoryW(path, ref sa)) return true;
            int err = Marshal.GetLastWin32Error();
            if (err == 183) return false;
            throw new Win32Exception(err);
        } finally { LocalFree(sd); }
    }
    // Owner, DACL and mandatory label as SDDL.
    public static string Sddl(string path) {
        IntPtr sd;
        int info = 0x1 | 0x4 | 0x10;
        int err = GetNamedSecurityInfoW(path, 1, info, IntPtr.Zero, IntPtr.Zero, IntPtr.Zero, IntPtr.Zero, out sd);
        if (err != 0) throw new Win32Exception(err);
        try {
            IntPtr text;
            if (!ConvertSecurityDescriptorToStringSecurityDescriptorW(sd, 1, info, out text, IntPtr.Zero)) throw new Win32Exception();
            try { return Marshal.PtrToStringUni(text); } finally { LocalFree(text); }
        } finally { LocalFree(sd); }
    }
}
}
`

	remoteAgentsWindowsHelpersSrc = `
$ProgressPreference = 'SilentlyContinue'
$utf8 = New-Object Text.UTF8Encoding $false
if (-not ('PrCoord.Proc' -as [type])) { Add-Type -TypeDefinition $native }
$me = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
$trusted = @($me, 'S-1-5-18', 'S-1-5-32-544')
function Test-Name([string]$n) {
    if ($n -cnotmatch '\A[A-Za-z0-9][A-Za-z0-9_-]{0,63}\z' -or
        $n -match '\A(CON|PRN|AUX|NUL|COM[0-9]|LPT[0-9])\z') { Fail 'invalid agent name' }
}
function Resolve-Root([string]$r) {
    if ($r -cnotmatch '\A(~[\\/]|[A-Za-z]:[\\/])[A-Za-z0-9 _.\\/-]*\z' -or
        $r -match '(\A|[\\/])\.\.([\\/]|\z)') { Fail 'invalid agent root' }
    if ($r -match '\A~[\\/]') { $r = Join-Path $HOME $r.Substring(2) }
    $r.TrimEnd('\', '/')
}
# Why a directory may not be trusted, or $null: a junction or link, an owner
# or an allowed ACL entry outside this user, SYSTEM and Administrators, or no
# High integrity label (so a non-elevated process could write into it).
function Test-Private([string]$path) {
    $item = Get-Item -LiteralPath $path -Force -ErrorAction SilentlyContinue
    if (-not $item -or -not $item.PSIsContainer) { return 'is not a directory' }
    if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) { return 'is a junction or link' }
    $sddl = [PrCoord.Dir]::Sddl($path)
    $sd = New-Object Security.AccessControl.RawSecurityDescriptor $sddl
    if ($trusted -notcontains $sd.Owner.Value) { return 'is owned by another account' }
    if ($null -eq $sd.DiscretionaryAcl) { return 'has no access list' }
    foreach ($ace in $sd.DiscretionaryAcl) {
        if ($ace -isnot [Security.AccessControl.CommonAce]) { return 'has an unexpected access entry' }
        if ($ace.AceQualifier -ne 'AccessDenied' -and $trusted -notcontains $ace.SecurityIdentifier.Value) {
            return 'grants access to another account'
        }
    }
    if ($sddl -cnotmatch '\(ML;[A-Z]*;(?=[A-Z]*NW)(?=[A-Z]*NR)[A-Z]+;;;(HI|SI)\)') { return 'lacks the High integrity label' }
    $null
}
function Assert-Private([string]$path, [string]$what) {
    $why = Test-Private $path
    if ($why) { Fail ($what + ' ' + $path + ' ' + $why + '; refusing to use it') }
}
# Creates a private directory atomically if missing, then checks it.
function Use-Private([string]$path, [string]$what) {
    if (-not (Test-Path -LiteralPath $path)) { [void][PrCoord.Dir]::Create($path, $me) }
    Assert-Private $path $what
}
# The root may not sit under a junction or link anywhere up its parent chain.
function Assert-NoLinkAbove([string]$root) {
    $p = Split-Path -Parent $root
    while ($p) {
        $item = Get-Item -LiteralPath $p -Force -ErrorAction SilentlyContinue
        if ($item -and ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
            Fail ('agent root ' + $root + ' is under a junction or link (' + $p + '); refusing to use it')
        }
        $p = Split-Path -Parent $p
    }
}
function Open-Root([string]$value, [bool]$create) {
    $root = Resolve-Root $value
    Assert-NoLinkAbove $root
    if (-not (Test-Path -LiteralPath $root)) {
        if (-not $create) { return $null }
        $parent = Split-Path -Parent $root
        if ($parent) { [void][IO.Directory]::CreateDirectory($parent) }
    }
    Use-Private $root 'agent root'
    $root
}
function Read-Json([string]$path) {
    if (-not (Test-Path -LiteralPath $path)) { return $null }
    try { [IO.File]::ReadAllText($path, $utf8) | ConvertFrom-Json } catch { $null }
}
function Write-Text([string]$path, [string]$text) {
    $tmp = $path + '.tmp'
    [IO.File]::WriteAllText($tmp, $text, $utf8)
    Move-Item -LiteralPath $tmp -Destination $path -Force
}
function Test-Script($proc, [string]$script) {
    $line = $proc.CommandLine()
    [bool]($line -and $line.ToLowerInvariant().Contains(('"' + $script + '"').ToLowerInvariant()))
}
# Facts about a recorded pid, all read through one process handle: its start
# time, whether it runs the expected script, and whether it is this user's.
function Get-Facts($rec, [string]$script) {
    $id = 0; $created = [int64]0
    if ($rec) { try { $id = [int]$rec.pid; $created = [int64]$rec.created } catch {} }
    $facts = [ordered]@{ pid = $id; created = $created; live_created = [int64]0; cmdline_match = $false; owner_match = $false }
    $proc = [PrCoord.Proc]::Query($id)
    if ($proc) {
        try {
            if (-not $proc.Exited()) {
                $facts.live_created = $proc.Created()
                $facts.cmdline_match = Test-Script $proc $script
                $facts.owner_match = ($proc.User() -eq $me)
            }
        } finally { $proc.Dispose() }
    }
    $facts
}
function Test-Verified($f) {
    $f.pid -gt 0 -and $f.created -ne 0 -and $f.live_created -eq $f.created -and $f.cmdline_match -and $f.owner_match
}
function Get-Holder([string]$root, [string]$session) {
    $dir = Join-Path $root ('.env-' + $session)
    if (Test-Private $dir) { return $null }
    $f = Get-Facts (Read-Json (Join-Path $dir 'holder-pid.json')) (Join-Path $dir 'holder.ps1')
    if (Test-Verified $f) { $f } else { $null }
}
function Start-Detached([string]$script, [string]$cwd) {
    $line = '"' + (Join-Path $PSHOME 'powershell.exe') + '" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "' + $script + '"'
    $r = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{ CommandLine = $line; CurrentDirectory = $cwd }
    if ($r.ReturnValue -ne 0) { Fail ('process creation failed: ' + $r.ReturnValue) }
}
# Connect to the verified holder's pipe; the pipe server must be that very
# process (pid, start time and user, read through one handle).
function Connect-Holder([string]$session, $holder) {
    $client = New-Object IO.Pipes.NamedPipeClientStream('.', ('pr-coord-env-' + $session), 'InOut')
    $deadline = (Get-Date).AddSeconds(10)
    while ($true) {
        try { $client.Connect(1000); break } catch {
            if ((Get-Date) -gt $deadline) { $client.Dispose(); Fail 'environment session is not answering' }
            Start-Sleep -Milliseconds 300
        }
    }
    $server = [PrCoord.Proc]::Query([PrCoord.Pipe]::Server($client.SafePipeHandle))
    if (-not $server) { $client.Dispose(); Fail 'environment pipe server is gone' }
    try {
        if ($server.Id -ne $holder.pid -or $server.Created() -ne $holder.created -or $server.User() -ne $me) {
            $client.Dispose(); Fail 'environment pipe is not served by the recorded holder'
        }
    } finally { $server.Dispose() }
    $client
}
function Send-Holder([string]$session, $holder, [string]$line) {
    $client = Connect-Holder $session $holder
    try {
        $w = New-Object IO.StreamWriter($client, $utf8); $w.AutoFlush = $true
        $r = New-Object IO.StreamReader($client, $utf8)
        $w.WriteLine($line)
        $r.ReadLine()
    } finally { $client.Dispose() }
}
`

	remoteAgentsWindowsBootSrc = `
$ErrorActionPreference = 'Stop'
$enc = New-Object Text.UTF8Encoding $false
function Out-Ok($o) {
    $j = ConvertTo-Json -InputObject $o -Compress -Depth 6
    [Console]::Out.WriteLine('PRCOORD-OK ' + [Convert]::ToBase64String($enc.GetBytes($j)))
}
function Fail([string]$m) {
    [Console]::Out.WriteLine('PRCOORD-ERROR ' + [Convert]::ToBase64String($enc.GetBytes($m)))
    [Environment]::Exit(1)
}
try {
    $h = $enc.GetString([Convert]::FromBase64String([Console]::In.ReadLine())) | ConvertFrom-Json
    & ([ScriptBlock]::Create($h.script)) $h.args
} catch { Fail $_.Exception.Message }
`

	remoteAgentsWindowsRunBodySrc = `
$utf8 = New-Object Text.UTF8Encoding $false
$dir = $PSScriptRoot
# One wrapper per agent directory: hold run.lock for this process's lifetime.
try { $runLock = [IO.File]::Open((Join-Path $dir 'run.lock'), 'OpenOrCreate', 'ReadWrite', 'None') } catch { exit 1 }
function Write-Text([string]$name, [string]$text) {
    $tmp = Join-Path $dir ('.' + $name + '.tmp')
    [IO.File]::WriteAllText($tmp, $text, $utf8)
    Move-Item -LiteralPath $tmp -Destination (Join-Path $dir $name) -Force
}
function Stamp { (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ') }
try {
    Add-Type -TypeDefinition $native
    [PrCoord.Job]::ContainSelf()
} catch {
    Write-Text 'failed.json' (ConvertTo-Json -Compress -InputObject ([ordered]@{
        at = (Stamp); reason = ('wrapper setup failed: ' + $_.Exception.Message) }))
    exit 1
}
$self = [PrCoord.Proc]::Self()
Write-Text 'pid.json' (ConvertTo-Json -Compress -InputObject ([ordered]@{
    pid = $self.Id; created = $self.Created(); started = (Stamp) }))
$log = Join-Path $dir 'output.log'
$prompt = Join-Path $dir 'prompt.md'
$spec = [IO.File]::ReadAllText((Join-Path $dir 'launch.json'), $utf8) | ConvertFrom-Json
function Quote-Arg([string]$s) {
    if ($s -match '["%!^&|<>\r\n]') { throw 'argument contains a cmd.exe metacharacter' }
    if ($s -ne '' -and $s -notmatch '\s') { return $s }
    '"' + ($s -replace '(\\+)\z', '$1$1') + '"'
}
# PATH lookup only, never the working directory (the checkout).
function Resolve-Exe([string]$name) {
    if ([IO.Path]::IsPathRooted($name)) { return $name }
    $c = Get-Command -CommandType Application -Name $name -ErrorAction SilentlyContinue | Select-Object -First 1
    if (-not $c) { throw ('not found on PATH: ' + $name) }
    $c.Source
}
# Reporter runs inside the job; it never delays the agent start, and the end
# report gets $wait ms before the job (and with it the reporter) closes.
function Start-Report($argv, [string[]]$extra, [int]$wait) {
    $a = @(@($argv) + $extra)
    if (-not $argv -or $a.Count -eq 0) { return }
    try {
        $psi = New-Object Diagnostics.ProcessStartInfo
        $psi.FileName = Resolve-Exe $a[0]
        if ($a.Count -gt 1) { $psi.Arguments = (@($a[1..($a.Count - 1)]) | ForEach-Object { Quote-Arg $_ }) -join ' ' }
        $psi.UseShellExecute = $false
        $psi.CreateNoWindow = $true
        $psi.WorkingDirectory = $dir
        $p = [Diagnostics.Process]::Start($psi)
        if ($wait -gt 0) { [void]$p.WaitForExit($wait) }
    } catch {}
}
Start-Report $spec.working @() 0
$rc = 1
try {
    $argv = @($spec.command | ForEach-Object { $_.Replace('{prompt_file}', $prompt) })
    $argv[0] = Resolve-Exe $argv[0]
    $line = ($argv | ForEach-Object { Quote-Arg $_ }) -join ' '
    $psi = New-Object Diagnostics.ProcessStartInfo
    $psi.FileName = Join-Path $env:SystemRoot 'System32\cmd.exe'
    $psi.Arguments = '/d /s /c "' + $line + ' < "' + $prompt + '" > "' + $log + '" 2>&1"'
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    $psi.WorkingDirectory = $spec.cwd
    $p = [Diagnostics.Process]::Start($psi)
    $p.WaitForExit()
    $rc = $p.ExitCode
} catch {
    [IO.File]::AppendAllText($log, ('wrapper error: ' + $_.Exception.Message + "` + "`" + `r` + "`" + `n"), $utf8)
}
[IO.File]::AppendAllText($log, ('EXIT ' + $rc + "` + "`" + `r` + "`" + `n"), $utf8)
Write-Text 'exit.code' ([string]$rc)
Start-Report $spec.done (@(('remote agent exited ' + $rc + '; log ' + $log + ' on ' + $env:COMPUTERNAME)) + @($spec.done_args)) 30000
exit $rc
`

	remoteAgentsWindowsHolderTailSrc = `
$cfg = [IO.File]::ReadAllText((Join-Path $dir 'holder.json'), $utf8) | ConvertFrom-Json
$root = $cfg.root
$sec = New-Object IO.Pipes.PipeSecurity
$sec.AddAccessRule((New-Object IO.Pipes.PipeAccessRule(
    (New-Object Security.Principal.SecurityIdentifier $me), 'FullControl', 'Allow')))
$pipeName = 'pr-coord-env-' + $cfg.session
function New-Server {
    try { New-Object IO.Pipes.NamedPipeServerStream($pipeName, 'InOut', 1, 'Byte', 'None', 4096, 4096, $sec) }
    catch { Fail ('pipe name unavailable: ' + $_.Exception.Message) }
}
# Only local clients of this user at High integrity, judged by the client's
# own token through impersonation (SSH logons are network logons, so the
# NETWORK group cannot be denied; SMB clients are refused here).
function Test-Client($server) {
    if ([PrCoord.Pipe]::Remote($server.SafePipeHandle)) { return $false }
    [PrCoord.Pipe]::ClientIs($server.SafePipeHandle, $me, 0x3000)
}
$server = New-Server
$self = [PrCoord.Proc]::Self()
Write-Text (Join-Path $dir 'holder-pid.json') (ConvertTo-Json -Compress -InputObject ([ordered]@{
    pid = $self.Id; created = $self.Created() }))
$held = $false
while ($true) {
    if (-not $server) { $server = New-Server }
    try {
        $server.WaitForConnection()
        $w = New-Object IO.StreamWriter($server, $utf8); $w.AutoFlush = $true
        $r = New-Object IO.StreamReader($server, $utf8)
        $line = $r.ReadLine()  # impersonation needs a message read first
        if (-not (Test-Client $server)) { $line = $null; $w.WriteLine('denied'); continue }
        if ($line -cmatch '\Acredential ([A-Za-z0-9_-]+)\z') {
            if ($held) { $w.WriteLine('already-held') } else {
                [Environment]::SetEnvironmentVariable('GH_TOKEN', $Matches[1], 'Process')
                [Environment]::SetEnvironmentVariable('COPILOT_GITHUB_TOKEN', $Matches[1], 'Process')
                $held = $true
                $w.WriteLine('ok')
            }
            $Matches.Clear(); $line = $null
        } elseif ($line -cmatch '\Alaunch ([A-Za-z0-9][A-Za-z0-9_-]{0,63})\z') {
            $agent = Join-Path $root $Matches[1]
            $script = Join-Path $agent 'run.ps1'
            if (-not $held) { $w.WriteLine('no-credential') }
            elseif ((Test-Private $root) -or (Test-Private $agent) -or -not (Test-Path -LiteralPath $script)) { $w.WriteLine('untrusted') }
            else {
                $psi = New-Object Diagnostics.ProcessStartInfo
                $psi.FileName = Join-Path $PSHOME 'powershell.exe'
                $psi.Arguments = '-NoProfile -NonInteractive -ExecutionPolicy Bypass -File "' + $script + '"'
                $psi.UseShellExecute = $false; $psi.CreateNoWindow = $true; $psi.WorkingDirectory = $agent
                $w.WriteLine('started ' + [Diagnostics.Process]::Start($psi).Id)
            }
        } elseif ($line -eq 'ping') { $w.WriteLine('pong') } else { $w.WriteLine('invalid') }
    } catch {
    } finally { $server.Dispose(); $server = $null }
}
`

	remoteAgentsWindowsHolderHeadSrc = `
$dir = $PSScriptRoot
try { $holderLock = [IO.File]::Open((Join-Path $dir 'holder.lock'), 'OpenOrCreate', 'ReadWrite', 'None') } catch { exit 1 }
function Fail([string]$m) {
    [IO.File]::WriteAllText((Join-Path $dir 'holder-error.txt'), $m)
    exit 1
}
`

	remoteAgentsWindowsStartBodySrc = `
Test-Name $A.name
$root = Open-Root $A.root $true
$holder = $null
if ($A.session) {
    Test-Name $A.session
    $holder = Get-Holder $root $A.session
    if (-not $holder) { Fail 'required environment session is not running' }
}
$dir = Join-Path $root $A.name
Use-Private $dir 'agent folder'
try { $startLock = [IO.File]::Open((Join-Path $dir 'start.lock'), 'OpenOrCreate', 'ReadWrite', 'None') }
catch { Fail 'another start of this agent is in progress' }
try { ([IO.File]::Open((Join-Path $dir 'run.lock'), 'OpenOrCreate', 'ReadWrite', 'None')).Dispose() }
catch { Fail 'agent is already running' }
if (Test-Verified (Get-Facts (Read-Json (Join-Path $dir 'pid.json')) (Join-Path $dir 'run.ps1'))) { Fail 'agent is already running' }
$log = Join-Path $dir 'output.log'
if (Test-Path -LiteralPath $log) { Move-Item -LiteralPath $log -Destination (Join-Path $dir 'output.1.log') -Force }
foreach ($old in @('exit.code', 'pid.json', 'stopped.json', 'failed.json')) {
    Remove-Item -LiteralPath (Join-Path $dir $old) -Force -ErrorAction SilentlyContinue
}
foreach ($p in $A.files.PSObject.Properties) {
    if ($p.Name -cnotmatch '\A[A-Za-z0-9][A-Za-z0-9_.-]{0,99}\z') { Fail 'invalid launch file name' }
    Write-Text (Join-Path $dir $p.Name) ([string]$p.Value)
}
function Fail-Start([string]$m) {
    if (-not (Test-Path -LiteralPath (Join-Path $dir 'failed.json'))) {
        Write-Text (Join-Path $dir 'failed.json') (ConvertTo-Json -Compress -InputObject ([ordered]@{
            at = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ'); reason = $m }))
    }
    Fail $m
}
$script = Join-Path $dir 'run.ps1'
try {
    if ($holder) {
        $reply = Send-Holder $A.session $holder ('launch ' + $A.name)
        if ($reply -notlike 'started *') { Fail-Start ('environment session refused the launch: ' + $reply) }
    } else {
        Start-Detached $script $dir
    }
} catch { Fail-Start $_.Exception.Message }
$deadline = (Get-Date).AddSeconds(30)
while (-not (Test-Path -LiteralPath (Join-Path $dir 'pid.json'))) {
    $failed = Read-Json (Join-Path $dir 'failed.json')
    if ($failed) { Fail ('agent wrapper failed: ' + $failed.reason) }
    if ((Get-Date) -gt $deadline) { Fail-Start 'agent wrapper did not start' }
    Start-Sleep -Milliseconds 200
}
Out-Ok (Read-Json (Join-Path $dir 'pid.json'))
`

	remoteAgentsWindowsListBodySrc = `
$root = Open-Root $A.root $false
$agents = [Collections.Generic.List[object]]::new()
if ($root) {
    foreach ($d in Get-ChildItem -LiteralPath $root -Directory -Force) {
        if ($d.Name -cnotmatch '\A[A-Za-z0-9][A-Za-z0-9_-]{0,63}\z') { continue }
        $why = Test-Private $d.FullName
        if ($why) { [void]$agents.Add([pscustomobject]@{ name = $d.Name; untrusted = $why }); continue }
        if (-not (Test-Path -LiteralPath (Join-Path $d.FullName 'launch.json'))) { continue }
        $stopped = Test-Path -LiteralPath (Join-Path $d.FullName 'stopped.json')
        $rcFile = Join-Path $d.FullName 'exit.code'
        $rc = if (Test-Path -LiteralPath $rcFile) { ([IO.File]::ReadAllText($rcFile)).Trim() } else { $null }
        $rec = Read-Json (Join-Path $d.FullName 'pid.json')
        if ($stopped -or -not [string]::IsNullOrEmpty($rc)) {
            $f = [ordered]@{ pid = 0; created = [int64]0; live_created = [int64]0; cmdline_match = $false; owner_match = $false }
        } else {
            $f = Get-Facts $rec (Join-Path $d.FullName 'run.ps1')
        }
        $failed = Read-Json (Join-Path $d.FullName 'failed.json')
        $f['name'] = $d.Name
        $f['started'] = if ($rec) { [string]$rec.started } else { '' }
        $f['rc'] = $rc
        $f['stopped'] = $stopped
        $f['failed'] = if ($failed) { [string]$failed.reason } else { $null }
        [void]$agents.Add([pscustomobject]$f)
    }
}
$envState = ''
if ($A.session) {
    Test-Name $A.session
    $envState = if ($root -and (Get-Holder $root $A.session)) { 'running' } else { 'not running' }
}
Out-Ok ([ordered]@{ agents = @($agents.ToArray()); env = $envState })
`

	remoteAgentsWindowsTailBodySrc = `
Test-Name $A.name
$root = Open-Root $A.root $false
if (-not $root) { Fail 'no agents on this host' }
$dir = Join-Path $root $A.name
Assert-Private $dir 'agent folder'
$log = Join-Path $dir 'output.log'
if (-not (Test-Path -LiteralPath $log)) { Fail 'no log for this agent' }
$text = (Get-Content -LiteralPath $log -Tail ([int]$A.lines) -Encoding UTF8) -join "` + "`" + `n"
Out-Ok ([ordered]@{ text = $text })
`

	remoteAgentsWindowsKillBodySrc = `
Test-Name $A.name
$expectPid = [int]$A.pid; $expectCreated = [int64]$A.created
if ($expectPid -le 0 -or $expectCreated -eq 0) { Fail 'refusing to stop: no verified process recorded' }
$root = Open-Root $A.root $false
if (-not $root) { Fail 'no agents on this host' }
if ($A.kind -eq 'agent') {
    $dir = Join-Path $root $A.name; $recFile = Join-Path $dir 'pid.json'; $script = Join-Path $dir 'run.ps1'
} elseif ($A.kind -eq 'holder') {
    $dir = Join-Path $root ('.env-' + $A.name); $recFile = Join-Path $dir 'holder-pid.json'; $script = Join-Path $dir 'holder.ps1'
} else { Fail 'invalid kill kind' }
Assert-Private $dir 'folder'
$rec = Read-Json $recFile
if (-not $rec -or [int]$rec.pid -ne $expectPid -or [int64]$rec.created -ne $expectCreated) {
    Fail 'refusing to stop: the record changed'
}
$proc = [PrCoord.Proc]::Open($expectPid)
if (-not $proc) { Fail 'process already exited; nothing stopped' }
try {
    if ($proc.Exited()) { Fail 'process already exited; nothing stopped' }
    if ($proc.Created() -ne $expectCreated -or -not (Test-Script $proc $script) -or $proc.User() -ne $me) {
        Fail 'refusing to stop: the recorded process is not verified as this agent'
    }
    if (-not $proc.Terminate()) { Fail 'could not terminate the process' }
    [void]$proc.WaitExit(10000)
} finally { $proc.Dispose() }
if ($A.kind -eq 'agent') {
    Write-Text (Join-Path $dir 'stopped.json') (ConvertTo-Json -Compress -InputObject ([ordered]@{
        at = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ'); pid = $expectPid }))
}
Out-Ok ([ordered]@{ killed = $expectPid })
`

	remoteAgentsWindowsEnvPrepareBodySrc = `
Test-Name $A.session
$root = Open-Root $A.root $true
if (Get-Holder $root $A.session) { Out-Ok ([ordered]@{ running = $true }); return }
$dir = Join-Path $root ('.env-' + $A.session)
Use-Private $dir 'environment folder'
foreach ($old in @('holder-pid.json', 'holder-error.txt')) {
    Remove-Item -LiteralPath (Join-Path $dir $old) -Force -ErrorAction SilentlyContinue
}
Write-Text (Join-Path $dir 'holder.json') (ConvertTo-Json -Compress -InputObject ([ordered]@{ root = $root; session = $A.session }))
Write-Text (Join-Path $dir 'holder.ps1') ([string]$A.holder)
Out-Ok ([ordered]@{ running = $false })
`

	remoteAgentsWindowsEnvBodySrc = `
Test-Name $A.session
$root = Open-Root $A.root $false
if (-not $root) { Fail 'agent root missing' }
if (Get-Holder $root $A.session) { Fail 'environment holder is already running; stop it with agent-env --stop to replace its credential' }
$token = [Console]::In.ReadLine()
if (-not $token -or $token -cnotmatch '\A[A-Za-z0-9_-]+\z') { Fail 'invalid credential input' }
$dir = Join-Path $root ('.env-' + $A.session)
Assert-Private $dir 'environment folder'
Start-Detached (Join-Path $dir 'holder.ps1') $dir
$deadline = (Get-Date).AddSeconds(30)
$holder = $null
while (-not $holder) {
    $err = Join-Path $dir 'holder-error.txt'
    if (Test-Path -LiteralPath $err) { Fail ('environment holder failed: ' + [IO.File]::ReadAllText($err)) }
    if ((Get-Date) -gt $deadline) { Fail 'environment holder did not start' }
    Start-Sleep -Milliseconds 200
    $holder = Get-Holder $root $A.session
}
# The credential only passes through .NET method calls, never a cmdlet or
# function parameter that module logging could record.
$client = Connect-Holder $A.session $holder
try {
    $w = New-Object IO.StreamWriter($client, $utf8); $w.AutoFlush = $true
    $r = New-Object IO.StreamReader($client, $utf8)
    $w.Write('credential '); $w.WriteLine($token)
    $token = $null
    $reply = $r.ReadLine()
} finally { $client.Dispose() }
if ($reply -ne 'ok') { Fail ('environment holder did not accept the credential: ' + $reply) }
Out-Ok 'environment session started'
`

	remoteAgentsWindowsHolderFactsBodySrc = `
Test-Name $A.session
$root = Open-Root $A.root $false
if (-not $root) { Out-Ok ([ordered]@{ pid = 0 }); return }
$dir = Join-Path $root ('.env-' + $A.session)
if (Test-Private $dir) { Out-Ok ([ordered]@{ pid = 0 }); return }
Out-Ok (Get-Facts (Read-Json (Join-Path $dir 'holder-pid.json')) (Join-Path $dir 'holder.ps1'))
`
)
