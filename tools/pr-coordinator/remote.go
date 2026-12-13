package main

// Remote test runs and multi-host local certification.

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"flag"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

// remoteRtNotAdmitted is RT_NOT_ADMITTED: rt --admit-now declined the run.
const remoteRtNotAdmitted = 75

const (
	remoteCertHostWaitSeconds = 2700
	remoteCertHostPollSeconds = 30
	remoteCertWaitLogInterval = 180
)

func init() {
	registerCommand("rt", remoteRtMain)
	registerCommand("cert", remoteCertMain)
	registerCommand("cert-pr", remoteCertPrMain)
}

// Package-level hooks that the tests replace (mock.patch.object(remote, ...)).
var (
	remoteRun              = remoteRunImpl
	remoteRecord           = remoteRecordImpl
	remoteRemote           = remoteRemoteImpl
	remoteLocked           = Locked
	remoteJSONGh           = landingJSONGh
	remoteCertArgs         = remoteCertArgsImpl
	remoteAgentCoordStatus = AgentCoordStatus
	remoteReachable        = func(key string) bool { return P.Reachable(key) }
	remoteSleep            = sleepSeconds
	remoteMonotonic        = func() float64 { return float64(app.Clock.Now().Sub(remoteEpoch)) / float64(time.Second) }
	remoteCheckCertPlan    = remoteCheckCertPlanImpl
	remoteTryAdmitCertHost = remoteTryAdmitCertHostImpl
	remotePrepareWorktree  = worktreesPrepare
)

var remoteEpoch = time.Now()

// remoteRunImpl is run(): subprocess.run with cwd defaulting to the checkout.
// Unlike Python's check=True default, callers state Check explicitly.
func remoteRunImpl(argv []string, o RunOpts) *Proc {
	if o.Cwd == "" {
		o.Cwd = P.Checkout
	}
	return Run(argv, o)
}

// remoteGit is git(wt, *args): checked, stdout stripped.
func remoteGit(wt string, args ...string) string {
	argv := append([]string{"git", "-C", wt}, args...)
	return strings.TrimSpace(remoteRun(argv, RunOpts{CaptureStdout: true, Timeout: 180, Check: true}).Stdout)
}

// remoteRecordImpl is record(*args): dashboard bookkeeping must never fail
// the work it describes.
func remoteRecordImpl(args ...any) {
	strs := make([]string, len(args))
	for i, a := range args {
		strs[i] = Str(a)
	}
	remoteRun(CLI(strs...), RunOpts{Timeout: 90})
}

var remotePSQuote = regexp.MustCompile("(['‘’‚‛])")

// remotePS quotes one PowerShell argument. PowerShell also ends a
// single-quoted string at U+2018..U+201B.
func remotePS(arg string) string {
	return "'" + remotePSQuote.ReplaceAllString(arg, "$1$1") + "'"
}

// remoteRemoteImpl is remote(host, argv, cwd=..., **kwargs): run argv on a
// configured host (locally for a host without ssh). o carries the
// subprocess options, including Check (Python's default is check=True).
func remoteRemoteImpl(host string, argv []string, cwd string, o RunOpts) *Proc {
	ssh := P.SSH(host)
	if len(ssh) == 0 {
		if cwd != "" {
			o.Cwd = expandUser(cwd)
		}
		return remoteRun(argv, o)
	}
	spec := remoteSpec(host)
	if Truthy(spec.Get("windows")) {
		script := "$ErrorActionPreference='Stop'; "
		if cwd != "" {
			path := strings.TrimPrefix(cwd, "~/")
			directory := remotePS(cwd)
			if path != cwd {
				directory = "(Join-Path $HOME " + remotePS(path) + ")"
			}
			script += "Set-Location -LiteralPath " + directory + "; "
		}
		if argv[0] == "powershell-script" {
			quoted := make([]string, 0, len(argv))
			for _, a := range argv[2:] {
				quoted = append(quoted, remotePS(a))
			}
			script += "& {\n" + argv[1] + "\n} " + strings.Join(quoted, " ")
		} else {
			quoted := make([]string, len(argv))
			for i, a := range argv {
				quoted[i] = remotePS(a)
			}
			script += "& " + strings.Join(quoted, " ")
		}
		script += "; exit $LASTEXITCODE"
		units := utf16.Encode([]rune(script))
		raw := make([]byte, 2*len(units))
		for i, u := range units {
			binary.LittleEndian.PutUint16(raw[2*i:], u)
		}
		encoded := base64.StdEncoding.EncodeToString(raw)
		return remoteRun(append(append([]string{}, ssh...), "powershell", "-NoProfile", "-EncodedCommand", encoded), o)
	}
	prefix := Str(spec.GetOr("shell_prefix", ""))
	directory := ""
	if strings.HasPrefix(cwd, "~/") {
		directory = `"$HOME"/` + ShlexQuote(cwd[2:])
	} else if cwd != "" {
		directory = ShlexQuote(cwd)
	}
	command := ""
	if directory != "" {
		command = "cd " + directory + " && "
	}
	command += ShlexJoin(argv)
	return remoteRun(append(append([]string{}, ssh...), prefix+command), o)
}

// remoteSpec is P.hosts[host] (KeyError when unknown).
func remoteSpec(host string) *Map {
	spec, ok := P.Hosts.Get(host).(*Map)
	if !ok {
		panic(KeyError(host))
	}
	return spec
}

// remoteStrings converts a config list to strings.
func remoteStrings(v any) []string {
	var out []string
	for _, x := range asList(v) {
		out = append(out, Str(x))
	}
	return out
}

// remoteFloat is float(value) for a configured number.
func remoteFloat(v any) float64 {
	if f, ok := AsFloat(v); ok {
		return f
	}
	if s, ok := v.(string); ok {
		return parseFloat(s)
	}
	panic(TypeError("float() argument must be a string or a real number, not '" + typeName(v) + "'"))
}

// remoteEnvs is ",".join(envs.replace(",", " ").split()).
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
		err = checkChoice("host", rest[0], P.Hosts.Keys())
	}
	if err != nil {
		return cl.Fail(err)
	}
	host, wt := rest[0], resolvePath(rest[1])
	spec := remoteSpec(host)
	if !Truthy(spec.Get("ssh")) || Truthy(spec.Get("windows")) || !Truthy(spec.GetOr("rt", false)) {
		return cl.Fail(usagef("this host is not configured for POSIX remote testing"))
	}
	sha := remoteGit(wt, "rev-parse", "HEAD")
	root := strings.TrimRight(IdxStr(spec, "checkout"), "/")
	name := filepath.Base(wt)
	dest := fmt.Sprintf("%s/%s/rt-%s", root, Str(spec.GetOr("rt_root", "scratch")), name)
	if strings.ContainsAny(name, "\r\n/") || strings.Contains(name, ":") {
		return cl.Fail(usagef("worktree name contains unsupported characters"))
	}
	envs := Str(P.Get("remote_tests", "envs", ""))
	cl.Visit(func(f *flag.Flag) {
		if f.Name == "envs" {
			envs = *envsFlag
		}
	})
	context := map[string]any{
		"host":            host,
		"sha":             sha,
		"worktree":        wt,
		"remote_worktree": dest,
		"host_checkout":   root,
		"envs":            remoteEnvs(envs),
	}
	admission := P.Expand(spec.GetOr("rt_admission", []any{}), "hosts."+host+".rt_admission", context)
	prefix := P.Command("remote_tests", "prefix", spec.GetOr("rt_prefix", []any{}), context)
	commandLine := append(append([]string{}, prefix...), gate...)
	retry := NewRetry(P.Data, "rt", NewMap(
		"head", sha,
		"host", host,
		"worktree", wt,
		"envs", context["envs"],
		"command_line", ToAny(commandLine),
		"settings", P.Settings.Get("remote_tests"),
		"spec", spec,
	))
	admitNow := *admitNowFlag

	admitted := func() bool {
		ok := false
		Try(func() {
			ok = len(admission) > 0 && remoteRemote(host, admission, "", RunOpts{Timeout: 30}).Code == 0
		}, "OSError", "SubprocessError")
		return ok
	}
	declined := func() int {
		fmt.Fprintf(app.Stderr, "Remote tests: %s cannot admit this run now.\n", host)
		return remoteRtNotAdmitted
	}

	var release func()
	if e := Try(func() { release = remoteLocked(fmt.Sprintf("rt-%s.lock", host), !admitNow, "") }, "BlockingIOError"); e != nil {
		return declined()
	}
	defer release()
	if admitNow && !admitted() {
		return declined()
	}
	prep := P.Command("remote_tests", "prepare", nil, context)
	if len(prep) == 0 {
		panic(ValueError("remote_tests.prepare must provision the configured remote worktree"))
	}
	excludes := remoteStrings(P.Get("remote_tests", "excludes", []any{".git", "out", ".venv", "node_modules", "target"}))
	argv := []string{"rsync", "-as", "--delete"}
	if Truthy(spec.Get("rsync_path")) {
		argv = append(argv, "--rsync-path", Str(spec.Get("rsync_path")))
	}
	hasGit := false
	for _, path := range excludes {
		argv = append(argv, "--exclude", path)
		if path == ".git" {
			hasGit = true
		}
	}
	if !hasGit {
		panic(ValueError("remote_tests.excludes must keep .git"))
	}
	provision := P.Command("remote_tests", "provision", nil, context)
	retry.Check()
	step := "prepare"
	if e := Try(func() {
		fmt.Fprintf(app.Stderr, "Remote tests: preparing %s:%s at %s\n", host, dest, sha[:min(9, len(sha))])
		remoteRemote(host, prep, "", RunOpts{Timeout: 1800, Check: true})
		step = "synchronize"
		sync := append(append([]string{}, argv...), wt+"/", Str(spec.Get("ssh"))+":"+strings.TrimPrefix(dest, "~/")+"/")
		remoteRun(sync, RunOpts{Timeout: 1800, Check: true})
		step = "provision"
		if len(provision) > 0 {
			remoteRemote(host, provision, dest, RunOpts{Timeout: 1800, Check: true})
		}
	}, retryActionErrors...); e != nil {
		retry.Failed(step+"-"+retryErrorClass(e), e.Msg)
		panic(e)
	}
	rid := "rt-" + UUID4Hex()[:12]
	if admitNow && !admitted() {
		return declined()
	}
	remoteRecord("run-state", "--machine", host, "--task", ShlexJoin(gate), "--title", name, rid, "running")
	defer remoteRecord("run-state", rid, "done")
	var result int
	if e := Try(func() {
		result = remoteRemote(host, commandLine, dest, RunOpts{Timeout: 5400}).Code
	}, retryActionErrors...); e != nil {
		retry.Failed("test-"+retryErrorClass(e), e.Msg)
		panic(e)
	}
	if result != 0 {
		retry.Failed(fmt.Sprintf("test-exit-%d", result), fmt.Sprintf("%s on %s exited %d", rid, host, result))
	}
	// Keep capacity denial distinguishable from a failed remote command.
	if admitNow && result == remoteRtNotAdmitted {
		return 1
	}
	return result
}

// ---- certification ----

// remoteCertArgsImpl is cert_args: placeholder values for certification hooks.
func remoteCertArgsImpl(wt string, pr int, target, sha, base, host string) map[string]any {
	spec := remoteSpec(host)
	platform := Str(spec.GetOr("platform", ""))
	root := Str(spec.GetOr("checkout", ""))
	dest := fmt.Sprintf("%s/%s/certify-%s", strings.TrimRight(root, "/"), Str(spec.GetOr("cert_root", "scratch")), sha)
	layers, _ := P.Get("certification", "layers", NewMap()).(*Map)
	layer := layers.GetOr(target, target)
	if layer == "platform" {
		layer = platform
	}
	config := Str(P.Get("certification", "remote_config", ""))
	remoteConfig := ""
	if config != "" {
		path := expandUser(config)
		if !filepath.IsAbs(path) {
			path = filepath.Join(filepath.Dir(P.ConfigFile), path)
		}
		remoteConfig = Resolve(path)
	}
	return map[string]any{
		"worktree":        wt,
		"pr":              pr,
		"target":          target,
		"sha":             sha,
		"base":            base,
		"host":            host,
		"platform":        platform,
		"layer":           layer,
		"remote_worktree": dest,
		"host_checkout":   root,
		"remote_config":   remoteConfig,
	}
}

// remoteCertHostCommand is cert_host_command: a host override or the
// project's local/remote hook.
func remoteCertHostCommand(host, hook string, ctx map[string]any) []string {
	spec := remoteSpec(host)
	key := "cert_" + hook
	if v, ok := spec.Lookup(key); ok {
		return P.Expand(v, "", ctx)
	}
	kind := "local"
	if len(P.SSH(host)) > 0 {
		kind = "remote"
	}
	return P.Command("certification", kind+"_"+hook, nil, ctx)
}

// remoteCertCapacity runs the host's admission hook; output carries the
// stdout/stderr redirection.
func remoteCertCapacity(host string, ctx map[string]any, output RunOpts) bool {
	admission := remoteCertHostCommand(host, "admission", ctx)
	if len(admission) == 0 {
		return true
	}
	ok := false
	Try(func() {
		o := output
		o.DevNull, o.Check, o.Timeout = true, false, 30
		ok = remoteRemote(host, admission, "", o).Code == 0
	}, "OSError", "SubprocessError")
	return ok
}

var remoteCertLabels = map[string]bool{"certification": true, "local certification": true, "remote certification": true}

// remoteCertReservation classifies a host reservation separately from
// ordinary cert contention: "reserved", "busy" or "" (None).
func remoteCertReservation(snapshot *Map, names map[string]bool, wholeHost bool, longHoldSeconds float64) string {
	now := UnixNow()
	type hold struct {
		label     any
		remaining float64
	}
	var holds []hold
	locks, _ := snapshot.GetOr("locks", NewMap()).(*Map)
	for _, name := range locks.Keys() {
		if !names[name] {
			continue
		}
		lock, _ := locks.Get(name).(*Map)
		expires := lock.Get("expires")
		if !Truthy(expires) {
			expires = now
		}
		f, _ := AsFloat(expires)
		holds = append(holds, hold{lock.Get("reason"), f - now})
	}
	for _, l := range asList(snapshot.GetOr("leases", []any{})) {
		lease, _ := l.(*Map)
		match := false
		for _, n := range asList(lease.GetOr("locks", []any{})) {
			if s, ok := n.(string); ok && names[s] {
				match = true
			}
		}
		if match || (wholeHost && Truthy(lease.Get("exclusive"))) {
			granted, _ := AsFloat(lease.GetOr("granted", now))
			expect, _ := AsFloat(lease.GetOr("expect", 0))
			holds = append(holds, hold{lease.Get("label"), granted + expect - now})
		}
	}
	for _, h := range holds {
		label, ok := h.label.(string)
		if !ok || !remoteCertLabels[label] || h.remaining > longHoldSeconds {
			return "reserved"
		}
	}
	if len(holds) > 0 {
		return "busy"
	}
	return ""
}

// remoteCertHostStates lazily yields (host, state) like the Python
// generator: state is "reserved", "offline", "busy" or "" (available).
func remoteCertHostStates(slots []string) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		controller := remoteAgentCoordStatus(nil)
		threshold := remoteFloat(P.Get("certification", "long_hold_seconds", 3600))
		for _, key := range slots {
			if !P.Hosts.Has(key) {
				panic(ValueError("unknown certification host " + strconv.Quote(key)))
			}
			spec := remoteSpec(key)
			alias := Str(spec.Get("ssh"))
			if !Truthy(spec.Get("ssh")) {
				alias = ""
			}
			names := map[string]bool{key: true}
			if alias != "" {
				names[alias] = true
			}
			state := remoteCertReservation(controller, names, alias == "", threshold)
			if state == "reserved" {
				if !yield(key, state) {
					return
				}
				continue
			}
			if !remoteReachable(key) {
				if !yield(key, "offline") {
					return
				}
				continue
			}
			if alias != "" && Truthy(spec.Get("agent_coord")) {
				host := key
				worker := remoteAgentCoordStatus(func(argv []string, o RunOpts) *Proc {
					return remoteRemote(host, argv, "", o)
				})
				workerNames := names
				if lock := spec.Get("cert_worker_lock"); Truthy(lock) {
					workerNames = map[string]bool{Str(lock): true}
					for n := range names {
						workerNames[n] = true
					}
				}
				remoteState := remoteCertReservation(worker, workerNames, true, threshold)
				if remoteState == "reserved" || state == "" {
					state = remoteState
				}
			}
			if !yield(key, state) {
				return
			}
		}
	}
}

// remoteExitStack collects lock releases (contextlib.ExitStack).
type remoteExitStack struct {
	mu       sync.Mutex
	releases []func()
}

func (s *remoteExitStack) Push(release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releases = append(s.releases, release)
}

// PopAll moves the callbacks to a new stack (ExitStack.pop_all).
func (s *remoteExitStack) PopAll() *remoteExitStack {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := &remoteExitStack{releases: s.releases}
	s.releases = nil
	return out
}

// Close releases in reverse order.
func (s *remoteExitStack) Close() {
	s.mu.Lock()
	releases := s.releases
	s.releases = nil
	s.mu.Unlock()
	for i := len(releases) - 1; i >= 0; i-- {
		releases[i]()
	}
}

// remoteTryLock takes a lock without waiting; false when it is held.
func remoteTryLock(stack *remoteExitStack, name string) bool {
	var release func()
	if e := Try(func() { release = remoteLocked(name, false, "") }, "BlockingIOError"); e != nil {
		return false
	}
	stack.Push(release)
	return true
}

type remoteHostRetry struct {
	host  string
	retry *Retry
}

type remoteBlocked struct {
	host string
	exc  *PyErr
}

func remoteCertRetry(pr int, target, sha, base, host string) *Retry {
	return NewRetry(P.Data, "cert", NewMap(
		"pr", pr,
		"head", sha,
		"target", target,
		"base", base,
		"host", host,
		"settings", P.Settings.Get("certification"),
		"spec", remoteSpec(host),
	))
}

// remoteBlockedHosts returns the hosts whose retry limit refuses another
// attempt, in order.
func remoteBlockedHosts(retries []remoteHostRetry) []remoteBlocked {
	var blocked []remoteBlocked
	for _, r := range retries {
		if e := Try(r.retry.Check, "RetryLimit"); e != nil {
			blocked = append(blocked, remoteBlocked{r.host, e})
		}
	}
	return blocked
}

// RemoteCertifyOpts are certify's keyword arguments.
type RemoteCertifyOpts struct {
	Attempt  int
	Admitted string // host already admitted by the router ("" for None)
	OnStatus func(phase string)
}

// remoteCertify certifies wt at sha for one target and returns the exit code.
func remoteCertify(wt string, pr int, target, sha, base string, o RemoteCertifyOpts) int {
	slotsCfg, _ := P.Get("certification", "slots", NewMap()).(*Map)
	slots := remoteStrings(slotsCfg.GetOr(target, []any{}))
	if len(slots) == 0 {
		panic(ValueError("no hosts configured in certification.slots." + target))
	}
	path := filepath.Join(P.Data, "logs")
	MkdirMode(path, 0o700, false, true)
	short := sha[:min(9, len(sha))]
	host := o.Admitted
	if host == "" {
		host = "pending"
	}
	status := func(phase string) {
		if o.OnStatus != nil {
			o.OnStatus(phase)
		}
		remoteRecord("cert-state", "--target", target, "--sha", short, "--machine", host, "--task", os.Getpid(), pr, phase)
	}
	var (
		code    int
		retry   bool
		logPath string
		ctx     map[string]any
		done    bool
	)
	func() {
		stack := &remoteExitStack{}
		defer stack.Close()
		if !remoteTryLock(stack, fmt.Sprintf("job-%d-%s-%s.lock", pr, target, sha)) {
			code, done = 0, true
			return
		}
		status("queued")
		required := false
		for _, t := range asList(P.Get("certification", "must_run", []any{})) {
			if t == target {
				required = true
			}
		}
		var retries []remoteHostRetry
		for _, key := range slots {
			retries = append(retries, remoteHostRetry{key, remoteCertRetry(pr, target, sha, base, key)})
		}
		retries = remoteDedupRetries(retries)
		retryOf := map[string]*Retry{}
		for _, r := range retries {
			retryOf[r.host] = r.retry
		}
		deadline := remoteMonotonic() + remoteFloat(P.Get("certification", "slot_timeout", 2700))
		for host == "pending" {
			blocked := remoteBlockedHosts(retries)
			if len(blocked) == len(retries) {
				status("error")
				parts := make([]string, len(blocked))
				for i, b := range blocked {
					parts[i] = b.host + ": " + b.exc.Msg
				}
				panic(&PyErr{Type: "RetryLimit", Msg: strings.Join(parts, "; ")})
			}
			isBlocked := map[string]bool{}
			for _, b := range blocked {
				isBlocked[b.host] = true
			}
			var waiting []any
			for _, c := range asList(LoadMap(filepath.Join(P.Data, "state.json")).GetOr("certs", []any{})) {
				cm, _ := c.(*Map)
				if cm.Get("status") == "queued" {
					waiting = append(waiting, cm.Get("target"))
				}
			}
			var unavailable []string
			for key, state := range remoteCertHostStates(slots) {
				if isBlocked[key] {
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
				preferred := remoteSpec(key).Get("cert_priority")
				if preferred != target && remoteContains(waiting, preferred) {
					continue
				}
				n, _ := AsInt(remoteSpec(key).GetOr("slots", 1))
				for slot := 0; slot < n; slot++ {
					if remoteTryLock(stack, fmt.Sprintf("cert-host-%s-%d.lock", key, slot)) {
						host = key
						break
					}
				}
				if host != "pending" {
					break
				}
			}
			if host == "pending" {
				if !required && len(unavailable) == len(slots) {
					if len(blocked) > 0 {
						status("error")
						panic(&PyErr{Type: "RetryLimit", Msg: "No alternative host available; " + blocked[0].exc.Msg})
					}
					status("skipped")
					remoteRecord("log", fmt.Sprintf("PR #%d: %s cert skipped; no host available (%s)", pr, target, strings.Join(unavailable, ", ")))
					code, done = 0, true
					return
				}
				if !required && remoteMonotonic() >= deadline {
					status("skipped")
					code, done = 0, true
					return
				}
				remoteSleep(30)
			}
		}
		hostRetry := retryOf[host]
		var info any
		if e := Try(func() {
			hostRetry.Observe("head-check", func() {
				info = remoteJSONGh("pr", "view", strconv.Itoa(pr), "--json", "headRefOid")
			})
		}, retryActionErrors...); e != nil {
			status("error")
			panic(e)
		}
		if Idx(info, "headRefOid") != sha {
			status("superseded")
			code, done = 0, true
			return
		}
		status("running")
		var command []string
		isRemote := false
		if e := Try(func() {
			hostRetry.Observe("configuration", func() {
				ctx = remoteCertArgs(wt, pr, target, sha, base, host)
				isRemote = len(P.SSH(host)) > 0
				kind := "local"
				var def any = []any{"just", "certify"}
				if isRemote {
					kind, def = "remote", []any{}
				}
				command = P.Command("certification", kind+"_command", def, ctx)
				if len(command) == 0 {
					panic(ValueError("certification." + kind + "_command is required"))
				}
				command = append(command, P.Command("certification", target+"_args", nil, ctx)...)
				command = append(command, P.Expand(remoteSpec(host).GetOr("cert_args", []any{}), "", ctx)...)
				if o.Admitted != "" {
					command = append(command, P.Command("certification", "routed_"+kind+"_args", nil, ctx)...)
				}
			})
		}, retryActionErrors...); e != nil {
			status("error")
			panic(e)
		}
		logPath = filepath.Join(path, fmt.Sprintf("cert-%d-%s-%s.log", pr, target, short))
		var start int64
		var previousMtime any = 0
		if fi, err := os.Stat(logPath); err == nil {
			start = fi.Size()
			mt := fi.ModTime()
			previousMtime = float64(mt.Unix()) + float64(mt.Nanosecond())*1e-9
		}
		code = 1
		failureClass := ""
		capacityDeclined := false
		func() {
			file, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o666)
			if err != nil {
				panic(FromOSError(err, logPath))
			}
			log := bufio.NewWriterSize(file, 8192)
			defer file.Close()
			defer log.Flush()
			fmt.Fprintf(log, "CERT START %s %s\n", IsoFormat(app.Clock.Now().UTC()), Str(previousMtime))
			log.Flush()
			output := RunOpts{Stdout: file, StderrToStdout: true}
			preparationStarted := o.Admitted == ""
			defer func() {
				if preparationStarted {
					if e := Try(func() {
						cleanup := remoteCertHostCommand(host, "cleanup", ctx)
						if len(cleanup) > 0 && isRemote {
							out := output
							out.Timeout, out.Check = 1800, true
							remoteRemote(host, cleanup, "", out)
						} else if len(cleanup) > 0 {
							out := output
							out.Cwd, out.Timeout, out.Check = wt, 1800, true
							remoteRun(cleanup, out)
						}
					}, "OSError", "SubprocessError"); e != nil {
						fmt.Fprintf(log, "Cleanup failed: %s\n", e.Msg)
						log.Flush()
						if code == 0 {
							code = 1
						}
						if failureClass == "" {
							failureClass = "cleanup-" + retryErrorClass(e)
						}
					}
				}
				fmt.Fprintf(log, "\nCERT END %s\nEXIT %d\n", IsoFormat(app.Clock.Now().UTC()), code)
			}()
			if e := Try(func() {
				ctx["envs"] = ""
				hook := "prepare"
				if o.Admitted != "" {
					hook = "checkout_prepare"
				}
				prepare := remoteCertHostCommand(host, hook, ctx)
				if o.Admitted == "" || len(prepare) > 0 {
					if envs := P.Command("certification", "environments", nil, ctx); len(envs) > 0 {
						ctx["envs"] = strings.TrimSpace(remoteRun(envs, RunOpts{Cwd: wt, CaptureStdout: true, Timeout: 180, Check: true}).Stdout)
						prepare = remoteCertHostCommand(host, hook, ctx)
					}
				}
				if len(prepare) > 0 {
					preparationStarted = true
					out := output
					out.Timeout, out.Check = 3600, true
					if isRemote {
						remoteRemote(host, prepare, "", out)
					} else {
						out.Cwd = wt
						remoteRun(prepare, out)
					}
				}
				if o.Admitted != "" && !remoteCertCapacity(host, ctx, output) {
					capacityDeclined = true
					code = 0
					fmt.Fprintf(log, "%s cannot admit this certification now\n", host)
				} else {
					out := output
					out.Cwd, out.Timeout = wt, 6*3600
					code = remoteRun(command, out).Code
				}
			}, "OSError", "SubprocessError"); e != nil {
				failureClass = retryErrorClass(e)
				fmt.Fprintf(log, "%s\n", e.Msg)
				log.Flush()
			}
		}()
		if capacityDeclined && code == 0 {
			status("skipped")
			code, done = 0, true
			return
		}
		text := ""
		if data, err := os.ReadFile(logPath); err == nil && int64(len(data)) >= start {
			text = strings.ToValidUTF8(string(data[start:]), "�")
		}
		// The project's controller may refuse a host it finds busy (e.g. a
		// lock taken outside these slots): wait for it instead of reporting
		// an error.
		busy := false
		if code != 0 {
			for _, m := range remoteStrings(P.Get("certification", "busy_markers", []any{})) {
				if strings.Contains(text, m) {
					busy = true
				}
			}
		}
		failure := false
		for _, m := range remoteStrings(P.Get("certification", "test_failure_markers", []any{})) {
			if strings.Contains(text, m) {
				failure = true
			}
		}
		if code != 0 {
			kind := failureClass
			if busy {
				kind = "busy"
			} else if failure {
				kind = "tests"
			} else if kind == "" {
				kind = fmt.Sprintf("exit-%d", code)
			}
			hostRetry.Failed(kind, fmt.Sprintf("%s exited %d; output: %s (byte offset %d)", host, code, logPath, start))
		}
		busyRetries := remoteFloat(P.Get("certification", "busy_retries", 1))
		retry = o.Admitted == "" && busy && float64(o.Attempt) < min(1, busyRetries)
		if retry {
			if e := Try(hostRetry.Check, "RetryLimit"); e != nil {
				remoteRecord("log", e.Msg)
				fmt.Fprintln(app.Stderr, e.Msg)
				retry = false
			}
		}
		if retry {
			status("queued")
			remoteRecord("log", fmt.Sprintf("PR #%d: %s cert host %s busy; retrying", pr, target, host))
		} else if code == 0 {
			status("pass")
		} else if failure {
			status("fail")
		} else {
			status("error")
		}
	}()
	if done {
		return code
	}
	if retry {
		remoteSleep(remoteFloat(P.Get("certification", "busy_retry_seconds", 120)))
		return remoteCertify(wt, pr, target, sha, base, RemoteCertifyOpts{Attempt: o.Attempt + 1})
	}
	message := fmt.Sprintf("PR #%d: %s cert exit %d on %s (%s); log %s", pr, target, code, short, host, logPath)
	remoteRecord("log", message)
	values := map[string]any{"message": message}
	for k, v := range ctx {
		values[k] = v
	}
	if notify := P.Command("certification", "notify", nil, values); len(notify) > 0 {
		remoteRun(notify, RunOpts{Timeout: 30})
	}
	return code
}

// remoteContains is `value in values` with Python equality.
func remoteContains(values []any, value any) bool {
	for _, v := range values {
		if JSONEqual(v, value) {
			return true
		}
	}
	return false
}

func remoteCertMain(args []string) int {
	cl := newCommandLine("cert", "WORKTREE TARGET", "Certify the exact published head locally or on a configured host.")
	prFlag := cl.Int("pr", 0, "PR `number` (default: the worktree branch's PR)")
	rest, err := cl.Parse(args)
	if err == nil {
		err = wantArgs(rest, 2, 2, "WORKTREE TARGET")
	}
	slots, _ := P.Get("certification", "slots", NewMap()).(*Map)
	if err == nil {
		err = checkChoice("target", rest[1], slots.Keys())
	}
	if err != nil {
		return cl.Fail(err)
	}
	landingAssertOwner()
	wt := resolvePath(rest[0])
	prRef := ""
	if n := *prFlag; n != 0 {
		prRef = strconv.Itoa(n)
	} else {
		prRef = remoteGit(wt, "symbolic-ref", "--short", "HEAD")
	}
	pr := remoteJSONGh("pr", "view", prRef, "--json", "number,headRefOid,baseRefOid")
	sha := remoteGit(wt, "rev-parse", "HEAD")
	if sha != Idx(pr, "headRefOid") {
		panic(ValueError("certification worktree must be at the current published PR head"))
	}
	return remoteCertify(wt, IdxInt(pr, "number"), rest[1], sha, Str(Idx(pr, "baseRefOid")), RemoteCertifyOpts{})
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
	landingAssertOwner()
	force := *forceFlag
	requested := rest[1:]
	source := requested
	if len(source) == 0 {
		source = remoteStrings(P.Get("certification", "default_targets", []any{}))
	}
	var targets []string
	seen := map[string]bool{}
	for _, t := range source {
		if !seen[t] {
			seen[t] = true
			targets = append(targets, t)
		}
	}
	slots, _ := P.Get("certification", "slots", NewMap()).(*Map)
	unknown := func(names []string) bool {
		for _, n := range names {
			if !slots.Has(n) {
				return true
			}
		}
		return false
	}
	if unknown(requested) || (!certPolicyRouted() && (len(targets) == 0 || unknown(targets))) {
		return cl.Fail(usagef("provide configured certification targets"))
	}
	row := IdxMap(remoteJSONGh("pr", "view", strconv.Itoa(number), "--json", "headRefName,headRefOid,baseRefOid,isCrossRepository"))
	if Truthy(Idx(row, "isCrossRepository")) {
		panic(ValueError("cert-pr needs a branch in the configured repository"))
	}
	sha := IdxStr(row, "headRefOid")
	if head := *headFlag; head != "" && sha != head {
		panic(ValueError("head changed before certification was requested"))
	}
	remoteCheckCertReview(number, sha, force, true)
	stack := &remoteExitStack{}
	defer stack.Close()
	// Per head: a push while an older head certifies must start the new head
	// (the old run is superseded).
	if !remoteTryLock(stack, fmt.Sprintf("cert-pr-%d-%s.lock", number, sha)) {
		fmt.Fprintf(app.Stdout, "PR #%d head %s: certification already running\n", number, sha[:min(9, len(sha))])
		return 0
	}
	// Per PR: the certification worktree serves one head at a time, from
	// preparation through certification and cleanup, so a newer head waits
	// until an older run (stopped at its next head check) releases it.
	if !remoteTryLock(stack, fmt.Sprintf("cert-worktree-pr-%d.lock", number)) {
		fmt.Fprintf(app.Stdout, "PR #%d head %s: waiting for an older certification to release the certification worktree\n", number, sha[:min(9, len(sha))])
		stack.Push(remoteLocked(fmt.Sprintf("cert-worktree-pr-%d.lock", number), true, ""))
	}
	if certPolicyRouted() {
		return remoteCertifyRoute(number, row, requested, slots, force)
	}
	base := Str(Idx(row, "baseRefOid"))
	var runnable []string
	for _, target := range targets {
		hosts := remoteStrings(Idx(slots, target))
		var retries []remoteHostRetry
		for _, h := range hosts {
			retries = append(retries, remoteHostRetry{h, remoteCertRetry(number, target, sha, base, h)})
		}
		blocked := remoteBlockedHosts(remoteDedupRetries(retries))
		if len(blocked) > 0 && len(blocked) == len(hosts) {
			for _, b := range blocked {
				fmt.Fprintf(app.Stderr, "PR #%d %s on %s: %s\n", number, target, b.host, b.exc.Msg)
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
		return declined
	}
	sortedRunnable := append([]string{}, runnable...)
	sort.Strings(sortedRunnable)
	retry := NewRetry(P.Data, "cert-pr", NewMap(
		"pr", number,
		"head", sha,
		"targets", ToAny(sortedRunnable),
		"settings", P.Settings.Get("certification"),
	))
	var wt string
	retry.Observe("prepare", func() {
		remoteCheckCertReview(number, sha, force, false)
		WithLock(fmt.Sprintf("worktree-pr-%d.lock", number), true, "", func() {
			wt = remotePrepareWorktree(number, row, "cert")
		})
		prep := P.Command("certification", "controller_prepare", nil, map[string]any{"pr": number, "sha": sha, "worktree": wt})
		if len(prep) > 0 {
			remoteRun(prep, RunOpts{Cwd: wt, Timeout: 1800, Check: true})
		}
	})
	remoteCheckCertReview(number, sha, force, false)
	codes := make([]int, len(runnable))
	panics := make([]any, len(runnable))
	var wg sync.WaitGroup
	for i, target := range runnable {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { panics[i] = recover() }()
			codes[i] = remoteRun(CLI("cert", "--pr", strconv.Itoa(number), wt, target), RunOpts{}).Code
		}()
	}
	wg.Wait()
	result := declined
	for i := range runnable {
		if panics[i] != nil {
			panic(panics[i])
		}
		result = max(result, codes[i])
	}
	return result
}

// remoteDedupRetries keeps the first position and the last value of each
// host, like a dict comprehension.
func remoteDedupRetries(in []remoteHostRetry) []remoteHostRetry {
	var out []remoteHostRetry
	index := map[string]int{}
	for _, r := range in {
		if i, ok := index[r.host]; ok {
			out[i] = r
			continue
		}
		index[r.host] = len(out)
		out = append(out, r)
	}
	return out
}

// remoteCheckCertReview requires the exact head, an eligible PR and a
// settled review (unless forced).
func remoteCheckCertReview(pr int, head string, force, warn bool) {
	row := landingReview(pr)
	if Idx(row, "headRefOid") != head {
		panic(ValueError("head changed before certification"))
	}
	draftless := row.Copy()
	draftless.Set("isDraft", false)
	if !landingEligible(draftless, DefaultEligible()) {
		panic(ValueError("cert-pr needs an eligible owner or allowlisted bot PR in the configured repository"))
	}
	if !certPolicyReviewState(pr, head, row).Settled() {
		if !force {
			panic(ValueError("review is unsettled on this head; use --force to override"))
		}
		if warn {
			fmt.Fprintf(app.Stderr, "WARNING: forcing certification of unsettled head %s\n", head[:min(9, len(head))])
		}
	}
}

func remoteCheckCertPlanImpl(pr int, sha, base string, force bool) {
	remoteCheckCertReview(pr, sha, force, false)
	row := remoteJSONGh("pr", "view", strconv.Itoa(pr), "--json", "headRefOid,baseRefOid")
	if Idx(row, "headRefOid") != sha || Idx(row, "baseRefOid") != base {
		panic(ValueError("PR head or base changed; abandon the stale certification plan"))
	}
}

// remoteTryAdmitCertHostImpl tries once to reserve a mapped host slot; it
// returns the admitted host ("" for None) and the busy hosts.
func remoteTryAdmitCertHostImpl(pr int, target, sha, base string, hosts []string, stack *remoteExitStack) (string, []string) {
	var busy []string
	for host, state := range remoteCertHostStates(hosts) {
		if state == "offline" || state == "reserved" {
			continue
		}
		if state == "busy" {
			busy = append(busy, host)
			continue
		}
		ctx := remoteCertArgs(P.Checkout, pr, target, sha, base, host)
		admitted := func() bool {
			slotStack := &remoteExitStack{}
			defer slotStack.Close()
			acquired := false
			n, _ := AsInt(remoteSpec(host).GetOr("slots", 1))
			for slot := 0; slot < n; slot++ {
				if remoteTryLock(slotStack, fmt.Sprintf("cert-host-%s-%d.lock", host, slot)) {
					acquired = true
					break
				}
			}
			if !acquired {
				return false
			}
			if !remoteCertCapacity(host, ctx, RunOpts{Discard: true}) {
				return false
			}
			moved := slotStack.PopAll()
			stack.Push(moved.Close)
			return true
		}()
		if !admitted {
			busy = append(busy, host)
			continue
		}
		return host, []string{}
	}
	return "", busy
}

// remoteEvent is threading.Event.
type remoteEvent struct {
	once sync.Once
	ch   chan struct{}
}

func newRemoteEvent() *remoteEvent { return &remoteEvent{ch: make(chan struct{})} }

func (e *remoteEvent) Set() { e.once.Do(func() { close(e.ch) }) }

func (e *remoteEvent) IsSet() bool {
	select {
	case <-e.ch:
		return true
	default:
		return false
	}
}

// Wait blocks up to seconds and reports whether the event is set.
func (e *remoteEvent) Wait(seconds float64) bool {
	select {
	case <-e.ch:
		return true
	case <-app.Clock.After(time.Duration(seconds * float64(time.Second))):
		return e.IsSet()
	}
}

// remoteLayerTarget is one (target, hosts) candidate for a layer.
type remoteLayerTarget struct {
	target string
	hosts  []string
}

// RemoteAdmitOpts are admit_cert_host's keyword arguments; nil pointers
// and a nil InitialBusy mean None.
type RemoteAdmitOpts struct {
	WaitSeconds *float64
	PollSeconds *float64
	LogInterval *float64
	StopEvent   *remoteEvent
	InitialBusy []string
}

// remoteAdmitCertHost waits boundedly for a mapped certification host to
// admit this layer; it returns (target, host, true) once admitted.
func remoteAdmitCertHost(pr int, layer string, targets []remoteLayerTarget, sha, base string, force bool, stack *remoteExitStack, o RemoteAdmitOpts) (string, string, bool) {
	var waitSeconds, pollSeconds float64
	if o.WaitSeconds != nil {
		waitSeconds = *o.WaitSeconds
	} else {
		waitSeconds = remoteFloat(P.Get("certification", "cert_host_wait", remoteCertHostWaitSeconds))
	}
	if o.PollSeconds != nil {
		pollSeconds = *o.PollSeconds
	} else {
		pollSeconds = remoteFloat(P.Get("certification", "cert_host_poll", remoteCertHostPollSeconds))
	}
	logInterval := float64(remoteCertWaitLogInterval)
	if o.LogInterval != nil {
		logInterval = *o.LogInterval
	}
	stopped := func() bool { return o.StopEvent != nil && o.StopEvent.IsSet() }
	waitBudget := max(0.0, waitSeconds)
	poll := max(0.05, pollSeconds)
	deadline := remoteMonotonic() + waitBudget
	var lastLog *float64
	first := true
	for {
		if stopped() {
			return "", "", false
		}
		var busyHosts []string
		if first && o.InitialBusy != nil {
			busyHosts = append([]string{}, o.InitialBusy...)
			first = false
		} else {
			retrying := !first
			if retrying {
				if remoteMonotonic() >= deadline {
					return "", "", false
				}
				remoteCheckCertPlan(pr, sha, base, force)
				if stopped() || remoteMonotonic() >= deadline {
					return "", "", false
				}
			}
			first = false
			for _, t := range targets {
				if stopped() || (retrying && remoteMonotonic() >= deadline) {
					return "", "", false
				}
				host, busy := remoteTryAdmitCertHost(pr, t.target, sha, base, t.hosts, stack)
				if host != "" {
					return t.target, host, true
				}
				for _, candidate := range busy {
					if !remoteHas(busyHosts, candidate) {
						busyHosts = append(busyHosts, candidate)
					}
				}
			}
		}
		if len(busyHosts) == 0 {
			return "", "", false
		}
		now := remoteMonotonic()
		remaining := deadline - now
		if remaining <= 0 {
			return "", "", false
		}
		if stopped() {
			return "", "", false
		}
		if lastLog == nil || now-*lastLog >= logInterval {
			fmt.Fprintf(app.Stdout, "PR #%d head %s: waiting for %s (%s)\n", pr, sha[:min(9, len(sha))], strings.Join(busyHosts, ", "), layer)
			lastLog = &now
		}
		sleepFor := min(poll, remaining)
		if o.StopEvent != nil {
			if o.StopEvent.Wait(sleepFor) {
				return "", "", false
			}
		} else {
			remoteSleep(sleepFor)
		}
	}
}

func remoteHas(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// remoteCertifyRoute certifies the layers the ready router requires on
// mapped local hosts, leaving the rest to hosted CI.
func remoteCertifyRoute(pr int, row *Map, requested []string, slots *Map, force bool) int {
	sha, base := IdxStr(row, "headRefOid"), Str(Idx(row, "baseRefOid"))
	path := certPolicyPlannedPath(pr, sha, base)
	MkdirMode(filepath.Dir(path), 0o700, false, true)
	remoteCheckCertPlan(pr, sha, base, force)
	var layers map[string]bool
	if e := Try(func() { layers = certPolicyRouterLayers(pr, sha, base) },
		"OSError", "ValueError", "KeyError", "TypeError", "SubprocessError"); e != nil {
		detail := e.Msg
		if e.Type == "CalledProcessError" {
			if stderr := strings.TrimSpace(e.Stderr); stderr != "" {
				detail = e.Msg + ": " + stderr
			}
		}
		panic(&PyErr{Type: "ValueError", Msg: "ready router unavailable: " + detail, Cause: e})
	}

	mapping := certPolicyRoutedTargets(layers, slots)
	for _, t := range requested {
		if mapping.Map(t).Len() == 0 {
			panic(ValueError("explicit certification targets must match the ready router plan"))
		}
	}
	latest := certPolicyStatuses(sha)
	for _, v := range latest.Values() {
		if v == "failure" {
			panic(ValueError("local tests failed on this head; fix the failure before readiness"))
		}
	}
	saved, _ := Load(path, NewMap()).(*Map)
	if saved.Get("outcome") == "failure" {
		panic(ValueError("local tests failed on this certification plan"))
	}
	if saved.Get("outcome") == "complete" && len(requested) == 0 {
		fmt.Fprintf(app.Stdout, "PR #%d head %s: certification plan already settled\n", pr, sha[:min(9, len(sha))])
		return 0
	}
	attemptPath := filepath.Join(filepath.Dir(path), fmt.Sprintf("%d-%s-attempts.json", pr, sha))
	attempted, _ := Load(attemptPath, NewMap()).(*Map)
	if attempted == nil {
		attempted = NewMap()
	}
	for _, v := range attempted.Values() {
		if v == "fail" {
			panic(ValueError("local tests failed on this certification head"))
		}
	}
	hosted := map[string]bool{}
	type routable struct {
		layer   string
		targets []remoteLayerTarget
	}
	var routables []routable
	candidates := requested
	if len(candidates) == 0 {
		candidates = mapping.Keys()
	}
	var pendingLayers []string
	for layer := range layers {
		if latest.Get(P.CertPrefix+layer) != "success" {
			pendingLayers = append(pendingLayers, layer)
		}
	}
	sort.Slice(pendingLayers, func(i, j int) bool {
		a, b := pendingLayers[i], pendingLayers[j]
		if (a != "generic") != (b != "generic") {
			return a == "generic"
		}
		return a < b
	})
	for _, layer := range pendingLayers {
		st := latest.Get(P.CertPrefix + layer)
		if st == "pending" || st == "error" || attempted.Has(layer) {
			hosted[layer] = true
			continue
		}
		var layerTargets []remoteLayerTarget
		for _, target := range candidates {
			hostMap := IdxMap(mapping, target)
			var hosts []string
			for _, h := range hostMap.Keys() {
				if hostMap.Get(h) == layer {
					hosts = append(hosts, h)
				}
			}
			if len(hosts) > 0 {
				layerTargets = append(layerTargets, remoteLayerTarget{target, hosts})
			}
		}
		if len(layerTargets) == 0 {
			hosted[layer] = true
			continue
		}
		routables = append(routables, routable{layer, layerTargets})
	}

	type initialItem struct {
		layer, target, host string
		stack               *remoteExitStack
	}
	type waitingItem struct {
		layer   string
		targets []remoteLayerTarget
		busy    []string
	}
	var initial []initialItem
	var waiting []waitingItem
	waitSeconds := max(0.0, remoteFloat(P.Get("certification", "cert_host_wait", remoteCertHostWaitSeconds)))
	func() {
		ok := false
		defer func() {
			if !ok {
				for _, it := range initial {
					it.stack.Close()
				}
			}
		}()
		for _, r := range routables {
			layerStack := &remoteExitStack{}
			admittedTarget, admittedHost := "", ""
			var busyHosts []string
			func() {
				fine := false
				defer func() {
					if !fine {
						layerStack.Close()
					}
				}()
				for _, t := range r.targets {
					host, busy := remoteTryAdmitCertHost(pr, t.target, sha, base, t.hosts, layerStack)
					if host != "" {
						admittedTarget, admittedHost = t.target, host
						break
					}
					for _, candidate := range busy {
						if !remoteHas(busyHosts, candidate) {
							busyHosts = append(busyHosts, candidate)
						}
					}
				}
				fine = true
			}()
			if admittedHost != "" {
				initial = append(initial, initialItem{r.layer, admittedTarget, admittedHost, layerStack})
			} else {
				layerStack.Close()
				if len(busyHosts) > 0 && waitSeconds > 0 {
					waiting = append(waiting, waitingItem{r.layer, r.targets, busyHosts})
				} else {
					hosted[r.layer] = true
				}
			}
		}
		ok = true
	}()

	if len(initial) > 0 || len(waiting) > 0 {
		stopEvent := newRemoteEvent()
		var attemptLock, wtLock sync.Mutex
		wt := ""
		wtBlocked := false

		ensureWorktree := func() string {
			wtLock.Lock()
			defer wtLock.Unlock()
			if wt != "" || wtBlocked {
				return wt
			}
			remoteCheckCertPlan(pr, sha, base, force)
			if e := Try(func() {
				WithLock(fmt.Sprintf("worktree-pr-%d.lock", pr), false, "", func() {
					wt = remotePrepareWorktree(pr, row, "cert")
				})
			}, "BlockingIOError"); e != nil {
				wtBlocked = true
				stopEvent.Set()
			}
			return wt
		}

		type outcome struct {
			layer, result string
		}
		runLayer := func(layer, target, host string, layerStack *remoteExitStack) (out outcome) {
			defer layerStack.Close()
			defer func() {
				if r := recover(); r != nil {
					stopEvent.Set()
					panic(r)
				}
			}()
			if stopEvent.IsSet() {
				return outcome{layer, ""}
			}
			worktree := ensureWorktree()
			if worktree == "" {
				return outcome{layer, "hosted"}
			}
			remoteCheckCertPlan(pr, sha, base, force)
			phase := ""
			func() {
				attemptLock.Lock()
				defer attemptLock.Unlock()
				attempted.Set(layer, "started")
				Save(attemptPath, attempted)
			}()
			remoteCertify(worktree, pr, target, sha, base, RemoteCertifyOpts{
				Admitted: host, OnStatus: func(value string) { phase = value },
			})
			func() {
				attemptLock.Lock()
				defer attemptLock.Unlock()
				attempted.Set(layer, phase)
				Save(attemptPath, attempted)
			}()
			if phase == "fail" {
				stopEvent.Set()
			}
			return outcome{layer, phase}
		}

		waitAndRun := func(layer string, layerTargets []remoteLayerTarget, busyHosts []string) outcome {
			layerStack := &remoteExitStack{}
			var target, host string
			var admitted bool
			func() {
				defer func() {
					if r := recover(); r != nil {
						layerStack.Close()
						stopEvent.Set()
						panic(r)
					}
				}()
				target, host, admitted = remoteAdmitCertHost(pr, layer, layerTargets, sha, base, force, layerStack,
					RemoteAdmitOpts{StopEvent: stopEvent, InitialBusy: busyHosts})
			}()
			if !admitted {
				layerStack.Close()
				if stopEvent.IsSet() {
					return outcome{layer, ""}
				}
				return outcome{layer, "hosted"}
			}
			return runLayer(layer, target, host, layerStack)
		}

		total := len(initial) + len(waiting)
		results := make([]outcome, total)
		panics := make([]any, total)
		var wg sync.WaitGroup
		for i, it := range initial {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { panics[i] = recover() }()
				results[i] = runLayer(it.layer, it.target, it.host, it.stack)
			}()
		}
		for j, it := range waiting {
			i := len(initial) + j
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { panics[i] = recover() }()
				results[i] = waitAndRun(it.layer, it.targets, it.busy)
			}()
		}
		wg.Wait()
		outcomes := NewMap()
		for i := range results {
			if panics[i] != nil {
				panic(panics[i])
			}
			outcomes.Set(results[i].layer, results[i].result)
		}
		for _, v := range outcomes.Values() {
			if v == "fail" {
				Save(path, NewMap("outcome", "failure"))
				return 1
			}
		}
		for _, layer := range outcomes.Keys() {
			if outcomes.Get(layer) != "pass" {
				hosted[layer] = true
			}
		}
	}
	remoteCheckCertPlan(pr, sha, base, force)
	sortedHosted := certPolicySortedLayers(hosted)
	if len(hosted) > 0 {
		fmt.Fprintf(app.Stdout, "PR #%d head %s: hosted fallback for %s\n", pr, sha[:min(9, len(sha))], strings.Join(sortedHosted, ", "))
	}
	if len(requested) == 0 {
		Save(path, NewMap("outcome", "complete", "hosted", ToAny(sortedHosted)))
	}
	return 0
}
