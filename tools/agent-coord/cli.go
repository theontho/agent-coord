package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const helpText = `agent-coord - share this computer's CPU and RAM between agents, and message them

QUOTA
  agent-coord check [--io] [--cores N|MIN:MAX] [--mem SIZE] [--peak SIZE] [--exclusive | --exclusive-lock NAME]
      Exit 0 if a lease that size would start now, else 1 with the reason
      and when it would be expected to start if it joined the line now (an
      estimate). --json adds free cores and memory, the line's length and
      expected_start/expected_in/expected_source.
      --hosts H1,H2,local asks each machine (over ssh; local is this one)
      and ranks them: those that could start it first, then the soonest
      expected start, then by free cores.
      --explain lists every rule as "agent-coord why" does, for this probe.
  agent-coord why ID [--json]
      Why waiting request ID has not started: every rule on its own (not
      just the first that blocks), pass or FAIL with the numbers and the
      leases responsible (with their predicted ends), its place in line and
      the backfill verdict, fair share, the expected start, and what would
      let it start now (a smaller --mem from its label's learned estimate,
      --cores MIN:MAX, another host).
  agent-coord run [--io] [--cores N|MIN:MAX] [--mem SIZE] [--peak SIZE] --label TEXT [--exclusive | --exclusive-lock NAME]
                  [--headroom N] [--expect D] [--max-wait D] [--priority ship]
                  [--detach --unit NAME] [--shared-tmp] [--tmpfs SIZE] [--disk-slot SIZE|slotN [--keep]] [--core-dumps] [--jobserver] [--ports N] [--idle]
                  [--notify-on-fail AGENT|all] [--notify-signal] [--oom-retry[=N]] [--project NAME] -- CMD ...
      Wait in line until N cores and SIZE of RAM are free, then run CMD capped
      at them (systemd scope: CPUQuota, MemoryMax; exceeding MemoryMax kills
      CMD). Timing runs (--exclusive, --exclusive-lock or positive --headroom)
      use normal priority with the same limits. Ordinary runs use nice 19 and
      idle IO on Linux, nice 19 on macOS and idle priority on Windows.
      status --json shows process_priority (normal or low) separately from
      queue priority. On mixed-core Windows systems, both kinds of run can
      use fast cores without pinning.
      On macOS the client samples the tree each second: it throttles sustained
      CPU over N (stop/continue duty cycle) and stops CMD past 1.2x SIZE.
      AGENT_COORD_DARWIN_QOS=utility adds a utility QoS clamp for ordinary
      runs (never background priority). On Windows CMD runs in a job object
      (weight-based CPU sharing, a hard cap of N while another timing run
      holds cores, job memory limit with a warning at 90%;
      allocations past the limit fail). CMD sees COMPUTE_LEASE_CORES=N:
      give its tools that many threads. COMPUTE_LEASE_FAST_CORES and
      COMPUTE_LEASE_TOTAL_CORES count fast and total physical cores in
      its starting CPU set, not its quota. The lease ends when CMD exits.
      While it waits it prints the expected start (an estimate), again when
      that moves by more than a quarter.
      CMD gets a private TMPDIR (also TMP, TEMP), removed when the lease ends
      however it ends (--shared-tmp: keep the usual temp directory; --tmpfs SIZE:
      back it with a size-capped tmpfs on Linux via bwrap, counted against --mem),
      and runs without core dumps (--core-dumps: allow them). --notify-on-fail sends
      AGENT (or all) a message when CMD fails or is killed. CMD also sees
      COMPUTE_LEASE_MEM (MiB), e.g. for Bazel's --local_resources.
      On Linux the scope sits in leases.slice/leases-PROJECT.slice (CPU
      shared by weight: agent CLIs first, then projects by weight) with
      MemoryHigh at 90% of SIZE; past SIZE the kernel kills the whole job
      (exit 137, why: oom). --idle: CPU only when the project's other leases
      leave some (CPUWeight=idle).
      --oom-retry[=N] (for --detach; CMD must be safe to re-run): after CMD is
      killed for memory, run it again (once, or up to N times) at the larger
      of 1.5x --mem and the label's raised estimate; never after other
      failures or past the lease capacity.
      --reserve holds capacity for later work (it needs --expect); a run or
      hold with --from-reservation ID then starts at once in part of that
      capacity, which goes back to the reservation when it ends.
      run, hold and check warn on stderr when --mem is under what the label
      needed (a recent memory kill, or its last runs' peaks) or over twice
      its estimate, --cores is over twice its learned claim, or --disk is
      under its recent growth or over twice its estimate (history --peaks).
  --cores MIN:MAX  Elastic lease (prefer it for builds and test suites; Linux
                with a systemd user session): starts as soon as MIN cores are
                free, with as many up to MAX as a fixed --cores N would
                start with then (past its project's fair share only into
                free cores while no other project waits). While it
                runs the service may shrink its cap toward MIN (when others
                wait, or when it uses under half for 2 min) and grow it back
                toward MAX; never below MIN, never killed for this.
                COMPUTE_LEASE_FILE names a file rewritten atomically on each
                change: line 1 the cores to use
                now, line 2 JSON (lease, min, max, granted, reason, time); poll
                it. Also COMPUTE_LEASE_MIN/_MAX. Without a systemd scope (macOS,
                Windows, --detach) it is granted MIN and fixed. A single N is a
                fixed lease, never resized: keep fixed leases for timing runs.
  --notify-signal  Also send SIGUSR1 to CMD (only the process run starts) when
                its elastic grant changes. It TERMINATES a command without a
                SIGUSR1 handler, including sh -c, make and other wrappers:
                prefer polling the lease file.
  --jobserver   Be a GNU make jobserver for the lease (Linux, macOS): nested
                make (4.4+), cargo and ninja (1.13+) share N job slots
                instead of each running N jobs. Sets MAKEFLAGS and
                CARGO_MAKEFLAGS (-jN --jobserver-auth=fifo:PATH); call make
                without -j, which would start a jobserver of its own. Elastic
                grants add slots, and a shrink withholds them as jobs finish.
  --ports N     A block of N free TCP ports for the lease, freed when it
                ends: AGENT_COORD_PORT_BASE, AGENT_COORD_PORTS (and PORT when
                N is 1). For ports that stay put across runs use
                agent-coord serve                Run the service (its service manager does).
  agent-coord ports.
  --project NAME   Fair-share group: counts on its own only if NAME is listed
                under [projects.NAME] in the config; otherwise the project is
                the git repository (its main checkout's folder, worktrees
                included; for hold, the held process's where readable).
  agent-coord hold [--io] [--cores N] [--mem SIZE] --label TEXT
                   [--pid PID] [--pidfile PATH] [--unit NAME] [--exclusive]
      Register a job that is already running (no waiting: it is running),
      until PID exits. Prints the lease ID. Holding a VM's qemu PID replaces
      its measured use with the lease. A PID file or unit follows restarts.
  agent-coord hold --label watch:NAME --pid PID --owner-pid PID --expect D
      Register a watcher without a compute lease. D is a hard expiry.
  agent-coord poll ID [--json]   Track a lease across process restarts; --json
      adds a waiting request's position and expected start (an estimate).
  agent-coord release ID [--force]
      End a lease or queued request. Another agent's needs --force (they
      are told, and its locks cool as after a crash).
  agent-coord demote ID [--headroom N]
      Turn a running --exclusive lease into a --headroom lease (default 2
      cores kept unclaimed) so other work can start beside it. Happens by
      itself once one is held an hour while others wait.
  --io          For downloads, uploads and disk streaming: start without
                waiting for free cores (memory, disk, locks, headroom and a
                whole-machine --exclusive still apply) and count measured CPU
                use, even during warmup. Defaults to 1 core and 512M.
                Memory counts at least the requested size, or more if the
                process tree uses more.
  --cores, --mem
                Optional: left out, they are chosen from what the label's
                earlier runs used, else similar labels' (the same but for
                numbers and hashes), else the project's, else a small default,
                and printed. --reserve needs both.
  --peak SIZE   The job's measured peak memory (e.g. from another host or a
                cloud run). Admission counts it plus 15% instead of --mem,
                which stays the hard cap. Without it, a --mem over twice the
                label's measured peak gets a warning with a suggested size.
  --exclusive   Whole-machine exclusive: wait until no other lease is held,
                then keep new ones waiting until this one ends. Small requests
                (<= 2 cores, 6G, no disk) may still start while it waits, for
                its first 30 min of waiting only.
  --exclusive-lock NAME
                Exclusive on resource NAME only (e.g. gpu, for a GPU timing
                run): holds NAME like --lock, waits until nobody else holds it,
                and its cores count in full (unless --io) so they stay
                guaranteed. CPU-only leases still run beside it in the rest of
                the machine. Repeatable. Prefer it to --exclusive.
  --headroom N  Start only when N cores beyond this lease are unclaimed
                (non-IO leases counted at their full size), and keep them unclaimed
                while it runs: bounds CPU contention for timing runs.
                With Linux cpuset delegation, this and --exclusive-lock
                prefer fast cores and warn about mixed or slow-only pins.
                Headroom need not be fast. status --json and check --json
                report fast_cores and total_cores (read-only on macOS and Windows).
  --expect D    Expected run time (e.g. 10m), not a time limit. Defaults to the
                90th percentile of the last 20 successful runs for this agent/label,
                or 30m without history. Safe backfill may pass a blocked head.
  --max-wait D  Give up (exit 75) if not started within D (30m, 2h).
  --priority ship  Join the line ahead of every request without a priority
                (behind earlier ship requests and exclusive requests past
                their pass window). Running leases are never
                pre-empted; jobs behind it backfill only when they do not
                delay it (or the other priority requests waiting). On run and
                check.
  --disk PATH:SIZE  Reserve SIZE of free space on PATH's disk for the job's
                peak (temp + outputs); repeatable. Waits until it's free
                beyond other reservations and a 20G margin. The service
                measures how far the disk's free space drops while the lease
                runs and learns it per label.
  --disk-slot SIZE|slotN  Lease a pre-provisioned quota'd directory from the
                disk pool (Linux; see disk-pool setup): waits for a free slot
                >= SIZE (or kept slotN), empties a free slot, exports
                AGENT_COORD_DISK (and AGENT_COORD_DISK_SLOT), and empties it
                at lease end. --keep preserves contents for a follow-up job.
                Writes past the cap fail inside the job (why: disk-quota).
  --lock NAME   Hold named resource NAME (windows-vm, gpu, nas-io, ...) for
                the lease; waits while anyone else holds it, or, for a counted
                resource ([resources.NAME] count = N), while all N slots are
                taken. Repeatable. CMD sees AGENT_COORD_LOCK_GEN=gpu:42,vm:7,
                each lock's generation. A label starting with one of a
                resource's labels = [...] takes a slot without --lock.

RESOURCES
  agent-coord phase [ID] (--exclusive-lock NAME | --release NAME)
      Acquire or release an exclusive lock on a running lease. Without ID,
      use the enclosing run. Acquisition fails if the lock or capacity is busy.
  agent-coord lock NAME --reason TEXT [--pid PID] [--ttl D] [--json]
      Own NAME (a VM, the GPU, the NAS link ...) until unlock, PID exits or
      D passes. Fails if someone else holds it. Prints the lock's generation
      (fencing token): every grant of NAME gets a higher one, never reused.
      After an unclean loss (holder died, TTL lapsed, forced) NAME cools for
      lock_delay seconds (default 15) before anyone may take it. For a
      counted resource ([resources.NAME] count = N) it takes one of N slots
      (each slot cools on its own); locking again with another --pid takes
      another slot, so a launcher can hold one per agent session.
  agent-coord lock NAME --extend --ttl D [--gen N]
      Push your lock's expiry to D from now, keeping its generation.
  agent-coord unlock NAME [--gen N] [--force]
      --gen N frees NAME only if it is still generation N (also with
      --force): a lock you lost (TTL, crash, force) is never your successor's
      to free. Forcing another agent's lock tells it, and NAME cools. On a
      counted resource --gen N picks the slot; without it, your only one.
  agent-coord ports [--count N] [--json]
      Print the first port of this worktree's (agent's) block of N (default
      20) ports from the pool ([ports] range = "20000-29999", block = 20 in
      the config), skipping ports something listens on. Sticky: the same
      block every time, until --release or the agent goes unseen for 7 days.
  agent-coord ports --release | --list [--json]
  run refuses to work or write on the HDD archive pool (ZFS, /mnt/nas): its
  working directory, or -o/--outdir/-T/--tmp-dir/... values there. Reading
  references from it is fine. --allow-archive overrides (archiving a result).

AGENT SESSIONS (Linux RAM ceiling)
  agent-coord agent [--name NAME] -- CMD [ARG ...]
      Start an agent CLI in its own scope (agent-NAME-PID.scope) in
      agents.slice, then exec CMD unchanged (terminal, signals, exit status).
      Use it in wrapper scripts, mise [wrappers] or aliases for claude, codex,
      copilot, gemini, pi and the like. Nothing is placed when already in
      agents.slice; without systemd and cgroup v2 (macOS, Windows,
      containers) CMD just runs, after one warning.
  agent-coord agent --adopt [--pid PID] [--name NAME] [--quiet] [--strict]
      Move an agent CLI that is already running (by default the nearest
      ancestor that is not a shell or wrapper) and its process tree into
      agents.slice. Never fails the caller: it says why in one line and exits
      0 (--strict: 1). For session-start hooks.
  agent-coord agent --status [--pid PID] [--json]
      Exit 0 if the agent runs in agents.slice (or a lease scope), 1 if not,
      2 where there is none.
  agent-coord delegate setup|undo|status [--dry-run] [--json]
      Install or remove the optional Linux root drop-in
      (/etc/systemd/system/user@.service.d/agent-coord-delegate.conf) that
      delegates io and cpuset to user managers (run setup/undo through
      sudo-session run --). status shows the delegated controllers and the
      root block scheduler.
  agent-coord disk-pool setup --fs xfs|btrfs|zfs --path DIR --slots "4x50G,4x200G" [--owner USER] [--dataset POOL/DS] [--base-projid N] [--dry-run]
      One-time root setup (via sudo-session run --) of a pre-provisioned pool
      of quota'd directories on Linux (refuses ext4 because project IDs are
      bypassable). Prints every command it runs.
  agent-coord disk-pool status [--json]
  agent-coord disk-pool release (slotN|--all) [--force]
      Show pool slots, or empty and free kept slots.

MESSAGES
  agent-coord send --to AGENT|all TEXT
  agent-coord inbox [--wait D] [--all] [--peek] [--everyone] [--json]
      Unread messages (then marked read; --peek leaves them unread,
      --everyone shows all agents').
  agent-coord agents                       Agents seen, newest first.
  eval "$(agent-coord [--as NAME] session [--pid PID])"
      Opt-in session token for your agent name: prints AGENT_COORD_AS and
      AGENT_COORD_SESSION for the shell, and every request from it carries
      the token. While NAME has a session, lock, unlock, release, phase and
      inbox refuse another session's token (requests without one still
      work, with a warning). Running it again replaces the token; if the old
      one was in use, NAME's inbox is told two sessions share the name.
      --pid PID ends the session when PID exits; --end ends it now.

  agent-coord status [--json]              Leases, line (with expected starts),
                                           warnings, free capacity, active
                                           projects and their shares, host
                                           pressure (PSI, Linux) and agents'
                                           penalty tiers; --json adds each
                                           lease's predicted end.
  agent-coord history [--since D] [--json] Lease events (requested, waiting,
                                           started, resized, frozen, thawed,
                                           ended, cancelled, penalty) with
                                           wait/run times and measured peaks
                                           (memory, cores); default last 24h.
  agent-coord history --host [--since D] [--json]
      The whole machine each minute: cores busy, used by leases and by agent
      CLIs, and claimed; requests waiting; CPU, memory and io pressure.
  agent-coord history --peaks [PREFIX] [--last N] [--since D] [--json]
      Per label starting with PREFIX: measured memory and CPU peaks of its
      last N (40) runs in D (30 days), and the --mem, --cores and --disk the
      service learns from them: decayed 95th percentile + 15% (raised at once
      after a memory kill; x (1 + 1/n) with under 5 runs).
  agent-coord alerts [--since D] [--json]  Alerts raised and cleared (default last
                                           24h): idle-with-queue, long-wait,
                                           failing-unattended, stalled-lease,
                                           disk-low, pressure.
  agent-coord replay FILE [--policy NAME] [--cores N] [--mem SIZE] [--outside N] [--since D] [--json]
      Run the jobs in a history file through admission again on a simulated
      clock and compare the delay by run length with what was recorded.
      Policies: current, short-pass, shortest-first, shared (share_cpu).
      Give --cores and --mem for a file from another machine, and --outside
      for the cores used outside leases when there is no host.jsonl beside it.
  agent-coord report [--days N] [--by label|as|repo] [--top N] [--bedside] [--bedside-dir DIR] [--bedside-compare] [--json]
      Per label (or agent, or repo) over the last N (30) days: jobs, queue
      wait, run time, reserved vs used cores and memory, OOM kills and crash
      signals, CPU efficiency, suggested --cores/--mem, energy/power/GPU
      totals when measured, and the groups that reserved the most memory they
      never used (GiB-hours). --bedside merges historical bedside jobs/*.jsonl
      records without double-counting; --bedside-compare compares side by side.
  agent-coord jobs [--since D] [--days N] [--by label|as|repo] [--top N] [--bedside] [--bedside-dir DIR] [--bedside-compare] [--overlay ID] [--json]
      Completed job telemetry (CPU, memory, disk I/O, PSI, per-PID GPU/VRAM,
      apportioned watts, energy Wh, and power cost). --bedside imports/merges
      bedside jobs/*.jsonl (deduped by lease ID); --bedside-compare compares
      agent-coord vs bedside totals; --overlay ID queries bedside Protocol 4
      history for that job's [start, end] window.
  agent-coord usage [--since D] [--by agent|provider|model|repo|day|pr] [--agent KIND] [--hosts H1,H2] [--live] [--sessions [--limit N]] [--storage] [--rollup] [--refresh-prices] [--bedside] [--bedside-dir DIR] [--bedside-compare] [--local] [--json]
      Token usage and estimated token cost across coding agents (claude, codex, agy,
      gemini, grok, copilot, vscode-copilot, cursor, cursor-agent, pi,
      opencode, amp, hermes, dsh) parsed incrementally from their local session
      logs into 15-minute UTC buckets (default last 7d). --hosts merges across
      SSH peers (same as 'agent-coord fleet'); --storage reports local agent
      log/state disk usage; --sessions and --by pr link root sessions,
      subagents, agent-coord jobs and pr-coord PRs; --refresh-prices updates the
      live model pricing catalog (models.dev, OpenRouter, and OpenRouter
      generation calibration) before scanning; --bedside / --bedside-compare
      merge or compare against bedside's dataset.
  agent-coord fleet [--hosts H1,H2,local] [--since D] [--by agent|provider|model|repo|day|host] [--agent KIND] [--json]
      Aggregate token usage, daily history, top repos, live sessions, and
      deduplicated quotas in parallel across this host and SSH peers.
  agent-coord quota [--provider LIST] [--account NAME] [--refresh] [--cached] [--history] [--events] [--since D] [--json]
      Remaining account quota, reset times, and provider status across agy,
      claude, codex, grok, copilot and opencode-go by default (plus gemini,
      cursor and openrouter via --provider or [quota.accounts.NAME] in
      config.toml), cached for 5 min.
      --history and --events inspect recorded quota history and detected
      chunk-back/reset/spike events (default --since 7d).
      --ingest-claude reads Claude Code statusLine JSON from stdin to record
      live 5h/7d percentages with zero API calls.
  agent-coord credits [--provider LIST] [--days N] [--refresh] [--cached] [--json]
      Organization / API spend and extra credit tracking across Copilot AI
      Credits (1 AIC = $0.01), Anthropic/Claude, OpenAI/Codex, and Google
      Cloud/Gemini (plus [org.credits.NAME] grants in config.toml).
  agent-coord [tui|top] [--tab overview|usage|quotas|sessions|jobs|inbox] [--since D]
                      [--by agent|provider|model|repo|day|pr] [--agent KIND] [--hosts H1,H2]
                      [--privacy 0|1|2] [--no-mouse] [--refresh] [--interval D]
                      [--dump WxH | --dump-ansi WxH] [--keys STR] [--no-color]
      Interactive terminal UI (launched by default when run with no arguments
      on a TTY; prints help when piped). Responsive from mobile (32 cols) to
      wide terminals. Supports mouse clicks/scroll wheel (--no-mouse disables)
      and --privacy 1|2 screenshot redaction (p cycles off/names/all).
      Keys: 1-5/Tab views, j/k scroll, Enter drill-down/job graphs, Esc back,
      w window, v group, a agent, c chart tok$/tok, f fleet toggle, p privacy,
      r refresh, R live quotas/credits/status, ? help, q quit.

PROJECTS
  Use MIN:MAX for everything except timing runs. Fairness between projects
  applies to elastic (MIN:MAX) leases: a waiting request shrinks other
  projects' elastic leases (never below MIN) as far as its project's fair
  share (cores x weight / active projects' weights, weight 1 by default), and
  elastic leases even out toward those shares; a timing run may take them down
  to their MIN, whatever its share. Between projects equally far over their
  shares, the one that used more lately (decayed, usage_half_life 2h) gives
  first. Fixed and timing leases are never shrunk.
  The line stays first come, first served. Optional
  ~/.config/agent-coord/config.toml: resize timings, [projects.NAME] weight = 2
  (bad values are ignored and shown in status).

SERVICE (Windows; on Linux use systemctl --user ... agent-coord)
  agent-coord service install|uninstall|start|stop|restart|status
      install starts the service at logon (HKCU Run key) and now. Without it,
      the CLI starts the service on demand.

Lease anything using more than 2 cores or 2 GB for more than a few minutes.
Running QEMU guests and other unleased load are measured and counted. --as NAME sets who you are
(default: $AGENT_COORD_AS, else your git worktree's folder name). Sizes: 512M, 8G.
`

// Hooks replaced in tests.
var (
	stdout        io.Writer = os.Stdout
	stderr        io.Writer = os.Stderr
	goos                    = runtime.GOOS
	getpid                  = os.Getpid
	noCoreDumpsFn           = noCoreDumps
	ownedDirFn              = ownedDir
	readJobsFn              = readJobs
	readHistoryFn           = readHistory
	nowFn                   = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }
	sleepFn                 = func(seconds float64) { time.Sleep(time.Duration(seconds * float64(time.Second))) }
)

func out(format string, args ...any) { fmt.Fprintf(stdout, format+"\n", args...) }
func errln(format string, args ...any) {
	fmt.Fprintf(stderr, format+"\n", args...)
}

// ---------------------------------------------------------------- parsing

var (
	sizePattern     = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)([KMGT]?)i?B?$`)
	durationPattern = regexp.MustCompile(`^(\d+(?:\.\d+)?)([smhd]?)$`)
	negativeNumber  = regexp.MustCompile(`^-\d+$|^-\d*\.\d+$`)
)

func parseSize(text string) (int64, error) {
	m := sizePattern.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, fmt.Errorf("not a size: %s (e.g. 512M, 8G)", text)
	}
	value, _ := strconv.ParseFloat(m[1], 64)
	scale := map[string]float64{"": 1, "K": 1024, "M": float64(MiB), "G": float64(GiB), "T": float64(GiB) * 1024}
	return int64(value * scale[strings.ToUpper(m[2])]), nil
}

func parseDuration(text string) (float64, error) {
	m := durationPattern.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, fmt.Errorf("not a duration: %s (e.g. 30m, 2h, 7d)", text)
	}
	value, _ := strconv.ParseFloat(m[1], 64)
	return value * map[string]float64{"": 1, "s": 1, "m": 60, "h": 3600, "d": 86400}[m[2]], nil
}

var coresPattern = regexp.MustCompile(`^(\d+(?:\.\d+)?)(?::(\d+(?:\.\d+)?))?$`)

// parseCores is N (fixed) or MIN:MAX (elastic); MAX is nil for a fixed size.
func parseCores(text string) (float64, *float64, error) {
	m := coresPattern.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, nil, fmt.Errorf("not cores: %s (e.g. 4, or 2:8 for MIN:MAX)", text)
	}
	low, _ := strconv.ParseFloat(m[1], 64)
	if low <= 0 {
		return 0, nil, errors.New("cores must be positive")
	}
	if m[2] == "" {
		return low, nil, nil
	}
	high, _ := strconv.ParseFloat(m[2], 64)
	if high < low {
		return 0, nil, fmt.Errorf("MAX below MIN in %s", text)
	}
	if high == low {
		return low, nil, nil
	}
	return low, &high, nil
}

func parseExpect(text string) (float64, error) {
	value, err := parseDuration(text)
	if err != nil {
		return 0, err
	}
	if math.IsInf(value, 0) || math.IsNaN(value) || value <= 0 {
		return 0, errors.New("expect must be a positive finite duration")
	}
	return value, nil
}

type diskSpec struct {
	path string
	size int64
}

func parseDisk(text string) (diskSpec, error) {
	i := strings.LastIndex(text, ":")
	if i <= 0 {
		return diskSpec{}, fmt.Errorf("not PATH:SIZE: %s (e.g. /home:150G)", text)
	}
	size, err := parseSize(text[i+1:])
	if err != nil {
		return diskSpec{}, err
	}
	return diskSpec{text[:i], size}, nil
}

// Args holds every subcommand's options.
type Args struct {
	Agent, Action string

	Idle bool // run --idle: CPUWeight=idle (Linux)
	Host bool // history --host: the per-minute host samples

	File, Policy string  // replay
	Outside      float64 // replay: cores used outside leases

	AutoCores, AutoMem bool // not given: the service picks them (autosize.go)

	IO, Exclusive, Reserve, AllowArchive, Detach, SharedTmp, CoreDumps bool
	NotifyOnFail                                                       string
	JSON, All, Force                                                   bool

	Cores           *float64 // MIN of a MIN:MAX range
	MaxCores        *float64 // MAX of a MIN:MAX range, else nil
	Project         string
	Repo            string // the repository the job runs in (set by validate)
	NotifySignal    bool
	Jobserver       bool // run --jobserver
	Ports           int  // run --ports N
	Count           int  // ports --count N
	ReleasePorts    bool // ports --release
	ListPorts       bool // ports --list
	OOMRetry        int  // run --oom-retry[=N]: retries after a memory kill
	Mem             *int64
	Peak            *int64
	Tmpfs           *int64
	DiskSlotSize    *int64
	DiskSlotReq     string
	DiskSlotKeep    bool
	Hosts           string
	FromReservation string
	Headroom        float64
	ExclusiveLock   []string
	Disk            []diskSpec
	Lock            []string
	Expect          *float64
	Priority        string
	Label           string
	MaxWait         *float64
	PID             *int
	OwnerPID        *int
	Pidfile         *string
	Unit            string
	ManagedUnit     string
	Command         []string

	ID, PhaseLock, Release string
	Since                  *float64
	Peaks                  *string
	Last                   int
	Days                   float64
	DaysSet                bool
	By                     string
	Top                    int
	To                     string
	Text                   []string
	Wait                   *float64
	Peek                   bool
	Everyone               bool
	Name, Reason           string
	TTL                    *float64
	Gen                    *int
	Extend, End            bool
	ServiceAction          string
	DelegateAction         string
	DiskPoolAction         string
	DiskPoolFS             string
	DiskPoolPath           string
	DiskPoolSlots          string
	DiskPoolOwner          string
	DiskPoolDataset        string
	BaseProjID             int
	DryRun                 bool

	UsageBy        string // usage --by agent|provider|model|repo|day|host|pr
	FilterAgent    string // usage --agent KIND
	Limit          int    // usage --sessions --limit N
	Live, Local    bool   // usage --live, --local
	Sessions       bool   // usage --sessions (linked session trees + subagents + coord jobs + PRs)
	Storage        bool   // usage --storage (agent storage disk usage breakdown)
	Rollup         bool   // usage --rollup (compact 365d + rolling 24h pre-aggregated rollup)
	RefreshPrices  bool   // usage --refresh-prices (refresh live pricing catalog + OpenRouter calibration)
	Bedside        bool   // usage/report/jobs --bedside (merge bedside dataset)
	BedsideDir     string // usage/report/jobs --bedside-dir DIR
	BedsideCompare bool   // usage/report/jobs --bedside-compare
	Overlay        string // jobs --overlay ID (query bedside Protocol 4 history for job window)
	JobsGrouped    bool   // jobs --by set explicitly
	Provider       string // quota --provider LIST
	Refresh        bool   // quota --refresh, tui --refresh
	Cached         bool   // quota --cached
	IngestClaude   bool   // quota --ingest-claude
	History        bool   // quota --history
	Events         bool   // quota --events

	Tab      string   // tui --tab overview|usage|quotas|sessions|leases|inbox
	Dump     string   // tui --dump WxH
	DumpANSI string   // tui --dump-ansi WxH
	Keys     string   // tui --keys STR
	Interval *float64 // tui --interval D
	NoColor  bool     // tui --no-color
	NoMouse  bool     // tui --no-mouse
	Privacy  int      // tui --privacy 0|1|2

	Explain bool // check --explain
}

func (a *Args) cores() float64 { return *a.Cores }
func (a *Args) mem() int64     { return *a.Mem }

type option struct {
	name     string
	flag     bool // takes no value
	optional bool // the value may be left out: "" (history --peaks)
	set      func(a *Args, v string) error
}

type usageError struct{ prog, msg string }

func (e *usageError) Error() string { return e.msg }

// Option value parsers.
func parseFloatArg(v string) (float64, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid float value: '%s'", v)
	}
	return f, nil
}

func parseIntArg(v string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, fmt.Errorf("invalid int value: '%s'", v)
	}
	return n, nil
}

func parseUnitArg(v string) (string, error) {
	unit, err := unitName(v)
	if err != nil {
		return "", fmt.Errorf("invalid unit_name value: '%s'", v)
	}
	return unit, nil
}

func parseStringArg(v string) (string, error) { return v, nil }

// choiceError is the usage error for a value outside choices.
func choiceError(v string, choices []string) error {
	quoted := make([]string, len(choices))
	for i, c := range choices {
		quoted[i] = "'" + c + "'"
	}
	return fmt.Errorf("invalid choice: '%s' (choose from %s)", v, strings.Join(quoted, ", "))
}

// valueOpt stores the parsed value in *dest.
func valueOpt[T any](name string, parse func(string) (T, error), dest func(a *Args) *T) option {
	return option{name: name, set: func(a *Args, v string) error {
		x, err := parse(v)
		if err == nil {
			*dest(a) = x
		}
		return err
	}}
}

// ptrOpt stores a pointer to the parsed value (nil: not given).
func ptrOpt[T any](name string, parse func(string) (T, error), dest func(a *Args) **T) option {
	return option{name: name, set: func(a *Args, v string) error {
		x, err := parse(v)
		if err == nil {
			*dest(a) = &x
		}
		return err
	}}
}

// appendOpt is a repeatable option.
func appendOpt[T any](name string, parse func(string) (T, error), dest func(a *Args) *[]T) option {
	return option{name: name, set: func(a *Args, v string) error {
		x, err := parse(v)
		if err == nil {
			*dest(a) = append(*dest(a), x)
		}
		return err
	}}
}

func strOpt(name string, dest func(a *Args) *string) option {
	return valueOpt(name, parseStringArg, dest)
}

func choiceOpt(name string, choices []string, dest func(a *Args) *string) option {
	return valueOpt(name, func(v string) (string, error) {
		if !contains(choices, v) {
			return "", choiceError(v, choices)
		}
		return v, nil
	}, dest)
}

func flagOpt(name string, dest func(a *Args) *bool) option {
	return option{name: name, flag: true, set: func(a *Args, _ string) error { *dest(a) = true; return nil }}
}

var subcommands = []string{"run", "hold", "check", "status", "poll", "phase", "history", "alerts", "report", "jobs",
	"send", "inbox", "agents", "lock", "unlock", "release", "demote", "session", "serve", "service", "ports", "why", "delegate", "disk-pool", "usage", "fleet", "fleet-export", "quota", "credits", "tui", "top", "replay"}

// optionsFor lists a subcommand's options and its required ones.
func optionsFor(action string) ([]option, []string) {
	var opts []option
	var required []string
	switch action {
	case "run", "hold", "check":
		opts = append(opts,
			flagOpt("--io", func(a *Args) *bool { return &a.IO }),
			option{name: "--cores", set: func(a *Args, v string) error {
				low, high, err := parseCores(v)
				if err == nil {
					a.Cores, a.MaxCores = &low, high
				}
				return err
			}},
			strOpt("--project", func(a *Args) *string { return &a.Project }),
			ptrOpt("--mem", parseSize, func(a *Args) **int64 { return &a.Mem }),
			ptrOpt("--peak", parseSize, func(a *Args) **int64 { return &a.Peak }),
			flagOpt("--exclusive", func(a *Args) *bool { return &a.Exclusive }),
			appendOpt("--exclusive-lock", parseStringArg, func(a *Args) *[]string { return &a.ExclusiveLock }),
			valueOpt("--headroom", parseFloatArg, func(a *Args) *float64 { return &a.Headroom }),
			appendOpt("--disk", parseDisk, func(a *Args) *[]diskSpec { return &a.Disk }),
			appendOpt("--lock", parseStringArg, func(a *Args) *[]string { return &a.Lock }),
			ptrOpt("--expect", parseExpect, func(a *Args) **float64 { return &a.Expect }),
		)
		if action != "hold" {
			opts = append(opts,
				choiceOpt("--priority", Priorities, func(a *Args) *string { return &a.Priority }),
				option{name: "--disk-slot", set: func(a *Args, v string) error {
					v = strings.TrimSpace(v)
					if diskSlotNamePattern.MatchString(v) {
						a.DiskSlotReq = v
						a.DiskSlotSize = nil
						return nil
					}
					sz, err := parseSize(v)
					if err != nil {
						return err
					}
					if sz <= 0 {
						return errors.New("disk-slot size must be positive")
					}
					a.DiskSlotSize = &sz
					a.DiskSlotReq = ""
					return nil
				}},
			)
		}
		opts = append(opts, strOpt("--label", func(a *Args) *string { return &a.Label }))
		if action == "check" {
			opts = append(opts, strOpt("--hosts", func(a *Args) *string { return &a.Hosts }),
				flagOpt("--json", func(a *Args) *bool { return &a.JSON }),
				flagOpt("--explain", func(a *Args) *bool { return &a.Explain }))
			break
		}
		required = append(required, "--label")
		opts = append(opts,
			ptrOpt("--max-wait", parseDuration, func(a *Args) **float64 { return &a.MaxWait }),
			flagOpt("--reserve", func(a *Args) *bool { return &a.Reserve }),
			strOpt("--from-reservation", func(a *Args) *string { return &a.FromReservation }),
			valueOpt("--unit", parseUnitArg, func(a *Args) *string { return &a.Unit }),
		)
		if action == "hold" {
			opts = append(opts,
				ptrOpt("--pid", parseIntArg, func(a *Args) **int { return &a.PID }),
				ptrOpt("--owner-pid", parseIntArg, func(a *Args) **int { return &a.OwnerPID }),
				ptrOpt("--pidfile", parseStringArg, func(a *Args) **string { return &a.Pidfile }),
			)
		} else {
			opts = append(opts,
				flagOpt("--allow-archive", func(a *Args) *bool { return &a.AllowArchive }),
				flagOpt("--detach", func(a *Args) *bool { return &a.Detach }),
				strOpt("--managed-unit", func(a *Args) *string { return &a.ManagedUnit }),
				flagOpt("--shared-tmp", func(a *Args) *bool { return &a.SharedTmp }),
				ptrOpt("--tmpfs", parseSize, func(a *Args) **int64 { return &a.Tmpfs }),
				flagOpt("--keep", func(a *Args) *bool { return &a.DiskSlotKeep }),
				flagOpt("--core-dumps", func(a *Args) *bool { return &a.CoreDumps }),
				flagOpt("--idle", func(a *Args) *bool { return &a.Idle }),
				strOpt("--notify-on-fail", func(a *Args) *string { return &a.NotifyOnFail }),
				option{name: "--oom-retry", optional: true, set: func(a *Args, v string) error {
					a.OOMRetry = 1
					if v != "" {
						n, err := parseIntArg(v)
						if err != nil || n < 0 {
							return fmt.Errorf("invalid count: %s", v)
						}
						a.OOMRetry = n
					}
					return nil
				}},
				flagOpt("--notify-signal", func(a *Args) *bool { return &a.NotifySignal }),
				flagOpt("--jobserver", func(a *Args) *bool { return &a.Jobserver }),
				valueOpt("--ports", parsePortCount, func(a *Args) *int { return &a.Ports }),
			)
		}
	case "status", "poll", "why":
		opts = append(opts, flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "ports":
		opts = append(opts,
			valueOpt("--count", parsePortCount, func(a *Args) *int { return &a.Count }),
			flagOpt("--release", func(a *Args) *bool { return &a.ReleasePorts }),
			flagOpt("--list", func(a *Args) *bool { return &a.ListPorts }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "replay":
		opts = append(opts,
			valueOpt("--outside", parseFloatArg, func(a *Args) *float64 { return &a.Outside }),
			strOpt("--policy", func(a *Args) *string { return &a.Policy }),
			ptrOpt("--cores", parseFloatArg, func(a *Args) **float64 { return &a.Cores }),
			ptrOpt("--mem", parseSize, func(a *Args) **int64 { return &a.Mem }),
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "demote":
		opts = append(opts, valueOpt("--headroom", parseFloatArg, func(a *Args) *float64 { return &a.Headroom }))
	case "phase":
		opts = append(opts,
			strOpt("--exclusive-lock", func(a *Args) *string { return &a.PhaseLock }),
			strOpt("--release", func(a *Args) *string { return &a.Release }))
	case "history":
		opts = append(opts,
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }),
			option{name: "--peaks", optional: true, set: func(a *Args, v string) error { a.Peaks = &v; return nil }},
			flagOpt("--host", func(a *Args) *bool { return &a.Host }),
			valueOpt("--last", parseIntArg, func(a *Args) *int { return &a.Last }))
	case "alerts":
		opts = append(opts,
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "report":
		opts = append(opts,
			option{name: "--days", set: func(a *Args, v string) error {
				x, err := parseFloatArg(v)
				if err != nil {
					return err
				}
				a.Days = x
				a.DaysSet = true
				return nil
			}},
			choiceOpt("--by", []string{"label", "as", "repo"}, func(a *Args) *string { return &a.By }),
			valueOpt("--top", parseIntArg, func(a *Args) *int { return &a.Top }),
			flagOpt("--bedside", func(a *Args) *bool { return &a.Bedside }),
			strOpt("--bedside-dir", func(a *Args) *string { return &a.BedsideDir }),
			flagOpt("--bedside-compare", func(a *Args) *bool { return &a.BedsideCompare }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "jobs":
		opts = append(opts,
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			option{name: "--days", set: func(a *Args, v string) error {
				x, err := parseFloatArg(v)
				if err != nil {
					return err
				}
				a.Days = x
				a.DaysSet = true
				return nil
			}},
			option{name: "--by", set: func(a *Args, v string) error {
				choices := []string{"label", "as", "repo"}
				if !contains(choices, v) {
					return choiceError(v, choices)
				}
				a.By = v
				a.JobsGrouped = true
				return nil
			}},
			valueOpt("--top", parseIntArg, func(a *Args) *int { return &a.Top }),
			flagOpt("--bedside", func(a *Args) *bool { return &a.Bedside }),
			strOpt("--bedside-dir", func(a *Args) *string { return &a.BedsideDir }),
			flagOpt("--bedside-compare", func(a *Args) *bool { return &a.BedsideCompare }),
			strOpt("--overlay", func(a *Args) *string { return &a.Overlay }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "send":
		opts = append(opts, strOpt("--to", func(a *Args) *string { return &a.To }))
		required = append(required, "--to")
	case "inbox":
		opts = append(opts,
			ptrOpt("--wait", parseDuration, func(a *Args) **float64 { return &a.Wait }),
			flagOpt("--all", func(a *Args) *bool { return &a.All }),
			flagOpt("--peek", func(a *Args) *bool { return &a.Peek }),
			flagOpt("--everyone", func(a *Args) *bool { return &a.Everyone }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "lock":
		opts = append(opts,
			strOpt("--reason", func(a *Args) *string { return &a.Reason }),
			ptrOpt("--pid", parseIntArg, func(a *Args) **int { return &a.PID }),
			ptrOpt("--ttl", parseDuration, func(a *Args) **float64 { return &a.TTL }),
			flagOpt("--extend", func(a *Args) *bool { return &a.Extend }),
			flagOpt("--force", func(a *Args) *bool { return &a.Force }),
			ptrOpt("--gen", parseIntArg, func(a *Args) **int { return &a.Gen }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "unlock":
		opts = append(opts, flagOpt("--force", func(a *Args) *bool { return &a.Force }),
			ptrOpt("--gen", parseIntArg, func(a *Args) **int { return &a.Gen }))
	case "release":
		opts = append(opts, flagOpt("--force", func(a *Args) *bool { return &a.Force }))
	case "session":
		opts = append(opts, ptrOpt("--pid", parseIntArg, func(a *Args) **int { return &a.PID }),
			flagOpt("--end", func(a *Args) *bool { return &a.End }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "delegate":
		opts = append(opts,
			flagOpt("--dry-run", func(a *Args) *bool { return &a.DryRun }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "disk-pool":
		opts = append(opts,
			strOpt("--fs", func(a *Args) *string { return &a.DiskPoolFS }),
			strOpt("--path", func(a *Args) *string { return &a.DiskPoolPath }),
			strOpt("--slots", func(a *Args) *string { return &a.DiskPoolSlots }),
			strOpt("--owner", func(a *Args) *string { return &a.DiskPoolOwner }),
			strOpt("--dataset", func(a *Args) *string { return &a.DiskPoolDataset }),
			valueOpt("--base-projid", parseIntArg, func(a *Args) *int { return &a.BaseProjID }),
			flagOpt("--dry-run", func(a *Args) *bool { return &a.DryRun }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }),
			flagOpt("--all", func(a *Args) *bool { return &a.All }),
			flagOpt("--force", func(a *Args) *bool { return &a.Force }))
	case "usage":
		opts = append(opts,
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			choiceOpt("--by", []string{"agent", "provider", "model", "repo", "day", "pr"}, func(a *Args) *string { return &a.UsageBy }),
			strOpt("--agent", func(a *Args) *string { return &a.FilterAgent }),
			strOpt("--hosts", func(a *Args) *string { return &a.Hosts }),
			valueOpt("--limit", parseIntArg, func(a *Args) *int { return &a.Limit }),
			flagOpt("--live", func(a *Args) *bool { return &a.Live }),
			flagOpt("--local", func(a *Args) *bool { return &a.Local }),
			flagOpt("--sessions", func(a *Args) *bool { return &a.Sessions }),
			flagOpt("--storage", func(a *Args) *bool { return &a.Storage }),
			flagOpt("--rollup", func(a *Args) *bool { return &a.Rollup }),
			flagOpt("--refresh-prices", func(a *Args) *bool { return &a.RefreshPrices }),
			flagOpt("--bedside", func(a *Args) *bool { return &a.Bedside }),
			strOpt("--bedside-dir", func(a *Args) *string { return &a.BedsideDir }),
			flagOpt("--bedside-compare", func(a *Args) *bool { return &a.BedsideCompare }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "fleet":
		opts = append(opts,
			strOpt("--hosts", func(a *Args) *string { return &a.Hosts }),
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			choiceOpt("--by", []string{"agent", "provider", "model", "repo", "day", "host"}, func(a *Args) *string { return &a.UsageBy }),
			strOpt("--agent", func(a *Args) *string { return &a.FilterAgent }),
			flagOpt("--local", func(a *Args) *bool { return &a.Local }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "fleet-export":
		opts = append(opts,
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			choiceOpt("--by", []string{"agent", "provider", "model", "repo", "day"}, func(a *Args) *string { return &a.UsageBy }),
			strOpt("--agent", func(a *Args) *string { return &a.FilterAgent }),
			flagOpt("--local", func(a *Args) *bool { return &a.Local }))
	case "quota":
		opts = append(opts,
			strOpt("--provider", func(a *Args) *string { return &a.Provider }),
			strOpt("--account", func(a *Args) *string { return &a.Name }),
			flagOpt("--refresh", func(a *Args) *bool { return &a.Refresh }),
			flagOpt("--cached", func(a *Args) *bool { return &a.Cached }),
			flagOpt("--ingest-claude", func(a *Args) *bool { return &a.IngestClaude }),
			flagOpt("--history", func(a *Args) *bool { return &a.History }),
			flagOpt("--events", func(a *Args) *bool { return &a.Events }),
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "credits":
		opts = append(opts,
			strOpt("--provider", func(a *Args) *string { return &a.Provider }),
			option{name: "--days", set: func(a *Args, v string) error {
				x, err := parseFloatArg(v)
				if err != nil {
					return err
				}
				a.Days = x
				a.DaysSet = true
				return nil
			}},
			flagOpt("--refresh", func(a *Args) *bool { return &a.Refresh }),
			flagOpt("--cached", func(a *Args) *bool { return &a.Cached }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "tui", "top":
		opts = append(opts,
			choiceOpt("--tab", []string{"overview", "usage", "quotas", "sessions", "leases", "jobs", "inbox", "messages", "1", "2", "3", "4", "5", "6"}, func(a *Args) *string { return &a.Tab }),
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			choiceOpt("--by", []string{"agent", "provider", "model", "repo", "day", "host", "pr"}, func(a *Args) *string { return &a.UsageBy }),
			strOpt("--agent", func(a *Args) *string { return &a.FilterAgent }),
			strOpt("--hosts", func(a *Args) *string { return &a.Hosts }),
			strOpt("--bedside-dir", func(a *Args) *string { return &a.BedsideDir }),
			flagOpt("--bedside-compare", func(a *Args) *bool { return &a.BedsideCompare }),
			flagOpt("--local", func(a *Args) *bool { return &a.Local }),
			flagOpt("--refresh", func(a *Args) *bool { return &a.Refresh }),
			ptrOpt("--interval", parseDuration, func(a *Args) **float64 { return &a.Interval }),
			strOpt("--dump", func(a *Args) *string { return &a.Dump }),
			strOpt("--dump-ansi", func(a *Args) *string { return &a.DumpANSI }),
			strOpt("--keys", func(a *Args) *string { return &a.Keys }),
			flagOpt("--no-color", func(a *Args) *bool { return &a.NoColor }),
			flagOpt("--no-mouse", func(a *Args) *bool { return &a.NoMouse }),
			valueOpt("--privacy", func(v string) (int, error) {
				n, err := parseIntArg(v)
				if err != nil || n < 0 || n > 2 {
					return 0, fmt.Errorf("expected 0, 1, or 2, got %q", v)
				}
				return n, nil
			}, func(a *Args) *int { return &a.Privacy }))
	}
	return opts, required
}

func looksLikeOption(arg string) bool {
	return strings.HasPrefix(arg, "-") && len(arg) > 1 && !negativeNumber.MatchString(arg)
}

// parseArgs parses the command line. A *usageError means exit 2; errHelp
// means the help was asked for.
var errHelp = errors.New("help")

func parseArgs(argv []string) (*Args, error) {
	a := &Args{Last: MemHistoryKeep, Days: 30, By: "label", Top: 30}
	i := 0
	for ; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--as" {
			if i+1 >= len(argv) || looksLikeOption(argv[i+1]) {
				return nil, &usageError{"agent-coord", "argument --as: expected one argument"}
			}
			i++
			a.Agent = argv[i]
		} else if strings.HasPrefix(arg, "--as=") {
			a.Agent = arg[len("--as="):]
		} else if arg == "-h" || arg == "--help" {
			return nil, errHelp
		} else if looksLikeOption(arg) {
			return nil, &usageError{"agent-coord", "unrecognized arguments: " + strings.Join(argv[i:], " ")}
		} else {
			break
		}
	}
	if i >= len(argv) {
		return nil, &usageError{"agent-coord", "the following arguments are required: action"}
	}
	a.Action = argv[i]
	if !contains(subcommands, a.Action) {
		return nil, &usageError{"agent-coord", "argument action: " + choiceError(a.Action, subcommands).Error()}
	}
	prog := "agent-coord " + a.Action
	opts, required := optionsFor(a.Action)
	seen := map[string]bool{}
	var positionals, extras []string
	rest := argv[i+1:]
	for j := 0; j < len(rest); j++ {
		arg := rest[j]
		if arg == "--" {
			if a.Action == "run" {
				a.Command = append([]string{}, rest[j+1:]...)
			} else {
				positionals = append(positionals, rest[j+1:]...)
			}
			break
		}
		if !looksLikeOption(arg) {
			if a.Action == "run" {
				a.Command = append([]string{}, rest[j:]...)
				break
			}
			positionals = append(positionals, arg)
			continue
		}
		if arg == "-h" || arg == "--help" {
			return nil, errHelp
		}
		name, value, hasValue := strings.Cut(arg, "=")
		var spec *option
		for k := range opts {
			if opts[k].name == name {
				spec = &opts[k]
			}
		}
		if spec == nil {
			extras = append(extras, arg)
			continue
		}
		seen[name] = true
		switch {
		case spec.flag:
			if hasValue {
				return nil, &usageError{prog, fmt.Sprintf("argument %s: ignored explicit argument '%s'", name, value)}
			}
		case spec.optional:
			// run's first positional is its command: give run's values with =.
			if !hasValue && a.Action != "run" {
				if j+1 < len(rest) && !looksLikeOption(rest[j+1]) && rest[j+1] != "--" {
					j++
					value = rest[j]
				}
			}
		default:
			if !hasValue {
				if j+1 >= len(rest) || looksLikeOption(rest[j+1]) || rest[j+1] == "--" {
					return nil, &usageError{prog, fmt.Sprintf("argument %s: expected one argument", name)}
				}
				j++
				value = rest[j]
			}
		}
		if err := spec.set(a, value); err != nil {
			return nil, &usageError{prog, fmt.Sprintf("argument %s: %v", name, err)}
		}
	}
	// Positionals.
	var missing []string
	take := func(dest *string, name string, needed bool) {
		if len(positionals) > 0 {
			*dest, positionals = positionals[0], positionals[1:]
		} else if needed {
			missing = append(missing, name)
		}
	}
	switch a.Action {
	case "poll", "release", "demote", "why":
		take(&a.ID, "id", true)
	case "phase":
		take(&a.ID, "id", false)
	case "replay":
		take(&a.File, "file", true)
	case "lock", "unlock":
		take(&a.Name, "name", true)
	case "service":
		take(&a.ServiceAction, "service_action", true)
		serviceActions := []string{"install", "uninstall", "start", "stop", "restart", "status"}
		if a.ServiceAction != "" && !contains(serviceActions, a.ServiceAction) {
			return nil, &usageError{prog, "argument service_action: " + choiceError(a.ServiceAction, serviceActions).Error()}
		}
	case "delegate":
		take(&a.DelegateAction, "delegate_action", true)
		delegateActions := []string{"setup", "undo", "status"}
		if a.DelegateAction != "" && !contains(delegateActions, a.DelegateAction) {
			return nil, &usageError{prog, "argument delegate_action: " + choiceError(a.DelegateAction, delegateActions).Error()}
		}
	case "disk-pool":
		take(&a.DiskPoolAction, "disk_pool_action", true)
		diskPoolActions := []string{"setup", "status", "release"}
		if a.DiskPoolAction != "" && !contains(diskPoolActions, a.DiskPoolAction) {
			return nil, &usageError{prog, "argument disk_pool_action: " + choiceError(a.DiskPoolAction, diskPoolActions).Error()}
		}
		if a.DiskPoolAction == "release" {
			take(&a.Name, "slot", false)
		}
	case "send":
		if len(positionals) == 0 {
			missing = append(missing, "text")
		}
		a.Text, positionals = positionals, nil
	}
	for _, name := range required {
		if !seen[name] {
			missing = append([]string{name}, missing...)
		}
	}
	if a.Action == "lock" {
		if a.Extend && !seen["--ttl"] {
			missing = append(missing, "--ttl")
		}
		if !a.Extend && !seen["--reason"] {
			missing = append([]string{"--reason"}, missing...)
		}
		if !a.Extend && a.Gen != nil {
			return nil, &usageError{prog, "argument --gen: only with --extend (each lock gets a new generation)"}
		}
	}
	if a.Action == "phase" {
		if a.PhaseLock != "" && seen["--release"] {
			return nil, &usageError{prog, "argument --release: not allowed with argument --exclusive-lock"}
		}
		if !seen["--exclusive-lock"] && !seen["--release"] {
			return nil, &usageError{prog, "one of the arguments --exclusive-lock --release is required"}
		}
	}
	if len(missing) > 0 {
		return nil, &usageError{prog, "the following arguments are required: " + strings.Join(missing, ", ")}
	}
	extras = append(extras, positionals...)
	if len(extras) > 0 {
		return nil, &usageError{"agent-coord", "unrecognized arguments: " + strings.Join(extras, " ")}
	}
	return a, nil
}

// validate is main()'s checks after parsing; it fills in defaults.
func validate(a *Args) error {
	perr := func(msg string) error { return &usageError{"agent-coord", msg} }
	isLease := a.Action == "run" || a.Action == "hold" || a.Action == "check"
	if a.Reserve && !a.IO && isLease && (a.Cores == nil || a.Mem == nil) {
		return perr("--reserve needs --cores and --mem")
	}
	if a.Action == "hold" && a.OwnerPID != nil {
		if a.PID == nil || a.Pidfile != nil || a.Unit != "" {
			return perr("watchers require --pid and cannot follow --pidfile or --unit")
		}
		if a.Cores != nil || a.Mem != nil || a.IO || a.Exclusive || len(a.Lock) > 0 ||
			len(a.ExclusiveLock) > 0 || len(a.Disk) > 0 || a.Headroom != 0 || a.MaxWait != nil || a.Reserve {
			return perr("watchers do not take compute lease options")
		}
	} else if isLease {
		if !a.IO {
			a.AutoCores, a.AutoMem = a.Cores == nil, a.Mem == nil
		}
		if a.Cores == nil {
			a.Cores = ptr(1.0)
		}
		if a.Mem == nil {
			a.Mem = ptr(IODefaultMem)
		}
	}
	if a.MaxCores != nil && (a.Action == "hold" || a.IO || a.Exclusive || len(a.ExclusiveLock) > 0 ||
		a.Headroom != 0 || a.Reserve || a.FromReservation != "") {
		return perr("--cores MIN:MAX is for ordinary run leases; timing runs (--exclusive, " +
			"--exclusive-lock, --headroom), --io, --reserve, --from-reservation and hold take a fixed --cores")
	}
	if a.Agent == "" {
		a.Agent = defaultAgent()
	}
	if isLease && a.OwnerPID == nil {
		// The repository is what fair shares go by (for hold, the held
		// process's, where readable); a --project name counts on its own
		// only when the service's config lists it.
		dir := cwd()
		if a.Action == "hold" && a.PID != nil {
			if held := processCwd(*a.PID); held != "" {
				dir = held
			}
		}
		a.Repo = gitRepo(dir)
		if a.Project == "" {
			a.Project = a.Repo
		}
	}
	if a.Exclusive && len(a.ExclusiveLock) > 0 {
		return perr("--exclusive already excludes everything; drop --exclusive-lock")
	}
	if a.Reserve && a.IO {
		return perr("--reserve counts cores in full; drop --io")
	}
	if a.Reserve && a.Expect == nil {
		return perr("--reserve needs --expect (reserved leases never learn a run time)")
	}
	if a.Action == "hold" && !((a.PID != nil && *a.PID != 0) || (a.Pidfile != nil && *a.Pidfile != "") || a.Unit != "") {
		return perr("hold requires --pid, --pidfile or --unit")
	}
	if a.Action == "ports" && a.ReleasePorts && (a.ListPorts || a.Count > 0) {
		return perr("ports --release takes no --count or --list")
	}
	if a.Action == "ports" && a.ListPorts && a.Count > 0 {
		return perr("ports --list takes no --count")
	}
	if a.Action == "run" && a.Detach != (a.Unit != "") {
		return perr("run --detach and --unit NAME must be used together")
	}
	if a.Action == "run" && a.Tmpfs != nil {
		if *a.Tmpfs <= 0 {
			return perr("--tmpfs must be greater than 0")
		}
		if a.SharedTmp {
			return perr("--tmpfs cannot be used with --shared-tmp")
		}
		if *a.Tmpfs > a.mem() && !a.AutoMem {
			return perr(fmt.Sprintf("--tmpfs %s exceeds --mem %s (tmpfs pages count against --mem)",
				human(float64(*a.Tmpfs)), human(float64(a.mem()))))
		}
	}
	if a.Action == "run" && a.DiskSlotKeep && a.DiskSlotSize == nil && a.DiskSlotReq == "" {
		return perr("--keep requires --disk-slot")
	}
	return nil
}

// run is the CLI: it returns the process's exit code.
func run(argv []string) int {
	if len(argv) == 0 {
		if stdout == os.Stdout && tuiIsTTY(os.Stdin) && tuiIsTTY(os.Stdout) {
			return exitCode(cmdTUI(&Args{Action: "tui"}))
		}
		fmt.Fprint(stdout, helpText)
		return 0
	}
	if argv[0] == "-h" || argv[0] == "--help" || argv[0] == "help" {
		fmt.Fprint(stdout, helpText)
		return 0
	}
	if argv[0] == "--version" || argv[0] == "-V" || argv[0] == "version" {
		fmt.Fprintln(stdout, versionString())
		return 0
	}
	if argv[0] == "agent" {
		return cmdAgent(argv[1:]) // CMD's arguments are never parsed
	}
	a, err := parseArgs(argv)
	if err == nil {
		err = validate(a)
	}
	if err == nil {
		err = dispatch(a)
	}
	return exitCode(err)
}

func exitCode(err error) int {
	var usage *usageError
	var exit *exitError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errHelp):
		fmt.Fprint(stdout, helpText)
		return 0
	case errors.As(err, &usage):
		fmt.Fprintf(stderr, "usage: %s ...\n%s: error: %s\n", usage.prog, usage.prog, usage.msg)
		return 2
	case errors.As(err, &exit):
		if exit.msg != "" {
			fmt.Fprintln(stderr, exit.msg)
		}
		return exit.code
	}
	fmt.Fprintf(stderr, "agent-coord: %v\n", err)
	return 1
}

func dispatch(a *Args) error {
	var code int
	var err error
	switch a.Action {
	case "serve":
		err = serve("", "", Options{})
	case "run":
		code, err = cmdRun(a)
	case "hold":
		err = cmdHold(a)
	case "check":
		code, err = cmdCheck(a)
	case "status":
		err = cmdStatus(a)
	case "history":
		err = cmdHistory(a)
	case "alerts":
		err = cmdAlerts(a)
	case "report":
		err = cmdReport(a)
	case "replay":
		err = cmdReplay(a)
	case "jobs":
		err = cmdJobs(a)
	case "poll":
		code, err = cmdPoll(a)
	case "why":
		code, err = cmdWhy(a)
	case "phase":
		err = cmdPhase(a)
	case "send":
		err = cmdSend(a)
	case "inbox":
		err = cmdInbox(a)
	case "agents":
		err = cmdAgents(a)
	case "ports":
		err = cmdPorts(a)
	case "release":
		var r map[string]any
		if r, err = request(map[string]any{"op": "release", "id": a.ID, "agent": a.Agent, "force": a.Force}); err == nil {
			warnReply(r)
		}
	case "demote":
		var r map[string]any
		if r, err = request(map[string]any{"op": "demote", "id": a.ID, "agent": a.Agent, "headroom": a.Headroom}); err == nil {
			out("%s: counts %s cores, keeps %s unclaimed", a.ID, gv(r["cores"]), gv(r["headroom"]))
		}
	case "lock":
		err = cmdLock(a)
	case "session":
		err = cmdSession(a)
	case "unlock":
		var r map[string]any
		if r, err = request(map[string]any{"op": "unlock", "agent": a.Agent, "name": a.Name, "force": a.Force,
			"gen": nilOr(a.Gen)}); err == nil {
			warnReply(r)
		}
	case "service":
		code, err = cmdService(a.ServiceAction)
	case "delegate":
		code, err = cmdDelegate(a)
	case "disk-pool":
		code, err = cmdDiskPool(a)
	case "usage":
		err = cmdUsage(a)
	case "fleet":
		err = cmdFleet(a)
	case "fleet-export":
		err = cmdFleetExport(a)
	case "quota":
		err = cmdQuota(a)
	case "credits":
		err = cmdCredits(a)
	case "tui", "top":
		err = cmdTUI(a)
	}
	if err != nil {
		return err
	}
	if code != 0 {
		return &exitError{code: code}
	}
	return nil
}

// ---------------------------------------------------------------- helpers

func cwd() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	return dir
}

// resolvePath is Path.resolve(): absolute, symlinks resolved where they exist.
func resolvePath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	// Resolve the longest existing prefix.
	dir, base := filepath.Split(abs)
	dir = filepath.Clean(dir)
	if dir == abs {
		return abs
	}
	return filepath.Join(resolvePath(dir), base)
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nilOr[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func orEmpty(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func leaseRequest(a *Args, pid int) map[string]any {
	dir := cwd()
	disk := map[string]any{}
	for _, d := range a.Disk {
		disk[d.path] = d.size
	}
	repo := a.Repo
	if repo == "" {
		repo = gitRepo(dir)
	}
	return map[string]any{"op": "acquire", "agent": a.Agent, "cwd": dir, "pid": pid,
		"cores": a.cores(), "max_cores": nilOr(a.MaxCores), "mem": a.mem(), "label": a.Label, "io": a.IO,
		"exclusive": a.Exclusive, "locks": orEmpty(a.Lock),
		"exclusive_locks": orEmpty(a.ExclusiveLock), "headroom": a.Headroom,
		"expect": nilOr(a.Expect), "disk": disk, "reserve": a.Reserve,
		"priority": nilIfEmpty(a.Priority), "repo": repo, "project": nilIfEmpty(a.Project),
		"client": ClientVersion, "peak": nilOr(a.Peak),
		"from_reservation": nilIfEmpty(a.FromReservation),
		"disk_slot_size":   nilOr(a.DiskSlotSize), "disk_slot_req": nilIfEmpty(a.DiskSlotReq),
		"disk_slot_keep": a.DiskSlotKeep}
}

// warnSize prints a reply's sizing warnings (--mem, --cores or --disk far
// off what the label's runs measured), one per line.
func warnSize(reply map[string]any) {
	if w := str(reply["warning"]); truthy(reply["warning"]) {
		for _, part := range strings.Split(w, "\n") {
			errln("agent-coord: warning: %s", part)
		}
	}
}

// warnProtocol says when the service speaks another protocol version: one of
// the two was not restarted after an update. Services from before versions
// give none.
func warnProtocol(reply map[string]any) {
	v, ok := num(reply["protocol"])
	switch {
	case !ok || int(v) == ProtocolVersion:
	case int(v) < ProtocolVersion:
		errln("agent-coord: the running service is older than this client; restart it to get everything this version does")
	default:
		errln("agent-coord: the running service is newer than this client; run skill-dump update")
	}
}

// gv formats a decoded number like g.
func gv(v any) string {
	f, ok := num(v)
	if !ok {
		return str(v)
	}
	return g(f)
}

func fv(v any) float64 { f, _ := num(v); return f }

func humanV(v any) string { return human(fv(v)) }

func localTime(seconds float64, layout string) string {
	sec, frac := math.Modf(seconds)
	return time.Unix(int64(sec), int64(frac*1e9)).Local().Format(layout)
}

// ---------------------------------------------------------------- commands

func cmdPoll(a *Args) (int, error) {
	result, err := request(map[string]any{"op": "poll", "id": a.ID})
	if err != nil {
		return 0, err
	}
	switch {
	case a.JSON:
		data, _ := marshal(result)
		out("%s", data)
	case truthy(result["restarting"]):
		out("restarting")
	default:
		out("%s", str(result["state"]))
	}
	if result["state"] == "gone" {
		return 1, nil
	}
	return 0, nil
}

func cmdPhase(a *Args) error {
	name := a.PhaseLock
	if name == "" {
		name = a.Release
	}
	reply, err := request(map[string]any{"op": "phase", "id": nilIfEmpty(a.ID), "pid": getpid(),
		"agent": a.Agent, "name": name, "release": a.Release != ""})
	if err != nil {
		return err
	}
	warnReply(reply)
	out("%s", str(reply["id"]))
	return nil
}

func checkRequest(a *Args) map[string]any {
	disk := map[string]any{}
	for _, d := range a.Disk {
		disk[mountOf(d.path)] = d.size
	}
	agent := a.Agent
	if agent == "" {
		agent = defaultAgent()
	}
	return map[string]any{"op": "check", "cores": a.cores(), "max_cores": nilOr(a.MaxCores), "mem": a.mem(), "io": a.IO,
		"exclusive": a.Exclusive, "locks": orEmpty(a.Lock),
		"exclusive_locks": orEmpty(a.ExclusiveLock), "headroom": a.Headroom,
		"agent": agent, "label": a.Label, "expect": nilOr(a.Expect), "disk": disk,
		"priority": nilIfEmpty(a.Priority), "peak": nilOr(a.Peak),
		"project": nilIfEmpty(a.Project), "repo": nilIfEmpty(a.Repo), "client": ClientVersion,
		"resizable":      a.MaxCores != nil && hasScopesFn(),
		"disk_slot_size": nilOr(a.DiskSlotSize), "disk_slot_req": nilIfEmpty(a.DiskSlotReq)}
}

func cmdCheck(a *Args) (int, error) {
	if a.Hosts != "" {
		if a.Explain {
			return 0, &usageError{"agent-coord check", "--explain is for this machine; drop --hosts"}
		}
		return checkHosts(a) // each host chooses the sizes not given
	}
	if err := autoSize(a); err != nil {
		return 0, err
	}
	req := checkRequest(a)
	if a.Explain {
		req["explain"] = true
	}
	reply, err := request(req)
	if err != nil {
		return 0, err
	}
	warnSize(reply)
	if a.Explain && !a.JSON {
		if _, ok := reply["rules"]; !ok {
			return 0, fail("agent-coord: the service is older than this client and cannot --explain; restart it")
		}
		printExplain("this request", reply)
	} else if a.JSON {
		data, _ := marshal(reply)
		out("%s", data)
	} else if cores, ok := num(reply["cores"]); truthy(reply["ok"]) && ok && a.MaxCores != nil {
		out("ok (%s cores)", g(cores))
	} else if truthy(reply["ok"]) {
		out("ok")
	} else {
		out("no: %s; %s", str(reply["reason"]), expectedText(reply))
	}
	if truthy(reply["ok"]) {
		return 0, nil
	}
	return 1, nil
}

// expectedText is a waiting request's expected start from a reply: "expected
// start ~12m (estimate)", "expected start ? (why)", or "" from an older
// service that sends none.
func expectedText(reply map[string]any) string {
	if _, ok := reply["expected_in"]; !ok {
		return ""
	}
	if reply["expected_in"] == nil {
		if note := str(reply["expected_note"]); note != "" {
			return "expected start ? (" + note + ")"
		}
		return "expected start ?"
	}
	return "expected start " + approxDuration(fv(reply["expected_in"])) + " (estimate)"
}

func cmdHold(a *Args) error {
	dir := cwd()
	if a.OwnerPID != nil {
		reply, err := request(map[string]any{"op": "watch", "agent": a.Agent, "cwd": dir,
			"pid": nilOr(a.PID), "owner_pid": *a.OwnerPID, "label": a.Label, "expect": nilOr(a.Expect)})
		if err != nil {
			return err
		}
		out("%s", str(reply["id"]))
		return nil
	}
	if err := autoSize(a); err != nil {
		return err
	}
	unit := ""
	if a.Unit != "" {
		var err error
		if unit, err = unitName(a.Unit); err != nil {
			return fail("agent-coord: %v", err)
		}
	}
	pidfile := ""
	if a.Pidfile != nil && *a.Pidfile != "" {
		pidfile = resolvePath(expandUser(*a.Pidfile))
	}
	if unit != "" && goos != "darwin" && goos != "linux" {
		return fail("agent-coord hold: use --pidfile on this platform")
	}
	candidates := []int{0, 0, 0}
	if unit != "" {
		candidates[0] = unitPID(unit)
	}
	if pidfile != "" {
		candidates[1] = readPidfile(pidfile)
	}
	if a.PID != nil {
		candidates[2] = *a.PID
	}
	pid := 0
	for _, p := range candidates {
		if p > 0 && alive(p) {
			pid = p
			break
		}
	}
	if pid == 0 && unit == "" && pidfile == "" {
		shown := "None"
		if a.PID != nil {
			shown = strconv.Itoa(*a.PID)
		}
		return fail("agent-coord hold: no process %s", shown)
	}
	req := leaseRequest(a, pid)
	req["running"] = true
	req["unit"] = nilIfEmpty(unit)
	req["pidfile"] = nilIfEmpty(pidfile)
	reply, err := request(req)
	if err != nil {
		return err
	}
	warnSize(reply)
	out("%s", str(reply["id"]))
	return nil
}

func cmdSession(a *Args) error {
	req := map[string]any{"op": "session", "agent": a.Agent, "cwd": cwd(), "end": a.End}
	if a.PID != nil {
		req["pid"] = *a.PID
	}
	r, err := request(req)
	if err != nil {
		return err
	}
	if a.End {
		errln("agent-coord: ended session %s; unset AGENT_COORD_SESSION", str(r["ended"]))
		return nil
	}
	if !truthy(r["session"]) {
		return fail("agent-coord: this service has no sessions (restart it to update)")
	}
	warnReply(r)
	if a.JSON {
		data, _ := marshal(r)
		out("%s", strings.TrimSpace(string(data)))
		return nil
	}
	out("export AGENT_COORD_AS=%s", posixQuote(a.Agent))
	out("export AGENT_COORD_SESSION=%s", posixQuote(str(r["session"])))
	errln("agent-coord: session %s for %s", str(r["id"]), a.Agent)
	return nil
}

// posixQuote single-quotes s for a POSIX shell.
func posixQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func cmdSend(a *Args) error {
	_, err := request(map[string]any{"op": "send", "agent": a.Agent, "cwd": cwd(), "to": a.To,
		"text": strings.Join(a.Text, " ")})
	return err
}

func cmdInbox(a *Args) error {
	wait := 0.0
	if a.Wait != nil {
		wait = *a.Wait
	}
	deadline := time.Now().Add(time.Duration(wait * float64(time.Second)))
	var reply map[string]any
	var messages []any
	warned := false
	for {
		req := map[string]any{"op": "inbox", "all": a.All}
		if a.Peek {
			req["peek"] = true
		}
		if a.Everyone {
			req["everyone"] = true
			req["peek"] = true
		} else {
			req["agent"] = a.Agent
			req["cwd"] = cwd()
		}
		var err error
		reply, err = request(req)
		if err != nil {
			return err
		}
		if !warned {
			warnReply(reply)
			warned = true
		}
		messages, _ = reply["messages"].([]any)
		if len(messages) > 0 || !time.Now().Before(deadline) {
			break
		}
		sleepFn(Poll)
	}
	if a.JSON {
		data, _ := marshal(reply)
		out("%s", data)
		return nil
	}
	for _, item := range messages {
		m, _ := item.(map[string]any)
		out("[%s] %s -> %s: %s", localTime(fv(m["time"]), "15:04"), str(m["from"]), str(m["to"]), str(m["text"]))
	}
	if len(messages) == 0 {
		out("no new messages")
	}
	return nil
}

func cmdAgents(_ *Args) error {
	reply, err := request(map[string]any{"op": "agents"})
	if err != nil {
		return err
	}
	agents, _ := reply["agents"].([]any)
	for _, item := range agents {
		x, _ := item.(map[string]any)
		ago := (nowFn() - numOr(x, "last_seen", 0)) / 60
		cli := ""
		if pid := numOr(x, "pid", 0); pid > 0 {
			cli = fmt.Sprintf("  (%s, pid %.0f)", str(x["cli"]), pid)
		}
		out("  %-32s seen %5.0f min ago  %s%s", str(x["name"]), ago, str(x["cwd"]), cli)
	}
	return nil
}

func cmdLock(a *Args) error {
	var pid any
	if a.PID != nil {
		pid = *a.PID
	}
	req := map[string]any{"op": "lock", "agent": a.Agent, "cwd": cwd(), "name": a.Name,
		"reason": a.Reason, "pid": pid, "ttl": nilOr(a.TTL)}
	if a.Force {
		req["force"] = true
	}
	if a.Extend {
		req["extend"], req["gen"] = true, nilOr(a.Gen)
	}
	r, err := request(req)
	if err != nil {
		return err
	}
	if a.Extend && !truthy(r["extended"]) {
		// A service from before --extend took it as a new lock.
		return fail("agent-coord: this service cannot extend locks (restart it to update); %s was locked again", a.Name)
	}
	warnReply(r)
	if a.JSON {
		data, _ := marshal(r)
		out("%s", strings.TrimSpace(string(data)))
	} else if truthy(r["gen"]) && truthy(r["count"]) {
		out("%s generation %s (%s of %s slots held)", a.Name, gv(r["gen"]), gv(r["held"]), gv(r["count"]))
	} else if truthy(r["gen"]) {
		out("%s generation %s", a.Name, gv(r["gen"]))
	}
	return nil
}

// lockLine is status's line for a plain lock (or one slot of a counted
// resource).
func lockLine(name string, lock map[string]any, now float64) {
	since := (now - numOr(lock, "since", 0)) / 60
	until := ""
	if truthy(lock["expires"]) {
		until = fmt.Sprintf(", expires in %.0f min", (fv(lock["expires"])-now)/60)
	}
	gen := ""
	if truthy(lock["gen"]) {
		gen = "#" + gv(lock["gen"])
	}
	out("  lock   %-22s %5.0f min  %s: %s%s", name+gen, since, str(lock["agent"]), str(lock["reason"]), until)
}

// warnReply shows a reply's warning, if any, on stderr.
func warnReply(r map[string]any) {
	if w := str(r["warning"]); w != "" {
		errln("agent-coord: %s", w)
	}
}

const mixedCoreWarning = "mixed core classes: timings may not be comparable"
const slowCoreWarning = "no fast cores in this pin: compare only with runs on the same core type"

func cmdStatus(a *Args) error {
	s, err := request(map[string]any{"op": "status"})
	if err != nil {
		return err
	}
	if a.JSON {
		out("%s", marshalIndent(s))
		return nil
	}
	now := nowFn()
	capacity, _ := s["capacity"].(map[string]any)
	free, _ := s["free"].(map[string]any)
	line := fmt.Sprintf("%s cores, %s for leases (%s kept back); free %.1f cores, %s",
		gv(capacity["cores"]), humanV(capacity["mem"]), humanV(capacity["reserve"]),
		fv(free["cores"]), humanV(free["mem"]))
	if load, ok := s["load"].([]any); ok && len(load) > 0 {
		parts := make([]string, len(load))
		for i, x := range load {
			parts[i] = fmt.Sprintf("%.1f", fv(x))
		}
		line += "; load " + strings.Join(parts, " ")
	}
	out("%s", line)
	if s["available"] != nil {
		out("memory actually available now: %s (leases need theirs plus %s of it)",
			humanV(s["available"]), humanV(capacity["reserve"]))
	}
	if m, ok := s["measured_mem"].(map[string]any); ok && len(m) > 0 {
		out("memory by measured use: leases use %s of %s reserved, may grow %s; free %s after that, the reserve and a %s margin (sizes may total %sx)",
			humanV(m["used"]), human(fv(capacity["mem"])-fv(free["mem"])), humanV(m["growth"]),
			humanV(m["free"]), humanV(m["margin"]), gv(m["overcommit"]))
	}
	printPressure(s)
	printStatusQuota(s)
	type row struct {
		state string
		x     map[string]any
	}
	var rows []row
	leases, _ := s["leases"].([]any)
	queue, _ := s["queue"].([]any)
	for _, x := range leases {
		m, _ := x.(map[string]any)
		rows = append(rows, row{"held", m})
	}
	for _, x := range queue {
		m, _ := x.(map[string]any)
		rows = append(rows, row{"waiting", m})
	}
	for _, r := range rows {
		x := r.x
		start := fv(x["asked"])
		if has(x, "granted") {
			start = fv(x["granted"])
		}
		since := (now - start) / 60
		flag := ""
		if truthy(x["exclusive"]) {
			flag = " EXCLUSIVE"
		}
		if truthy(x["exclusive_locks"]) {
			flag += " EXCLUSIVE-ON " + strings.Join(strList(x["exclusive_locks"]), ",")
		}
		if truthy(x["headroom"]) {
			flag += fmt.Sprintf(" headroom %s cores", gv(x["headroom"]))
		}
		if truthy(x["reserve"]) {
			flag += " RESERVED"
		}
		if truthy(x["priority"]) {
			flag += " PRIORITY " + str(x["priority"])
		}
		if truthy(x["locks"]) {
			names := strList(x["locks"])
			if gens, ok := x["lock_gens"].(map[string]any); ok {
				for i, name := range names {
					if gen := gens[name]; truthy(gen) {
						names[i] += "#" + gv(gen)
					}
				}
			}
			flag += " locks " + strings.Join(names, ",")
		}
		if disk, ok := x["disk"].(map[string]any); ok && len(disk) > 0 {
			var parts []string
			for _, m := range sortedKeys(disk) {
				parts = append(parts, m+":"+humanV(disk[m]))
			}
			flag += " disk " + strings.Join(parts, ",")
		}
		if unit := str(x["unit"]); unit != "" {
			flag += " unit " + unit
		} else if unit := str(x["run_unit"]); unit != "" {
			flag += " unit " + unit
		}
		var detail string
		if r.state == "waiting" {
			if text := expectedText(x); text != "" {
				flag += " " + text
			}
			detail = str(x["reason"])
		} else if detail = str(x["overrun_reason"]); detail == "" {
			detail = str(x["backfill_reason"])
		}
		why := ""
		if detail != "" {
			why = " -- " + detail
		}
		cpu := fmt.Sprintf("%4s cores", gv(x["cores"]))
		if truthy(x["max_cores"]) {
			cpu = fmt.Sprintf("%4s of %s:%s cores", gv(x["cores"]), gv(x["min_cores"]), gv(x["max_cores"]))
			if r.state == "held" && !truthy(x["elastic"]) {
				if x["resize_kind"] == "fixed" {
					flag += " fixed: scope not resizable"
				} else {
					flag += " fixed at its start size (no systemd scope)"
				}
			}
			if truthy(x["shrunk"]) {
				flag += " SHRUNK (" + str(x["resize_note"]) + ")"
			} else if truthy(x["resize_note"]) && r.state == "held" {
				flag += " (" + str(x["resize_note"]) + ")"
			}
		}
		if truthy(x["holding_back"]) {
			flag += " HOLDS BACK project " + strings.Join(strList(x["holding_back"]), ", ") + " (fixed: never shrunk)"
		}
		mem := x["mem"]
		if v, ok := x["claimed_mem"]; ok {
			mem = v
		}
		if has(x, "mem_used") {
			flag += fmt.Sprintf(" using %s (peak %s)", humanV(x["mem_used"]), humanV(x["mem_peak"]))
		}
		if truthy(x["io"]) {
			flag += " io"
			cpu = gv(x["cores"]) + "-core cap"
			if r.state == "held" {
				cpu += fmt.Sprintf(", %s used", gv(x["measured_cores"]))
			}
		}
		if truthy(x["project"]) {
			flag += " [project " + str(x["project"]) + "]"
		}
		if cpus := str(x["allowed_cpus"]); cpus != "" {
			flag += " cpus " + cpus
		}
		if truthy(x["mixed_core_classes"]) {
			flag += " (" + mixedCoreWarning + ")"
		} else if truthy(x["slow_cores_only"]) {
			flag += " (" + slowCoreWarning + ")"
		}
		if slot := str(x["disk_slot"]); slot != "" {
			flag += " disk-slot " + slot
		}
		if has(x, "frozen") {
			flag += fmt.Sprintf(" PAUSED for %s pressure %.0f min", pressureName(str(x["frozen_for"])),
				(now-fv(x["frozen"]))/60)
		}
		if telTag := formatLeaseTelemetryTag(x); telTag != "" {
			flag += " " + telTag
		}
		tracking := ""
		if has(x, "missing_since") {
			tracking = " restarting"
		}
		out("  %-6s %-7s %s %6s %5.0f min  %s: %s%s (pid %s)%s%s", str(x["id"]), r.state, cpu, humanV(mem),
			since, str(x["agent"]), str(x["label"]), flag, gv(x["pid"]), tracking, why)
		if warnings, ok := x["exclusive_warnings"].(map[string]any); ok {
			keys := sortedKeys(warnings)
			sort.SliceStable(keys, func(i, j int) bool { return keys[i] == "overrun" && keys[j] != "overrun" })
			for _, k := range keys {
				out("    warning: %s", str(warnings[k]))
			}
		}
	}
	if alerts, _ := s["alerts"].([]any); len(alerts) > 0 {
		out("alerts:")
		for _, item := range alerts {
			al, _ := item.(map[string]any)
			out("  %s", alertLine(al, now))
		}
	}
	projects, _ := s["projects"].([]any)
	warned := false
	for _, item := range projects {
		p, _ := item.(map[string]any)
		warned = warned || truthy(p["warning"])
	}
	if len(projects) > 1 || warned {
		out("projects (active; fair share = cores x weight / active weights; applies to elastic leases):")
		for _, item := range projects {
			p, _ := item.(map[string]any)
			line := fmt.Sprintf("  %-24s weight %s  share %.1f  holds %s  waiting %s", str(p["name"]), gv(p["weight"]),
				fv(p["share"]), gv(p["held"]), gv(p["waiting"]))
			if truthy(p["waiting"]) {
				line += fmt.Sprintf(" (%s cores)", gv(p["waiting_cores"]))
			}
			if has(p, "fair_factor") {
				line += fmt.Sprintf("  recent use %.1f core-h, factor %.2f", fv(p["usage"]), fv(p["fair_factor"]))
			}
			if truthy(p["warning"]) {
				line += "  WARNING: " + str(p["warning"])
			}
			out("%s", line)
		}
	}
	for _, e := range strList(s["config_errors"]) {
		out("config: %s", e)
	}
	if has(s, "busy_cores") {
		out("cores busy now (measured): %s of %s; CPU admission uses this; memory admission uses lease sizes, or measured use plus growth allowances when those do not fit",
			gv(s["busy_cores"]), gv(capacity["cores"]))
	}
	if truthy(s["unleased_cores"]) {
		out("  other  running %4s cores                   work not leased through agent-coord (measured)",
			gv(s["unleased_cores"]))
	}
	if locks, ok := s["locks"].(map[string]any); ok {
		slots, _ := s["lock_slots"].(map[string]any)
		for _, name := range sortedKeys(locks) {
			list := []any{locks[name]}
			if more, ok := slots[name].([]any); ok {
				list = append(list, more...)
			}
			for _, item := range list {
				lock, _ := item.(map[string]any)
				lockLine(name, lock, now)
			}
		}
	}
	if resources, ok := s["resources"].(map[string]any); ok {
		for _, name := range sortedKeys(resources) {
			r, _ := resources[name].(map[string]any)
			line := fmt.Sprintf("  slots  %-22s %s/%s held", name, gv(r["held"]), gv(r["count"]))
			if truthy(r["cooling"]) {
				line += fmt.Sprintf(", %s cooling", gv(r["cooling"]))
			}
			out("%s", line)
		}
	}
	if cooling, ok := s["cooling"].(map[string]any); ok {
		for _, name := range sortedKeys(cooling) {
			cool, _ := cooling[name].(map[string]any)
			out("  lock   %-22s cooling %.0f s more (%s %.0f s ago)", name, math.Ceil(fv(cool["until"])-now),
				str(cool["why"]), now-fv(cool["since"]))
		}
	}
	if disks, ok := s["disks"].(map[string]any); ok {
		for _, mount := range sortedKeys(disks) {
			d, _ := disks[mount].(map[string]any)
			extra := ""
			if sched := str(d["scheduler"]); sched != "" {
				extra = " (" + sched + ")"
			}
			out("  disk   %-22s %s free, %s reserved%s", mount, humanV(d["free"]), humanV(d["reserved"]), extra)
		}
	}
	if pool, ok := s["disk_pool"].(map[string]any); ok && len(pool) > 0 {
		printDiskPool(pool, now)
	}
	ports, _ := s["ports"].([]any)
	for _, item := range ports {
		out("%s", portsLine(item))
	}
	watchers, _ := s["watchers"].([]any)
	for _, item := range watchers {
		w, _ := item.(map[string]any)
		remaining := math.Max(0, fv(w["expires"])-now)
		expiry := fmt.Sprintf("expires in %.0fs", remaining)
		if has(w, "kill_after") {
			expiry = "reaping"
		}
		out("  %-6s watch   %s: %s (pid %s, owner pid %s, %s)", str(w["id"]), str(w["agent"]), str(w["label"]),
			gv(w["pid"]), gv(w["owner_pid"]), expiry)
	}
	vms, _ := s["vms"].([]any)
	for _, item := range vms {
		vm, _ := item.(map[string]any)
		name := str(vm["name"])
		if name == "" {
			name = "qemu"
		}
		out("  vm     running %4s cores %6s            %s (pid %s, measured)", gv(vm["cores"]), humanV(vm["mem"]),
			name, gv(vm["pid"]))
	}
	if len(rows) == 0 && len(vms) == 0 && len(watchers) == 0 && len(ports) == 0 {
		out("  nothing held")
	}
	return nil
}

func cmdHistory(a *Args) error {
	now := nowFn()
	if a.Peaks != nil {
		since := 30 * 24 * 3600.0
		if a.Since != nil {
			since = *a.Since
		}
		found := peaks(readHistoryFn(now-since, ""), *a.Peaks, a.Last)
		if a.JSON {
			out("%s", marshalIndent(found))
			return nil
		}
		labels := make([]string, 0, len(found))
		for label := range found {
			labels = append(labels, label)
		}
		sort.Strings(labels)
		for _, label := range labels {
			p := found[label]
			cores, scope, killed := "", "", ""
			if v, ok := p["cores_peak_max"]; ok {
				cores = fmt.Sprintf(", %s cores", gv(v))
			}
			if v, ok := p["mem_peak_scope_max"]; ok {
				scope = fmt.Sprintf(" (scope %s with cache)", humanV(v))
			}
			if truthy(p["oom_bumps"]) {
				killed = fmt.Sprintf(", %s killed for memory", gv(p["oom_bumps"]))
			}
			peak := "-"
			if v, ok := p["mem_peak_max"]; ok {
				peak = humanV(v)
			}
			var suggest []string
			if v, ok := p["suggest_mem"]; ok {
				mem := "--mem " + humanV(v)
				if f := fv(p["confidence_factor"]); f > 1 {
					mem += fmt.Sprintf(" (x%.2f for few runs)", f)
				}
				suggest = append(suggest, mem)
			}
			if v, ok := p["suggest_cores"]; ok {
				suggest = append(suggest, "--cores "+gv(v))
			}
			if disk, ok := p["suggest_disk"].(map[string]any); ok {
				for _, mount := range sortedKeys(disk) {
					suggest = append(suggest, "--disk "+mount+":"+humanV(disk[mount]))
				}
			}
			if len(suggest) == 0 {
				suggest = []string{"nothing yet"}
			}
			out("%s: %s run(s)%s, peak %s%s%s; asked %s; suggest %s", label, gv(p["runs"]), killed,
				peak, scope, cores, humanV(p["mem_asked_last"]), strings.Join(suggest, " "))
		}
		if len(found) == 0 {
			out("no measured runs for that label prefix")
		}
		return nil
	}
	since := 24 * 3600.0
	if a.Since != nil {
		since = *a.Since
	}
	if a.Host {
		return printHostSamples(a, now-since)
	}
	events := readHistoryFn(now-since, "")
	if a.JSON {
		for _, e := range events {
			data, _ := marshal(e)
			out("%s", data)
		}
		return nil
	}
	for _, e := range events {
		stamp := localTime(fv(e["time"]), "01-02 15:04:05")
		if e["event"] == "alert" || e["event"] == "alert-cleared" {
			out("%s %s %s", stamp, str(e["event"]), alertLine(e, 0))
			continue
		}
		if e["event"] == "command-memory-limit" {
			out("%s %s %s: %s %s", stamp, str(e["event"]), str(e["agent"]), str(e["scope"]),
				rssOverLimit(fv(e["mem_peak"]), fv(e["mem_limit"])))
			continue
		}
		if e["event"] == "penalty" {
			line := fmt.Sprintf("%s penalty %s %s: P%s, level %s", stamp, str(e["action"]), str(e["agent"]),
				gv(e["tier"]), gv(e["level"]))
			if has(e, "until") {
				line += fmt.Sprintf(" until %s (%s)", localTime(fv(e["until"]), "15:04"), str(e["resource"]))
			}
			out("%s", line)
			continue
		}
		flag := ""
		switch e["exclusive"] {
		case "machine":
			flag = " EXCLUSIVE"
		case "lock":
			flag = " EXCLUSIVE-ON " + strings.Join(strList(e["exclusive_locks"]), ",")
		}
		if truthy(e["locks"]) {
			flag += " locks " + strings.Join(strList(e["locks"]), ",")
		}
		if truthy(e["io"]) {
			flag += " io"
		}
		if truthy(e["reserve"]) {
			flag += " reserved"
		}
		if truthy(e["priority"]) {
			flag += " priority " + str(e["priority"])
		}
		if truthy(e["max_cores"]) {
			flag += fmt.Sprintf(" %s:%s", gv(e["min_cores"]), gv(e["max_cores"]))
		}
		if truthy(e["project"]) {
			flag += " [project " + str(e["project"]) + "]"
		}
		var times []string
		for _, key := range []string{"wait", "waited", "run"} {
			if v, ok := e[key]; ok {
				name := key
				if key == "waited" {
					name = "wait"
				}
				times = append(times, name+" "+minutes(v))
			}
		}
		if v, ok := e["code"]; ok {
			times = append(times, "exit "+gv(v))
		}
		if e["event"] == "resized" {
			times = append(times, fmt.Sprintf("%s->%s cores", gv(e["from"]), gv(e["cores"])))
		}
		if has(e, "mem_peak") || has(e, "cores_peak") {
			var peak []string
			if v, ok := e["mem_peak"]; ok {
				peak = append(peak, humanV(v))
			}
			if v, ok := e["cores_peak"]; ok {
				peak = append(peak, gv(v)+" cores")
			}
			times = append(times, "peak "+strings.Join(peak, ", "))
		}
		if telParts := formatHistoryTelemetryParts(e); len(telParts) > 0 {
			times = append(times, telParts...)
		}
		if has(e, "exclusive_seconds") {
			for _, key := range []string{"exclusive", "observed", "active"} {
				times = append(times, key+" "+minutes(e[key+"_seconds"]))
			}
		}
		detail := str(e["reason"])
		if detail == "" {
			detail = str(e["why"])
		}
		if detail == "" {
			detail = str(e["backfill_reason"])
		}
		if resource, ok := e["resource"]; ok {
			var parts []string
			for _, x := range []string{str(resource), detail} {
				if x != "" {
					parts = append(parts, x)
				}
			}
			detail = strings.Join(parts, " ")
		}
		line := fmt.Sprintf("%s %-9s %-6s %4sc %6s %s: %s%s", stamp, str(e["event"]), str(e["id"]),
			gv(e["cores"]), humanV(e["mem"]), str(e["agent"]), str(e["label"]), flag)
		if len(times) > 0 {
			line += " [" + strings.Join(times, ", ") + "]"
		}
		if detail != "" {
			line += " -- " + detail
		}
		out("%s", line)
	}
	if len(events) == 0 {
		out("no events in that time")
	}
	return nil
}

// alertLine is one alert (active, or an alert event): kind, subject, for how
// long (when now is given) and detail.
func alertLine(e map[string]any, now float64) string {
	line := str(e["kind"]) + " " + str(e["subject"])
	if now > 0 && has(e, "since") {
		line += fmt.Sprintf(" (%.0f min)", (now-fv(e["since"]))/60)
	}
	if detail := str(e["detail"]); detail != "" {
		line += " -- " + detail
	}
	return line
}

func isDefaultReadHistoryFn() bool {
	return reflect.ValueOf(readHistoryFn).Pointer() == reflect.ValueOf(readHistory).Pointer()
}

// cmdAlerts lists the alert events (raised and cleared) in the history.
func cmdAlerts(a *Args) error {
	since := 24 * 3600.0
	if a.Since != nil {
		since = *a.Since
	}
	events := []map[string]any{}
	appendAlert := func(e map[string]any) {
		if e["event"] == "alert" || e["event"] == "alert-cleared" {
			events = append(events, e)
		}
	}
	if isDefaultReadHistoryFn() {
		eachHistoryFiltered(nowFn()-since, "", [][]byte{[]byte(`"alert`)}, appendAlert)
	} else {
		for _, e := range readHistoryFn(nowFn()-since, "") {
			appendAlert(e)
		}
	}
	for _, e := range events {
		if a.JSON {
			data, _ := marshal(e)
			out("%s", data)
			continue
		}
		event := "raised"
		if e["event"] == "alert-cleared" {
			event = "cleared"
		}
		out("%s %-7s %s", localTime(fv(e["time"]), "01-02 15:04:05"), event, alertLine(e, 0))
	}
	if len(events) == 0 && !a.JSON {
		out("no alerts in that time")
	}
	return nil
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func loadCoordJobRecords(since float64) []map[string]any {
	records := readJobsFn(since, "")
	seen := map[string]bool{}
	for _, r := range records {
		seen[str(r["id"])] = true
	}
	// Leases that ended before job telemetry: rebuilt from the history.
	var histEvents []map[string]any
	if isDefaultReadHistoryFn() {
		eachHistoryFiltered(since, "", [][]byte{[]byte(`"ended"`), []byte(`"waiting"`)}, func(e map[string]any) {
			histEvents = append(histEvents, e)
		})
	} else {
		histEvents = readHistoryFn(since, "")
	}
	for _, r := range jobsFromHistory(histEvents) {
		if !seen[str(r["id"])] {
			records = append(records, r)
		}
	}
	return records
}

func humanBytesShort(b float64) string {
	switch {
	case b >= float64(GiB):
		return fmt.Sprintf("%.1fG", b/float64(GiB))
	case b >= float64(MiB):
		return fmt.Sprintf("%.0fM", b/float64(MiB))
	case b >= 1024:
		return fmt.Sprintf("%.0fK", b/1024)
	default:
		return fmt.Sprintf("%.0fB", b)
	}
}

func formatEnergyCost(cost float64, cur string) string {
	if cur == "" {
		cur = "$"
	}
	if cost >= 0.01 {
		return fmt.Sprintf("%s%.2f", cur, cost)
	}
	return fmt.Sprintf("%s%.4f", cur, cost)
}

// padLeftRunes right-aligns s to width visible runes (not UTF-8 bytes) so
// multi-byte currency symbols like €, £, ¥ keep tabular columns aligned.
func padLeftRunes(s string, width int) string {
	n := utf8.RuneCountInString(s)
	if n >= width {
		return s
	}
	return strings.Repeat(" ", width-n) + s
}

func formatEnergyWhShort(wh float64) string {
	if wh >= 1000 {
		return fmt.Sprintf("%.2fkWh", wh/1000.0)
	}
	if wh >= 10 {
		return fmt.Sprintf("%.1fWh", wh)
	}
	return fmt.Sprintf("%.2fWh", wh)
}

func formatEnergyPowerLabel(wh float64) string {
	if wh >= 100 {
		return fmt.Sprintf("%.2f kWh", wh/1000.0)
	}
	if wh >= 10 {
		return fmt.Sprintf("%.1fWh", wh)
	}
	return fmt.Sprintf("%.2fWh", wh)
}

func formatLeaseTelemetryTag(x map[string]any) string {
	var parts []string
	w := fv(x["watts"])
	wh := fv(x["energy_wh"])
	cost := fv(x["cost_usd"])
	cur := str(x["currency"])
	if w > 0 || wh > 0 {
		var p string
		if w > 0 {
			p = fmt.Sprintf("%.1fW", w)
		}
		if wh > 0 {
			if p != "" {
				p += fmt.Sprintf(" (%.2fWh", wh)
				if cost > 0 {
					p += " pwr " + formatEnergyCost(cost, cur)
				}
				p += ")"
			} else {
				p = fmt.Sprintf("%.2fWh", wh)
				if cost > 0 {
					p += " pwr " + formatEnergyCost(cost, cur)
				}
			}
		}
		parts = append(parts, p)
	}
	gpuPct := fv(x["gpu_pct"])
	if gpuPct == 0 {
		gpuPct = fv(x["gpu_pct_avg"])
	}
	vramMiB := fv(x["peak_vram_mib"])
	if gpuPct > 0 || vramMiB > 0 {
		gpart := "gpu"
		if gpuPct > 0 {
			gpart += fmt.Sprintf(" %.0f%%", gpuPct)
		}
		if vramMiB > 0 {
			gpart += " " + humanBytesShort(vramMiB*float64(MiB))
		}
		parts = append(parts, gpart)
	}
	rb, wb := fv(x["io_read_bytes"]), fv(x["io_write_bytes"])
	if rb > 0 || wb > 0 {
		parts = append(parts, fmt.Sprintf("io %s/%s", humanBytesShort(rb), humanBytesShort(wb)))
	}
	pc, pm, pi := fv(x["psi_cpu_avg"]), fv(x["psi_mem_avg"]), fv(x["psi_io_avg"])
	if pc > 0 || pm > 0 || pi > 0 {
		parts = append(parts, fmt.Sprintf("psi %.1f%%/%.1f%%/%.1f%%", pc, pm, pi))
	}
	return strings.Join(parts, " ")
}

func formatHistoryTelemetryParts(e map[string]any) []string {
	var parts []string
	wh := fv(e["energy_wh"])
	wa := fv(e["watts_avg"])
	cost := fv(e["cost_usd"])
	cur := str(e["currency"])
	if wh > 0 || wa > 0 {
		var sub []string
		if wa > 0 {
			sub = append(sub, fmt.Sprintf("%.1fW", wa))
		}
		if cost > 0 {
			sub = append(sub, "pwr "+formatEnergyCost(cost, cur))
		}
		if wh > 0 {
			s := fmt.Sprintf("%.2fWh", wh)
			if len(sub) > 0 {
				s += " (" + strings.Join(sub, ", ") + ")"
			}
			parts = append(parts, s)
		} else {
			parts = append(parts, strings.Join(sub, ", "))
		}
	}
	gpuAvg := fv(e["gpu_pct_avg"])
	vramMiB := fv(e["peak_vram_mib"])
	if gpuAvg > 0 || vramMiB > 0 {
		var gp []string
		if gpuAvg > 0 {
			gp = append(gp, fmt.Sprintf("%.0f%%", gpuAvg))
		}
		if vramMiB > 0 {
			gp = append(gp, humanBytesShort(vramMiB*float64(MiB))+" vram")
		}
		parts = append(parts, "gpu "+strings.Join(gp, " "))
	}
	rb, wb := fv(e["io_read_bytes"]), fv(e["io_write_bytes"])
	if rb > 0 || wb > 0 {
		parts = append(parts, fmt.Sprintf("io %s/%s", humanBytesShort(rb), humanBytesShort(wb)))
	}
	pc, pm, pi := fv(e["psi_cpu_avg"]), fv(e["psi_mem_avg"]), fv(e["psi_io_avg"])
	if pc > 0 || pm > 0 || pi > 0 {
		parts = append(parts, fmt.Sprintf("psi %.1f%%/%.1f%%/%.1f%%", pc, pm, pi))
	}
	return parts
}

func cmdReport(a *Args) error {
	since := nowFn() - a.Days*86400
	records := loadCoordJobRecords(since)
	cfg := loadConfig(ConfigFile)

	if a.BedsideCompare {
		bdir := defaultBedsideJobsDir(firstNonEmpty(a.BedsideDir, cfg.BedsideDir))
		ds, err := readBedsideJobs(bdir, since)
		if err != nil {
			return fail("agent-coord report --bedside-compare: %v", err)
		}
		cmpRows := compareBedsideJobs(records, ds, a.By)
		if a.Top > 0 && len(cmpRows) > a.Top {
			cmpRows = cmpRows[:a.Top]
		}
		if a.JSON {
			out("%s", marshalIndent(map[string]any{"days": a.Days, "by": a.By, "bedside": ds, "rows": cmpRows}))
			return nil
		}
		printBedsideJobsCompare(ds, cmpRows, a.By)
		return nil
	}

	var bedsideDS *BedsideJobsDataset
	var bedsideAdded, bedsideEnriched int
	if a.Bedside || a.BedsideDir != "" {
		bdir := defaultBedsideJobsDir(firstNonEmpty(a.BedsideDir, cfg.BedsideDir))
		ds, err := readBedsideJobs(bdir, since)
		if err != nil {
			return fail("agent-coord report --bedside: %v", err)
		}
		bedsideDS = ds
		records, bedsideAdded, bedsideEnriched = mergeBedsideJobs(records, ds)
	}

	rows := summarizeJobs(records, a.By)
	if a.Top > 0 && len(rows) > a.Top {
		rows = rows[:a.Top]
	}
	if a.JSON {
		if rows == nil {
			rows = []map[string]any{}
		}
		bands, blocked := blockedTime(records)
		payload := map[string]any{"days": a.Days, "by": a.By, "jobs": len(records), "groups": rows,
			"bands": bands, "blocked": blocked}
		if bedsideDS != nil {
			payload["bedside"] = bedsideDS
			payload["bedside_added"] = bedsideAdded
			payload["bedside_enriched"] = bedsideEnriched
		}
		out("%s", marshalIndent(payload))
		return nil
	}
	if len(rows) == 0 {
		out("no ended leases in that time")
		return nil
	}
	numFmt := func(v any, format string) string {
		if v == nil {
			return "-"
		}
		return fmt.Sprintf(format, fv(v))
	}
	gib := func(v any) string {
		if v == nil {
			return "-"
		}
		return fmt.Sprintf("%.1f", fv(v)/float64(GiB))
	}
	totalWait, totalRun, totalWh, totalCost := 0.0, 0.0, 0.0, 0.0
	costCur := ""
	for _, r := range records {
		totalWait += numOr(r, "w", 0)
		totalRun += numOr(r, "r", 0)
		totalWh += numOr(r, "ew", 0)
		totalCost += numOr(r, "cost", 0)
		if costCur == "" && truthy(r["cur"]) {
			costCur = str(r["cur"])
		}
	}
	headerLine := fmt.Sprintf("%d jobs in %s days: %.1f h queued, %.1f h running", len(records), g(a.Days), totalWait/3600, totalRun/3600)
	if totalWh > 0 {
		headerLine += fmt.Sprintf(", %.2f Wh", totalWh)
		if totalCost > 0 {
			headerLine += " (power cost " + formatEnergyCost(totalCost, costCur) + ")"
		}
	}
	out("%s", headerLine)
	out("%-28s %5s %7s %6s %7s  %20s  %18s %4s %9s %4s  SUGGEST", strings.ToUpper(a.By), "JOBS", "WAIT_H",
		"AVG_W", "AVG_RUN", "CORES req/avg/p90pk", "MEM_G req/p95/max", "OOM", "SIG", "EFF")
	for _, row := range rows {
		cores := fmt.Sprintf("%.1f/%s/%s", fv(row["cores_req_avg"]), numFmt(row["cores_used_avg"], "%.1f"),
			numFmt(row["cores_peak_p90"], "%.1f"))
		mem := fmt.Sprintf("%s/%s/%s", gib(row["mem_req_avg"]), gib(row["mem_peak_p95"]), gib(row["mem_peak_max"]))
		signals, _ := row["signals"].(map[string]any)
		var sigParts []string
		for _, k := range sortedKeys(signals) {
			sigParts = append(sigParts, k+gv(signals[k]))
		}
		sig := strings.Join(sigParts, ",")
		if sig == "" {
			sig = "-"
		}
		var suggest []string
		if v, ok := row["suggest_cores"]; ok {
			suggest = append(suggest, "--cores "+gv(v))
		}
		if v, ok := row["suggest_mem"]; ok {
			suggest = append(suggest, "--mem "+g(roundUp(fv(v)/float64(GiB), 0.5))+"G")
		}
		if wh := fv(row["energy_wh_total"]); wh > 0 {
			eTag := fmt.Sprintf("%.2fWh", wh)
			if c := fv(row["cost_total"]); c > 0 {
				eTag += "/pwr " + formatEnergyCost(c, str(row["currency"]))
			}
			suggest = append(suggest, eTag)
		}
		if vram := fv(row["vram_peak_max"]); vram > 0 {
			suggest = append(suggest, "vram "+humanBytesShort(vram))
		}
		oom := gv(row["oom_kills"])
		if !truthy(row["oom_kills"]) {
			oom = gv(row["killed"])
		}
		out("%-28s %5s %7.1f %5.1fm %6.1fm  %20s  %18s %4s %9s %4s  %s", truncateRunes(str(row["group"]), 28),
			gv(row["jobs"]), fv(row["wait_total_s"])/3600, fv(row["wait_avg_s"])/60, fv(row["run_avg_s"])/60,
			cores, mem, oom, truncateRunes(sig, 9), numFmt(row["efficiency"], "%.2f"), strings.Join(suggest, " "))
	}
	out("%s", "AVG_W/AVG_RUN per job; cores: requested / average used (cgroup CPU time over run time) / 90th "+
		"percentile of peak; memory: requested / 95th percentile / largest measured peak (GiB); "+
		"EFF: CPU time used over cores reserved x run time (peak over request without cgroup data); "+
		"SUGGEST: p90 peak cores + 15%; --mem as admission learns it (decayed p95 of peaks + 15%, "+
		"raised after memory kills, more with under 5 runs).")
	if bedsideDS != nil {
		out("merged bedside jobs (%s): %d added, %d enriched (%d bedside total)", bedsideDS.Dir, bedsideAdded, bedsideEnriched, bedsideDS.JobCount)
	}
	printBlockedTime(records)
	mostUnused(rows, 5)
	longestWaits(records, 5)
	return nil
}

func cmdJobs(a *Args) error {
	sinceSec := a.Days * 86400
	if a.Since != nil {
		sinceSec = *a.Since
	}
	since := nowFn() - sinceSec
	records := loadCoordJobRecords(since)
	cfg := loadConfig(ConfigFile)

	if a.BedsideCompare {
		bdir := defaultBedsideJobsDir(firstNonEmpty(a.BedsideDir, cfg.BedsideDir))
		ds, err := readBedsideJobs(bdir, since)
		if err != nil {
			return fail("agent-coord jobs --bedside-compare: %v", err)
		}
		cmpRows := compareBedsideJobs(records, ds, a.By)
		if a.Top > 0 && len(cmpRows) > a.Top {
			cmpRows = cmpRows[:a.Top]
		}
		if a.JSON {
			out("%s", marshalIndent(map[string]any{"since_seconds": sinceSec, "by": a.By, "bedside": ds, "rows": cmpRows}))
			return nil
		}
		printBedsideJobsCompare(ds, cmpRows, a.By)
		return nil
	}

	var bedsideDS *BedsideJobsDataset
	var bedsideAdded, bedsideEnriched int
	if a.Bedside || a.BedsideDir != "" {
		bdir := defaultBedsideJobsDir(firstNonEmpty(a.BedsideDir, cfg.BedsideDir))
		ds, err := readBedsideJobs(bdir, since)
		if err != nil {
			return fail("agent-coord jobs --bedside: %v", err)
		}
		bedsideDS = ds
		records, bedsideAdded, bedsideEnriched = mergeBedsideJobs(records, ds)
	}

	// Optional Protocol 4 history overlay for a specific completed job window.
	if a.Overlay != "" {
		var target map[string]any
		for i := len(records) - 1; i >= 0; i-- {
			if str(records[i]["id"]) == a.Overlay {
				target = records[i]
				break
			}
		}
		if target == nil {
			return fail("agent-coord jobs --overlay: job %s not found", a.Overlay)
		}
		endTS := int64(numOr(target, "t", 0))
		runS := int64(math.Max(1, math.Ceil(numOr(target, "r", 1))))
		startTS := endTS - runS
		step := uint32(max(1, runS/60))
		metrics := []string{"cpu", "p.pkg", "p.cpu", "p.wall", "g0.u", "g0.pw", "t.cpu"}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		hist, err := QueryBedsideHistoryOnce(ctx, "", startTS, endTS+1, step, metrics)
		cancel()
		if err != nil {
			return fail("agent-coord jobs --overlay %s: %v", a.Overlay, err)
		}
		if a.JSON {
			out("%s", marshalIndent(map[string]any{"job": target, "overlay": hist}))
			return nil
		}
		out("job %s (%s): %s .. %s (%ds, tier %s, step %ds)",
			str(target["id"]), str(target["lb"]),
			localTime(float64(startTS), "01-02 15:04:05"),
			localTime(float64(endTS), "15:04:05"),
			runS, hist.Tier, hist.Step)
		for _, s := range hist.Series {
			var sumV, maxV float64
			minV := math.Inf(1)
			n := 0
			for _, b := range s.Buckets {
				if !b.Valid {
					continue
				}
				sumV += b.Avg
				if b.Min < minV {
					minV = b.Min
				}
				if b.Max > maxV {
					maxV = b.Max
				}
				n++
			}
			if n == 0 {
				continue
			}
			out("  %-10s  avg %7.1f  min %7.1f  max %7.1f  (%d buckets)", s.Name, sumV/float64(n), minV, maxV, n)
		}
		return nil
	}

	// Grouped mode (--by)
	if a.JobsGrouped {
		rows := summarizeJobs(records, a.By)
		if a.Top > 0 && len(rows) > a.Top {
			rows = rows[:a.Top]
		}
		if a.JSON {
			payload := map[string]any{"since_seconds": sinceSec, "by": a.By, "jobs": len(records), "groups": rows}
			if bedsideDS != nil {
				payload["bedside"] = bedsideDS
				payload["bedside_added"] = bedsideAdded
				payload["bedside_enriched"] = bedsideEnriched
			}
			out("%s", marshalIndent(payload))
			return nil
		}
		if len(rows) == 0 {
			out("no jobs in that time")
			return nil
		}
		out("%-24s %5s %7s %7s %8s %8s %7s %7s",
			strings.ToUpper(a.By), "JOBS", "RUN_M", "WATTS", "WH", "PWR_COST", "GPU%", "VRAM")
		for _, row := range rows {
			watts := "-"
			if v := fv(row["watts_avg"]); v > 0 {
				watts = fmt.Sprintf("%.1fW", v)
			}
			wh := "-"
			if v := fv(row["energy_wh_total"]); v > 0 {
				wh = fmt.Sprintf("%.2f", v)
			}
			cost := "-"
			if v := fv(row["cost_total"]); v > 0 {
				cost = formatEnergyCost(v, str(row["currency"]))
			}
			gpu := "-"
			if v := fv(row["gpu_pct_avg"]); v > 0 {
				gpu = fmt.Sprintf("%.0f%%", v)
			}
			vram := "-"
			if v := fv(row["vram_peak_max"]); v > 0 {
				vram = humanBytesShort(v)
			}
			out("%-24s %5s %7.1f %7s %8s %s %7s %7s",
				truncateRunes(str(row["group"]), 24), gv(row["jobs"]), fv(row["run_total_s"])/60,
				watts, wh, padLeftRunes(cost, 8), gpu, vram)
		}
		if bedsideDS != nil {
			out("merged bedside jobs (%s): %d added, %d enriched (%d bedside total)", bedsideDS.Dir, bedsideAdded, bedsideEnriched, bedsideDS.JobCount)
		}
		return nil
	}

	// Per-job list (newest first)
	sort.SliceStable(records, func(i, j int) bool {
		return numOr(records[i], "t", 0) > numOr(records[j], "t", 0)
	})
	shown := records
	if a.Top > 0 && len(shown) > a.Top {
		shown = shown[:a.Top]
	}
	if a.JSON {
		windowWh := 0.0
		windowCostByCur := map[string]float64{}
		for _, r := range records {
			if v, ok := num(r["ew"]); ok && v > 0 {
				windowWh += v
			}
			pc := fv(r["power_cost_usd"])
			if pc <= 0 {
				pc = fv(r["cost"])
			}
			if pc > 0 {
				cur := firstNonEmpty(strings.TrimSpace(str(r["cur"])), "$")
				windowCostByCur[cur] += pc
			}
		}
		payload := map[string]any{"since_seconds": sinceSec, "jobs": shown, "window_jobs_total": len(records)}
		if windowWh > 0 {
			payload["window_energy_wh"] = round(windowWh, 3)
		}
		if len(windowCostByCur) > 0 {
			rounded := make(map[string]float64, len(windowCostByCur))
			for cur, v := range windowCostByCur {
				rounded[cur] = round(v, 4)
			}
			payload["window_power_cost_by_currency"] = rounded
		}
		if bedsideDS != nil {
			payload["bedside"] = bedsideDS
			payload["bedside_added"] = bedsideAdded
			payload["bedside_enriched"] = bedsideEnriched
		}
		out("%s", marshalIndent(payload))
		return nil
	}
	if len(shown) == 0 {
		out("no jobs in that time")
		return nil
	}
	out("%-7s %-20s %6s %5s %6s %11s %6s %6s %6s %7s %8s",
		"ID", "LABEL", "RUN", "CPU", "MEM", "IO(R/W)", "GPU%", "VRAM", "WATTS", "WH", "PWR_COST")
	for _, r := range shown {
		runStr := fmt.Sprintf("%.0fs", numOr(r, "r", 0))
		if run := numOr(r, "r", 0); run >= 60 {
			runStr = fmt.Sprintf("%.1fm", run/60)
		}
		cpuStr := "-"
		if v, ok := num(r["ca"]); ok && v > 0 {
			cpuStr = fmt.Sprintf("%.1fc", v)
		} else if v, ok := num(r["cp"]); ok && v > 0 {
			cpuStr = fmt.Sprintf("%.1fc", v)
		}
		memStr := "-"
		if v, ok := num(r["mu"]); ok && v > 0 {
			memStr = humanBytesShort(v)
		}
		ioStr := "-"
		rb, wb := numOr(r, "rb", 0), numOr(r, "wb", 0)
		if rb > 0 || wb > 0 {
			ioStr = humanBytesShort(rb) + "/" + humanBytesShort(wb)
		}
		gpuStr := "-"
		if v, ok := num(r["gu"]); ok && v > 0 {
			gpuStr = fmt.Sprintf("%.0f%%", v)
		}
		vramStr := "-"
		if v, ok := num(r["gm"]); ok && v > 0 {
			vramStr = humanBytesShort(v)
		}
		wStr := "-"
		if v, ok := num(r["wa"]); ok && v > 0 {
			wStr = fmt.Sprintf("%.1fW", v)
		}
		whStr := "-"
		if v, ok := num(r["ew"]); ok && v > 0 {
			whStr = fmt.Sprintf("%.2f", v)
		}
		costStr := "-"
		if v, ok := num(r["cost"]); ok && v > 0 {
			costStr = formatEnergyCost(v, str(r["cur"]))
		}
		out("%-7s %-20s %6s %5s %6s %11s %6s %6s %6s %7s %s",
			truncateRunes(str(r["id"]), 7), truncateRunes(str(r["lb"]), 20),
			runStr, cpuStr, memStr, ioStr, gpuStr, vramStr, wStr, whStr, padLeftRunes(costStr, 8))
	}
	if bedsideDS != nil {
		out("merged bedside jobs (%s): %d added, %d enriched (%d bedside total)", bedsideDS.Dir, bedsideAdded, bedsideEnriched, bedsideDS.JobCount)
	}
	return nil
}

func printBedsideJobsCompare(ds *BedsideJobsDataset, rows []BedsideJobCompareRow, by string) {
	out("bedside jobs dataset: %s (files: %s, %d jobs, %.2f Wh)",
		ds.Dir, strings.Join(ds.FilesRead, ","), ds.JobCount, ds.TotalWh)
	if len(rows) == 0 {
		out("no jobs to compare")
		return
	}
	out("%-24s %5s %5s %5s %8s %8s %8s %7s",
		strings.ToUpper(by), "AC_N", "BS_N", "BOTH", "AC_WH", "BS_WH", "DELTA%", "BS_VRAM")
	for _, r := range rows {
		delta := "-"
		if r.DeltaWhPct != nil {
			delta = fmt.Sprintf("%+.1f%%", *r.DeltaWhPct)
		}
		vram := "-"
		if r.BedsideVRAMPeak > 0 {
			vram = humanBytesShort(float64(r.BedsideVRAMPeak))
		}
		out("%-24s %5d %5d %5d %8.2f %8.2f %8s %7s",
			truncateRunes(r.Group, 24), r.CoordJobs, r.BedsideJobs, r.OverlapJobs,
			r.CoordWh, r.BedsideWh, delta, vram)
	}
}

// mostUnused prints the n groups that reserved the most memory they never
// used (GiB-hours of requested minus sampled peak, over run time).
func mostUnused(rows []map[string]any, n int) {
	wasted := []map[string]any{}
	for _, row := range rows {
		if fv(row["mem_unused_gib_h"]) >= 0.1 {
			wasted = append(wasted, row)
		}
	}
	if len(wasted) == 0 {
		return
	}
	sort.SliceStable(wasted, func(i, j int) bool {
		return fv(wasted[i]["mem_unused_gib_h"]) > fv(wasted[j]["mem_unused_gib_h"])
	})
	out("")
	out("MOST MEMORY RESERVED BUT UNUSED (GiB-hours of --mem above the sampled peak)")
	for _, row := range wasted[:min(n, len(wasted))] {
		suggest := ""
		if v, ok := row["suggest_mem"]; ok {
			suggest = "  suggest --mem " + humanV(v)
		}
		out("  %8.1f GiB-h  %3.0f%% unused  %-28s%s", fv(row["mem_unused_gib_h"]), 100*fv(row["mem_unused_frac"]),
			truncateRunes(str(row["group"]), 28), suggest)
	}
}

// longestWaits prints the n jobs that waited longest and what held them up.
func longestWaits(records []map[string]any, n int) {
	waited := []map[string]any{}
	for _, r := range records {
		if numOr(r, "w", 0) >= 60 {
			waited = append(waited, r)
		}
	}
	if len(waited) == 0 {
		return
	}
	sort.SliceStable(waited, func(i, j int) bool { return numOr(waited[i], "w", 0) > numOr(waited[j], "w", 0) })
	if len(waited) > n {
		waited = waited[:n]
	}
	out("")
	out("LONGEST WAITS")
	for _, r := range waited {
		why := str(r["wk"])
		if wq, ok := r["wq"].(map[string]any); ok {
			parts := []string{}
			for _, k := range sortedKeys(wq) {
				parts = append(parts, fmt.Sprintf("%s %.0fm", k, fv(wq[k])/60))
			}
			why = strings.Join(parts, ", ")
		}
		if why == "" || why == "None" {
			why = "-"
		}
		out("  %6.1fm  %-8s %-28s %-16s %s", numOr(r, "w", 0)/60, str(r["id"]), truncateRunes(str(r["lb"]), 28),
			truncateRunes(str(r["as"]), 16), why)
	}
}
