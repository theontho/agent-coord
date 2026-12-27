package prcoord

// Remote test runs (rt) and certification on configured hosts (cert,
// cert-pr): commands on hosts over ssh, host admission and reservations,
// certification logs and retry records, and the routed certification that
// certifies each layer the ready router requires on a mapped host.

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// remoteRtNotAdmitted is the exit status of rt --admit-now when the host
// declines the run.
const remoteRtNotAdmitted = 75

// remoteCertWaitLogInterval is how often a routed certification waiting
// for a busy host says so.
const remoteCertWaitLogInterval = 180 * time.Second

func init() {
	registerCommand("rt", remoteRtMain)
	registerCommand("cert", remoteCertMain)
	registerCommand("cert-pr", remoteCertPrMain)
}

// Seams the tests replace.
var (
	remoteCheckCertPlan    = remoteCheckCertPlanImpl
	remoteTryAdmitCertHost = remoteTryAdmitCertHostImpl
)

// shortSHA is a commit ID's first nine characters.
func shortSHA(sha string) string { return sha[:min(9, len(sha))] }

// ---- commands on hosts ----

var remotePSQuote = regexp.MustCompile("(['‘’‚‛])")

// remotePS quotes one PowerShell argument. PowerShell also ends a
// single-quoted string at U+2018..U+201B.
func remotePS(arg string) string {
	return "'" + remotePSQuote.ReplaceAllString(arg, "$1$1") + "'"
}

// hostCommand returns the argv that runs argv on host in dir ("" for the
// login directory) and the local directory to start it in: an ssh command
// for a host with ssh, else argv itself in dir (default: the checkout). A
// Windows host runs it through PowerShell; there, argv
// "powershell-script SCRIPT ARGS..." runs SCRIPT with ARGS.
func hostCommand(host string, argv []string, dir string) ([]string, string, error) {
	spec, ok := P.Host(host)
	if !ok {
		return nil, "", fmt.Errorf("unknown host %q", host)
	}
	if len(argv) == 0 {
		return nil, "", errors.New("empty command")
	}
	ssh := P.SSH(host)
	if ssh == nil {
		if dir == "" {
			return argv, P.Checkout, nil
		}
		return argv, expandUser(dir), nil
	}
	if spec.Windows {
		script := "$ErrorActionPreference='Stop'; "
		if dir != "" {
			directory := remotePS(dir)
			if path, home := strings.CutPrefix(dir, "~/"); home {
				directory = "(Join-Path $HOME " + remotePS(path) + ")"
			}
			script += "Set-Location -LiteralPath " + directory + "; "
		}
		quote := func(args []string) string {
			quoted := make([]string, len(args))
			for i, a := range args {
				quoted[i] = remotePS(a)
			}
			return strings.Join(quoted, " ")
		}
		if argv[0] == "powershell-script" && len(argv) > 1 {
			script += "& {\n" + argv[1] + "\n} " + quote(argv[2:])
		} else {
			script += "& " + quote(argv)
		}
		script += "; exit $LASTEXITCODE"
		units := utf16.Encode([]rune(script))
		raw := make([]byte, 2*len(units))
		for i, u := range units {
			binary.LittleEndian.PutUint16(raw[2*i:], u)
		}
		encoded := base64.StdEncoding.EncodeToString(raw)
		return append(slices.Clone(ssh), "powershell", "-NoProfile", "-EncodedCommand", encoded), "", nil
	}
	command := ""
	if path, home := strings.CutPrefix(dir, "~/"); home {
		command = `cd "$HOME"/` + ShlexQuote(path) + " && "
	} else if dir != "" {
		command = "cd " + ShlexQuote(dir) + " && "
	}
	return append(slices.Clone(ssh), spec.ShellPrefix+command+ShlexJoin(argv)), "", nil
}

// sshLost is ssh's exit status when it cannot connect or loses the
// connection.
const sshLost = 255

// sshLostError reports that host's connection failed. A remote command that
// itself exits 255 looks the same.
func sshLostError(host string) error {
	return &unavailableError{"ssh-connection", fmt.Errorf("%s: ssh could not connect or lost the connection (exit status %d)", host, sshLost)}
}

// onHost runs argv on host in dir with its output to stdout and stderr
// (nil discards) and returns its exit status; a nonzero exit is not an
// error, but a failed ssh connection is.
func onHost(ctx context.Context, host string, argv []string, dir string, o CmdOpts, stdout, stderr io.Writer) (int, error) {
	cmd, wd, err := hostCommand(host, argv, dir)
	if err != nil {
		return -1, err
	}
	o.Dir = wd
	code, err := runCmdOpts(ctx, cmd, o, stdout, stderr)
	if err == nil && code == sshLost && P.SSH(host) != nil {
		err = sshLostError(host)
	}
	return code, err
}

// remoteJobStart records, under an ID, the process group of the shell sshd
// started for a command: sshd gives each command its own session, which no
// signal reaches when the client dies. It records nothing when the shell does
// not lead its group, and drops records older than a week.
const remoteJobStart = `d="${TMPDIR:-/tmp}"; find "$d" -maxdepth 1 -name "pr-coord-job-*" -mtime +7 -exec rm -f {} + 2>/dev/null
g=$(ps -o pgid= -p $$ | tr -d " "); [ "$g" = "$PPID" ] && echo "$g" >"$d/pr-coord-job-$1"; exit 0`

const defaultRemoteJobStopGrace = 5 * time.Second

var remoteJobStopGrace = defaultRemoteJobStopGrace

// remoteJobStop ends a recorded process group: SIGTERM, then SIGKILL after
// the configured grace period (five seconds by default). It exits 3 when no
// group was recorded.
const remoteJobStop = `f="${TMPDIR:-/tmp}/pr-coord-job-$1"; [ -s "$f" ] || exit 3; read -r g <"$f"; rm -f "$f"
kill -s TERM -- "-$g" 2>/dev/null; i=0; n=${2:-25}; step=${3:-0.2}
while [ "$i" -lt "$n" ] && kill -s 0 -- "-$g" 2>/dev/null; do sleep "$step"; i=$((i+1)); done
kill -s KILL -- "-$g" 2>/dev/null; exit 0`

func currentRemoteJobStopGrace() time.Duration {
	if raw := strings.TrimSpace(app.Getenv("PR_COORD_STOP_GRACE")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d >= 0 {
			return d
		}
	}
	return remoteJobStopGrace
}

func remoteJobStopTimeout(grace time.Duration) time.Duration {
	return max(30*time.Second, grace+25*time.Second)
}

func remoteJobStopArgs(id string, grace time.Duration) []string {
	if grace <= 0 {
		return []string{"sh", "-c", remoteJobStop, "pr-coord", id, "0", "0"}
	}
	step := 200 * time.Millisecond
	stepStr := "0.2"
	if grace < step {
		step = 50 * time.Millisecond
		stepStr = "0.05"
	}
	n := max(1, int((grace+step-1)/step))
	return []string{"sh", "-c", remoteJobStop, "pr-coord", id, strconv.Itoa(n), stepStr}
}

// onHostJob is onHost for a long command: when it times out, is cancelled or
// loses its connection, its process group is ended before onHostJob returns,
// so the caller's lock and cleanup do not race a command still running. On a
// Windows host over ssh only the local ssh is ended.
func onHostJob(ctx context.Context, host string, argv []string, dir string, o CmdOpts, stdout, stderr io.Writer) (int, error) {
	ssh := P.SSH(host)
	spec, _ := P.Host(host)
	if ssh == nil || spec.Windows {
		o.Group = true
		return onHost(ctx, host, argv, dir, o, stdout, stderr)
	}
	cmd, _, err := hostCommand(host, argv, dir)
	if err != nil {
		return -1, err
	}
	id := UUID4Hex()
	last := len(cmd) - 1
	cmd[last] = ShlexJoin([]string{"sh", "-c", remoteJobStart, "pr-coord", id}) + " && " + cmd[last]
	code, err := runCmdOpts(ctx, cmd, o, stdout, stderr)
	if err == nil && code == sshLost {
		err = sshLostError(host)
	}
	if err == nil {
		return code, nil
	}
	grace := currentRemoteJobStopGrace()
	stop, serr := runCapture(context.WithoutCancel(ctx), append(ssh, ShlexJoin(remoteJobStopArgs(id, grace))), remoteJobStopTimeout(grace))
	if serr == nil {
		serr = checkExit(stop)
	}
	// Without a connection there may never have been a remote command.
	if serr != nil && !unavailable(err) && stderr != nil {
		fmt.Fprintf(stderr, "%s: could not confirm that the interrupted command stopped (%s); check the host\n", host, commandLine(argv))
	}
	return code, err
}

// onHostChecked is onHostJob failing with an *ExitError on a nonzero exit.
func onHostChecked(ctx context.Context, host string, argv []string, dir string, o CmdOpts, stdout, stderr io.Writer) error {
	code, err := onHostJob(ctx, host, argv, dir, o, stdout, stderr)
	if err == nil && code != 0 {
		cmd, _, _ := hostCommand(host, argv, dir)
		err = &ExitError{Argv: cmd, Code: code}
	}
	return err
}

// runLogged runs argv locally in dir, in its own process group, with stdout
// and stderr to w (nil discards), failing with an *ExitError on a nonzero
// exit.
func runLogged(ctx context.Context, argv []string, dir string, timeout time.Duration, w io.Writer) error {
	code, err := runCmdOpts(ctx, argv, CmdOpts{Dir: dir, Timeout: timeout, Group: true}, w, w)
	if err == nil && code != 0 {
		err = &ExitError{Argv: argv, Code: code}
	}
	return err
}

// hostReachable is true for a local host and for an ssh host that answers
// in time.
func hostReachable(ctx context.Context, host string) bool {
	ssh := P.SSH(host)
	if ssh == nil {
		return true
	}
	code, err := runCmdOpts(ctx, append(ssh, "exit 0"), CmdOpts{Timeout: 30 * time.Second}, nil, nil)
	return err == nil && code == 0
}

// remoteGit runs git in wt and returns its trimmed output.
func remoteGit(ctx context.Context, wt string, args ...string) (string, error) {
	p, err := runCaptureIn(ctx, append([]string{"git", "-C", wt}, args...), CmdOpts{Timeout: 180 * time.Second})
	if err != nil {
		return "", err
	}
	if err := checkExit(p); err != nil {
		return "", err
	}
	return strings.TrimSpace(p.Stdout), nil
}

// recordFailure records err's failure class, after prefix, as a failed
// attempt of r and returns err. An interrupted attempt did not fail, nor did
// one that could not reach GitHub or the host.
func recordFailure(ctx context.Context, r *Retry, prefix string, err error) error {
	if ctx.Err() != nil || unavailable(err) {
		return err
	}
	if _, rerr := r.Record(prefix+failureClass(err), err.Error()); rerr != nil {
		return errors.Join(err, rerr)
	}
	return err
}

// lockWait takes DATA/locks/NAME, waiting for another holder unless ctx
// ends first.
func lockWait(ctx context.Context, name string) (func(), error) {
	path := filepath.Join(P.Data, "locks", name)
	delay := 5 * time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, err := lockFile(path, false)
		if err == nil {
			return release, nil
		}
		if !errors.Is(err, errLockHeld) {
			return nil, err
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		if delay < 50*time.Millisecond {
			delay = min(50*time.Millisecond, delay*2)
		}
	}
}

// lockStack holds lock releases; Close releases them in reverse order.
type lockStack struct {
	mu       sync.Mutex
	releases []func()
}

func (s *lockStack) Push(release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releases = append(s.releases, release)
}

// Close releases the held locks, newest first.
func (s *lockStack) Close() {
	s.mu.Lock()
	releases := s.releases
	s.releases = nil
	s.mu.Unlock()
	for i := len(releases) - 1; i >= 0; i-- {
		releases[i]()
	}
}

// TryLock takes DATA/locks/NAME without waiting and holds it on the stack;
// false when another holder has it.
func (s *lockStack) TryLock(name string) (bool, error) {
	release, err := lockFile(filepath.Join(P.Data, "locks", name), false)
	if errors.Is(err, errLockHeld) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s.Push(release)
	return true, nil
}

// remoteEnvs normalizes a comma or space separated environment list.
func remoteEnvs(envs string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(envs, ",", " ")), ",")
}

// ---- rt ----

func remoteRtMain(raw []string) int {
	cl := newCommandLine("rt", "HOST WORKTREE [--] COMMAND...", "Run a test command against a POSIX host's synchronized worktree.")
	envsFlag := cl.String("envs", "", "override `environments` sent to the preparation hook")
	admitNowFlag := cl.Bool("admit-now", false, "decline with exit 75 instead of waiting for remote capacity")
	rest, err := cl.Parse(raw)
	if err == nil && len(rest) < 2 {
		err = usagef("provide HOST and WORKTREE")
	}
	var gate []string
	if err == nil {
		gate = rest[2:]
		if len(gate) > 0 && gate[0] == "--" {
			gate = gate[1:]
		}
		if len(gate) == 0 {
			err = usagef("provide a test command after --")
		}
	}
	if err == nil {
		err = checkChoice("host", rest[0], P.HostKeys())
	}
	if err != nil {
		return cl.Fail(err)
	}
	host, wt := rest[0], resolvePath(rest[1])
	if spec, _ := P.Host(host); spec.SSH == "" || spec.Windows || !spec.RT {
		return cl.Fail(usagef("this host is not configured for POSIX remote testing"))
	}
	if name := filepath.Base(wt); strings.ContainsAny(name, "\r\n/:") {
		return cl.Fail(usagef("worktree name contains unsupported characters"))
	}
	envs := P.Cfg.RemoteTests.Envs
	cl.Visit(func(f *flag.Flag) {
		if f.Name == "envs" {
			envs = *envsFlag
		}
	})
	ctx, stop := signalContext()
	defer stop()
	code, err := remoteRt(ctx, host, wt, gate, envs, *admitNowFlag)
	if err != nil {
		return commandFailed(ctx, err)
	}
	return code
}

// remoteRt synchronizes wt to host's remote worktree and runs gate there,
// returning its exit status.
func remoteRt(ctx context.Context, host, wt string, gate []string, envs string, admitNow bool) (int, error) {
	spec, _ := P.Host(host)
	sha, err := remoteGit(ctx, wt, "rev-parse", "HEAD")
	if err != nil {
		return 1, err
	}
	root := strings.TrimRight(spec.Checkout, "/")
	name := filepath.Base(wt)
	dest := fmt.Sprintf("%s/%s/rt-%s", root, spec.RTRoot, name)
	rt := &P.Cfg.RemoteTests
	values := map[string]string{
		"host":            host,
		"sha":             sha,
		"worktree":        wt,
		"remote_worktree": dest,
		"host_checkout":   root,
		"envs":            remoteEnvs(envs),
	}
	admission := P.Expand(spec.RTAdmission, values)
	prefix := rt.Prefix
	if prefix == nil {
		prefix = spec.RTPrefix
	}
	commandLine := append(P.Expand(prefix, values), gate...)
	retry := NewRetry(P.Data, "rt", map[string]any{
		"head":         sha,
		"host":         host,
		"worktree":     wt,
		"envs":         values["envs"],
		"command_line": commandLine,
		"settings":     *rt,
		"spec":         spec,
	})

	admitted := func() bool {
		if len(admission) == 0 {
			return false
		}
		code, err := onHost(ctx, host, admission, "", CmdOpts{Timeout: 30 * time.Second}, app.Stdout, app.Stderr)
		return err == nil && code == 0
	}
	declined := func() (int, error) {
		fmt.Fprintf(app.Stderr, "Remote tests: %s cannot admit this run now.\n", host)
		return remoteRtNotAdmitted, nil
	}
	lock := "rt-" + host + ".lock"
	var release func()
	if admitNow {
		release, err = lockFile(filepath.Join(P.Data, "locks", lock), false)
		if errors.Is(err, errLockHeld) {
			return declined()
		}
	} else {
		release, err = lockWait(ctx, lock)
	}
	if err != nil {
		return 1, err
	}
	defer release()
	if admitNow && !admitted() {
		return declined()
	}
	prep := P.Expand(rt.Prepare, values)
	if len(prep) == 0 {
		return 1, errors.New("remote_tests.prepare must provision the configured remote worktree")
	}
	argv := []string{"rsync", "-as", "--delete"}
	if spec.RsyncPath != "" {
		argv = append(argv, "--rsync-path", spec.RsyncPath)
	}
	for _, path := range rt.Excludes {
		argv = append(argv, "--exclude", path)
	}
	if !slices.Contains(rt.Excludes, ".git") {
		return 1, errors.New("remote_tests.excludes must keep .git")
	}
	provision := P.Expand(rt.Provision, values)
	if err := retry.Check(); err != nil {
		return 1, err
	}
	step := "prepare"
	err = func() error {
		fmt.Fprintf(app.Stderr, "Remote tests: preparing %s:%s at %s\n", host, dest, shortSHA(sha))
		long := CmdOpts{Timeout: 1800 * time.Second}
		if err := onHostChecked(ctx, host, prep, "", long, app.Stdout, app.Stderr); err != nil {
			return err
		}
		step = "synchronize"
		sync := append(argv, wt+"/", spec.SSH+":"+strings.TrimPrefix(dest, "~/")+"/")
		if err := runChecked(ctx, sync, CmdOpts{Dir: P.Checkout, Timeout: long.Timeout}); err != nil {
			return err
		}
		step = "provision"
		if len(provision) > 0 {
			return onHostChecked(ctx, host, provision, dest, long, app.Stdout, app.Stderr)
		}
		return nil
	}()
	if err != nil {
		return 1, recordFailure(ctx, retry, step+"-", err)
	}
	rid := "rt-" + UUID4Hex()[:12]
	if admitNow && !admitted() {
		return declined()
	}
	task := ShlexJoin(gate)
	recordState(func(s *state.State) {
		applyRun(s, runUpdate{ID: rid, Status: "running", Host: &host, Cmd: &task, Label: &name})
	})
	defer recordState(func(s *state.State) { applyRun(s, runUpdate{ID: rid, Status: "done"}) })
	result, err := onHostJob(ctx, host, commandLine, dest, CmdOpts{Timeout: 5400 * time.Second}, app.Stdout, app.Stderr)
	if err != nil {
		return 1, recordFailure(ctx, retry, "test-", err)
	}
	if result != 0 {
		if _, err := retry.Record(fmt.Sprintf("test-exit-%d", result), fmt.Sprintf("%s on %s exited %d", rid, host, result)); err != nil {
			return 1, err
		}
	}
	// Keep capacity denial distinguishable from a failed remote command.
	if admitNow && result == remoteRtNotAdmitted {
		return 1, nil
	}
	return result, nil
}

// ---- certification hosts ----

// certValues are the placeholder values of certification hooks.
type certValues struct {
	Worktree, Target, SHA, Base, Host, Platform, Layer string
	RemoteWorktree, HostCheckout, RemoteConfig         string
	PR                                                 int
	// Envs is the selected environments, once selected (HasEnvs); until
	// then {envs} stays unexpanded.
	Envs    string
	HasEnvs bool
}

// vars are the values for Project.Expand.
func (v certValues) vars() map[string]string {
	m := map[string]string{
		"worktree": v.Worktree, "pr": strconv.Itoa(v.PR), "target": v.Target, "sha": v.SHA, "base": v.Base,
		"host": v.Host, "platform": v.Platform, "layer": v.Layer, "remote_worktree": v.RemoteWorktree,
		"host_checkout": v.HostCheckout, "remote_config": v.RemoteConfig,
	}
	if v.HasEnvs {
		m["envs"] = v.Envs
	}
	return m
}

// newCertValues are the hook values for certifying wt at sha for target on
// host.
func newCertValues(wt string, pr int, target, sha, base, host string) (certValues, error) {
	spec, ok := P.Host(host)
	if !ok {
		return certValues{}, fmt.Errorf("unknown certification host %q", host)
	}
	layer := P.Cfg.Certification.Layer(target)
	if layer == "platform" {
		layer = spec.Platform
	}
	remoteConfig := ""
	if config := P.Cfg.Certification.RemoteConfig; config != "" {
		path := expandUser(config)
		if !filepath.IsAbs(path) {
			path = filepath.Join(filepath.Dir(P.ConfigFile), path)
		}
		remoteConfig = Resolve(path)
	}
	return certValues{
		Worktree: wt, PR: pr, Target: target, SHA: sha, Base: base, Host: host,
		Platform: spec.Platform, Layer: layer,
		RemoteWorktree: fmt.Sprintf("%s/%s/certify-%s", strings.TrimRight(spec.Checkout, "/"), spec.CertRoot, sha),
		HostCheckout:   spec.Checkout,
		RemoteConfig:   remoteConfig,
	}, nil
}

// certHostCommand is a host's override of a certification hook, or the
// project's local or remote hook.
func certHostCommand(host, hook string, v certValues) []string {
	spec, _ := P.Host(host)
	if cmd := spec.CertHook(hook); cmd != nil {
		return P.Expand(cmd, v.vars())
	}
	return P.Expand(P.Cfg.Certification.Hook(spec.SSH != "", hook), v.vars())
}

// certCapacity runs the host's admission hook (output to w; nil discards)
// and reports whether it admits a certification now, and whether the host
// could not be reached.
func certCapacity(ctx context.Context, host string, v certValues, w io.Writer) (admitted, offline bool) {
	admission := certHostCommand(host, "admission", v)
	if len(admission) == 0 {
		return true, false
	}
	code, err := onHost(ctx, host, admission, "", CmdOpts{Timeout: 30 * time.Second}, w, w)
	return err == nil && code == 0, unavailable(err)
}

// checkCertHosts fails when a certification slot names an unconfigured
// host.
func checkCertHosts() error {
	for _, target := range P.Cfg.SlotKeys() {
		for _, host := range P.Cfg.Certification.Slots[target] {
			if _, ok := P.Host(host); !ok {
				return fmt.Errorf("unknown certification host %q", host)
			}
		}
	}
	return nil
}

// coordStatus is the part of `agent-coord status --json` that
// certification reads: held locks and granted leases.
type coordStatus struct {
	Locks  coordLocks   `json:"locks"`
	Leases []coordLease `json:"leases"`
}

// coordLocks are the held locks by name; a list of names (as some
// versions write) carries no reservation details and is ignored.
type coordLocks map[string]coordLock

func (l *coordLocks) UnmarshalJSON(b []byte) error {
	var byName map[string]coordLock
	if json.Unmarshal(b, &byName) == nil {
		*l = byName
	}
	return nil
}

type coordLock struct {
	Reason  string  `json:"reason"`
	Expires float64 `json:"expires"` // Unix time; 0 when unknown
}

type coordLease struct {
	Locks     []string `json:"locks"`
	Label     string   `json:"label"`
	Exclusive bool     `json:"exclusive"`
	Granted   *float64 `json:"granted"` // Unix time
	Expect    float64  `json:"expect"`  // expected seconds
}

// readCoordStatus reads host's live reservations ("" for this machine's);
// none when they cannot be read.
func readCoordStatus(ctx context.Context, host string) coordStatus {
	argv := []string{"agent-coord", "status", "--json"}
	var out strings.Builder
	var code int
	var err error
	if host == "" {
		code, err = runCmdOpts(ctx, argv, CmdOpts{Timeout: 10 * time.Second}, &out, nil)
	} else {
		code, err = onHost(ctx, host, argv, "", CmdOpts{Timeout: 10 * time.Second}, &out, nil)
	}
	var status coordStatus
	if err != nil || code != 0 || json.Unmarshal([]byte(out.String()), &status) != nil {
		return coordStatus{}
	}
	return status
}

// certReservationLabels are the lease labels of certification itself.
var certReservationLabels = map[string]bool{"certification": true, "local certification": true, "remote certification": true}

// certReservation classifies the holds on a host (named by names) in a
// reservation snapshot: "reserved" for a hold other than a short
// certification, "busy" for short certification holds, else "".
func certReservation(snapshot coordStatus, names map[string]bool, wholeHost bool, longHoldSeconds float64) string {
	now := UnixNow()
	type hold struct {
		label     string
		remaining float64
	}
	var holds []hold
	for name, lock := range snapshot.Locks {
		if names[name] {
			expires := lock.Expires
			if expires == 0 {
				expires = now
			}
			holds = append(holds, hold{lock.Reason, expires - now})
		}
	}
	for _, lease := range snapshot.Leases {
		match := slices.ContainsFunc(lease.Locks, func(n string) bool { return names[n] })
		if match || (wholeHost && lease.Exclusive) {
			granted := now
			if lease.Granted != nil {
				granted = *lease.Granted
			}
			holds = append(holds, hold{lease.Label, granted + lease.Expect - now})
		}
	}
	for _, h := range holds {
		if !certReservationLabels[h.label] || h.remaining > longHoldSeconds {
			return "reserved"
		}
	}
	if len(holds) > 0 {
		return "busy"
	}
	return ""
}

// readRemoteCoordStatus reads a remote host's agent-coord status in a single
// SSH call, returning whether SSH reached the host (false on exit 255 or
// timeout/exec error) alongside the parsed reservation snapshot.
func readRemoteCoordStatus(ctx context.Context, host string) (coordStatus, bool) {
	argv := []string{"agent-coord", "status", "--json"}
	var out strings.Builder
	code, err := onHost(ctx, host, argv, "", CmdOpts{Timeout: 10 * time.Second}, &out, nil)
	if err != nil || code == 255 {
		return coordStatus{}, false
	}
	var status coordStatus
	if code != 0 || json.Unmarshal([]byte(out.String()), &status) != nil {
		return coordStatus{}, true
	}
	return status, true
}

const certHostProbeConcurrency = 8

// certHostStates yields each slot host's state in slots preference order:
// "reserved", "offline", "busy" or "" (available). Remote slots are probed in
// parallel (collapsing reachability + agent-coord status into one SSH call for
// agent_coord hosts) and yielded as soon as each slot in preference order
// completes; stopping early cancels remaining probes. The hosts must be
// configured (checkCertHosts).
func certHostStates(ctx context.Context, slots []string) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		if len(slots) == 0 || ctx.Err() != nil {
			return
		}
		controller := readCoordStatus(ctx, "")
		threshold := P.Cfg.Certification.LongHoldSeconds

		type slotProbe struct {
			key          string
			alias        string
			agentCoord   bool
			workerNames  map[string]bool
			initialState string
			needsRemote  bool
		}
		probes := make([]slotProbe, len(slots))
		var remoteIdxs []int
		for i, key := range slots {
			spec, _ := P.Host(key)
			alias := spec.SSH
			names := map[string]bool{key: true}
			if alias != "" {
				names[alias] = true
			}
			st := certReservation(controller, names, alias == "", threshold)
			sp := slotProbe{
				key:          key,
				alias:        alias,
				agentCoord:   spec.AgentCoord,
				initialState: st,
			}
			if st != "reserved" && alias != "" {
				sp.needsRemote = true
				if spec.AgentCoord {
					workerNames := maps.Clone(names)
					if lock := spec.CertWorkerLock; lock != "" {
						workerNames[lock] = true
					}
					sp.workerNames = workerNames
				}
				remoteIdxs = append(remoteIdxs, i)
			}
			probes[i] = sp
		}

		results := make([]string, len(slots))
		ready := make([]chan struct{}, len(slots))
		for i, sp := range probes {
			ready[i] = make(chan struct{})
			if !sp.needsRemote {
				results[i] = sp.initialState
				close(ready[i])
			}
		}

		probeCtx, cancelProbes := context.WithCancel(ctx)
		var wg sync.WaitGroup
		defer func() {
			cancelProbes()
			wg.Wait()
		}()

		if len(remoteIdxs) > 0 {
			workers := min(len(remoteIdxs), certHostProbeConcurrency)
			jobs := make(chan int, len(remoteIdxs))
			for _, idx := range remoteIdxs {
				jobs <- idx
			}
			close(jobs)
			for range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for idx := range jobs {
						sp := probes[idx]
						st := sp.initialState
						if probeCtx.Err() != nil {
							st = "offline"
						} else if sp.agentCoord {
							remoteStatus, reachable := readRemoteCoordStatus(probeCtx, sp.key)
							if !reachable {
								st = "offline"
							} else {
								remoteState := certReservation(remoteStatus, sp.workerNames, true, threshold)
								if remoteState == "reserved" || st == "" {
									st = remoteState
								}
							}
						} else if !hostReachable(probeCtx, sp.key) {
							st = "offline"
						}
						results[idx] = st
						close(ready[idx])
					}
				}()
			}
		}

		for i, sp := range probes {
			select {
			case <-ready[i]:
			case <-ctx.Done():
				return
			}
			if ctx.Err() != nil {
				return
			}
			if !yield(sp.key, results[i]) {
				return
			}
		}
	}
}

const remoteCertProbeWorkers = 8

type certHostProberCtxKey struct{}

func withCertHostProber(ctx context.Context, prober *certHostProber) context.Context {
	return context.WithValue(ctx, certHostProberCtxKey{}, prober)
}

func certHostProberFromContext(ctx context.Context) *certHostProber {
	prober, _ := ctx.Value(certHostProberCtxKey{}).(*certHostProber)
	return prober
}

func isDefaultRemoteTryAdmit() bool {
	return reflect.ValueOf(remoteTryAdmitCertHost).Pointer() == reflect.ValueOf(remoteTryAdmitCertHostImpl).Pointer()
}

type certHostProbeEntry struct {
	key          string
	agentCoord   bool
	workerNames  map[string]bool
	initialState string
	needsRemote  bool
	started      bool
	state        string
	done         chan struct{}
}

// certHostProber deduplicates host reservation and SSH reachability probes
// across targets and layers while letting callers consume results in priority
// order without waiting for unused lower-priority probes.
type certHostProber struct {
	probeCtx   context.Context
	cancel     context.CancelFunc
	controller coordStatus
	threshold  float64
	sem        chan struct{}
	wg         sync.WaitGroup

	mu      sync.Mutex
	entries map[string]*certHostProbeEntry
}

func newCertHostProber(ctx context.Context) *certHostProber {
	probeCtx, cancel := context.WithCancel(ctx)
	return &certHostProber{
		probeCtx:   probeCtx,
		cancel:     cancel,
		controller: readCoordStatus(ctx, ""),
		threshold:  P.Cfg.Certification.LongHoldSeconds,
		sem:        make(chan struct{}, remoteCertProbeWorkers),
		entries:    map[string]*certHostProbeEntry{},
	}
}

func (p *certHostProber) Close() {
	p.cancel()
	p.wg.Wait()
}

func (p *certHostProber) newEntryLocked(key string) *certHostProbeEntry {
	spec, _ := P.Host(key)
	alias := spec.SSH
	names := map[string]bool{key: true}
	if alias != "" {
		names[alias] = true
	}
	st := certReservation(p.controller, names, alias == "", p.threshold)
	entry := &certHostProbeEntry{
		key:          key,
		agentCoord:   spec.AgentCoord,
		initialState: st,
		done:         make(chan struct{}),
	}
	if st != "reserved" && alias != "" {
		entry.needsRemote = true
		if spec.AgentCoord {
			workerNames := maps.Clone(names)
			if lock := spec.CertWorkerLock; lock != "" {
				workerNames[lock] = true
			}
			entry.workerNames = workerNames
		}
	} else {
		entry.state = st
		entry.started = true
		close(entry.done)
	}
	p.entries[key] = entry
	return entry
}

func (p *certHostProber) NeedsRemote(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.entries[key]
	if !ok {
		entry = p.newEntryLocked(key)
	}
	return entry.needsRemote
}

func (p *certHostProber) Warmup(hosts []string) {
	var toProbe []*certHostProbeEntry
	p.mu.Lock()
	for _, key := range hosts {
		entry, ok := p.entries[key]
		if !ok {
			entry = p.newEntryLocked(key)
		}
		if entry.needsRemote && !entry.started {
			entry.started = true
			toProbe = append(toProbe, entry)
		}
	}
	p.mu.Unlock()

	for _, entry := range toProbe {
		p.wg.Go(func() {
			defer close(entry.done)
			select {
			case p.sem <- struct{}{}:
				defer func() { <-p.sem }()
			case <-p.probeCtx.Done():
				entry.state = "offline"
				return
			}
			st := entry.initialState
			if p.probeCtx.Err() != nil {
				st = "offline"
			} else if entry.agentCoord {
				remoteStatus, reachable := readRemoteCoordStatus(p.probeCtx, entry.key)
				if !reachable {
					st = "offline"
				} else {
					remoteState := certReservation(remoteStatus, entry.workerNames, true, p.threshold)
					if remoteState == "reserved" || st == "" {
						st = remoteState
					}
				}
			} else if !hostReachable(p.probeCtx, entry.key) {
				st = "offline"
			}
			entry.state = st
		})
	}
}

func (p *certHostProber) State(ctx context.Context, key string) (string, bool) {
	p.mu.Lock()
	entry, ok := p.entries[key]
	needWarm := !ok || (entry.needsRemote && !entry.started)
	p.mu.Unlock()
	if needWarm {
		p.Warmup([]string{key})
		p.mu.Lock()
		entry = p.entries[key]
		p.mu.Unlock()
	}
	select {
	case <-entry.done:
		return entry.state, true
	case <-ctx.Done():
		return "", false
	}
}

// hostRetry is a host's retry limit for one certification.
type hostRetry struct {
	host  string
	retry *Retry
}

// certRetries are the retry limits of certifying target on each host, one
// per host in first-seen order.
func certRetries(pr int, target, sha, base string, hosts []string) []hostRetry {
	var out []hostRetry
	for _, host := range hosts {
		if slices.ContainsFunc(out, func(r hostRetry) bool { return r.host == host }) {
			continue
		}
		spec, _ := P.Host(host)
		out = append(out, hostRetry{host, NewRetry(P.Data, "cert", map[string]any{
			"pr":       pr,
			"head":     sha,
			"target":   target,
			"base":     base,
			"host":     host,
			"settings": P.Cfg.Certification,
			"spec":     spec,
		})})
	}
	return out
}

// blockedHost is a host whose retry limit refuses another attempt.
type blockedHost struct {
	host string
	err  *RetryLimitError
}

// blockedHosts returns the hosts whose retry limit refuses another
// attempt, in order.
func blockedHosts(retries []hostRetry) ([]blockedHost, error) {
	var blocked []blockedHost
	for _, r := range retries {
		err := r.retry.Check()
		var limit *RetryLimitError
		if errors.As(err, &limit) {
			blocked = append(blocked, blockedHost{r.host, limit})
		} else if err != nil {
			return nil, err
		}
	}
	return blocked, nil
}

// ---- certification ----

// certifyOpts are certify's options.
type certifyOpts struct {
	Attempt  int
	Admitted string // host already admitted by the router ("" for none)
	OnStatus func(phase string)
}

// certAttempt is one certification attempt's outcome.
type certAttempt struct {
	code     int
	finished bool // nothing more to do (skipped, superseded or already running)
	retry    bool // the host was busy: try again
	host     string
	logPath  string
	values   certValues
}

// remoteCertify certifies wt at sha for one target and returns the
// certification's exit status.
func remoteCertify(ctx context.Context, wt string, pr int, target, sha, base string, o certifyOpts) (int, error) {
	if len(P.Cfg.Certification.Slots[target]) == 0 {
		return 1, fmt.Errorf("no hosts configured in certification.slots.%s", target)
	}
	if err := checkCertHosts(); err != nil {
		return 1, err
	}
	for {
		a, err := certifyAttempt(ctx, wt, pr, target, sha, base, o)
		if err != nil {
			return 1, err
		}
		if a.finished {
			return a.code, nil
		}
		if a.retry {
			if err := sleepContext(ctx, seconds(P.Cfg.Certification.BusyRetrySeconds)); err != nil {
				return 1, err
			}
			o = certifyOpts{Attempt: o.Attempt + 1, OnStatus: o.OnStatus}
			continue
		}
		message := fmt.Sprintf("PR #%d: %s cert exit %d on %s (%s); log %s", pr, target, a.code, shortSHA(sha), a.host, a.logPath)
		recordState(func(s *state.State) { applyLog(s, message) })
		values := a.values.vars()
		values["message"] = message
		if notify := P.Expand(P.Cfg.Certification.Notify, values); len(notify) > 0 {
			if _, err := runInherit(ctx, notify, CmdOpts{Dir: P.Checkout, Timeout: 30 * time.Second}); err != nil {
				fmt.Fprintf(app.Stderr, "pr-coord: certification notification: %v\n", err)
			}
		}
		return a.code, nil
	}
}

// certifyAttempt waits for a host (unless the router admitted one), then
// prepares, certifies and cleans up, logging to DATA/logs.
func certifyAttempt(ctx context.Context, wt string, pr int, target, sha, base string, o certifyOpts) (certAttempt, error) {
	cert := &P.Cfg.Certification
	slots := cert.Slots[target]
	logDir := filepath.Join(P.Data, "logs")
	if err := os.Mkdir(logDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return certAttempt{}, err
	}
	short := shortSHA(sha)
	host := cmp.Or(o.Admitted, "pending")
	pid := strconv.Itoa(os.Getpid())
	status := func(phase string) {
		if o.OnStatus != nil {
			o.OnStatus(phase)
		}
		u := certUpdate{PR: pr, Target: target, Status: phase, SHA: short, Host: host, Task: pid}
		recordState(func(s *state.State) { applyCert(s, u) })
	}
	failed := func(err error) (certAttempt, error) {
		status("error")
		return certAttempt{}, err
	}
	finished := certAttempt{finished: true}
	stack := &lockStack{}
	defer stack.Close()
	if ok, err := stack.TryLock(fmt.Sprintf("job-%d-%s-%s.lock", pr, target, sha)); err != nil || !ok {
		return finished, err
	}
	status("queued")
	required := slices.Contains(cert.MustRun, target)
	retries := certRetries(pr, target, sha, base, slots)
	deadline := app.Clock.Now().Add(seconds(cert.SlotTimeout))
	for host == "pending" {
		blocked, err := blockedHosts(retries)
		if err != nil {
			return failed(err)
		}
		if len(blocked) == len(retries) {
			parts := make([]string, len(blocked))
			for i, b := range blocked {
				parts[i] = b.host + ": " + b.err.Error()
			}
			return failed(errors.New(strings.Join(parts, "; ")))
		}
		snapshot, err := loadState()
		if err != nil {
			return failed(err)
		}
		var waiting []string
		for _, c := range snapshot.Certs {
			if c.Status == "queued" {
				waiting = append(waiting, c.Target)
			}
		}
		var unavailable []string
		for key, state := range certHostStates(ctx, slots) {
			if slices.ContainsFunc(blocked, func(b blockedHost) bool { return b.host == key }) {
				unavailable = append(unavailable, key+" (retry limit)")
				continue
			}
			if state == "offline" || state == "reserved" {
				unavailable = append(unavailable, key+" ("+state+")")
				continue
			}
			if state == "busy" {
				continue
			}
			spec, _ := P.Host(key)
			if preferred := spec.CertPriority; preferred != "" && preferred != target && slices.Contains(waiting, preferred) {
				continue
			}
			for slot := range spec.Slots {
				ok, err := stack.TryLock(fmt.Sprintf("cert-host-%s-%d.lock", key, slot))
				if err != nil {
					return failed(err)
				}
				if ok {
					host = key
					break
				}
			}
			if host != "pending" {
				break
			}
		}
		if host != "pending" {
			break
		}
		if !required && len(unavailable) == len(slots) {
			if len(blocked) > 0 {
				return failed(fmt.Errorf("no alternative host available; %w", blocked[0].err))
			}
			status("skipped")
			text := fmt.Sprintf("PR #%d: %s cert skipped; no host available (%s)", pr, target, strings.Join(unavailable, ", "))
			recordState(func(s *state.State) { applyLog(s, text) })
			return finished, nil
		}
		if !required && !app.Clock.Now().Before(deadline) {
			status("skipped")
			return finished, nil
		}
		if err := sleepContext(ctx, 30*time.Second); err != nil {
			return failed(err)
		}
	}
	hostRetry := certRetries(pr, target, sha, base, []string{host})[0].retry
	if err := hostRetry.Check(); err != nil {
		return failed(err)
	}
	var head prHead
	if err := ghJSON(ctx, &head, "pr", "view", strconv.Itoa(pr), "--json", "headRefOid"); err != nil {
		return failed(recordFailure(ctx, hostRetry, "head-check-", err))
	}
	if head.HeadRefOid != sha {
		status("superseded")
		return finished, nil
	}
	status("running")
	values, err := newCertValues(wt, pr, target, sha, base, host)
	if err != nil {
		return failed(err)
	}
	spec, _ := P.Host(host)
	isRemote := spec.SSH != ""
	kind, baseCommand, routed := "local", cert.LocalCommand, cert.RoutedLocalArgs
	if isRemote {
		kind, baseCommand, routed = "remote", cert.RemoteCommand, cert.RoutedRemoteArgs
	}
	command := P.Expand(baseCommand, values.vars())
	if len(command) == 0 {
		return failed(recordFailure(ctx, hostRetry, "configuration-", valueErrorf("certification.%s_command is required", kind)))
	}
	command = append(command, P.Expand(cert.TargetArgs[target], values.vars())...)
	command = append(command, P.Expand(spec.CertArgs, values.vars())...)
	if o.Admitted != "" {
		command = append(command, P.Expand(routed, values.vars())...)
	}

	logPath := filepath.Join(logDir, fmt.Sprintf("cert-%d-%s-%s.log", pr, target, short))
	var start int64
	previousMtime := 0.0
	if fi, err := os.Stat(logPath); err == nil {
		start = fi.Size()
		mt := fi.ModTime()
		previousMtime = float64(mt.Unix()) + float64(mt.Nanosecond())*1e-9
	}
	run, err := certRun(ctx, certRunSpec{
		wt: wt, host: host, remote: isRemote, admitted: o.Admitted != "",
		command: command, values: &values, logPath: logPath, previousMtime: strconv.FormatFloat(previousMtime, 'f', -1, 64),
	})
	if err != nil {
		return failed(err)
	}
	if run.declined && run.code == 0 {
		status("skipped")
		return finished, nil
	}
	text := ""
	if data, err := os.ReadFile(logPath); err == nil && int64(len(data)) >= start {
		text = strings.ToValidUTF8(string(data[start:]), "\uFFFD")
	}
	contains := func(markers []string) bool {
		return slices.ContainsFunc(markers, func(m string) bool { return strings.Contains(text, m) })
	}
	// The project's controller may refuse a host it finds busy (e.g. a lock
	// taken outside these slots): wait for it instead of reporting an error.
	busy := run.code != 0 && contains(cert.BusyMarkers)
	failure := contains(cert.TestFailureMarkers)
	if run.code != 0 && (!run.lost || busy || failure) {
		kind := run.failureClass
		switch {
		case busy:
			kind = "busy"
		case failure:
			kind = "tests"
		case kind == "":
			kind = fmt.Sprintf("exit-%d", run.code)
		}
		if _, err := hostRetry.Record(kind, fmt.Sprintf("%s exited %d; output: %s (byte offset %d)", host, run.code, logPath, start)); err != nil {
			return failed(err)
		}
	}
	retry := o.Admitted == "" && busy && float64(o.Attempt) < min(1, cert.BusyRetries)
	if retry {
		err := hostRetry.Check()
		var limit *RetryLimitError
		if errors.As(err, &limit) {
			recordState(func(s *state.State) { applyLog(s, limit.Error()) })
			fmt.Fprintln(app.Stderr, limit.Error())
			retry = false
		} else if err != nil {
			return failed(err)
		}
	}
	switch {
	case retry:
		status("queued")
		text := fmt.Sprintf("PR #%d: %s cert host %s busy; retrying", pr, target, host)
		recordState(func(s *state.State) { applyLog(s, text) })
	case run.code == 0:
		status("pass")
	case failure:
		status("fail")
	default:
		status("error")
	}
	return certAttempt{code: run.code, retry: retry, host: host, logPath: logPath, values: values}, nil
}

// certRunSpec is a certification run on an admitted host.
type certRunSpec struct {
	wt, host         string
	remote, admitted bool // admitted: the router admitted the host
	command          []string
	values           *certValues // gains the selected environments
	logPath          string
	previousMtime    string
}

// certRunResult is a certification run's outcome.
type certRunResult struct {
	code         int
	failureClass string // why preparation, the run or cleanup failed
	declined     bool   // the host's admission declined the run
	lost         bool   // it failed because the connection did
}

// certRun prepares the host, runs the certification command and cleans up,
// with every command's output appended to the log. A command that fails or
// cannot run makes the result a failure; only a log that cannot be written
// or an interruption is an error.
func certRun(ctx context.Context, r certRunSpec) (res certRunResult, err error) {
	file, err := os.OpenFile(r.logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o666)
	if err != nil {
		return res, err
	}
	defer func() {
		if cerr := file.Close(); err == nil {
			err = cerr
		}
	}()
	fmt.Fprintf(file, "CERT START %s %s\n", IsoFormat(app.Clock.Now().UTC()), r.previousMtime)
	res.code = 1
	preparationStarted := !r.admitted
	run := func(ctx context.Context, argv []string, timeout time.Duration) error {
		if r.remote {
			return onHostChecked(ctx, r.host, argv, "", CmdOpts{Timeout: timeout}, file, file)
		}
		return runLogged(ctx, argv, r.wt, timeout, file)
	}
	defer func() {
		if preparationStarted {
			// Clean up even after an interruption.
			cleanup := certHostCommand(r.host, "cleanup", *r.values)
			if len(cleanup) > 0 {
				if cerr := run(context.WithoutCancel(ctx), cleanup, 1800*time.Second); cerr != nil {
					fmt.Fprintf(file, "Cleanup failed: %s\n", cerr)
					if res.code == 0 {
						res.code = 1
					}
					if res.failureClass == "" && !res.lost {
						res.failureClass, res.lost = "cleanup-"+failureClass(cerr), unavailable(cerr)
					}
				}
			}
		}
		fmt.Fprintf(file, "\nCERT END %s\nEXIT %d\n", IsoFormat(app.Clock.Now().UTC()), res.code)
	}()
	runErr := func() error {
		r.values.Envs, r.values.HasEnvs = "", true
		hook := "prepare"
		if r.admitted {
			hook = "checkout_prepare"
		}
		prepare := certHostCommand(r.host, hook, *r.values)
		if !r.admitted || len(prepare) > 0 {
			if envs := P.Expand(P.Cfg.Certification.Environments, r.values.vars()); len(envs) > 0 {
				p, err := runCaptureIn(ctx, envs, CmdOpts{Dir: r.wt, Timeout: 180 * time.Second})
				if err == nil {
					err = checkExit(p)
				}
				if err != nil {
					return err
				}
				r.values.Envs = strings.TrimSpace(p.Stdout)
				prepare = certHostCommand(r.host, hook, *r.values)
			}
		}
		if len(prepare) > 0 {
			preparationStarted = true
			if err := run(ctx, prepare, 3600*time.Second); err != nil {
				return err
			}
		}
		if r.admitted {
			if admitted, _ := certCapacity(ctx, r.host, *r.values, file); !admitted {
				res.declined, res.code = true, 0
				fmt.Fprintf(file, "%s cannot admit this certification now\n", r.host)
				return nil
			}
		}
		code, err := runCmdOpts(ctx, r.command, CmdOpts{Dir: r.wt, Timeout: 6 * time.Hour, Group: true}, file, file)
		if err == nil {
			res.code = code
			// The controller passes on the status of the ssh it runs.
			res.lost = r.remote && code == sshLost
		}
		return err
	}()
	if runErr != nil {
		if ctx.Err() != nil {
			return res, runErr
		}
		res.failureClass, res.lost = failureClass(runErr), unavailable(runErr)
		fmt.Fprintf(file, "%s\n", runErr)
	}
	return res, nil
}

// prHead is a `gh pr view` row.
type prHead struct {
	Number            int    `json:"number"`
	HeadRefName       string `json:"headRefName"`
	HeadRefOid        string `json:"headRefOid"`
	BaseRefOid        string `json:"baseRefOid"`
	IsCrossRepository bool   `json:"isCrossRepository"`
}

func remoteCertMain(args []string) int {
	cl := newCommandLine("cert", "WORKTREE TARGET", "Certify the exact published head locally or on a configured host.")
	prFlag := cl.Int("pr", 0, "PR `number` (default: the worktree branch's PR)")
	rest, err := cl.Parse(args)
	if err == nil {
		err = wantArgs(rest, 2, 2, "WORKTREE TARGET")
	}
	if err == nil {
		err = checkChoice("target", rest[1], P.Cfg.SlotKeys())
	}
	if err != nil {
		return cl.Fail(err)
	}
	ctx, stop := signalContext()
	defer stop()
	code, err := func() (int, error) {
		if err := assertOwner(ctx); err != nil {
			return 1, err
		}
		wt := resolvePath(rest[0])
		ref := strconv.Itoa(*prFlag)
		if *prFlag == 0 {
			branch, err := remoteGit(ctx, wt, "symbolic-ref", "--short", "HEAD")
			if err != nil {
				return 1, err
			}
			ref = branch
		}
		var pr prHead
		if err := ghJSON(ctx, &pr, "pr", "view", ref, "--json", "number,headRefOid,baseRefOid"); err != nil {
			return 1, err
		}
		sha, err := remoteGit(ctx, wt, "rev-parse", "HEAD")
		if err != nil {
			return 1, err
		}
		if sha != pr.HeadRefOid {
			return 1, errors.New("certification worktree must be at the current published PR head")
		}
		return remoteCertify(ctx, wt, pr.Number, rest[1], sha, pr.BaseRefOid, certifyOpts{})
	}()
	if err != nil {
		return commandFailed(ctx, err)
	}
	return code
}

func remoteCertPrMain(args []string) int {
	cl := newCommandLine("cert-pr", "PR [TARGET...]", "Prepare a certification worktree for a PR and run configured targets.")
	headFlag := cl.String("head", "", "require an exact published PR head `SHA`")
	forceFlag := cl.Bool("force", false, "allow an unsettled head")
	rest, err := cl.Parse(args)
	if err == nil && len(rest) == 0 {
		err = usagef("provide the PR number")
	}
	var number int
	if err == nil {
		number, err = positionalInt("PR", rest[0])
	}
	if err != nil {
		return cl.Fail(err)
	}
	ctx, stop := signalContext()
	defer stop()
	if err := assertOwner(ctx); err != nil {
		return commandFailed(ctx, err)
	}
	requested := rest[1:]
	source := requested
	if len(source) == 0 {
		source = P.Cfg.Certification.DefaultTargets
	}
	var targets []string
	for _, t := range source {
		if !slices.Contains(targets, t) {
			targets = append(targets, t)
		}
	}
	unknown := func(names []string) bool {
		return slices.ContainsFunc(names, func(n string) bool {
			_, ok := P.Cfg.Certification.Slots[n]
			return !ok
		})
	}
	if unknown(requested) || (!certPolicyRouted() && (len(targets) == 0 || unknown(targets))) {
		return cl.Fail(usagef("provide configured certification targets"))
	}
	code, err := remoteCertPR(ctx, number, *headFlag, requested, targets, *forceFlag)
	if err != nil {
		return commandFailed(ctx, err)
	}
	return code
}

// remoteCertPR prepares the PR's certification worktree and certifies its
// published head for targets, or the routed layers.
func remoteCertPR(ctx context.Context, number int, wantHead string, requested, targets []string, force bool) (int, error) {
	if err := checkCertHosts(); err != nil {
		return 1, err
	}
	var row prHead
	if err := ghJSON(ctx, &row, "pr", "view", strconv.Itoa(number), "--json", "headRefName,headRefOid,baseRefOid,isCrossRepository"); err != nil {
		return 1, err
	}
	if row.IsCrossRepository {
		return 1, errors.New("cert-pr needs a branch in the configured repository")
	}
	sha := row.HeadRefOid
	if wantHead != "" && sha != wantHead {
		return 1, errors.New("head changed before certification was requested")
	}
	if err := remoteCheckCertReview(ctx, number, sha, force, true); err != nil {
		return 1, err
	}
	stack := &lockStack{}
	defer stack.Close()
	// Per head: a push while an older head certifies must start the new head
	// (the old run is superseded).
	if ok, err := stack.TryLock(fmt.Sprintf("cert-pr-%d-%s.lock", number, sha)); err != nil || !ok {
		if err == nil {
			fmt.Fprintf(app.Stdout, "PR #%d head %s: certification already running\n", number, shortSHA(sha))
		}
		return 0, err
	}
	// Per PR: the certification worktree serves one head at a time, from
	// preparation through certification and cleanup, so a newer head waits
	// until an older run (stopped at its next head check) releases it.
	worktreeLock := fmt.Sprintf("cert-worktree-pr-%d.lock", number)
	if ok, err := stack.TryLock(worktreeLock); err != nil {
		return 1, err
	} else if !ok {
		fmt.Fprintf(app.Stdout, "PR #%d head %s: waiting for an older certification to release the certification worktree\n", number, shortSHA(sha))
		release, err := lockWait(ctx, worktreeLock)
		if err != nil {
			return 1, err
		}
		stack.Push(release)
	}
	if certPolicyRouted() {
		return remoteCertifyRoute(ctx, number, row, requested, force)
	}
	base := row.BaseRefOid
	var runnable []string
	for _, target := range targets {
		hosts := P.Cfg.Certification.Slots[target]
		blocked, err := blockedHosts(certRetries(number, target, sha, base, hosts))
		if err != nil {
			return 1, err
		}
		if len(blocked) > 0 && len(blocked) == len(hosts) {
			for _, b := range blocked {
				fmt.Fprintf(app.Stderr, "PR #%d %s on %s: %s\n", number, target, b.host, b.err)
			}
		} else {
			runnable = append(runnable, target)
		}
	}
	declined := 0
	if len(runnable) != len(targets) {
		declined = 1
	}
	if len(runnable) == 0 {
		return declined, nil
	}
	retry := NewRetry(P.Data, "cert-pr", map[string]any{
		"pr":       number,
		"head":     sha,
		"targets":  slices.Sorted(slices.Values(runnable)),
		"settings": P.Cfg.Certification,
	})
	if err := retry.Check(); err != nil {
		return 1, err
	}
	wt, err := func() (string, error) {
		if err := remoteCheckCertReview(ctx, number, sha, force, false); err != nil {
			return "", err
		}
		release, err := lockWait(ctx, fmt.Sprintf("worktree-pr-%d.lock", number))
		if err != nil {
			return "", err
		}
		wt, err := prepareWorktree(ctx, number, sha, row.HeadRefName, "cert")
		release()
		if err != nil {
			return "", asValueError(err)
		}
		prep := P.Expand(P.Cfg.Certification.ControllerPrepare, map[string]string{"pr": strconv.Itoa(number), "sha": sha, "worktree": wt})
		if len(prep) > 0 {
			if err := runChecked(ctx, prep, CmdOpts{Dir: wt, Timeout: 1800 * time.Second, Group: true}); err != nil {
				return "", err
			}
		}
		return wt, nil
	}()
	if err != nil {
		return 1, recordFailure(ctx, retry, "prepare-", err)
	}
	if err := remoteCheckCertReview(ctx, number, sha, force, false); err != nil {
		return 1, err
	}
	codes := make([]int, len(runnable))
	errs := make([]error, len(runnable))
	var wg sync.WaitGroup
	for i, target := range runnable {
		wg.Go(func() {
			codes[i], errs[i] = remoteCertify(ctx, wt, number, target, sha, base, certifyOpts{})
		})
	}
	wg.Wait()
	result := declined
	for i := range runnable {
		if errs[i] != nil {
			return 1, errs[i]
		}
		result = max(result, codes[i])
	}
	return result, nil
}

// asValueError gives a worktree refusal the "ValueError" failure class the
// Python-era tool recorded; command, file and retry-limit failures keep
// theirs.
func asValueError(err error) error {
	var limit *RetryLimitError
	if failureClass(err) == "RuntimeError" && !errors.As(err, &limit) {
		return &classError{"ValueError", err}
	}
	return err
}

// remoteCheckCertReview requires the exact head, an eligible PR and a
// settled review (unless forced).
func remoteCheckCertReview(ctx context.Context, pr int, head string, force, warn bool) error {
	row, err := landingReview(ctx, pr)
	if err != nil {
		return err
	}
	if row.HeadRefOid != head {
		return valueErrorf("head changed before certification")
	}
	draftless := *row
	draftless.IsDraft = false
	if !landingEligible(&draftless, DefaultEligible()) {
		return valueErrorf("cert-pr needs an eligible owner or allowlisted bot PR in the configured repository")
	}
	state, err := certPolicyReviewState(ctx, pr, head, row)
	if err != nil {
		return err
	}
	if !state.Settled() {
		if !force {
			return valueErrorf("review is unsettled on this head; use --force to override")
		}
		if warn {
			fmt.Fprintf(app.Stderr, "WARNING: forcing certification of unsettled head %s\n", shortSHA(head))
		}
	}
	return nil
}

// remoteCheckCertPlanImpl requires the plan's head and base to be current
// and its review settled.
func remoteCheckCertPlanImpl(ctx context.Context, pr int, sha, base string, force bool) error {
	if err := remoteCheckCertReview(ctx, pr, sha, force, false); err != nil {
		return err
	}
	var row prHead
	if err := ghJSON(ctx, &row, "pr", "view", strconv.Itoa(pr), "--json", "headRefOid,baseRefOid"); err != nil {
		return err
	}
	if row.HeadRefOid != sha || row.BaseRefOid != base {
		return errors.New("PR head or base changed; abandon the stale certification plan")
	}
	return nil
}

// remoteTryAdmitCertHostImpl tries once to reserve a slot on one of hosts
// that admits target now, holding it on stack; it returns the admitted
// host ("" for none) and the busy hosts.
func remoteTryAdmitCertHostImpl(ctx context.Context, pr int, target, sha, base string, hosts []string, stack *lockStack) (string, []string, error) {
	unique := make([]string, 0, len(hosts))
	seen := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		if !seen[h] {
			seen[h] = true
			unique = append(unique, h)
		}
	}
	if len(unique) == 0 || ctx.Err() != nil {
		return "", nil, nil
	}
	prober := certHostProberFromContext(ctx)
	if prober == nil {
		prober = newCertHostProber(ctx)
		defer prober.Close()
	}

	tryBatch := func(batch []string) (string, []string, error) {
		type cand struct {
			host      string
			slot      *lockStack
			busyOnly  bool
			admitted  bool
			offline   bool
			evaluated bool
		}
		cands := make([]cand, len(batch))
		for i, h := range batch {
			cands[i].host = h
		}

		candCtxs := make([]context.Context, len(batch))
		candCancels := make([]context.CancelFunc, len(batch))
		for i := range batch {
			candCtxs[i], candCancels[i] = context.WithCancel(ctx)
		}
		defer func() {
			for _, cancel := range candCancels {
				cancel()
			}
		}()

		var mu sync.Mutex
		bestWinner := len(batch)
		var firstErr error
		cancelAll := func() {
			for _, cancel := range candCancels {
				cancel()
			}
		}

		evalCand := func(i int) {
			mu.Lock()
			skip := i >= bestWinner || firstErr != nil
			mu.Unlock()
			if skip || candCtxs[i].Err() != nil {
				return
			}
			host := batch[i]
			state, ok := prober.State(candCtxs[i], host)
			if !ok {
				return
			}
			if state == "offline" || state == "reserved" {
				mu.Lock()
				cands[i].offline = true
				cands[i].evaluated = true
				mu.Unlock()
				return
			}
			if state == "busy" {
				mu.Lock()
				cands[i].busyOnly = true
				cands[i].evaluated = true
				mu.Unlock()
				return
			}
			values, err := newCertValues(P.Checkout, pr, target, sha, base, host)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancelAll()
				}
				mu.Unlock()
				return
			}
			spec, _ := P.Host(host)
			slot := &lockStack{}
			acquired := false
			for n := range spec.Slots {
				ok, lerr := slot.TryLock(fmt.Sprintf("cert-host-%s-%d.lock", host, n))
				if lerr != nil {
					slot.Close()
					mu.Lock()
					if firstErr == nil {
						firstErr = lerr
						cancelAll()
					}
					mu.Unlock()
					return
				}
				if ok {
					acquired = true
					break
				}
			}
			if !acquired {
				slot.Close()
				mu.Lock()
				cands[i].busyOnly = true
				cands[i].evaluated = true
				mu.Unlock()
				return
			}
			admitted, offline := true, false
			if len(certHostCommand(host, "admission", values)) > 0 {
				admitted, offline = certCapacity(candCtxs[i], host, values, nil)
			}
			mu.Lock()
			cands[i].slot = slot
			cands[i].admitted = admitted
			cands[i].offline = offline
			cands[i].evaluated = true
			if admitted && i < bestWinner {
				bestWinner = i
				for q := i + 1; q < len(batch); q++ {
					candCancels[q]()
				}
			}
			mu.Unlock()
		}

		if len(batch) == 1 {
			evalCand(0)
		} else {
			workers := min(len(batch), remoteCertProbeWorkers)
			jobs := make(chan int, len(batch))
			for i := range batch {
				jobs <- i
			}
			close(jobs)
			var wg sync.WaitGroup
			for range workers {
				wg.Go(func() {
					for i := range jobs {
						evalCand(i)
					}
				})
			}
			wg.Wait()
		}

		if firstErr != nil {
			for i := range cands {
				if cands[i].slot != nil {
					cands[i].slot.Close()
				}
			}
			return "", nil, firstErr
		}

		winnerIdx := -1
		for i := range cands {
			if cands[i].admitted {
				winnerIdx = i
				break
			}
		}
		if winnerIdx >= 0 {
			for i := range cands {
				if i != winnerIdx && cands[i].slot != nil {
					cands[i].slot.Close()
				}
			}
			stack.Push(cands[winnerIdx].slot.Close)
			return cands[winnerIdx].host, nil, nil
		}

		var busy []string
		for i := range cands {
			if cands[i].slot != nil {
				cands[i].slot.Close()
			}
			if ctx.Err() == nil && cands[i].evaluated && (cands[i].busyOnly || !cands[i].offline) {
				busy = append(busy, cands[i].host)
			}
		}
		return "", busy, nil
	}

	split := 0
	for split < len(unique) && !prober.NeedsRemote(unique[split]) {
		split++
	}
	var allBusy []string
	if split > 0 {
		host, busy, err := tryBatch(unique[:split])
		if err != nil || host != "" {
			return host, nil, err
		}
		allBusy = append(allBusy, busy...)
	}
	if split < len(unique) && ctx.Err() == nil {
		rem := unique[split:]
		prober.Warmup(rem)
		host, busy, err := tryBatch(rem)
		if err != nil || host != "" {
			return host, nil, err
		}
		allBusy = append(allBusy, busy...)
	}
	return "", allBusy, nil
}

// stopSignal tells routed layers waiting for a host to give up.
type stopSignal struct {
	once sync.Once
	ch   chan struct{}
}

func newStopSignal() *stopSignal { return &stopSignal{ch: make(chan struct{})} }

func (s *stopSignal) Set() { s.once.Do(func() { close(s.ch) }) }

func (s *stopSignal) IsSet() bool {
	select {
	case <-s.ch:
		return true
	default:
		return false
	}
}

// layerTarget is a certification target and its hosts mapped to one layer.
type layerTarget struct {
	target string
	hosts  []string
}

// admitOpts are remoteAdmitCertHost's settings.
type admitOpts struct {
	Wait, Poll  time.Duration // the wait budget and the time between probes
	LogInterval time.Duration // how often to say what it waits for
	Stop        *stopSignal   // nil: never stopped
	// InitialBusy, if not nil, are the hosts a first probe found busy.
	InitialBusy []string
}

// certAdmitOpts are the configured admission settings.
func certAdmitOpts(stop *stopSignal, busy []string) admitOpts {
	cert := &P.Cfg.Certification
	return admitOpts{Wait: seconds(cert.CertHostWait), Poll: seconds(cert.CertHostPoll),
		LogInterval: remoteCertWaitLogInterval, Stop: stop, InitialBusy: busy}
}

// remoteAdmitCertHost waits boundedly for a mapped certification host to
// admit this layer; it returns the target and host once one is admitted.
func remoteAdmitCertHost(ctx context.Context, pr int, layer string, targets []layerTarget, sha, base string, force bool,
	stack *lockStack, o admitOpts) (target, host string, ok bool, err error) {
	stopped := func() bool { return o.Stop != nil && o.Stop.IsSet() }
	var stopCh <-chan struct{}
	if o.Stop != nil {
		stopCh = o.Stop.ch
	}
	poll := max(50*time.Millisecond, o.Poll)
	deadline := app.Clock.Now().Add(max(0, o.Wait))
	expired := func() bool { return !app.Clock.Now().Before(deadline) }
	var lastLog time.Time
	logged := false
	first := true
	for {
		if stopped() {
			return "", "", false, nil
		}
		var busyHosts []string
		if first && o.InitialBusy != nil {
			busyHosts = slices.Clone(o.InitialBusy)
			first = false
		} else {
			retrying := !first
			if retrying {
				if expired() {
					return "", "", false, nil
				}
				if err := remoteCheckCertPlan(ctx, pr, sha, base, force); err != nil {
					return "", "", false, err
				}
				if stopped() || expired() {
					return "", "", false, nil
				}
			}
			first = false
			probeCtx := ctx
			var prober *certHostProber
			if len(targets) > 1 && isDefaultRemoteTryAdmit() {
				prober = newCertHostProber(ctx)
				probeCtx = withCertHostProber(ctx, prober)
			}
			for _, t := range targets {
				if stopped() || (retrying && expired()) {
					if prober != nil {
						prober.Close()
					}
					return "", "", false, nil
				}
				host, busy, err := remoteTryAdmitCertHost(probeCtx, pr, t.target, sha, base, t.hosts, stack)
				if err != nil {
					if prober != nil {
						prober.Close()
					}
					return "", "", false, err
				}
				if host != "" {
					if prober != nil {
						prober.Close()
					}
					return t.target, host, true, nil
				}
				for _, candidate := range busy {
					if !slices.Contains(busyHosts, candidate) {
						busyHosts = append(busyHosts, candidate)
					}
				}
			}
			if prober != nil {
				prober.Close()
			}
		}
		if len(busyHosts) == 0 {
			return "", "", false, nil
		}
		now := app.Clock.Now()
		remaining := deadline.Sub(now)
		if remaining <= 0 || stopped() {
			return "", "", false, nil
		}
		if !logged || now.Sub(lastLog) >= o.LogInterval {
			fmt.Fprintf(app.Stdout, "PR #%d head %s: waiting for %s (%s)\n", pr, shortSHA(sha), strings.Join(busyHosts, ", "), layer)
			lastLog, logged = now, true
		}
		select {
		case <-ctx.Done():
			return "", "", false, ctx.Err()
		case <-stopCh:
			return "", "", false, nil
		case <-app.Clock.After(min(poll, remaining)):
		}
	}
}

// routedPlan is a routed certification plan's saved outcome,
// DATA/cert-plans/PR-HEAD-BASE.json.
type routedPlan struct {
	Outcome string   `json:"outcome"` // "complete" or "failure"
	Hosted  []string `json:"hosted"`  // layers left to hosted CI
}

// MarshalJSON writes hosted (possibly empty) for a complete plan only.
func (p routedPlan) MarshalJSON() ([]byte, error) {
	hosted := p.Hosted
	if hosted == nil {
		hosted = []string{}
	}
	if p.Outcome != "complete" {
		return state.Marshal(struct {
			Outcome string `json:"outcome"`
		}{p.Outcome})
	}
	return state.Marshal(struct {
		Outcome string   `json:"outcome"`
		Hosted  []string `json:"hosted"`
	}{p.Outcome, hosted})
}

// remoteCertifyRoute certifies the layers the ready router requires on
// mapped local hosts, leaving the rest to hosted CI.
func remoteCertifyRoute(ctx context.Context, pr int, row prHead, requested []string, force bool) (int, error) {
	sha, base := row.HeadRefOid, row.BaseRefOid
	cert := &P.Cfg.Certification
	path := certPolicyPlannedPath(pr, sha, base)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return 1, err
	}
	if err := remoteCheckCertPlan(ctx, pr, sha, base, force); err != nil {
		return 1, err
	}
	layers, err := certPolicyRouterLayers(ctx, pr, sha, base)
	if err != nil {
		return 1, fmt.Errorf("ready router unavailable: %w", err)
	}
	routed := certPolicyRoutedTargets(layers)
	hostsOf := map[string][]HostLayer{}
	var allTargets []string
	for _, t := range routed {
		hostsOf[t.Target] = t.Hosts
		allTargets = append(allTargets, t.Target)
	}
	for _, t := range requested {
		if len(hostsOf[t]) == 0 {
			return 1, errors.New("explicit certification targets must match the ready router plan")
		}
	}
	statuses, err := certPolicyStatuses(ctx, sha)
	if err != nil {
		return 1, err
	}
	latest := map[string]string{}
	for _, st := range statuses {
		latest[st.Context] = st.State
		if st.State == "failure" {
			return 1, errors.New("local tests failed on this head; fix the failure before readiness")
		}
	}
	var saved routedPlan
	if err := readOptionalJSON(path, &saved); err != nil {
		return 1, err
	}
	if saved.Outcome == "failure" {
		return 1, errors.New("local tests failed on this certification plan")
	}
	if saved.Outcome == "complete" && len(requested) == 0 {
		fmt.Fprintf(app.Stdout, "PR #%d head %s: certification plan already settled\n", pr, shortSHA(sha))
		return 0, nil
	}
	attemptPath := filepath.Join(filepath.Dir(path), fmt.Sprintf("%d-%s-attempts.json", pr, sha))
	attempted := map[string]string{} // layer -> latest phase
	if err := readOptionalJSON(attemptPath, &attempted); err != nil {
		return 1, err
	}
	if attempted == nil {
		attempted = map[string]string{}
	}
	for _, phase := range attempted {
		if phase == "fail" {
			return 1, errors.New("local tests failed on this certification head")
		}
	}

	hosted := map[string]bool{}
	type routable struct {
		layer   string
		targets []layerTarget
	}
	var routables []routable
	candidates := requested
	if len(candidates) == 0 {
		candidates = allTargets
	}
	var pendingLayers []string
	for layer := range layers {
		if latest[cert.StatusPrefix+layer] != "success" {
			pendingLayers = append(pendingLayers, layer)
		}
	}
	sort.Slice(pendingLayers, func(i, j int) bool {
		a, b := pendingLayers[i], pendingLayers[j]
		if (a == "generic") != (b == "generic") {
			return a == "generic"
		}
		return a < b
	})
	for _, layer := range pendingLayers {
		st := latest[cert.StatusPrefix+layer]
		if _, tried := attempted[layer]; st == "pending" || st == "error" || tried {
			hosted[layer] = true
			continue
		}
		var layerTargets []layerTarget
		for _, target := range candidates {
			var hosts []string
			for _, h := range hostsOf[target] {
				if h.Layer == layer && !slices.Contains(hosts, h.Host) {
					hosts = append(hosts, h.Host)
				}
			}
			if len(hosts) > 0 {
				layerTargets = append(layerTargets, layerTarget{target, hosts})
			}
		}
		if len(layerTargets) == 0 {
			hosted[layer] = true
			continue
		}
		routables = append(routables, routable{layer, layerTargets})
	}

	// Admit what can start now; layers whose hosts are busy wait boundedly.
	type admittedLayer struct {
		layer, target, host string
		stack               *lockStack
	}
	type waitingLayer struct {
		layer   string
		targets []layerTarget
		busy    []string
	}
	var initial []admittedLayer
	var waiting []waitingLayer
	releaseInitial := func() {
		for _, it := range initial {
			it.stack.Close()
		}
	}
	probeCtx := ctx
	var prober *certHostProber
	if len(routables) > 0 && isDefaultRemoteTryAdmit() {
		prober = newCertHostProber(ctx)
		probeCtx = withCertHostProber(ctx, prober)
	}
	for _, r := range routables {
		layerStack := &lockStack{}
		admittedTarget, admittedHost := "", ""
		var busyHosts []string
		for _, t := range r.targets {
			host, busy, err := remoteTryAdmitCertHost(probeCtx, pr, t.target, sha, base, t.hosts, layerStack)
			if err != nil {
				layerStack.Close()
				releaseInitial()
				if prober != nil {
					prober.Close()
				}
				return 1, err
			}
			if host != "" {
				admittedTarget, admittedHost = t.target, host
				break
			}
			for _, candidate := range busy {
				if !slices.Contains(busyHosts, candidate) {
					busyHosts = append(busyHosts, candidate)
				}
			}
		}
		switch {
		case admittedHost != "":
			initial = append(initial, admittedLayer{r.layer, admittedTarget, admittedHost, layerStack})
		case len(busyHosts) > 0 && cert.CertHostWait > 0:
			layerStack.Close()
			waiting = append(waiting, waitingLayer{r.layer, r.targets, busyHosts})
		default:
			layerStack.Close()
			hosted[r.layer] = true
		}
	}
	if prober != nil {
		prober.Close()
	}

	if len(initial) > 0 || len(waiting) > 0 {
		outcomes, err := certRunLayers(ctx, pr, row, force, len(initial)+len(waiting), func(i int, run *layerRunner) (string, string, error) {
			if i < len(initial) {
				it := initial[i]
				phase, err := run.layer(it.layer, it.target, it.host, it.stack)
				return it.layer, phase, err
			}
			it := waiting[i-len(initial)]
			phase, err := run.waitAndRun(it.layer, it.targets, it.busy)
			return it.layer, phase, err
		}, attemptPath, attempted)
		if err != nil {
			return 1, err
		}
		for _, o := range outcomes {
			if o.phase == "fail" {
				if err := state.WriteJSON(path, routedPlan{Outcome: "failure"}); err != nil {
					return 1, err
				}
				return 1, nil
			}
		}
		for _, o := range outcomes {
			if o.phase != "pass" {
				hosted[o.layer] = true
			}
		}
	}
	if err := remoteCheckCertPlan(ctx, pr, sha, base, force); err != nil {
		return 1, err
	}
	sortedHosted := certPolicySortedLayers(hosted)
	if len(hosted) > 0 {
		fmt.Fprintf(app.Stdout, "PR #%d head %s: hosted fallback for %s\n", pr, shortSHA(sha), strings.Join(sortedHosted, ", "))
	}
	if len(requested) == 0 {
		if err := state.WriteJSON(path, routedPlan{Outcome: "complete", Hosted: sortedHosted}); err != nil {
			return 1, err
		}
	}
	return 0, nil
}

// layerOutcome is a routed layer's last certification phase ("" when it
// was stopped, "hosted" when it was left to hosted CI).
type layerOutcome struct {
	layer, phase string
}

// layerRunner runs routed layers concurrently: they share the
// certification worktree, the attempts file and a stop signal.
type layerRunner struct {
	ctx         context.Context
	pr          int
	row         prHead
	force       bool
	stop        *stopSignal
	attemptPath string

	attemptMu sync.Mutex
	attempted map[string]string

	wtMu      sync.Mutex
	wt        string
	wtBlocked bool
}

// worktree prepares the certification worktree once; "" when another
// process holds the worktree lock (every layer then stops).
func (r *layerRunner) worktree() (string, error) {
	r.wtMu.Lock()
	defer r.wtMu.Unlock()
	if r.wt != "" || r.wtBlocked {
		return r.wt, nil
	}
	if err := remoteCheckCertPlan(r.ctx, r.pr, r.row.HeadRefOid, r.row.BaseRefOid, r.force); err != nil {
		return "", err
	}
	release, err := lockFile(filepath.Join(P.Data, "locks", fmt.Sprintf("worktree-pr-%d.lock", r.pr)), false)
	if errors.Is(err, errLockHeld) {
		r.wtBlocked = true
		r.stop.Set()
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer release()
	wt, err := prepareWorktree(r.ctx, r.pr, r.row.HeadRefOid, r.row.HeadRefName, "cert")
	if err != nil {
		r.stop.Set()
		return "", err
	}
	r.wt = wt
	return wt, nil
}

// attempt records a layer's latest phase in the attempts file.
func (r *layerRunner) attempt(layer, phase string) error {
	r.attemptMu.Lock()
	defer r.attemptMu.Unlock()
	r.attempted[layer] = phase
	return state.WriteJSON(r.attemptPath, r.attempted)
}

// layer certifies one layer on its admitted host, releasing layerStack's
// host slot afterwards.
func (r *layerRunner) layer(layer, target, host string, layerStack *lockStack) (phase string, err error) {
	defer layerStack.Close()
	defer func() {
		if err != nil {
			r.stop.Set()
		}
	}()
	if r.stop.IsSet() {
		return "", nil
	}
	wt, err := r.worktree()
	if err != nil || wt == "" {
		return "hosted", err
	}
	sha, base := r.row.HeadRefOid, r.row.BaseRefOid
	if err := remoteCheckCertPlan(r.ctx, r.pr, sha, base, r.force); err != nil {
		return "", err
	}
	if err := r.attempt(layer, "started"); err != nil {
		return "", err
	}
	if _, err := remoteCertify(r.ctx, wt, r.pr, target, sha, base, certifyOpts{
		Admitted: host, OnStatus: func(value string) { phase = value },
	}); err != nil {
		return "", err
	}
	if err := r.attempt(layer, phase); err != nil {
		return "", err
	}
	if phase == "fail" {
		r.stop.Set()
	}
	return phase, nil
}

// waitAndRun waits boundedly for a busy layer's host, then certifies it.
func (r *layerRunner) waitAndRun(layer string, targets []layerTarget, busy []string) (string, error) {
	layerStack := &lockStack{}
	target, host, ok, err := remoteAdmitCertHost(r.ctx, r.pr, layer, targets, r.row.HeadRefOid, r.row.BaseRefOid, r.force,
		layerStack, certAdmitOpts(r.stop, busy))
	if err != nil {
		layerStack.Close()
		r.stop.Set()
		return "", err
	}
	if !ok {
		layerStack.Close()
		if r.stop.IsSet() {
			return "", nil
		}
		return "hosted", nil
	}
	return r.layer(layer, target, host, layerStack)
}

// certRunLayers runs n routed layers concurrently (run(i) runs the i-th)
// and returns their outcomes in order, or the first layer's error.
func certRunLayers(ctx context.Context, pr int, row prHead, force bool, n int,
	run func(i int, r *layerRunner) (string, string, error), attemptPath string, attempted map[string]string) ([]layerOutcome, error) {
	r := &layerRunner{ctx: ctx, pr: pr, row: row, force: force, stop: newStopSignal(),
		attemptPath: attemptPath, attempted: attempted}
	outcomes := make([]layerOutcome, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			var o layerOutcome
			o.layer, o.phase, errs[i] = run(i, r)
			outcomes[i] = o
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return outcomes, nil
}
