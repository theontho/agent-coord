package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// child is a started job: Wait returns Popen.wait()'s code (negative for a
// signal death).
type child interface {
	Wait() int
	Signal(sig os.Signal) error
	Kill() error
	Pid() int
}

// procChild is a job this client started, pinned by its os.Process (which
// never signals a reaped, reused PID) and checked by checkSignal.
type procChild struct {
	p     *os.Process
	start string   // processIdentity at spawn
	cpu   *float64 // set by Wait: see CPUSeconds
}

// CPUSeconds is the CPU time of the finished job and every descendant it
// waited for, however short it ran; false when unknown. Windows counts only
// the job's first process, so it reports none there.
func (c procChild) CPUSeconds() (float64, bool) {
	if windows || c.cpu == nil || *c.cpu < 0 {
		return 0, false
	}
	return *c.cpu, true
}

func (c procChild) Pid() int { return c.p.Pid }
func (c procChild) Signal(sig os.Signal) error {
	if err := checkSignal(c.p.Pid, c.start); err != nil {
		return err
	}
	return c.p.Signal(sig)
}
func (c procChild) Kill() error {
	if err := checkSignal(c.p.Pid, c.start); err != nil {
		return err
	}
	return c.p.Kill()
}
func (c procChild) Wait() int {
	state, err := c.p.Wait()
	if err != nil || state == nil {
		return 1
	}
	if c.cpu != nil {
		*c.cpu = (state.UserTime() + state.SystemTime()).Seconds()
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -int(ws.Signal())
	}
	return state.ExitCode()
}

// hasScopesFn is hasScopes, replaceable in tests.
var hasScopesFn = hasScopes

// watchOOMFn is watchOOM, replaceable in tests.
var watchOOMFn = watchOOM

// spawnFn is spawnLimited behind the child interface, replaceable in tests.
var spawnFn = func(cmd []string, cores float64, mem int64, env []string, opts SpawnOptions) (child, func(), error) {
	p, closer, err := spawnLimited(cmd, cores, mem, env, opts)
	if err != nil {
		return nil, closer, err
	}
	if p == nil {
		return nil, closer, errors.New("no process started")
	}
	return procChild{p: p, start: processIdentity(p.Pid), cpu: ptr(-1.0)}, closer, nil
}

// Commands of detached runs, replaceable in tests.
var (
	runCommand = func(argv []string, timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("command %q: %w", argv, err)
		}
		return nil
	}
	commandOutput = func(argv []string, timeout time.Duration) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		configureCommandTimeout(cmd)
		data, err := cmd.Output()
		return string(data), err
	}
	executable = stableExecutable
)

var errInterrupted = errors.New("interrupted")

// waitFor polls the lease until it is granted.
func waitFor(leaseID string, reply map[string]any, maxWait *float64, interrupted <-chan struct{}) (map[string]any, error) {
	var deadline time.Time
	if maxWait != nil {
		deadline = time.Now().Add(time.Duration(*maxWait * float64(time.Second)))
	}
	said, saidAt, first := "", time.Time{}, true
	longPoll, polled := false, false
	var told *float64 // the expected start last printed, as seconds from then
	var toldAt time.Time
	for reply["state"] == "waiting" {
		reason := str(reply["reason"])
		// Free capacity changes by the second: repeat at most once a minute.
		if first || (reason != said && time.Since(saidAt) > time.Minute) {
			errln("agent-coord: %s waiting: %s", leaseID, reason)
			said, saidAt, first = reason, time.Now(), false
		}
		// The expected start, when it first comes and when it moves by more
		// than a quarter of the wait it predicted.
		if in, ok := num(reply["expected_in"]); ok && reply["expected_in"] != nil {
			if told == nil || expectedMoved(*told-time.Since(toldAt).Seconds(), in) {
				errln("agent-coord: %s expected to start in %s (an estimate, not a promise)", leaseID, approxDuration(in))
				told, toldAt = &in, time.Now()
			}
		}
		if maxWait != nil && time.Now().After(deadline) {
			if _, err := callFn(map[string]any{"op": "release", "id": leaseID, "why": "max-wait", "pid": getpid()}, "", 120, true); err != nil {
				return nil, err
			}
			errln("agent-coord: gave up waiting")
			return nil, &exitError{code: 75}
		}
		// The service answers a poll as soon as the request starts, and says
		// so; one from before that answers at once, so sleep in between.
		pause := time.Duration(0)
		if polled && !longPoll {
			pause = time.Duration(Poll * float64(time.Second))
		}
		polled = true
		wait := MaxPollWait
		if maxWait != nil {
			wait = math.Min(wait, math.Max(0.1, time.Until(deadline).Seconds()))
		}
		type answer struct {
			reply map[string]any
			err   error
		}
		answered := make(chan answer, 1)
		go func() {
			time.Sleep(pause)
			r, err := callFn(map[string]any{"op": "poll", "id": leaseID, "wait": wait}, "", 120, true)
			answered <- answer{r, err}
		}()
		select {
		case <-interrupted:
			return nil, errInterrupted
		case a := <-answered:
			if a.err != nil {
				return nil, a.err
			}
			reply = a.reply
			longPoll = truthy(reply["long_poll"])
		}
	}
	if reply["state"] != "granted" {
		return nil, fail("agent-coord: lease %s vanished", leaseID)
	}
	return reply, nil
}

func envKeyMatches(kv, key string) bool {
	k, _, _ := strings.Cut(kv, "=")
	return k == key || (windows && strings.EqualFold(k, key))
}

// setEnv sets key=value in env, replacing any earlier value.
func setEnv(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !envKeyMatches(kv, key) {
			out = append(out, kv)
		}
	}
	return append(out, key+"="+value)
}

func getEnv(env []string, key string) string {
	for _, kv := range env {
		if envKeyMatches(kv, key) {
			_, v, _ := strings.Cut(kv, "=")
			return v
		}
	}
	return ""
}

func cmdRun(a *Args) (int, error) {
	command := a.Command
	if len(command) > 0 && command[0] == "--" {
		command = command[1:]
	}
	if len(command) == 0 {
		return 0, fail("agent-coord run: give the command after --")
	}
	if !a.AllowArchive {
		if bad := archiveWrites(command, cwd(), archiveMounts()); len(bad) > 0 {
			return 0, fail("%s", "agent-coord: the HDD archive pool holds reference archives only; run "+
				"heavy work on the SSDs (/home, /mnt/Windows). This command would work "+
				"or write there: "+strings.Join(bad, "; ")+". Reading inputs from it is "+
				"fine. Override with --allow-archive (e.g. archiving a finished result).")
		}
	}
	if err := autoSize(a); err != nil {
		return 0, err
	}
	if a.Detach {
		return 0, detachedRun(a, command)
	}
	return runWithRetry(a, command)
}

// isWSLCommand reports whether command invokes wsl or wsl.exe.
func isWSLCommand(command []string) bool {
	if len(command) == 0 {
		return false
	}
	base := command[0]
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	return strings.EqualFold(base, "wsl") || strings.EqualFold(base, "wsl.exe")
}

// runLeasedFn is runLeased, replaceable in tests.
var runLeasedFn = runLeased

// runLeased leases, runs the command once and releases; retry carries a
// retry's attempt, retry_of and mem_from (oomretry.go) into its request.
func runLeased(a *Args, command []string, retry map[string]any, outcome *runOutcome) (int, error) {
	pid := getpid()
	inSystemd := a.ManagedUnit != "" && goos == "linux"
	if inSystemd && unitPID(a.ManagedUnit) != pid {
		return 0, fail("agent-coord: managed run must be the named systemd service's main process")
	}
	req := leaseRequest(a, pid)
	if a.WSL || (goos == "windows" && isWSLCommand(command)) {
		req["wsl"] = true
	}
	req["run_unit"] = nilIfEmpty(a.ManagedUnit)
	req["private_tmp"] = PrivateTmp && !a.SharedTmp
	if a.Ports > 0 {
		req["ports"] = a.Ports
	}
	// Only a command in a scope of its own can be resized while it runs.
	req["resizable"] = a.MaxCores != nil && !inSystemd && hasScopesFn()
	// A command in a scope of its own goes in its project's slice (Linux).
	req["scoped"] = goos == "linux" && !inSystemd && hasScopesFn()
	// macOS uses nice 19 and work-conserving darwinCaps when idle.
	req["share_capable"] = goos == "darwin"
	req["idle"] = a.Idle
	for k, v := range retry {
		req[k] = v
	}
	reply, err := request(req)
	if err != nil {
		return 0, err
	}
	warnSize(reply)
	warnProtocol(reply)
	leaseID := str(reply["id"])
	outcome.leaseID = leaseID

	var (
		mu           sync.Mutex
		job          child
		running      bool
		caps         Caps
		stoppingUnit bool
		once         sync.Once
	)
	interrupted := make(chan struct{})
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case sig := <-sigs:
				mu.Lock()
				stoppingUnit = a.ManagedUnit != "" && sig == syscall.SIGTERM
				if job != nil && running {
					if caps != nil {
						caps.Resume() // a stopped job cannot act on the signal
					}
					if !windows {
						_ = job.Signal(sig)
					} else if sig == syscall.SIGTERM {
						_ = job.Kill()
					}
					// Windows: Ctrl+C/Ctrl+Break reach the child through the console.
				} else {
					once.Do(func() { close(interrupted) })
				}
				mu.Unlock()
			}
		}
	}()

	end := map[string]any{}
	defer func() {
		mu.Lock()
		stopping := stoppingUnit
		mu.Unlock()
		if !stopping {
			release := map[string]any{"op": "release", "id": leaseID, "agent": a.Agent, "pid": pid}
			for k, v := range end {
				release[k] = v
			}
			outcome.release, _ = callFn(release, "", 120, true)
		}
	}()
	interrupt := func() (int, error) {
		end["code"], end["why"] = 130, "interrupted"
		return 130, nil
	}

	if a.ExclusiveMemory && !truthy(reply["exclusive_memory"]) {
		return 0, fail("agent-coord: the service does not support --exclusive-memory")
	}
	granted, err := waitFor(leaseID, reply, a.MaxWait, interrupted)
	if errors.Is(err, errInterrupted) {
		return interrupt()
	}
	if err != nil {
		return 0, err
	}
	if a.ExclusiveMemory && !truthy(granted["exclusive_memory"]) {
		return 0, fail("agent-coord: the service did not grant --exclusive-memory")
	}
	cores := grantedCores(granted, a.cores())
	low, high := a.cores(), a.cores()
	rangeText := ""
	if a.MaxCores != nil {
		high = *a.MaxCores
		rangeText = fmt.Sprintf(" of %s:%s", g(low), g(high))
	}
	errln("agent-coord: %s started (%s cores%s, %s)", leaseID, g(cores), rangeText, humanCap(float64(a.mem())))
	if truthy(granted["mixed_core_classes"]) {
		errln("agent-coord: %s: %s", leaseID, mixedCoreWarning)
	} else if truthy(granted["slow_cores_only"]) {
		errln("agent-coord: %s: %s", leaseID, slowCoreWarning)
	}
	leaseFile := leaseFilePath(leaseID, pid)
	info := leaseInfo{Lease: leaseID, Min: low, Max: high, Granted: cores, Reason: "granted", Time: round(nowFn(), 1)}
	if err := writeLeaseFile(leaseFile, info); err != nil {
		errln("agent-coord: %s: lease file: %v", leaseID, err)
	}
	defer removeLeaseFile(leaseFile)
	env := setEnv(os.Environ(), "COMPUTE_LEASE_CORES", strconv.Itoa(max(int(cores), 1)))
	if has(granted, "total_cores") {
		env = setEnv(env, "COMPUTE_LEASE_TOTAL_CORES", gv(granted["total_cores"]))
		env = setEnv(env, "COMPUTE_LEASE_FAST_CORES", gv(granted["fast_cores"]))
	}
	env = threadEnv(env, cores)
	env = setEnv(env, "COMPUTE_LEASE_MIN", g(low))
	env = setEnv(env, "COMPUTE_LEASE_MAX", g(high))
	env = setEnv(env, "COMPUTE_LEASE_FILE", leaseFile)
	env = setEnv(env, "COMPUTE_LEASE_MEM", strconv.FormatInt(a.mem()/MiB, 10)) // MiB, for --local_resources and the like
	// Each lock's generation (fencing token), for tools that record it
	// with shared results.
	if gens, ok := granted["lock_gens"].(map[string]any); ok && len(gens) > 0 {
		env = setEnv(env, "AGENT_COORD_LOCK_GEN", genText(gens))
	}
	// JVMs size their heap from the host's RAM, not the scope's limit, and
	// get killed at it: tell them the lease's memory (heap up to 60% of it).
	java := fmt.Sprintf("-XX:MaxRAM=%d -XX:MaxRAMPercentage=60", a.mem())
	env = setEnv(env, "JAVA_TOOL_OPTIONS", strings.TrimSpace(getEnv(env, "JAVA_TOOL_OPTIONS")+" "+java))
	// A private temp directory the service made at the grant and removes
	// when the lease ends (a job killed at its memory cap never runs its own
	// cleanup). Older services send none.
	privateDir := ""
	if tmp := str(granted["tmp"]); tmp != "" && ownedDirFn(tmp) {
		privateDir = tmp
		for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
			env = setEnv(env, key, tmp)
		}
	}
	env = leasePortsEnv(env, a, leaseID, granted)
	diskSlotName := str(granted["disk_slot"])
	diskSlotPath := str(granted["disk_slot_path"])
	diskSlotSize := int64(fv(granted["disk_slot_size"]))
	if diskSlotPath != "" {
		env = setEnv(env, "AGENT_COORD_DISK", diskSlotPath)
		if diskSlotName != "" {
			env = setEnv(env, "AGENT_COORD_DISK_SLOT", diskSlotName)
		}
		errln("agent-coord: %s disk slot %s -> %s (%s)", leaseID, diskSlotName, diskSlotPath, human(float64(diskSlotSize)))
	}
	elastic := truthy(granted["elastic"])
	if a.Jobserver {
		if js, err := startJobserverFn(privateDir, cores); err != nil {
			jobserverNote(leaseID, err)
		} else {
			defer js.Close()
			env = jobserverEnv(env, cores, js.Path())
			if elastic {
				js.Follow(leaseFile)
			}
		}
	}
	if !(a.CoreDumps || CoreDumps) {
		noCoreDumpsFn()
	}
	if a.Tmpfs != nil && *a.Tmpfs > 0 {
		var warn string
		command, env, warn = wrapTmpfs(command, env, privateDir, *a.Tmpfs)
		if warn != "" {
			errln("agent-coord: %s: %s", leaseID, warn)
		}
	}
	opts := SpawnOptions{Unit: fmt.Sprintf("%s%s-%d", ScopePrefix, leaseID, pid)}
	if scope := str(granted["scope"]); scope != "" {
		// The service names the scope (and resizes it by that name).
		if !anyScope.MatchString(scope) {
			return 0, fail("agent-coord: bad scope name %s", quoteText(scope))
		}
		opts.Unit = strings.TrimSuffix(scope, ".scope")
	}
	if slice := str(granted["slice"]); slice != "" && anySlice.MatchString(slice) {
		opts.Slice = slice // older services name none: the manager's default slice
	}
	if cpus := str(granted["allowed_cpus"]); cpus != "" && anyCPUSet.MatchString(cpus) {
		opts.AllowedCPUs = cpus
	}
	opts.Share = int(clamp(fv(granted["cpu_share"]), 0, 10000))
	opts.Idle = a.Idle
	if a.MaxCores != nil && !elastic {
		errln("agent-coord: %s cannot be resized (no systemd scope); it keeps %s cores", leaseID, g(cores))
	}
	if inSystemd {
		opts = SpawnOptions{NoScope: true}
	} else if windows && a.ManagedUnit != "" {
		opts = SpawnOptions{Stdout: os.Stdout, Stderr: os.Stderr, Idle: a.Idle}
	}
	opts.RequireCap = a.ExclusiveMemory
	opts.Lease = leaseID
	select {
	case <-interrupted:
		return interrupt()
	default:
	}
	mu.Lock()
	started, closer, err := spawnFn(command, cores, a.mem(), env, opts)
	if err != nil {
		mu.Unlock()
		return 0, fail("agent-coord: could not run %s: %v", command[0], err)
	}
	if closer != nil {
		defer closer()
	}
	job, running = started, true
	var allowBurst atomic.Bool
	if v, ok := granted["cpu_burst"].(bool); ok {
		allowBurst.Store(v)
	} else {
		allowBurst.Store(!truthy(granted["reserve"]) && !truthy(granted["exclusive_locks"]) && numOr(granted, "headroom", 0) == 0)
	}
	if (darwin && DarwinCaps) || windows {
		// macOS: sampled caps; Windows: the job object's memory warnings
		// and CPU rate switching (nil for a command without a job).
		caps = startCaps(job.Pid(), cores, a.mem(), capsNotice(a, leaseID))
		if g, ok := caps.(interface{ setBurstAllowed(*atomic.Bool) }); ok {
			g.setBurstAllowed(&allowBurst)
		}
	}
	mu.Unlock()
	if pid := job.Pid(); pid > 1 && a.ManagedUnit == "" && !windows { // Windows ends the job with its client
		go func() {
			// So the lease outlives this process if it is killed (best effort).
			_, _ = callFn(map[string]any{"op": "poll", "id": leaseID, "pid": getpid(), "job_pid": pid}, "", 0, true)
		}()
	}
	stopFollowing := make(chan struct{})
	followCtx, cancelFollow := context.WithCancel(context.Background())
	defer cancelFollow()
	var oom *oomWatch
	if goos == "linux" && !opts.NoScope && opts.Unit != "" && hasScopesFn() {
		oom = watchOOMFn(job.Pid(), opts.Unit+".scope", stopFollowing)
	}
	var following sync.WaitGroup
	if goos == "darwin" && caps != nil && !DarwinCPUHardCap && !a.IO {
		following.Add(1)
		go func() {
			defer following.Done()
			ticker := time.NewTicker(time.Duration(math.Max(Poll, 0.25) * float64(time.Second)))
			defer ticker.Stop()
			for {
				select {
				case <-followCtx.Done():
					return
				case <-ticker.C:
					rep, err := callFn(map[string]any{"op": "poll", "id": leaseID}, "", 0, false)
					if err == nil {
						if b, ok := rep["cpu_burst"].(bool); ok {
							allowBurst.Store(b)
						}
					}
				}
			}
		}()
	}
	if elastic {
		following.Add(2)
		go func() {
			defer following.Done()
			reportScopeReadyContext(followCtx, leaseID, job.Pid(), opts.Unit+".scope")
		}()
		go func() {
			defer following.Done()
			signal := func(int) error { return job.Signal(notifySignal) }
			if notifySignal == nil {
				signal = nil
			}
			followGrantContext(followCtx, leaseID, job.Pid(), leaseFile, info, a.NotifySignal,
				time.Duration(Poll*float64(time.Second)), signal)
		}()
	}
	code := job.Wait()
	if timed, ok := job.(interface{ CPUSeconds() (float64, bool) }); ok {
		if secs, ok := timed.CPUSeconds(); ok {
			end["cpu_s"] = round(secs, 2)
		}
	}
	cancelFollow()
	close(stopFollowing)
	following.Wait()
	oomKills, oomPeak := oom.result()
	if oomPeak == 0 {
		oomPeak = a.mem() // no memory.peak (kernels before 5.19): it reached its cap
	}
	mu.Lock()
	running = false
	mu.Unlock()
	if caps != nil {
		caps.Close()
	}
	why := ""
	if caps != nil && caps.Why() != "" {
		end["why"] = caps.Why()
		why = fmt.Sprintf("stopped over --mem %s", humanCap(float64(a.mem())))
		errln("agent-coord: %s was stopped for using more than --mem %s (peak %s); lease more",
			leaseID, humanCap(float64(a.mem())), humanCap(float64(caps.Peak())))
	} else if oomKills > 0 {
		// memory.oom.group: the kernel killed the whole job at MemoryMax.
		end["why"] = "oom"
		why = fmt.Sprintf("killed at --mem %s (peak %s)", humanCap(float64(a.mem())), humanCap(float64(oomPeak)))
		errln("agent-coord: %s was killed at --mem %s (peak %s): out of memory, the whole job was stopped; lease more",
			leaseID, humanCap(float64(a.mem())), humanCap(float64(oomPeak)))
	} else if code == -9 {
		why = fmt.Sprintf("killed (memory over --mem %s?)", humanCap(float64(a.mem())))
		errln("agent-coord: %s was killed; if it used more than --mem %s, lease more", leaseID, humanCap(float64(a.mem())))
	} else if code != 0 && diskSlotPath != "" && diskSlotQuotaHitFn(diskSlotPath, diskSlotSize) {
		end["why"] = "disk-quota"
		why = fmt.Sprintf("hit disk slot quota (%s, %s)", diskSlotName, human(float64(diskSlotSize)))
		errln("agent-coord: %s %s: writes past the cap failed with EDQUOT/ENOSPC; lease a larger --disk-slot",
			leaseID, why)
	}
	if a.DiskSlotKeep && diskSlotName != "" {
		errln("agent-coord: %s kept disk slot %s (%s); reuse with --disk-slot %s or release with: agent-coord disk-pool release %s",
			leaseID, diskSlotName, diskSlotPath, diskSlotName, diskSlotName)
	}
	if code < 0 {
		end["signal"] = -code
		if why == "" {
			why = fmt.Sprintf("signal %d", -code)
		}
		code = 128 - code
	}
	end["code"] = code
	if code != 0 {
		if why == "" {
			why = fmt.Sprintf("exit %d", code)
		}
		outcome.why = why // told to --notify-on-fail by runWithRetry, unless it retries
	}
	return code, nil
}

// notifyFailure tells --notify-on-fail's recipients that the command failed,
// so an unattended job's failure doesn't sit unnoticed in a log.
func notifyFailure(a *Args, leaseID, why string) {
	text := fmt.Sprintf("FAILED: %s (%s, %s) in %s", a.Label, leaseID, why, cwd())
	if _, err := request(map[string]any{"op": "send", "agent": a.Agent, "cwd": cwd(), "to": a.NotifyOnFail,
		"text": text}); err != nil {
		errln("agent-coord: could not send the failure notice: %s", text)
	}
}

// capsNotice reports a cap acting on stderr and in the running agent's inbox.
func capsNotice(a *Args, leaseID string) func(kind, text string) {
	verbs := map[string]string{
		"warn": "warning", "term": "stopping", "kill": "killing",
		"throttle": "throttling", "unthrottle": "no longer throttling",
		"penalty": "penalty", "penalty-lifted": "penalty lifted for", "penalty-decayed": "penalty decayed for",
	}
	return func(kind, text string) {
		verb, ok := verbs[kind]
		if !ok {
			verb = kind
		}
		line := fmt.Sprintf("agent-coord: %s %s (%s): %s", verb, leaseID, a.Label, text)
		errln("%s", line)
		switch kind {
		case "warn", "term", "throttle":
			_, _ = request(map[string]any{"op": "notice", "id": leaseID,
				"text": strings.TrimPrefix(line, "agent-coord: ")})
		case "penalty", "penalty-lifted", "penalty-decayed":
			action := "entered"
			if kind == "penalty-lifted" {
				action = "lifted"
			} else if kind == "penalty-decayed" {
				action = "decayed"
			}
			tier, level := parsePenaltyNotice(text)
			_, _ = request(map[string]any{
				"op": "notice", "id": leaseID,
				"text":     strings.TrimPrefix(line, "agent-coord: "),
				"event":    "penalty",
				"action":   action,
				"tier":     tier,
				"level":    level,
				"resource": "mem",
			})
		}
	}
}

func parsePenaltyNotice(text string) (tier, level int) {
	if _, after, ok := strings.Cut(text, "P"); ok && len(after) > 0 && after[0] >= '1' && after[0] <= '9' {
		tier = int(after[0] - '0')
	}
	if _, after, ok := strings.Cut(text, "level "); ok {
		end := 0
		for end < len(after) && after[end] >= '0' && after[end] <= '9' {
			end++
		}
		level, _ = strconv.Atoi(after[:end])
	}
	return tier, level
}

func floatArg(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// detachedRun starts this same run as a systemd unit, a launchd job or a
// detached Windows process that outlives the caller.
func detachedRun(a *Args, command []string) error {
	unit, err := unitName(a.Unit)
	if err != nil {
		return fail("agent-coord: %v", err)
	}
	wrap := func(err error) error {
		return fail("agent-coord: could not start detached unit %s: %v", unit, err)
	}
	exe, err := executable()
	if err != nil {
		return wrap(err)
	}
	coresArg := floatArg(a.cores())
	if a.MaxCores != nil {
		coresArg += ":" + floatArg(*a.MaxCores)
	}
	worker := []string{exe, "--as=" + a.Agent, "run", "--label=" + a.Label, "--cores=" + coresArg,
		fmt.Sprintf("--mem=%d", a.mem()), "--headroom=" + floatArg(a.Headroom), "--managed-unit=" + unit}
	for _, f := range []struct {
		on   bool
		name string
	}{{a.IO, "io"}, {a.WSL || (goos == "windows" && isWSLCommand(command)), "wsl"}, {a.Exclusive, "exclusive"}, {a.ExclusiveMemory, "exclusive-memory"}, {a.AllowArchive, "allow-archive"}, {a.Reserve, "reserve"},
		{a.SharedTmp, "shared-tmp"}, {a.CoreDumps, "core-dumps"}, {a.Jobserver, "jobserver"}, {a.Idle, "idle"}} {
		if f.on {
			worker = append(worker, "--"+f.name)
		}
	}
	if a.Expect != nil {
		worker = append(worker, fmt.Sprintf("--expect=%fs", *a.Expect))
	}
	if a.Tmpfs != nil && *a.Tmpfs > 0 {
		worker = append(worker, fmt.Sprintf("--tmpfs=%d", *a.Tmpfs))
	}
	if a.DiskSlotReq != "" {
		worker = append(worker, "--disk-slot="+a.DiskSlotReq)
	} else if a.DiskSlotSize != nil && *a.DiskSlotSize > 0 {
		worker = append(worker, fmt.Sprintf("--disk-slot=%d", *a.DiskSlotSize))
	}
	if a.DiskSlotKeep {
		worker = append(worker, "--keep")
	}
	if a.MaxWait != nil {
		worker = append(worker, fmt.Sprintf("--max-wait=%fs", *a.MaxWait))
	}
	if a.Priority != "" {
		worker = append(worker, "--priority="+a.Priority)
	}
	if a.NotifyOnFail != "" {
		worker = append(worker, "--notify-on-fail="+a.NotifyOnFail)
	}
	if a.Ports > 0 {
		worker = append(worker, fmt.Sprintf("--ports=%d", a.Ports))
	}
	if a.OOMRetry > 0 {
		worker = append(worker, fmt.Sprintf("--oom-retry=%d", a.OOMRetry))
	}
	if a.Peak != nil {
		worker = append(worker, fmt.Sprintf("--peak=%d", *a.Peak))
	}
	if a.FromReservation != "" {
		worker = append(worker, "--from-reservation="+a.FromReservation)
	}
	if a.Project != "" && a.Project != a.Repo {
		worker = append(worker, "--project="+a.Project)
	}
	for _, name := range a.Lock {
		worker = append(worker, "--lock="+name)
	}
	for _, name := range a.ExclusiveLock {
		worker = append(worker, "--exclusive-lock="+name)
	}
	for _, d := range a.Disk {
		worker = append(worker, fmt.Sprintf("--disk=%s:%d", resolvePath(expandUser(d.path)), d.size))
	}
	worker = append(append(worker, "--"), command...)
	dir := cwd()
	type kv struct{ key, value string }
	var overrides []kv
	// The run client's own settings go with it (launchd starts it with no
	// environment of the caller's).
	for _, key := range []string{"AGENT_COORD_RUNTIME_DIR", "AGENT_COORD_STATE_DIR", "AGENT_COORD_DARWIN_QOS",
		"AGENT_COORD_DARWIN_CAPS", "AGENT_COORD_WINDOWS_CPU", "AGENT_COORD_WINDOWS_CPU_WEIGHT",
		"AGENT_COORD_WINDOWS_MEM_WARN"} {
		if v, ok := os.LookupEnv(key); ok {
			overrides = append(overrides, kv{key, v})
		}
	}
	switch goos {
	case "linux":
		help, err := commandOutput([]string{"systemd-run", "--help"}, 5*time.Second)
		if err != nil {
			return wrap(err)
		}
		cmd := []string{"systemd-run", "--user", "--collect", "--unit=" + unit,
			"--property=Type=exec", "--property=KillMode=mixed", "--working-directory=" + dir}
		cmd = append(cmd, "--slice="+projectSlice(a.Project))
		cmd = append(cmd, systemdLimits(a.cores(), a.mem(), limitOptions{idle: a.Idle, exclusiveMemory: a.ExclusiveMemory})...)
		if a.OOMRetry > 0 {
			// The kernel's kill of the command must not take the unit (and
			// this run, its main process) with it: the run retries at a
			// larger MemoryMax.
			for i, p := range cmd {
				if p == "OOMPolicy=kill" {
					cmd[i] = "OOMPolicy=continue"
				}
			}
			if !slices.Contains(cmd, "OOMPolicy=continue") {
				cmd = append(cmd, "-p", "OOMPolicy=continue")
			}
		}
		if strings.Contains(help, "--expand-environment") {
			cmd = append(cmd, "--expand-environment=no")
		} else {
			for i, arg := range worker {
				worker[i] = strings.ReplaceAll(arg, "$", "$$")
			}
		}
		for _, o := range overrides {
			cmd = append(cmd, "--setenv="+o.key+"="+o.value)
		}
		cmd = append(append(cmd, "--"), worker...)
		if err := runCommand(cmd, 20*time.Second); err != nil {
			return wrap(err)
		}
	case "darwin", "windows":
		directory := filepath.Join(filepath.Dir(StateFile), "units")
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return wrap(err)
		}
		log := filepath.Join(directory, unit+".log")
		if goos == "darwin" {
			plist := filepath.Join(directory, fmt.Sprintf("%s.%d.plist", unit, getpid()))
			env := map[string]string{}
			for _, o := range overrides {
				env[o.key] = o.value
			}
			f, err := os.OpenFile(plist, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return wrap(err)
			}
			_, err = f.WriteString(launchdPlist(unit, worker, dir, log, env))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				err = runCommand([]string{"launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), plist}, 15*time.Second)
			}
			_ = os.Remove(plist)
			if err != nil {
				return wrap(err)
			}
		} else {
			f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
			if err != nil {
				return wrap(err)
			}
			err = spawnBackground(worker, dir, f)
			f.Close()
			if err != nil {
				return wrap(err)
			}
		}
		out("log: %s", log)
	default:
		return wrap(errors.New("detached runs are unsupported on this platform"))
	}
	out("detached: %s", unit)
	return nil
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// launchdRunProcessType is a detached run's launchd ProcessType. Unset
// means Standard, which clamps the whole job to utility QoS and throughput
// tier 2 (a CPU-bound job ran at 11-28% of its speed from a shell, measured
// on macOS 27 under load); Adaptive (without XPC traffic) and Background run
// it at background priority (3-31%), which can starve it for hours (#26).
// Interactive leaves its priority to run, as for an attached run: nice 19,
// the duty cycle, and AGENT_COORD_DARWIN_QOS.
const launchdRunProcessType = "Interactive"

// launchdPlist is the job's property list (keys sorted, as plistlib writes
// them). Never add LowPriorityIO, Nice or a background ProcessType (see
// DarwinQoS; TestLaunchdPlistsNeverBackground).
func launchdPlist(label string, args []string, dir, log string, env map[string]string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	key := func(indent, k string) { fmt.Fprintf(&b, "%s<key>%s</key>\n", indent, xmlEscape(k)) }
	value := func(indent, v string) { fmt.Fprintf(&b, "%s<string>%s</string>\n", indent, xmlEscape(v)) }
	key("\t", "EnvironmentVariables")
	b.WriteString("\t<dict>\n")
	names := make([]string, 0, len(env))
	for k := range env {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		key("\t\t", k)
		value("\t\t", env[k])
	}
	b.WriteString("\t</dict>\n")
	key("\t", "Label")
	value("\t", label)
	key("\t", "ProcessType")
	value("\t", launchdRunProcessType)
	key("\t", "ProgramArguments")
	b.WriteString("\t<array>\n")
	for _, arg := range args {
		value("\t\t", arg)
	}
	b.WriteString("\t</array>\n")
	key("\t", "RunAtLoad")
	b.WriteString("\t<true/>\n")
	key("\t", "StandardErrorPath")
	value("\t", log)
	key("\t", "StandardOutPath")
	value("\t", log)
	key("\t", "WorkingDirectory")
	value("\t", dir)
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// stableExecutable is this program's path as a detached unit should run it:
// the launcher on PATH (~/.local/bin/agent-coord) when it leads to this
// binary, not the versioned file it resolves to, which an update replaces
// (a unit's restart would then fail to find it, #91).
func stableExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	candidates := []string{}
	if found, err := exec.LookPath("agent-coord"); err == nil {
		candidates = append(candidates, found)
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "agent-coord"))
	}
	return stablePath(exe, candidates), nil
}

// stablePath is the first candidate that is a different path to the same
// file as exe, or exe.
func stablePath(exe string, candidates []string) string {
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return exe
	}
	for _, c := range candidates {
		if !filepath.IsAbs(c) {
			continue
		}
		if target, err := filepath.EvalSymlinks(c); err == nil && target == real {
			return c
		}
	}
	return exe
}
