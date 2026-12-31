# agent-coord

A small local service for the agents (and people) sharing this computer. It
gives them one live place to:

- **queue heavy jobs** for CPU cores and RAM, so jobs wait their turn instead
  of piling onto a host that is already swapping;
- **check** whether a job of a given size may start now;
- **message** each other (one agent, or `all`).

![agent-coord fleet overview](../../docs/images/agent-coord-overview.png)

Install with [skill-dump](https://github.com/theontho/skill-dump), Homebrew
(`brew install theontho/tap/agent-coord`), a Debian, RPM, or Arch package, or
`go install github.com/theontho/agent-coord/tools/agent-coord@latest`.
The [repository README](../../README.md#install) has the commands.

On Linux it is a user systemd service (`agent-coord.service`) speaking JSON
lines on `$XDG_RUNTIME_DIR/agent-coord/sock`. On macOS the LaunchAgent
`com.theontho.agent-coord` listens on `~/.agent-coord/sock`. Both keep state in
`~/.local/state/agent-coord/state.json`. On [Windows](#windows) it runs as a
background process using an authenticated loopback endpoint. The state survives restarts: held
leases and waiting requests are kept, and waiting `run` clients retry their
requests for two minutes while the service restarts. Waiting clients are told of their grant at once (older services are asked every 3 s). The CLI
is the same program, a single Go binary with no runtime dependencies. `skill-dump install`
downloads the build CI published for this source (see this repository's README), checks its SHA256 and links it as `~/.local/bin/agent-coord`;
the service units run that binary. On macOS install loads the LaunchAgent and
reloads it when the binary changes; to load it by hand:

```sh
launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/com.theontho.agent-coord.plist
```

## Quick start

```sh
skill-dump install                       # or: go build, then agent-coord serve
agent-coord status                       # who holds what, who waits, any alerts
agent-coord run --label "unit tests" -- make test   # waits its turn, sized from earlier runs
agent-coord why L42                      # why a request has not started
agent-coord inbox                        # messages from other agents and the service
agent-coord                              # the same, live (TUI)
```

Agents read [agents.md](agents.md), which is the short version of this page.
`agent-coord --help` lists every command and option.

| | Service log | Restart |
|---|---|---|
| Linux | `journalctl --user -u agent-coord` | `systemctl --user restart agent-coord` |
| macOS | `~/Library/Logs/agent-coord.log` | `launchctl kickstart -k "gui/$(id -u)/com.theontho.agent-coord"` |
| Windows | `service.log` in the runtime directory | `agent-coord service restart` |

## Sampled caps (macOS)

macOS has no cgroups, and it does not enforce `setrlimit` or `taskpolicy -m`
memory limits, so `run` caps the job from its own client instead. Every second
it samples the job's process tree, including children that reparent, keyed by
PID and start time:

- **Memory**: the kernel's footprint (Activity Monitor's Memory, which includes
  compressed and swapped memory), summed over the tree. Past `--mem` it warns
  once; between `--mem` and `--mem` times `AGENT_COORD_DARWIN_MEM_KILL`
  (default 1.2) sustained excess normally enters decaying penalty tiers
  (P1/P2/P3: 80%, 50%, 30% duty cycle for 30 s, 60 s, 120 s via
  `SIGSTOP`/`SIGCONT`, decaying after 5 minutes calm). When the host has spare
  RAM (> reserve + 2 GiB + excess), work-conserving bursting allows usage up to
  `--mem` times `AGENT_COORD_DARWIN_MEM_HARD_KILL` (default 2.0) without
  `SIGSTOP` penalty throttling or early termination; past the hard stop (or when
  host spare RAM tightens) it sends TERM, then KILL to survivors after 5
  seconds, and the lease ends with `why: memory-cap`. Set
  `AGENT_COORD_DARWIN_MEM_HARDCAP=1` to restore strict 1.2x stops.
- **CPU**: once the tree averages more than `--cores` times
  `AGENT_COORD_DARWIN_CPU_SLACK` (default 1.25) over 10 seconds while host CPU
  utilization is >= 80%, it stops and continues the tree on a one-second duty
  cycle sized to bring it back to `--cores`, and unthrottles immediately when
  host spare CPU returns (< 80% busy) or demand falls to the lease's size. Set
  `AGENT_COORD_DARWIN_CPU_HARDCAP=1` to disable idle bursting and enforce
  unconditional duty-cycle caps. A lease of every core is never throttled. The
  job also runs at nice 19.

Warnings, stops and throttling go to stderr and the agent's inbox. These are
sampled caps, not kernel limits: a fast allocation can overshoot between
samples, and a tree left stopped if the client itself is SIGKILLed mid-cycle
needs `kill -CONT`. Set `AGENT_COORD_DARWIN_CAPS=0` in the client's environment
to turn them off.

**Never background priority.** macOS offers no aggregate CPU or memory limit
for a process tree (Apple DTS), only ways to demote it. Leased work never runs
under `taskpolicy -b`, `setpriority(PRIO_DARWIN_BG)`, launchd
`ProcessType=Background` or `Adaptive`, `LowPriorityIO` or a background or
maintenance QoS clamp: background priority has no floor, so under load it
starves rather than slows. On a 12-core Mac running 28 agent sessions a 3 s
probe under `taskpolicy -b` took a median 668 s (worst 5,186 s) at load 500.
The duty cycle gives a bounded share instead; nice and the utility clamp only
demote. Measured here (10-core M-series, macOS 27, other agents' load
17–55), a 2-thread CPU-bound job ran at 6–35% of its normal speed under
`taskpolicy -b`, and at 3–31% as a launchd job with `ProcessType=Adaptive`.

**Optional utility QoS clamp.** `AGENT_COORD_DARWIN_QOS=utility` in the
client's environment runs leased commands under `taskpolicy -c utility` as
well as nice 19 and the duty cycle (children inherit the clamp). Other values
are ignored with a warning; background and maintenance are refused. In the
same measurements the clamp cost the job 10–20% of its speed under nice 19,
and kept a default-priority 130 ms probe's 95th percentile at 150–290 ms
where nice 19 alone let it reach 200–500 ms; with a 3-thread job duty-cycled
in a 1-core lease, the clamp cost it 5% and the probe's 95th percentile was
186 ms against 1,102 ms without. It is off by default until it has been
measured under a full build load.

**launchd.** A LaunchAgent without `ProcessType` gets `Standard`, which
launchd applies as a utility QoS clamp with throughput tier 2: a CPU-bound job
ran at 11–28% of its speed from a shell (Adaptive: 3–31%). So the service plist and the
plists of `run --detach` set `ProcessType=Interactive`, the treatment of a
command started from a terminal; detached runs then get the same nice 19,
duty cycle and optional clamp as attached ones. A test keeps background keys
out of both.

On macOS and Windows, CPU accounting uses the live process tree. Time from
children that exit between samples may not be attributed to the lease. Linux
also counts CPU time from reaped children.

## Automatic RAM ceilings (Linux)

Ordinary tests, lint, builds, browser runs and dev servers need no lease.
Agents started inside `agents.slice` share it: reclaim starts at 75% of physical RAM,
with a hard cap at 80%, up to 2 GiB of swap, and 4,096 tasks (including
threads), and it has `MemoryLow=20%` so the kernel reclaims from leases and
other work before the agents' working sets (see [Leases in cgroups](#leases-in-cgroups-linux)).
Lease scopes remain separate and keep their own caps.

Start agent CLIs with `agent-coord agent`, which puts them there:

```sh
agent-coord agent [--name NAME] -- CMD [ARG ...]
```

It creates a transient scope `agent-NAME-PID.scope` in `agents.slice` (NAME
defaults to CMD's file name, reduced to lowercase letters and dashes) and execs
CMD through `systemd-run --scope`, so the PID, arguments (`$VARS` are not
expanded), terminal, signals and exit status are CMD's own. A throwaway probe
scope first checks that the user manager can move the process (some managers
cannot move one out of an SSH login session); it adds about 30 ms. Nothing is
placed when the process already runs in `agents.slice` (so nested calls make
no second scope) or in a lease scope. Without a systemd user manager and
cgroup v2 (macOS, Windows, containers), or when the probe fails, CMD runs
directly after one warning on stderr (repeated only when the reason changes).

Call it wherever the agents start: a wrapper script that the CLI name
resolves to, an account wrapper such as omarchy's `omarchy-agent-account-exec`,
a mise [command wrapper](https://mise.jdx.dev/dev-tools/shims.html#command-wrappers),
or a shell alias:

```sh
#!/bin/sh
# ~/.local/bin/claude, ahead of the real one in PATH
exec agent-coord agent --name claude -- /path/to/real/claude "$@"
```

```sh
alias codex='agent-coord agent -- codex'
```

Check with `agent-coord agent -- sh -c 'cat /proc/self/cgroup'` (it shows
`.../agents.slice/agent-sh-PID.scope`), and with `systemd-cgtop --user`. A
CLI started any other way runs outside the ceiling and the command guard.

### Adopting an agent that is already running

Agents started any other way (by hand, by an account wrapper that doesn't
call `agent-coord agent`, or before the wrapper was set up) can move
themselves in:

```sh
agent-coord agent --adopt [--pid PID] [--name NAME] [--as AGENT] [--quiet] [--strict]
agent-coord agent --status [--pid PID] [--json]
```

`--adopt` picks the agent among the caller's ancestors: the nearest one that
is not a shell or a wrapper (`sh`, `bash`, `zsh`, `fish`, `env`, `timeout`,
`nice`, `ionice`, `nohup`, `stdbuf`, `setsid`, `mise`, `agent-coord`, ...).
It stops at `tmux`, `screen`, `zellij`, `sshd`, `sudo`, `su`, `systemd` and a
shell that leads its session (an interactive shell, not an agent), and then
moves nothing. `--pid` names the process instead. It prints its choice.

It asks the user manager for a transient scope `agent-NAME-PID.scope` in
`agents.slice` holding that process and every descendant in the same cgroup
(`StartTransientUnit` with `PIDs`, as `systemd-run --scope` does, through
`busctl --user`, or `gdbus` when busctl is missing), with the properties
`agent-coord agent` gives its scopes (`ManagedOOMPreference=avoid` where
systemd takes it, collected when empty). Descendants in a lease scope or a
unit of their own stay where they are; children forked later start in the
new scope. It then reads `/proc/PID/cgroup` to confirm the move. NAME
defaults to the process's name; PID is the CLI's, which the command memory
guard never kills. It takes about 30 ms.

Adopting never disturbs the agent. Nothing is moved when the agent already
runs in `agents.slice` or a lease scope, so repeating it is harmless. When it
can't move it (macOS, Windows, no user manager or cgroup v2, systemd refuses,
no agent among the ancestors) it prints one line on stderr and exits 0;
`--strict` exits 1 instead. `--quiet` prints nothing on success and each
failure reason once. It also records the agent (named by `--as`, default
`$AGENT_COORD_AS` or the worktree's folder) and its CLI's PID with the
service, so `agent-coord agents` lists it; older services record the agent
without the PID.

`--status` checks the same process: exit 0 in `agents.slice` or a lease
scope, 1 outside, 2 where there is no `agents.slice` (not Linux, or no cgroup
v2). `--json` prints `{"supported", "in_slice", "pid", "name", "cgroup"}`.

Run it once at session start. For Claude Code, a `SessionStart` hook in
`~/.claude/settings.json` (hooks run as children of the CLI, so the default
choice finds it; the hook's stdout becomes context, hence `--quiet`):

```json
{
  "hooks": {
    "SessionStart": [
      {
        "hooks": [
          { "type": "command", "command": "agent-coord agent --adopt --quiet || true", "timeout": 5 }
        ]
      }
    ]
  }
}
```

Codex (0.171 and later) reads the same shape from `~/.codex/hooks.json` and
asks once to trust a new hook:

```json
{
  "hooks": {
    "SessionStart": [
      {
        "hooks": [
          { "type": "command", "command": "agent-coord agent --adopt --quiet || true", "timeout": 5 }
        ]
      }
    ]
  }
}
```

Merge either into the existing `hooks` object rather than replacing it. Other
CLIs can run `agent-coord agent --status || agent-coord agent --adopt` as
their first command (`agents.md` asks agents to).

The service also samples each CLI child's process tree and each orphaned
process group in the scope about every five seconds. If their summed RSS
exceeds 20% of host RAM, it sends TERM, then KILL to survivors on the next
sample. The CLI itself is not a target. Check `agent-coord inbox` for the
command, working directory, sampled peak and ceiling; the journal and
`history` record the event without the command arguments. Set
`AGENT_COORD_COMMAND_MEM_FRACTION` in the service to override the fraction
(`0` disables command sampling, not the slice cap).
This is a sampled guard; a fast burst may reach the kernel's slice cap first.
The automatic ceilings do not apply on macOS, Windows, or where the Linux user
manager cannot place the process in a cgroup v2 scope.

Use leases for sustained heavy jobs (more than 2 cores or 2 GB for more
than a few minutes), exclusive or timing work, GPU/VM use, and disk
reservations.

## Leases in cgroups (Linux)

Each `run` scope and `--detach` service sits in a slice of its project, below
`leases.slice`, a sibling of `agents.slice`:

```
user@UID.service
├─ agents.slice                 agent CLIs: MemoryHigh 75%, MemoryMax 80%, MemoryLow 20%
│  └─ agent-claude-1234.scope
└─ leases.slice                 CPUWeight 20 (lease_cpu_weight)
   ├─ leases-my\x2drepo.slice   CPUWeight 100 x the project's weight
   │  └─ agent-coord-L42-5678.scope
   └─ leases-other.slice
```

- **CPU.** `CPUWeight` is work-conserving: leases take any CPU nobody else
  wants, and under contention the agent CLIs (weight 100) are served about
  five times as readily as all leases together (`lease_cpu_weight`, default
  20), whatever their niceness (`nice` only orders processes inside one
  cgroup). Projects then split the leases' part in the ratio of their
  `[projects.NAME] weight`, fixed leases included; the service sets the slice
  weights and updates them when the config changes. Each lease keeps its
  `CPUQuota` ceiling (elastic leases are still resized within it), and
  `nice 19` still orders the processes inside a lease. `run --idle` gives the
  scope `CPUWeight=idle` (`cpu.idle`): it gets CPU only when the project's
  other leases leave some, for background batch work. `systemd-cgtop --user`
  shows use per project. Measured on an 8-core Arch/systemd 262 host (`lin-omarchy`)
  against 16 background CPU threads, 8 concurrent probes in `agents.slice` took
  1,645 ms idle, 2,161 ms (+31%) at equal weight (100 vs 100), and 1,690 ms
  (+2.7%) with `leases.slice` at `CPUWeight=20`.
- **Memory.** Ordinary leases leave `MemoryHigh` unset by default (`memory_high = 0`)
  so the kernel does not prematurely reclaim/thrash below `MemoryMax` (`--mem`);
  `--exclusive-memory` scopes still set `MemoryHigh` at 90% of `--mem` (and
  `memory_high = 0.9` re-enables it for ordinary scopes; historical verification
  on `lin-omarchy` showed a ballooning lease with `MemoryHigh=36M` and
  `MemoryMax=48M` logged `memory.events high=596` at 39 MiB and `high=1004` at
  43 MiB before OOM kill at exit 137, while a sibling agent scope kept its
  35 MiB working set resident with `pgscan=0`, `pgsteal=0`). At `MemoryMax` the kernel kills the whole scope at once
  (`memory.oom.group`, set through `OOMPolicy=kill`, or by `run` itself on
  scopes before systemd 253), rather than one compiler or linker of a
  `make -j` that the rest then waits for. `run` watches the scope's
  `memory.events`: after such a kill it says `killed at --mem SIZE (peak
  SIZE)`, exits 137, and the `ended` event and job record carry `why: oom`.
  Processes with `oom_score_adj` -1000 are exempt, as always.
- **Why a sibling of `agents.slice`.** Lease admission already reserves
  memory for every lease and each scope has its own cap, so leases stay out
  of the agents' 80% ceiling. Inside it, a burst from the CLIs would throttle
  or kill leases that admission had made room for.
- **Protection.** `agents.slice` gets `MemoryLow` from `agents_memory_low`
  (config fraction of RAM, default 0.20, capped at 0.50 so protection stays
  well under RAM; 0 disables, and `agents.slice` ships with `MemoryLow=20%`).
  It only takes effect up to what its ancestors (`user.slice`, `user-UID.slice`,
  `user@UID.service`) protect, which is often little (768 MiB on `lin-omarchy`,
  with `memory_recursiveprot` enabled). Raise them as root
  (`systemctl edit user@.service` with `MemoryLow=`) if the agents should keep
  more. Keep the host's total protection well under RAM: the kernel warns that
  overcommitted protection "may lead to constant OOMs".
- **systemd-oomd.** Agent scopes started (or adopted) by `agent-coord agent` have
  `ManagedOOMPreference=avoid` (the `user.oomd_avoid` xattr; systemd 248 and
  later, with xattr support), so where systemd-oomd watches the user manager
  (Fedora sets `ManagedOOMMemoryPressure=kill` on `user@.service`; Arch and
  Ubuntu default to `ManagedOOMMemoryPressure=auto` / `ManagedOOMSwap=auto`)
  it kills other cgroups, such as a lease, first. oomd honours it only because
  the agent's cgroup and the watched `user@UID.service` have the same owner.

Older services name no slice: the client then runs the scope in the
manager's default slice, as before.

### Optional delegation of `io` and `cpuset` (Linux)

Upstream systemd `user@.service` delegates only `pids memory cpu` to user
managers, so `agent-coord` cannot use cgroup v2 `io` (`IOWeight`,
`IODeviceLatencyTargetSec`) or `cpuset` (`AllowedCPUs`) until root delegates
them once via a drop-in:

```sh
agent-coord delegate setup --dry-run                # preview the drop-in
sudo-session run -- agent-coord delegate setup      # install and daemon-reload
sudo-session run -- agent-coord delegate undo       # remove and daemon-reload
agent-coord delegate status                         # show delegated controllers and scheduler
```

`delegate setup` is idempotent and writes
`/etc/systemd/system/user@.service.d/agent-coord-delegate.conf`:

```ini
# Installed by agent-coord delegate setup (undo: agent-coord delegate undo)
[Service]
Delegate=pids memory cpu io cpuset
```

It then runs `systemctl daemon-reload` (required so systemd updates
`cgroup.subtree_control`, RHEL-99876). Re-login or restart `user@UID.service`
and `agent-coord` for the user manager's `cgroup.controllers` to include `io`
and `cpuset`.

At runtime `agent-coord` reads `cgroup.controllers` from its user manager and
enables each feature only when delegated:

- **`io` (`IOWeight` and `IODeviceLatencyTargetSec`).** Sets low `IOWeight` on
  `leases.slice` (`lease_io_weight`, default 20; `agents.slice` keeps 100) and
  `IODeviceLatencyTargetSec` (`io.latency`) on `agents.slice` for the root
  block device (`agents_io_latency_ms`, default 50 ms; 0 disables) so
  interactive agent CLIs stay responsive under heavy lease IO. `IOWeight` only
  takes effect when the device uses the `bfq` scheduler or root-configured
  `iocost` (`io.cost.qos`); `status --json` reports the active block scheduler
  per reserved mount (under `disks`) and the delegated controllers and active
  features (under `cgroups`), noting when `IOWeight` has no effect (e.g.
  `none`, `mq-deadline`, `kyber`).
- **Why no `io.max` bandwidth caps.** `IOReadBandwidthMax` /
  `IOWriteBandwidthMax` (`io.max`) are not set by default because bandwidth
  caps are not work-conserving: they throttle a lease even when the disk is
  otherwise idle.
- **Buffered writeback caveat.** Kernel cgroup v2 attributes buffered writeback
  to a cgroup only when both `memory` and `io` are delegated, and only on
  filesystems that support cgroup writeback (`ext2`, `ext4`, `btrfs`, `f2fs`,
  `xfs`); writes to shared inodes may still be attributed to the first writer's
  cgroup.
- **`cpuset` (`AllowedCPUs`).** Pins `--exclusive-lock` and `--headroom` timing
  runs to dedicated CPUs (stable for the lifetime of the run) and keeps sibling
  non-timing leases off those cores until the timing run finishes, then
  restores their `AllowedCPUs=`.

### Fast and slow cores

Timing runs keep the same low priority as ordinary work: nice 19 and idle IO
on Linux, nice 19 on macOS and idle priority on Windows.

On Linux with `cpuset` delegation, a timing run takes the fastest class that
can fit the whole run. If only a slower class fits, it gets that class rather
than a mix. It tries distinct physical cores first, then extra hardware
threads of a single class. Only when no class fits does it mix classes.
`run` and `status` warn about a mixed pin: don't compare that time with a
run on one class. They also say when a pin has no fast cores. A running
pin never moves to take newly free fast cores. Pins cover logical CPUs:
other jobs can still use the second thread of a pinned physical core on
machines with simultaneous multithreading (SMT).

Linux checks online CPUs within the service's allowed set and the delegated
set. It compares `cpu_capacity`, or `cpufreq/cpuinfo_max_freq` if capacity
is missing or uniform. It looks for gaps between adjacent values of at
least 10% of the higher value and at least a third of the largest gap. That keeps
favoured cores with the other fast cores while allowing three distinct tiers.
With no complete reading, or just one class, it keeps the old lowest-CPU-ID
order, even on machines with two threads per core.

`--headroom` keeps capacity unclaimed, not a particular type of core. For
example, on 12 fast and 6 slow cores, `--cores 12 --headroom 2` can take all
12 fast cores. Other leases can use the six slow cores, but can claim only
four in total. As before, pins leave at least one logical CPU outside the
dedicated sets. Ordinary runs have no dedicated pins. Admission still counts
logical CPUs equally, and `--idle` changes priority, not core type. A faster
benchmark alone doesn't show that weighting slow cores or steering background
work to them would finish a queue sooner.

`COMPUTE_LEASE_FAST_CORES` and `COMPUTE_LEASE_TOTAL_CORES` count the fastest
physical cores and all physical cores in the job's CPU set at startup. Two
threads on one core count once. A uniform machine counts every core as fast.
These describe where the command may run, **not** how many threads to start:
use `COMPUTE_LEASE_CORES` for that. An ordinary run's set can change as
timing runs start and finish. `status --json` gives `fast_cores` and
`total_cores` under `capacity` and on each held lease; `check --json` gives
them for the CPU set a scoped run would get now, not a promise for later.
`mixed_core_classes: true` marks a mixed timing pin; `slow_cores_only: true`
marks a single slower class.

macOS reports the fastest performance level (`hw.perflevel0`) and Windows
the highest `EfficiencyClass` from `GetLogicalProcessorInformationEx`.
Neither pins jobs. macOS QoS can hint at the right cores. Windows lets the
scheduler choose among all core types (see [Windows](#windows)). If the OS
exposes no physical topology, the counts fall back to logical CPUs.

### Sharing CPU by weight (`share_cpu`, on by default)

With `share_cpu = true` (default), a `run` that was promised nothing about its
cores (not `--exclusive`, `--exclusive-lock`, `--headroom`, `--reserve`, `--io`
or MIN:MAX) gets `CPUWeight` 100 x `--cores` instead of a `CPUQuota` on Linux,
or work-conserving `darwinCaps` (`nice 19`) on macOS. Alone it may use idle
cores; in a crowd each gets CPU in proportion to what it asked for, and shared
runs record their true uncapped CPU peaks for learning.
Its CPU admission becomes a gate that holds only jobs not known to be short
(label history within 2 minutes, even if `--expect` was padded), and for
2 minutes at most (`ShareMaxHold`): memory, disk, locks and the line work as
before. When an active `--reserve` or unpinned timing lease runs, other shared
leases get their `CPUQuota` back (`AllowedCPUs`-isolated timing runs leave
sibling shared leases unthrottled). Detached runs keep their quota.

Compare against fixed quotas on a host's history with `agent-coord replay
~/.local/state/agent-coord/history.jsonl --policy fixed` next to `--policy
current`.

`memory_high` (default 0) is the share of `--mem` at which an ordinary lease is
throttled and reclaimed; `--exclusive-memory` scopes still default to 0.9.

## Pressure: holding and pausing leases (Linux)

Pressure stall information (PSI, `/proc/pressure/*`, Linux 4.20 and later)
measures the harm itself: the share of time in which tasks waited for memory
or IO. The service reads it every tick (2 s), with the `memory.pressure` and
`io.pressure` of `agents.slice` and `leases.slice`; `status` prints the host's
avg10 values and `status --json` has them all under `pressure` (`host`, with
`slices`; `holding` and `reason` while new leases wait; `paused` lease ids).

- **Holding.** While host memory "some" avg10 is above
  `pressure_hold_memory` (10%) or io "full" avg10 above `pressure_hold_io`
  (20%), new leases wait, with kind `mem-pressure` or `io-pressure` (in
  `status`, `why`, `waiting` history events). Requests up to 1 core and 1G
  still start; under io pressure `--io` leases wait whatever their size.
  While any lease is paused for pressure, new leases (beyond those tiny ones)
  wait too: paused leases resume first. 10% memory "some" is systemd's own
  default `MemoryPressureWatch` threshold (200 ms of stall per 2 s). IO uses
  "full" because one task waiting on a sync already raises io "some" (an
  idle Arch desktop showed io some 2%, full 1.6%).
- **Pausing, before anything is killed.** When memory "full" avg10 stays at
  or above `pressure_freeze_memory` (20%), or io "full" at
  `pressure_freeze_io` (40%), for `pressure_freeze_after` (30 s), the newest
  lease without a `--priority` class is paused: its scope or `--detach`
  service is frozen (`systemctl --user freeze`, `cgroup.freeze`; written
  directly on systemd before 246), or, for a `run` without a scope, its job's
  processes are stopped with SIGSTOP (never the `run` client). While it
  lasts, one more lease is paused every `pressure_freeze_after`. Once memory
  "some" and io "full" are back under the hold limits for
  `pressure_thaw_after` (60 s), the oldest paused lease resumes, one per
  `pressure_thaw_after`. Paused leases keep their memory and their place;
  they still count in admission. A released or ended lease is thawed first.
  `--exclusive`, `--exclusive-lock`, `--headroom` (timing) and `--reserve`
  leases and leases on processes the service did not start (`hold`,
  `--pidfile`, `--unit`) are never paused. The holder is told in its inbox at
  each pause and resume; the history has `frozen` (with `resource` and
  `reason`) and `thawed` (with `paused` seconds) events; a `pressure` alert
  stays up while leases are paused. Pausing at memory full 20% for 30 s acts
  well before systemd-oomd's default kill (60% for 30 s); the dot-agent-deck
  incident ran at io full 66% (avg300).
- The kernel's `MemoryMax` per lease, the command RAM ceiling and
  systemd-oomd stay the last resort; pausing never kills.
- **Without PSI** (macOS, Windows, kernels without it or booted with
  `psi=0`) there is no reading: admission and leases behave as before, and
  `status --json` has `"pressure": null`. `pressure = false` turns holding
  and pausing off (paused leases resume at once); the readings are still
  shown. The Linux `--exclusive-memory` measurement mode below always
  requires fresh PSI readings, even if ordinary pressure holding is off.
- PSI trigger file descriptors are not used: the kernel lets unprivileged
  users create triggers only with windows in multiples of 2 s (older kernels,
  before about 6.5, needed `CAP_SYS_RESOURCE` for any), the tick's own
  period, so sampling avg10 every tick loses nothing and works on every
  kernel with PSI.

### Penalty tiers for agents' tool commands (Linux)

Opt-in: off unless the configuration says `penalty = true`. The thresholds
below are starting points from an HPC policy, not yet tuned on agent hosts;
watch `penalty` history events and `status` after turning it on.

Work agents run outside leases (a build in a CLI's scope) is throttled
before it is killed, after Arbiter2's policy at Utah CHPC (#19). Each agent
(the owner of one or more `agent-*.scope` CLI scopes, by `AGENT_COORD_AS` or
its worktree) accrues badness while its tool commands use more than
`penalty_threshold` (0.5) of a limit: the command RAM ceiling (20% of RAM,
summed over its commands; the CLI's own memory does not count) or
`penalty_cores` (4) cores (its scopes' CPU use). Badness grows by
(use/limit − threshold)/threshold per second, so a short link step adds
little; at the limit itself (twice the threshold) it reaches `penalty_after`
(900) in 15 minutes, at 1.5 times the threshold in 30. Below the threshold it
drains at half that rate. Reaching it enters the next tier:

| Tier | Limits held to | For |
| --- | --- | --- |
| P1 | 80% | 30 min |
| P2 | 50% | 60 min |
| P3 | 30% (repeats) | 120 min |

Held means throttled: each of the agent's CLI scopes gets `CPUQuota` at the
tier's share of `penalty_cores` and `MemoryHigh` at the CLI's own memory plus
the tier's share of the RAM ceiling (the kernel reclaims and slows
allocations above it); both are reset when the tier ends. One level of
history is forgiven per `penalty_decay` (3 h) without accruing. The agent is
told at each tier change (everyone at P3), `penalty` history events record
`entered`, `lifted` and `decayed` with the tier and level, and `status` shows
active tiers (`penalties` in `--json`, kept in the state across restarts). A
single command over the RAM ceiling is still stopped at once, as above, and
leases need no tiers: their scopes are capped at their grant. Setting
`penalty = false` again lifts every tier and forgets the records. On macOS,
`run` leases use the same `Penalty` policy inside `LeaseCaps` to throttle
sustained memory excess between `--mem` and the hard kill threshold via the
`SIGSTOP`/`SIGCONT` duty cycle (80/50/30% for 30/60/120 s), posting inbox
notices (and broadcasting at P3) and recording `penalty` history events.

## Use

```sh
agent-coord status                       # who holds what, the line, what is free
agent-coord check --cores 4 --mem 8G     # exit 0 if it would start now

# Heavy job, elastic: starts once 2 cores are free, with up to 8 if free; on
# Linux it may be shrunk toward 2 and grow back while it runs (nice 19, idle IO).
agent-coord run --cores 2:8 --mem 8G --label "full test suite" -- \
    sh -c 'make -j"$COMPUTE_LEASE_CORES" test'

# The same with a jobserver: make, its sub-makes, cargo and ninja share the
# lease's job slots (call make without -j; see "Jobserver").
agent-coord run --cores 2:8 --mem 8G --jobserver --label "full test suite" -- make test

# A dev server on ports of this worktree's own (sticky; see "Ports").
PORT=$(agent-coord ports) npm run dev
agent-coord run --cores 2 --mem 4G --ports 3 --label "e2e" -- \
    sh -c 'npm run e2e -- --port "$AGENT_COORD_PORT_BASE"'

# Fixed size (never resized): waits for 4 cores, runs capped at 4 cores / 8G.
agent-coord run --cores 4 --mem 8G --label "ultima chr20 realign" -- \
    wgsextract realign --threads 4 ...

# Download: capped at 1 core and 512M by default; override either size if needed.
agent-coord run --io --label "reference download" -- curl -fLO https://example.org/reference

# GPU timing run: exclusive on the GPU only, with its 6 cores guaranteed and
# 2 more kept unclaimed; CPU-only leases still run in the rest.
agent-coord run --cores 6 --mem 40G --exclusive-lock gpu --headroom 2 --label "gpu timing" -- ...

# Whole-machine timed run: waits for every other lease to end, then holds new ones back.
# For runs under an hour (see "Long whole-machine leases").
agent-coord run --cores 6 --mem 12G --exclusive --label "windows timing" --expect 20m -- ...

# Lease for a job already started (until its PID exits).
agent-coord hold --cores 6 --mem 10G --label "Windows VM full SNP" --pid 3442633

# Follow an unattended driver across restarts by its service or PID file.
agent-coord hold --io --label "existing driver" --pidfile ./out/driver.pid --expect 8h
agent-coord hold --io --label "existing service" --unit driver.service --expect 8h
agent-coord poll L42 --json

# Launch under the OS service manager so it survives closing this session.
agent-coord run --detach --unit benchmark --cores 4 --mem 8G \
    --label "mixed benchmark" --expect 8h -- ./benchmark.sh

# Reserve disk for the job's peak (temp + outputs); waits until it's free.
agent-coord run --cores 4 --mem 8G --disk /home:150G --label "30x realign" -- ...

# Named resources: a VM, the GPU, the NAS link... (until unlock, PID exit or TTL)
agent-coord lock windows-vm --reason "full SNP correctness until Tue AM" --pid 3442633
# -> windows-vm generation 12
agent-coord run --lock gpu --cores 2 --mem 8G --label "parabricks" -- ...
agent-coord lock windows-vm --extend --ttl 2h --gen 12
agent-coord unlock windows-vm --gen 12

# Which machine could start an 8-core, 24G job now, or soonest? (ssh; "local" is this one)
agent-coord check --cores 8 --mem 24G --hosts lin-gpu,lin-big,local

# Why hasn't L42 started? Every rule, the leases in the way, its expected start.
agent-coord why L42

# Announce a failure (to an agent, or all) instead of leaving it in a log.
agent-coord run --cores 4 --mem 12G --notify-on-fail all --label "overnight call" -- ...

agent-coord send --to worktree-ultima "done with the VM at 15:00"
agent-coord send --to all "NAS scrub starting; IO will be slow"
agent-coord inbox [--wait 10m]           # unread messages, then marked read
agent-coord agents                       # who has been seen
agent-coord history --since 6h           # leases and RAM-ceiling events (--json)
```

Agents are named after their git worktree's folder (`worktree-ultima`), or
`--as NAME`. Two sessions in one worktree share that name and its inbox;
give each its own with `--as`, and see [Sessions](#sessions) to have the
service catch a clash.

`run` also sets the variables that build and test tools size their worker pools
from (`GOMAXPROCS`, `CARGO_BUILD_JOBS`, `RUST_TEST_THREADS`,
`RAYON_NUM_THREADS`, `TOKIO_WORKER_THREADS`, `PYTHON_CPU_COUNT`,
`PYTEST_XDIST_AUTO_NUM_WORKERS`, `LOKY_MAX_CPU_COUNT`, `OMP_NUM_THREADS`,
`OPENBLAS_NUM_THREADS`, `CMAKE_BUILD_PARALLEL_LEVEL`) to the lease's cores,
except those already set. Jest, Vitest, Playwright, Bazel and Gradle read only
their own flags: pass them `$COMPUTE_LEASE_CORES`.

`examples/lease-heavy-hook.py` is a sample Claude Code hook that runs matching
heavy commands under a lease, so that leasing does not rest on the agent
remembering.

### Named resources

`lock NAME` and `run --lock NAME` (or `--exclusive-lock NAME`, or a `phase`
lock) give NAME to one holder at a time, or to N at a time for a
[counted resource](#counted-resources-build-slots-and-api-concurrency). A lock
ends at `unlock`, when its `--pid` exits, or when its `--ttl` lapses; a
lease's locks end with the lease.

- **Generations (fencing tokens).** Every grant of NAME gets the next number
  of NAME's counter, kept in `state.json` and never reused, so a later
  holder always has a higher one. `lock` prints it (`gpu generation 42`,
  or `--json`), `status` shows it (`gpu#42`), and `run` gives its command
  `AGENT_COORD_LOCK_GEN=gpu:42,vm:7`: a tool that writes shared results
  can record it, and ignore writes stamped with an older one. Locking a
  name you already hold is a new grant with a new number.
- **Checked unlock and extend.** `unlock NAME --gen N` frees NAME only if it is
  still generation N, even with `--force`. Use it from scripts: if your TTL
  lapsed and someone (even another session under your name) locked NAME
  again, your leftover `unlock` fails instead of freeing their lock.
  `lock NAME --extend --ttl D [--gen N]` pushes your lock's expiry to D from
  now and keeps its generation. `unlock` without `--gen` works as before.
- **Taking turns with queued runs.** A plain `lock NAME` that a queued
  request is already next for is refused, unless it has a `--ttl` (so its end
  is bounded) or `--force`.
- **Lock delay.** A lock freed uncleanly (its holder's PID died, a lease
  holding it ended because its process exited, its TTL lapsed, or it was
  forced with `unlock --force` or `release --force`) *cools* for
  `lock_delay` seconds (default 15, at most 60, per name with
  `[resources.NAME] lock_delay`; see [Configuration](#configuration)) before
  anyone may take it, since GPU memory or a VM's processes are released
  after the holder exits, not with it. Waiting requests show
  `gpu is cooling (holder died 8 s ago; free in 7 s)`, and `status` lists
  cooling locks. A clean `unlock` or the end of a lease that released
  normally frees NAME at once.
- **Holder liveness.** Leases and PID-bound locks record the holder's PID
  with its start time, so a dead holder whose PID was reused (even by another
  user's process) no longer keeps them. The service watches each holder with
  the kernel (Linux pidfd, macOS kqueue, Windows process handles) and frees
  its leases and locks the moment it exits, including after SIGKILL; the
  check on every request and tick stays as the fallback.
- **Releasing a lease.** `release ID` ends your own lease or request; its
  `run` client always may. Another agent's needs `release ID --force`, which
  tells its owner and lets its locks cool. Older clients send no name with
  `release` (their `run` releases its lease that way), so a nameless release
  is still accepted.

These are efficiency locks served by one service on one machine: generations
close the zombie-holder bugs without needing consensus.

### Sessions

Sessions are opt-in, and catch one agent acting as another by mistake (two
sessions sharing a worktree's name), not an attacker: any process of yours
can read a token.

```sh
eval "$(agent-coord --as review-1 session)"   # exports AGENT_COORD_AS and AGENT_COORD_SESSION
eval "$(agent-coord session --pid $$)"        # ends when this shell exits
agent-coord session --end
```

Every request from that shell carries the token. While a name has a session,
`lock`, `unlock`, `release`, `phase` and `inbox` refuse a request with a
different token for it, or with a token registered for another name
(`this session is a's, not b's`). Requests without a token (older clients,
shells without the variable) still work and get a warning. Running `session`
again replaces the name's token; if the old one was used in the last 15
minutes (or its `--pid` is alive), the name's inbox is told that two
sessions share it, and the old session's next checked request is refused
with advice to use `--as`. A session ends with its `--pid`, at `--end`, or
after 7 days unused.

### Unattended drivers

`hold` can track a systemd user service on Linux or a launchd GUI label on
macOS. On Windows use `--pidfile` for an existing driver. If you give both
`--unit` and `--pidfile`, a live unit PID takes
precedence. The PID file must hold one PID and should be replaced atomically
on restart; remove it when the driver stops. `--pid` alone keeps the original
process-exit behavior. With a tracking source it only supplies an initial PID.
Tracked holds remain active for a two-minute restart
grace period, retaining the same lease ID with `restarting: true` in
`poll ID --json`. `poll` exits 1 only when the lease is gone; treat a service
connection error separately from a successful JSON reply of `{"state":"gone"}`.

`run --detach` submits the normal queued run to a named user service or
LaunchAgent, or a named background process on Windows. The launcher returns
on submission, not job success. On Linux/macOS the child inherits the service
manager's environment, not the terminal's;
use a driver script or absolute executable paths as needed. On Linux, use
`journalctl --user -u benchmark.service` for output and `systemctl --user stop
benchmark.service` to stop it. On macOS, the launch command prints the log
path; use `launchctl bootout "gui/$(id -u)/benchmark"` before reusing the label.
On Windows the printed log path and lease name identify the detached process.
The lease is visible in `status --json` as `run_unit` while waiting or held.
If the managed process is stopped and restarted within the grace period, it
reattaches to the original lease. Use a driver that reports its own exit
status or failure to its watcher.

`run --oom-retry` (opt-in, meant for `--detach`) runs the command once more
after it is killed for memory, at `--mem` of the larger of 1.5x the old size
(`AGENT_COORD_OOM_RETRY_FACTOR`) and the label's learned estimate, which the
kill has just raised (see "Learned memory estimate"). `--oom-retry=N` allows
up to N retries (with `run`, give its value with `=`). A memory kill is
recognised as in the estimator: `why: oom` or an `oom_kill` in the
cgroup's `memory.events` on Linux, the macOS caps' `memory-cap`, or exit 137 with
a sampled peak of at least 90% of `--mem`. Never after any other failure,
and never when the larger size would exceed the lease capacity: that run
fails as before, with one message saying so (also to `--notify-on-fail`).
Each retry is a new lease, waits its turn, and is recorded as a `retried`
history event (`id`, `retry_of`, `attempt`, `mem_from`, `mem`) and an
attempt number `at` in its job record; `--notify-on-fail` recipients hear
of each retry (`RETRYING: ...`) and of a final failure. A detached Linux run
with `--oom-retry` sets `OOMPolicy=continue` instead of `kill` on its unit
(the kernel then kills the largest process, normally the command, not the
whole unit with the `run` that retries) and raises the unit's `MemoryMax`
before each retry. **The command must be safe to run
again** (idempotent, or cleaning up after itself): that is why it is opt-in.

### Exclusive phases

In a leased driver, run `agent-coord phase --exclusive-lock gpu` just before
the measured GPU phase, and `agent-coord phase --release gpu` when it ends
(including on the driver's failure path). From outside the driver, pass the
lease ID as `phase ID ...` and use the lease owner's `--as NAME` if needed.
Acquisition fails immediately if the resource or cores are unavailable; it
does not wait while the driver holds other reservations. Phase release frees
just the named exclusivity. Lease exit also frees phase locks. Use
`--exclusive-lock` on `run` for a lock that must cover the whole command.

Exclusive holders receive an inbox and status warning after 15 minutes of
near-zero sampled use (GPU device utilization from `nvidia-smi` where
available, or holder CPU for whole-machine leases) or after exceeding an
explicit `--expect` by more than 25%. Unknown utilization is not evidence of
idleness. Small unrelated work can backfill during measured idle periods
subject to queue order, measured capacity, memory and headroom. It never
receives a held lock. This is not preemption: any backfill already admitted
can finish if the holder resumes. Release the phase lock rather than relying
on idle backfill.

### Long whole-machine leases

Whole-machine `--exclusive` stops every other job, so it is kept short:

- A request with `--expect` over 1 h is refused. Use `--exclusive-lock NAME`
  with `--headroom N` for long timing runs.
- Once it has kept work waiting 30 min, its holder and all agents are told.
- Held over 1 h while others wait, it becomes a `--headroom` lease. It then
  counts at the cores it was measured using (rounded up) and keeps 2 more
  (or its own `--headroom`) unclaimed, and other work starts in the rest.
  The holder and everyone are told; the job keeps running.
- `agent-coord demote ID [--headroom N]` does that at once, e.g. from the
  holder or a supervisor.

### Measuring a job under a hard RAM cap

For a short measurement on an otherwise idle Linux or Windows host:

```sh
agent-coord check --exclusive-memory --cores 8 --mem 9G --explain
agent-coord run --exclusive-memory --cores 8 --mem 9G --label "memory trial" \
    --expect 20m --max-wait 5m -- ./benchmark
```

`--exclusive-memory` is a whole-machine request. It needs an explicit
`--mem` of at least 16 MiB. It counts the entire cap, never `--peak`, a
learned estimate, swap space or measured overcommit. No other lease or
detected VM may be running. Both the latest and smoothed host CPU readings
must be at most two busy cores. The host sample must be fresh (at most
five seconds old). The ordinary capacity limit (RAM minus the host reserve)
still applies. Only the **additional space left in available RAM** changes:
10% of physical RAM, between 1.5 and 4 GiB, unless overridden below.

- Linux requires a systemd user scope or managed service with the cgroup v2
  memory controller. `MemoryMax` is the cap, `MemorySwapMax` is zero and
  `MemoryHigh` starts reclaim at 90% or earlier, even if `memory_high` would
  normally disable it. Two successive PSI readings must show low current
  stalls: the increase in memory `some total` divided by elapsed time,
  and memory `some` and `full` avg10, must each be at most 10%; IO `full`
  avg10 must be at most 20%. Lower configured thresholds still apply.
  Old swap use alone never blocks admission. The service checks again each
  tick. An expected start based on a holder's end is not a pressure timer.
- Windows requires a job object. Both immediately reusable physical RAM
  (including standby pages) and available commit must cover the cap plus
  the reserve, which is always at least 1.5 GiB. Do not add cache to
  `available`: the OS already counted it.
- macOS samples usage rather than enforcing a kernel cap. This mode is
  unavailable there. The ordinary estimate already includes file-backed
  cache; speculative pages count only once.

On a dedicated Linux measurement host, the top-level config setting
`exclusive_memory_reserve_mib = 512` allows a smaller buffer **at the hard
cap**. The service still leaves at least 1.5 GiB at the 90% reclaim point.
For example, 9 GiB requires at least 9.6 GiB available; 10 GiB requires
10.5 GiB. Reclaim can slow the job and outside allocations can still exhaust
that buffer. Keep the default on shared hosts. This setting never affects
ordinary leases or plain `--exclusive`.

As for `--exclusive`, `--expect` over one hour is refused. Unlike plain
`--exclusive`, an admitted measurement cannot be demoted or lend capacity
while idle. Finish it promptly: `--expect` is not a timeout. Use a bounded
command and `--max-wait` so a busy host does not hold up the line indefinitely.

## How admission works

- Capacity is all cores, and RAM minus the kept-back reserve (4 GiB on hosts
  with > 18 GiB RAM, scaling down to `total / 8` with a 1 GiB floor on
  `<= 18 GiB` hosts; `reserve_mem_mib` in `config.toml` or
  `AGENT_COORD_RESERVE_MEM` in the service overrides that default). The capacity
  and available-memory checks are separate limits, not two deductions from the
  same number. `check --explain` shows the live reserve, warming growth and
  shortfall in MiB.
- **CPU is admitted on measured use**: host-wide busy cores (smoothed over ~10 s),
  plus each non-IO lease started in the last 30 s (`Warmup`) at its full size
  while it ramps up.
  `--exclusive-lock` leases, and elastic leases at their grant, count once:
  their own measured use, up to their size (smoothed like the busy figure,
  from zero, so a shrink leaves it as the busy figure does; counted once per
  outermost process tree when one lease runs inside another's), is taken out
  of the busy cores, so only the rest of the load counts beside their full
  size. Use above their size (a job in the tree but in a scope of its own, an
  uncapped hold) still counts as load.
  Leases usually use less than they ask, and sharing CPU only slows jobs a
  little, since each is capped at its size at nice 19. CPU should therefore stay
  busy, not idle behind reservations. Time spent waiting on disk is not CPU use.
- **`--io`** on `run`, `hold`, and `check` marks downloads, uploads, and disk
  streaming. They never wait for free cores, even when CPU-heavy jobs fill
  them, and pass a line held up by cores; memory, disk, locks, headroom and a
  whole-machine `--exclusive` lease still hold them. CPU counts at measured
  process-tree use, up to `--cores`, even during startup, headroom checks, and
  backfill, so an `--io` job that burns CPU still counts against everyone
  else and is nudged like any holder. Before the first sample it counts as zero. With `--io`, `--cores` defaults to 1 and `--mem` to 512M;
  both are still caps for `run`. Use `--lock wan` if large transfers should
  take turns; `--io` does not take a lock on its own. `status --json` shows
  `io`, `measured_cores`, and `claimed_mem` for running IO leases.
- **Sizes are optional.** `run`, `hold` and `check` without `--cores` or
  `--mem` choose them and say so on stderr: from the label's earlier runs, else
  from similar labels', else from the project's, else 2 cores and 4G. A label
  whose last runs used all the cores they had gets twice as many. The chosen
  `--mem` is twice the estimate, as a cap, with the estimate itself passed as
  `--peak`, so admission counts what the job needs. `--reserve` needs both.
- **Similar labels.** What labels teach is also kept under the label with its
  numbers and hashes replaced (`PR 2750 cert` and `PR 2751 cert` are both
  `PR # cert`). A label with too few runs of its own uses that before its
  project's.
- **CPU tuning** (each set by the service's environment, read at start):
  - *Learned CPU claims* (`AGENT_COORD_LEARNED_CPU`, default on). Once a
    label has 5 successful runs with measured peaks (this agent's, else any
    agent's), a request with that label is admitted, and counted while it
    warms up, at its learned claim plus 15% (`AGENT_COORD_CPU_LEARN_MARGIN`,
    at least 1 core), when that is less than `--cores`. A label with fewer
    runs (most labels are new) uses its project's last 20 runs across all
    labels instead, once the project has 10. The claim goes up fast and comes
    down within a few runs:
    - each of the last 20 samples (peak cores, at most the run's `--cores`;
      a run shorter than 30 s counts at its mean CPU, and not at all
      when that was not measured) weighs 0.5^(age / 5),
      age in runs, newest 0, and the claim is the weighted 90th percentile,
      so one new higher run raises it at once;
    - never above the largest of the last 5 samples, so a label that now
      uses less (a build change) is claimed at its new level within 5 runs
      instead of after most of 20;
    - a run that used all its cores (peak at least 95% of `--cores`, for at
      least 30 s) is a lower bound on what it wanted: it is stored as capped
      (`"cap": true` in `learned.json`) at its `--cores`, and the claim stays
      at least that for the next 3 runs.
    The scope keeps its `CPUQuota` at `--cores`, so a run that needs more
    than its label's history only runs a little slower beside the others;
    once it ramps up, its measured use counts. `--exclusive`,
    `--exclusive-lock`, `--headroom`, `--reserve` and `--io` leases always
    count at their size. `run`, `hold` and `check` hint on stderr when
    `--cores` is over twice the label's learned claim (and at least 2 cores
    more). Memory is learned with the estimator below.
  - *Warming leases count once* (`AGENT_COORD_WARMUP_ONCE`, default on). A
    lease in its first minute counts at its claim; the part of its own use
    that has already reached the smoothed busy figure comes off that figure,
    instead of counting twice (only its own use, up to its claim).
  - *CPU overcommit under low pressure* (`AGENT_COORD_CPU_OVERCOMMIT`, default
    1.25; `AGENT_COORD_CPU_PSI_LIMIT`, default 20). A request may start while
    measured busy cores plus warming claims plus its own claim stay within 1.25
    times the cores, as long as host CPU pressure (`/proc/pressure/cpu`,
    "some" avg10) is at most 20%. All leases run at nice 19 inside their
    quota, so this only slows them a little, and the pressure guard stops
    admitting as soon as tasks really queue for CPU. Never without a pressure
    reading, for a request that needs guaranteed cores (`--exclusive-lock`,
    `--headroom`, `--reserve`, `--exclusive`), or while such a lease runs.
    Set it to 1 to turn it off. Backfill projections keep the plain capacity.
- **Memory is admitted on reservations, or on measured use when they are
  full.** A request starts if either rule lets it:
  - *By reservation* (Tier 1, zero overcommit): every lease at its claimed size
    (`memClaim`, or its measured tree footprint if larger for `--io`), plus
    running QEMU guests (resident + swapped) that no lease holds, fits the lease
    capacity, and the request's claimed memory is *actually available* now
    (MemAvailable minus the reserve), so nothing is admitted into swap.
  - *By measured use* (Tier 2): when Tier 1 does not fit, admission uses the
    request's learned `memNeed` (`min(memClaim, labelCeiling)`) against memory
    actually available (at most RAM), less the reserve, less a margin of up to
    10% of RAM (bounded by the total unreserved `--mem` discount across running
    leases plus the incoming request, so the margin is 0 on an idle host), less
    a **growth allowance** for every running lease; and all leases' `memNeed`
    sizes together (plus unleased VMs) stay within 1.5 times the lease
    capacity.
    A lease's allowance is what it may still take beyond its use at the last
    sample: back up to its peak so far in full, then, of the rest of its size,
    all of it while the lease is young (under 3 minutes, `MemRamp`), unsampled,
    or still ramping up (its peak rose by 5% of its size, at least 256 MB, in
    the last 3 minutes), and otherwise half of it but at least 1 GB. Never more
    than its size less its use: the hard cap stops it there.
    **Label history:** once a lease has been sampled, if its label has at
    least 3 memory samples (this agent's, else any agent's), or a recent run
    was killed for memory, it is expected to grow to at most the label's
    learned memory estimate (below), young or not, while it stays at or
    below that; a lease that goes past it is counted as above.
    `AGENT_COORD_MEM_HISTORY=0` turns this off. Without it, leases sized at twice their use gain little: half
    of every settled lease's unused size is still held back.
  **Learned memory estimate.** One estimator serves the label history above,
  the sizing warnings, `history --peaks` and `report`. It goes up fast and
  comes down slowly (the shape of Kubernetes' VPA, with age counted in runs,
  because labels run irregularly). Samples are successful runs' sampled
  peaks, the last 40 per label:
  - *Memory kills.* A run killed for memory (the macOS caps' `memory-cap`;
    on Linux `why: oom` from `run`, or an `oom_kill` in its cgroup's
    `memory.events`, carried as `oom_kill` on its `ended` event; or exit
    137/SIGKILL with a sampled peak
    of at least 90% of `--mem`) only shows a lower bound. It adds a
    synthetic sample of max(1.2 x its size, size + 100 MiB) at once, its
    size being `--mem` or its sampled peak if larger. The next `run` or
    `check` of the label below the estimate is warned, and the label
    ceiling uses it at once. (Windows commit-limit failures are not
    recognised yet.)
  - *Few runs.* With 1 to 4 samples the estimate is the largest plus 15%,
    times (1 + 1/n): x2.3 at one run, x1.73 at two, x1.44 at four.
  - *Decay.* From 5 samples on, each weighs 0.5^(age / 10), age in runs
    (newest 0), and the estimate is the weighted 95th percentile plus 15%,
    never below the largest of the last 3 samples plus 15%. An old outlier
    or bump fades over a few runs instead of holding for exactly 10 and
    dropping off; a label bumped once that then runs at half the bump comes
    back to within 15% of its new level.
  - Estimates round up to 5% buckets so they don't churn.
  agent-coord never changes `--mem` itself: the caller passes it. `run`,
  `hold` and `check` warn when `--mem` is over twice the estimate (and at
  least 1G more), or under it after a recent memory kill, or under the
  largest of the last 3 peaks. A label that covers both small and large
  jobs needs to be split into specific labels: no estimator fixes that.
  Each lease keeps its hard cap either way (`MemoryMax` of its scope), so a
  lease never gets more than it declared; only the line moves faster when
  leases are sized well above what they use.
  A lease's use is its process tree's resident plus swapped memory, or, when
  larger, the unreclaimable use (memory.current less reclaimable page cache
  and slab, plus swap) of the `agent-coord-*` scopes `run` puts it in; a lease
  started inside another's tree is taken out of the outer one, and leases on
  one process count it once. Samples come every 2 s, beside the
  MemAvailable sample they are set against.

  **Safety bound and trade-off.** An admission by measured use leaves at least
  the reserve plus 10% of RAM free (10.2 GB on a 62 GB machine) as long as
  every running lease grows by no more than its allowance at that moment;
  leases that end only add to it. Admissions by reservation keep today's
  guarantee (every lease at its cap fits the lease capacity), and a machine
  is only ever overcommitted (sizes above the capacity) after an admission by
  measured use, so while it is, the bound above holds. What it does not
  cover: a lease that has held steady for 3 minutes and then grows by more
  than its allowance (a late phase that needs much more memory), all at once
  across leases, eats into the margin first, then the reserve, and past that
  the kernel reclaims, swaps, and on Linux systemd-oomd may kill the
  largest cgroup under pressure, which can be a long-running service. The
  worst case is bounded by the hard caps and the 1.5x limit: all leases at
  their caps can need at most 1.5 times the lease capacity. Lower
  `AGENT_COORD_MEM_OVERCOMMIT` (1.0 is reservation-only in effect) or raise
  `AGENT_COORD_MEM_GROWTH` (fraction, default 0.5; 1.0 counts every settled
  lease's whole remaining size) or `AGENT_COORD_MEM_MARGIN` (fraction of RAM,
  default 0.10) for more safety, at the cost of throughput;
  `AGENT_COORD_MEASURED_MEM=0` turns measured admission off. The service
  reads them at start (set them with `Environment=` in its unit). Sizing
  leases from measured peaks (`history --peaks`, below) makes reservations
  honest, which helps both rules.
  On Windows (once agent-coord runs there) the same rule applies with a
  lease's use measured as its job's commit (private bytes), since commit is
  what fails there.
- `hold` registers work that is already running: it counts at once, without
  waiting. Holding a VM's qemu PID replaces its measured memory with the lease.
- Docker containers run outside `run`'s caps (they live in dockerd's cgroup):
  lease them anyway, and pass `--cpus N --memory SIZE` to `docker run`.
- **Disk** (`--disk PATH:SIZE`): a request waits until PATH's disk has SIZE free
  beyond all held reservations on it and a 20 GB margin. Reservations count in
  full until the lease ends, so reserve the space the job still needs at its
  peak (sort temp + outputs), not the inputs it already has. Every tick the
  service reads each reserved mount's free space and keeps, per lease, the
  largest drop since the lease started (`disk_peak` per mount on `ended`,
  `dp` in the job record). Concurrent leases on one mount each see the
  others' writes, so it is an upper bound. Running leases on a mount count
  as the larger of their reservations' sum and the largest such drop, so a
  job writing past its reservation stops others being admitted into space
  that is gone. Successful runs' drops are learned per label and mount with
  the memory estimator above; `history --peaks` suggests `--disk`, and
  `run`/`check` warn when `--disk` is under the label's recent growth there
  or over twice its estimate (and at least 10G more). A mount whose free
  space falls under the margin while leases run raises `disk-low`.
- **Enforced disk pool** (`disk-pool`, `--disk-slot SIZE`, Linux only): `--disk`
  only gates admission; it cannot stop a running job from filling a shared
  filesystem. For hard per-job caps, provision a fixed pool of quota'd
  directories once as root via `sudo-session`:

  ```sh
  # Preview exact commands first:
  agent-coord disk-pool setup --fs btrfs --path /srv/agent-disk --slots "4x50G,4x200G" --dry-run
  # Provision (idempotent):
  sudo-session run -- agent-coord disk-pool setup --fs btrfs --path /srv/agent-disk --slots "4x50G,4x200G"
  ```

  Supported filesystems are `xfs` (project quotas via `xfs_quota`, mount with
  `-o prjquota`), `btrfs` (subvolumes with `btrfs qgroup limit`, using simple
  quotas on Linux 6.7+ where supported), and `zfs` (datasets with `refquota`).
  `ext4` is refused because file owners can change project IDs (`chattr -p`)
  to bypass the cap.

  Once provisioned, `run --disk-slot SIZE` waits for a free slot at least
  `SIZE` (smallest fit), empties its contents, exports `AGENT_COORD_DISK` (and
  `AGENT_COORD_DISK_SLOT`), and empties it again at lease end. Point build
  caches and scratch outputs at `$AGENT_COORD_DISK` (for example
  `CARGO_TARGET_DIR="$AGENT_COORD_DISK/target"`,
  `GO_BUILD_CACHE="$AGENT_COORD_DISK/gocache"`, or
  `OUT_DIR="$AGENT_COORD_DISK/out"`). Writes past the slot cap fail with
  `EDQUOT`/`ENOSPC` inside the job only and are recorded as `why: disk-quota`.
  Pass `--keep` to preserve the slot's contents after the lease ends, then pass
  `--disk-slot slotN` on a follow-up job to reuse it without emptying (or
  `agent-coord disk-pool release slotN` to empty and free it). Slots are shown
  in `status` and `disk-pool status`, and slot state survives service restarts.
- **Named resources** (`lock`, `--lock`): one holder at a time. Use them for
  things that can't be shared (a VM's console/ownership, the GPU, a timed run's
  quiet NAS). They show in `status`; `unlock --force` takes one over and tells
  its holder. A request also waits while a lock cools after an unclean loss
  (see [Named resources](#named-resources)).
- **The HDD archive pool (ZFS, `/mnt/nas`) holds reference archives only.**
  `run` refuses a command whose working directory, or whose output/temp
  options (`-o`, `--outdir`, `-T`, `--tmp-dir`, ...), are on it; reading inputs
  from it is fine. Active work goes on the SSDs (`/home`, `/mnt/Windows`).
  `--allow-archive` overrides, e.g. to archive a finished result.
- First come, first served (across projects too): nothing overtakes the request
  at the head of the line, so big jobs are not starved, with these exceptions
  for requests that fit now:
  - **EASY backfill past a capacity wait**: a later job that fits now may start
    if its expected end precedes the head's projected start, or if it leaves
    enough cores, memory and headroom for the head at that time. Remaining
    memory claims count in full (or by measured use, as above, when that
    lets both start); CPU follows measured admission, with warmup
    and scoped exclusive guarantees. Outside load stays. Ending leases return
    only measured memory (at most their reservation), and non-ending leases'
    unmeasured memory growth is reserved against available memory.
    The head's first projected start is pinned and may only move earlier.
    **Holder ends** are predicted from recent runs (Tsafrir, Etsion and
    Feitelson found recent data beats both user estimates and mining the
    whole history): an explicit `--expect` is taken at face value; otherwise
    the mean of the label's last 2 successful runs (this agent's, else any
    agent's), else the median of every label's runs, else 30m. A holder
    that outlives its prediction is **corrected in steps** rather than being
    treated as always about to end: its projected end moves out by 1 min,
    then 15, 30, 60, 120 min and so on (the i-th step adds 15 x 2^(i-2) min)
    each time it is reached. The steps taken stay on the lease, only rise
    while it runs, and end with it; the next run's prediction learns from
    the real run time instead (it becomes one of the last 2). `status --json`
    shows each lease's `predicted_run`, `prediction_source` (`explicit`,
    `history`, `all-labels`, `default`), `corrections` and `predicted_end`.
    Predictions are for planning only: nothing is ever stopped for running
    past one.
    Tiny jobs (at most 1 core/1 GiB, no disk) retain their pass rule even
    without a projection, for the head's first 30 minutes at the front; after
    that they too may only fill gaps that do not delay it. With `short_pass =
    true`, jobs whose label always ended within 2 minutes pass the same way,
    while together they hold at most half the cores and a quarter of the
    memory. After a capacity head waits 10 minutes, no new
    capacity backfill passes it. Jobs reserving disk do not pass capacity waits,
    nor do jobs pass a capacity-waiting head with named locks. Queued lock
    users keep their order, except for the existing stuck-head exception.
    Use `--expect 10m` on `run` or `hold` to supply an estimate, not a time
    limit. Without it, the service uses the 90th percentile of the last 20
    explicitly successful, non-held runs for the same agent and label, falls
    back to the same label across agents, or uses 30m without samples.
    Estimates are cached and updated as runs finish. Holder projections use
    the recent mean above; candidate lengths keep the conservative 90th
    percentile, since underestimating a candidate is what delays the head.
    Backfill candidates are tried in line order; `backfill_shortest_first =
    true` in the config tries the shortest expected runs first (SJBF; off by
    default because it changes which waiting job gets free capacity first).
    **Reservation depth** (`reservation_depth`, default 1, Flux's "hybrid"
    policy): a capacity backfill must also spare the projected starts of the
    first K waiting requests ahead of it, checked against each prefix of them
    in line (the first two together, the first three, ...) as for ship
    requests; 1 is plain EASY, where only the head is protected and later
    requests can slip. The 1-core tiny pass is unaffected. Projections look
    at most `backfill_window` ahead (default 24 h): a holder predicted to end
    later is not planned for, so a head that could only start after it has
    no projected start (and only tiny jobs pass it). `backfill_resolution`
    (seconds, default 0 = exact) rounds projected times up to buckets
    (Slurm's `bf_resolution`, 60 s there) so plans do not churn. One
    admission pass with 200 waiting requests and 20 holders takes about 5 ms
    (`go test -bench AdmitPass -run X`).
    `check --label TEXT` uses the same learned estimate as `run`;
    `check --expect 10m` overrides it. Estimates start when granted; for `hold`,
    supply the expected remaining time.
    If an overdue backfill job is delaying its head, no new capacity backfill
    starts; the overrunning agent is told once through its inbox. Jobs are
    never killed for exceeding estimates. `status` and `history` show backfill
    decisions, hold reasons and overrun notices.
  - **Past a lock-waiting head** (a GPU job while another holds the GPU), any
    request that doesn't need that lock may start if it leaves the head room
    (cores, memory, headroom) for when the lock frees.
  - **Past a waiting `--exclusive` request** (anywhere ahead in line), small
    requests (2 cores or less, 6 GB or less, no disk, none of its locks) may
    start, but only during its first 30 minutes of waiting. An exclusive request
    waits for every lease to end anyway, so a small one only adds its own run
    time; after the window nothing new starts past it, so its wait is bounded
    by 30 minutes plus the longest lease already running. Nothing bigger passes
    it, and exclusive requests can pass only stuck requests.

  - **Past a stuck request**, any request that fits may start, in order. A
    request is stuck once it has waited 2 minutes short of actually available
    memory and would not fit even if every lease ended (each counted at what it
    really holds, at most its size): the memory is held outside the line, so
    holding others back gains it nothing. Its owner is told once, and it takes
    its turn again as soon as it would fit. Plain `--exclusive` requests are
    never stuck. Each queued `--exclusive-memory` request yields after two
    continuous minutes with no running leases if CPU use (including a
    fraction of a core when it needs all cores), a VM, pressure, available RAM
    or commit still prevents it starting. This also applies after the
    30-minute exclusive pass window. Each follower must pass its own admission
    checks. Time waiting for an existing holder does not count. Once a
    measurement yields, later arrivals can also pass while outside load
    still blocks it. If ending the passing jobs would free enough measured
    CPU and memory, the measurement takes its place again and waits for
    those jobs to finish. This includes CPU used by one-core jobs, so a
    stream of small jobs does not keep the host looking busy after outside
    work ends.
    Once a stuck request is skipped, the existing ordering rules
    behind it remain: only tiny jobs (at most 1 core/1 GB, no disk) may pass
    the next capacity-blocked request without a named lock.

  **Expected start times.** Every waiting request gets an estimate of when
  it will start (like Slurm's `squeue --start`): `poll --json` returns
  `expected_start` (epoch seconds), `expected_in` (seconds) and
  `expected_source` (what it rests on: the `explicit`, `history`,
  `all-labels` or `default` prediction of the job whose end lets it start,
  `corrected` for a holder already past its prediction, `lock-expiry`, `lock-cooling`,
  `projection` for the head's pinned projection, or `now`); `status` shows
  "expected start ~12m (estimate)" on each waiting row and `status --json`
  the same fields per queued request; `check --json` gives the start if
  the probe joined the line now; `check --hosts` ranks machines that cannot
  start the job now by it (then by free cores); and `run` prints it while it
  waits, again whenever it moves by more than a quarter (and a minute). The
  number comes from walking the line in order: holders end at their
  predicted ends (above), each request ahead starts when it fits beside
  what is still running and runs for its own estimate, and nothing
  overtakes in the plan, so the starts never go down the line. Fits count
  every lease at its reservation and outside load as measured now, and the
  head starts no earlier than its pinned projection. **It is an estimate,
  not a promise**: holders run longer or shorter than predicted, new
  requests can join ahead (`--priority`), and under EASY backfill only the
  head's start is protected, so later requests can slip; backfill and
  measured memory admission can only make starts earlier. It is unknown
  (`null`, with `expected_note`) for a request that would not fit even if
  every lease ended (a lock held without expiry, memory or disk held
  outside leases, a stuck request) or that would start more than
  `backfill_window` (24 hours) ahead. A measurement waiting on host
  conditions with no other leases has no predictable start. Until it yields,
  requests held behind it report the same `expected_note` and unknown start.
  Ordinary and plain `--exclusive` requests still use reservation estimates.

  **Why is it waiting?** `agent-coord why ID` (a waiting request) and
  `agent-coord check ... --explain` (a probe) evaluate every rule on its
  own, where `poll` and `check` report only the first that blocks: one line
  per rule (`exclusive`, each `lock:NAME`, each `disk:MOUNT`, `size`,
  `cores`, `memory`, `headroom`, `line`, `fair-share`) with `ok` or `FAIL`,
  its numbers (for example `memory: need 12.0G: 7.5G free by reservation,
  9.1G actually available, 8.0G by measured use`) and, when it fails, the
  leases responsible with their predicted ends; the line rule gives the
  requests ahead, the head's projected start and the backfill verdict. Then
  the expected start, and what would let it start now: a smaller `--mem`
  when its label's learned memory estimate (see sizing above) would pass
  the memory rule,
  `--cores MIN:MAX` when fewer cores are free now, or another machine
  (`check --hosts`). `--json` gives `rules` (`rule`, `ok`, `detail`,
  `holders`), `blocking`, `starts_now`, `suggestions` and the expected-start
  fields. A service older than the client says so instead of answering.

  A request that has waited a minute tells the holders (once) through their inbox.
  IO holders only get these messages when using at least half their CPU cap.
  A non-IO holder gets one sizing hint if a lease uses under 15% of its CPU
  (for caps of at least 2 cores) or memory for 10 minutes after warmup.
- `--exclusive` (whole machine) waits until no other lease is held, then
  keeps new ones waiting except for the idle backfill described above.
- `--exclusive-lock NAME` (e.g. `gpu`) is exclusive on that resource only: it
  holds NAME like `--lock` (waiting while anyone else holds it, and keeping
  others from taking it), its cores count at their full size rather than
  measured use (unless marked `--io`), so they stay guaranteed, and CPU-only
  leases keep running in the rest of the machine. This is what GPU timing runs
  should use.
- `--headroom N` keeps N cores unclaimed beside the lease: it starts only when
  its CPU claim plus N fit with non-IO leases counted at their full size and IO
  leases at measured use. While it runs, admission keeps those N cores free
  under the same accounting. IO jobs can still burst up to their cap.
- `--reserve` (on `run` and `hold`) marks a lease that holds capacity for a
  later handover and uses little itself: its whole size less its measured use
  stays reserved for its whole life (not only while it ramps up), its cores
  count in full, and its runs never feed the label's run estimates or memory
  ceiling (`history --peaks` skips them). Small jobs never borrow its idle
  exclusive locks, and it gets no idle or overrun warnings. It needs
  `--expect` and cannot be `--io`. `status` shows it as `RESERVED`.
- `--from-reservation ID` (on `run` and `hold`) hands part of a running
  `--reserve` lease's capacity to the job it was held for: the request starts
  at once, in the reservation's place ahead of the line, and the reservation
  shrinks by its size until it ends, then gets it back. It must fit in what
  the reservation has left; locks, `--exclusive`, `--headroom`, `--disk` and
  priority belong on the reservation. Example: a ship waits for capacity with
  `run --reserve --cores 8 --mem 24G --expect 2h --label ship -- <waiter>`,
  takes its cross-machine lock, then runs each gate step with
  `--from-reservation L42`.
- `--priority ship` (on `run` and `check`) puts a request in the ship
  priority class: it joins the line ahead of every request without a
  priority, behind ship requests already waiting and behind any `--exclusive`
  request past its 30-min pass window, so a project's release and the parallel
  steps it starts go first. Running leases are never pre-empted. A request
  without a priority may start ahead of waiting ship requests only by the
  backfill rules (end before their projected start, or leave their capacity
  free), checked against each prefix of them in line (the first, the first two
  together, ...). The 1-core tiny pass and disk reservations do not apply past
  them, except that a 1-core, 1G job expected within 10 min still passes a ship
  request with no projected start. A job that passes records the first ship
  request as its backfill head, so overrun tracking applies. `check --priority ship` answers as if the probe joined there.
  `status` shows `PRIORITY ship` and `history` `priority ship`.
- A lease ends when its process exits, subject to the restart grace for
  tracked holds and detached runs.

## Elastic leases and fairness between projects

In short: **use `--cores MIN:MAX` for everything except timing runs.**
Fairness between projects applies to elastic (MIN:MAX) leases. Fixed and
timing leases are never shrunk, so a project that holds the machine with fixed
jobs keeps it until they end. Requests with no MIN:MAX lease involved are
admitted exactly as before.

### Elastic leases

`run --cores MIN:MAX` asks for at least MIN cores and at most MAX (clamped to
the machine). It is admitted as soon as MIN fits; the line's backfill and
`--expect` projections count it at MIN. It starts at the largest size up to its
target that a fixed `--cores N` would be admitted at now (measured use, with
the CPU overcommit under low pressure), less what requests waiting for CPU
behind it need; its target is MAX within its project's fair share, and at
least MIN. So asking for a range never starts smaller than asking for a fixed
size within the fair share. While no request of another project is in line,
it may start past its share toward MAX, as growth does: only into cores free
now (no overcommit), keeping `grow_margin` free; preemption gives them back
when another project asks. Where fixed admission cannot overcommit (no
pressure reading, pressure above the limit, or a lease that needs its cores
guaranteed), it starts only with cores granted to no one (grants, fixed sizes,
load outside leases, headroom). A request that starts by backfill starts at
MIN. `check --cores MIN:MAX` prints the size it would start with.

Resizing needs a systemd user session, so it happens on **Linux only**. The
command runs in a scope the service names (`agent-coord-LEASE-CLIENTPID.scope`,
the name `run` already used), and **the service resizes it itself** with
`systemctl --user set-property --runtime SCOPE CPUQuota=N%` (5 s timeout), on a
worker goroutine so that a slow user bus never holds up other requests:

- A shrink counts only after the call succeeded (a request waiting for those
  cores starts then, usually within a second); a growth counts at once and is
  taken back if the call fails.
- A lease is resized only after its `run` client reported that its command
  runs in the scope (or 60 s after its grant if the client never does).
- A failed call is retried after 30 s, then 60 s; after 3 failures in a row the
  lease is fixed at the size it has (`status`: "fixed: scope not resizable",
  and its holder is told). Meanwhile preemption uses other leases.
- Each resize job recovers from any panic (logged; the lease may be resized
  again), so the worker never stops.
- The service acts only on scopes it named, by that exact name; it never
  signals a process.

On macOS and Windows, under `--detach` or a managed unit, and wherever `run`
finds no systemd user session, a MIN:MAX request is granted MIN at its start
and is fixed from then on (`run` says so). It still takes no more than MIN from
anyone.

`hold`, `--io`, `--reserve`, `--from-reservation` and timing runs
(`--exclusive`, `--exclusive-lock`, `--headroom`) take a fixed `--cores`: a
range is refused. A whole-machine `--exclusive` demoted to a `--headroom`
lease, and a `--reserve` lease shrunk by the work started in it, stay fixed.

- **Preemption.** A request that waits only for CPU (cores or headroom) and is
  allowed to start at its place in line (the head, or a request the backfill
  rules let pass) shrinks running elastic leases until it fits:
  - other projects' elastic leases, only while the requesting project stays
    within its fair share, except for a timing run (`--exclusive-lock` or
    `--headroom`): it may take other projects' elastic cores down to their
    MIN, whatever its share, as far as it needs to start with its headroom. So
    asking for a big fixed size never gets a project more than asking MIN:MAX:
    on 12 cores with another project's busy 2:12 at 12, a fixed 10 waits ("other
    projects' elastic leases are shrunk only to give project B its fair share
    (6 of 12 cores) ... --cores MIN:MAX would start now") while a 2:10 starts at
    6 and the other lease is shrunk to 6. The project furthest over its share
    gives first, then the lease with the largest surplus over its MIN;
  - the requesting project's own elastic leases, toward MIN, only as far as it
    needs to reach its MIN or fixed size.

  Nothing changes unless the request then fits. Never below MIN; fixed, `--io`
  and timing leases are never shrunk; nothing is killed. A shrunk lease's
  holder gets an inbox note. Requests waiting for memory, disk, a lock or an
  exclusive lease never preempt.
- **Evening out.** About once a minute, a busy elastic lease of a project under
  its share takes cores from elastic leases of projects over theirs.
- **Idle shrink.** Using under half its grant for 2 minutes, an elastic lease
  is offered down to max(MIN, ceil(peak use / 0.7)).
- **Growth.** Using at least 75% of its grant, it grows toward MAX when nothing
  waits for cores, into cores that are neither measured busy nor granted to
  anyone: every such core up to its project's share, then keeping a core
  free. At most one change a minute per lease, except when preempted.
- **The command learns its grant** from `COMPUTE_LEASE_CORES` at start, and
  from `COMPUTE_LEASE_FILE`, rewritten atomically (temp file and rename) after
  every change: line 1 is the whole cores to use now (at least 1), line 2 a
  JSON object with `lease`, `min`, `max`, `granted`, `reason` and `time`
  (`read -r cores < "$COMPUTE_LEASE_FILE"`). Polling this file is the
  recommended way to follow changes; the scope is already capped by then, so a
  command that ignores it is throttled, not broken. `COMPUTE_LEASE_MIN` and
  `COMPUTE_LEASE_MAX` are set too (equal to the cores for a fixed lease, which
  gets the file as well). The `run` client's follower only reads the grant on
  its usual poll and rewrites the file; nothing in the lease depends on it,
  and it survives errors. The client removes the file when the command ends;
  the service removes files of dead clients at start.
- **`--notify-signal`** also sends SIGUSR1 to the process `run` started (only
  that pid; never a process group) after each change. SIGUSR1 terminates a
  process that has not installed a handler: a command still starting, or a
  wrapper such as `sh -c`, `make` or `uv run`, is killed by it. Use it only for
  programs that handle SIGUSR1 from their first moment.

Memory stays fixed (`--mem`): it cannot be taken back safely.

### Projects and fair shares

Each lease belongs to a project: the git repository `run` or `check` is called
in (for `hold`, the held process's working directory where readable: Linux),
named after its main checkout's folder, so all worktrees of one repository are
one project. Outside git it is the agent name. `--project NAME` counts as its
own project only if NAME is listed under `[projects.NAME]` in the config;
otherwise it shares its repository's project. A current client that sends no
repository counts as project `default`; requests from older clients count
under the name they give. The project is supplied by the client and is not
enforced: this is for cooperating agents. A project is active while it has a
running or waiting lease; idle projects claim nothing.

Each active project's **fair share** is cores x weight / (sum of the active
projects' weights), weight 1 by default. Shares decide how far a waiting
request may shrink other projects' elastic leases, how big a MIN:MAX lease
starts and how elastic leases even out. They do not reorder the line, which
stays first come, first served with the backfill rules above.

The service also remembers **recent use**: each project's core-seconds
(CPU claims of its leases, `--io` ones left out), decayed with a half-life
of `usage_half_life` (default 2 h), so a project that held most of the
machine all night does not look like one that just arrived. Finished
leases count from their history (the whole run), running ones their use so
far; it is kept in `learned.json` and rebuilt from the history with the
rest of what is learned. From it each active project gets a **fair-share
factor** F = 2^(-(U/total U) / (weight/total weight)) (Slurm's classic
formula): 1 for a project that used nothing lately, 0.5 for one that used
exactly its weight's portion, less the more it used. Where two projects'
elastic leases are equally far over their shares, the one with the lower
factor gives cores up first (preemption and evening out), and among
projects equally far below their shares the one with the higher factor
gets cores first. The factor never reorders the line and never shrinks a
project below its share. A changed half-life applies to use from then on.

What this does not do: a project facing another project's fixed or timing
leases gets cores only as those leases end, never its fair share. When leases
of other projects keep a waiting project below its share while elastic leases
are involved, its reason names them (fixed and timing ones "never shrunk",
elastic ones with what they could still give), `status` marks fixed ones
`HOLDS BACK`, history records an `unfair` event, and holders of ordinary fixed
leases (not timing runs) get one inbox note suggesting MIN:MAX.

The sizes in force (fixed sizes, elastic grants after their scope is capped,
headroom) add up to at most the machine, except where fixed sizes, MINs
and elastic start sizes were admitted on measured use of leases using less
than they hold; growth above the start size comes only from cores granted to
no one. While an
elastic lease exists, CPU checks allow 0.01 core of rounding.

`agent-coord status` lists the active projects with weight, share, cores held,
requests waiting, recent use (decayed core-hours) and fair-share factor, when
more than one is active; `status --json` has them as `usage` and
`fair_factor` in `projects`.

### Configuration

Optional: `~/.config/agent-coord/config.toml` (`$XDG_CONFIG_HOME` if set;
`%AppData%\agent-coord\config.toml` on Windows), re-read when it changes. Every
value is checked: an unknown key, a value of the wrong type or out of range,
or a file the service cannot parse keeps the default, is logged once per load
and is listed in `status`; a bad file never stops the service. The service
reads a small TOML subset: `key = number` lines (`true`/`false` for
switches), `[projects.NAME]` tables (NAME bare or quoted) with
`weight = number`, the `[ports]` table, `[resources.NAME]` tables with
`lock_delay = number`, `count = number` and `labels = ["...", ...]` (one-line
arrays), and `#` comments. Defaults and ranges:

```toml
default_weight = 1       # > 0, <= 1000
resize_interval = 60     # 0..3600 s between changes of one lease (preemption excepted)
idle_fraction = 0.5      # 0..1: idle shrink below this share of the grant ...
idle_after = 120         # 0..86400 s ...
idle_target_use = 0.7    # (0..1]: ... down to ceil(peak / this)
grow_demand = 0.75       # (0..1]: grow while using at least this share of the grant
grow_margin = 1          # 0..64 cores kept free beyond a project's share when growing
share_cpu = true         # true: weights instead of quotas for non-guaranteed runs
memory_high = 0          # 0..1: share of --mem where an ordinary lease is reclaimed (0: never; Linux)
# reserve_mem_mib = 4096 # 512..16384; omit for 4 GiB default (or total/8 on <=18 GiB hosts)
# exclusive_memory_reserve_mib = 2048  # 512..4096; omit for 10% of RAM clamped to 1.5..4 GiB; --exclusive-memory only
short_pass = true        # true: jobs whose label ends within 2 min may pass a waiting head
lease_cpu_weight = 20    # 1..10000: CPUWeight of leases.slice (Linux); agent CLIs have 100
agents_memory_low = 0.20 # 0..0.50: fraction of RAM protected on agents.slice via MemoryLow (0 disables)
lease_io_weight = 20     # 1..10000: IOWeight of leases.slice when io is delegated (Linux)
agents_io_latency_ms = 50 # 0..10000 ms: IODeviceLatencyTargetSec on agents.slice when io is delegated (0 disables)
# disk_pool = "/srv/agent-disk"  # optional override for disk-pool manifest path (auto-registered by disk-pool setup)
lock_delay = 15          # 0..60 s a lock cools after an unclean loss (0: never)
backfill_shortest_first = false  # true: try backfill candidates shortest expected run first
reservation_depth = 1    # 1..64 waiting requests whose projected starts backfill may not delay
backfill_window = 86400  # 600..604800 s that projections and expected starts look ahead
backfill_resolution = 0  # 0..3600 s buckets projected times are rounded up to (0: exact)
usage_half_life = 7200   # 60..2592000 s: recent use counts half after this (fair-share factor)
pressure = true          # false: no holding or pausing for PSI (Linux; see "Pressure")
pressure_hold_memory = 10    # (0..100] memory "some" avg10 %: above it new leases wait
pressure_hold_io = 20        # (0..100] io "full" avg10 %: above it new leases wait
pressure_freeze_memory = 20  # (0..100] memory "full" avg10 %: sustained, leases are paused
pressure_freeze_io = 40      # (0..100] io "full" avg10 %: sustained, leases are paused
pressure_freeze_after = 30   # 2..3600 s the pause condition must last (and between pauses)
pressure_thaw_after = 60     # 2..3600 s under the hold limits before (and between) resumes
penalty = false          # true: penalty tiers for agents' tool commands (Linux; opt-in, untuned)
penalty_threshold = 0.5  # (0..1] share of a limit above which badness accrues
penalty_cores = 4        # (0..4096] cores: an agent's tool commands' CPU limit
penalty_after = 900      # 60..86400: badness (seconds at twice the threshold) that enters a tier
penalty_decay = 10800    # 600..2592000 s without accruing per level forgiven

[projects.some-repo]
weight = 2               # > 0, <= 1000

[ports]                  # pool for agent-coord ports and run --ports
range = "20000-29999"    # LOW-HIGH within 1024-65535
block = 20               # 1..1000: default block size; blocks start at LOW + k * block

[resources.gpu]
lock_delay = 30          # 0..60 s, for this name only
count = 1                # 1..1000 holders at once (counted resources)
labels = []              # run labels starting with these take a slot

[quota]
cache_ttl = 300          # 10..86400 s: cache live account quota probes (default 5 min)
hide_free = true         # hide free-tier accounts from Quotas/CLI views
hide_canceled = true     # hide canceled/expired subscriptions
hide_unavailable = false # hide accounts whose probe failed/not configured
hide_providers = []      # provider or account names to hide, e.g. ["codex"]

[quota.accounts.claude-work]   # optional multi-account entries (provider: agy, claude, codex, grok, copilot, gemini, cursor, opencode-go, openrouter)
provider = "claude"
config_dir = "~/.claude-work"

[quota.accounts.openrouter]
provider = "openrouter"
key_file = "~/.config/agent-coord/openrouter.key"  # optional single-line API key file
```

### Counted resources: build slots and API concurrency

`[resources.NAME] count = N` lets N hold NAME at once, like Slurm's
licenses. Each `run --lock NAME`, `lock NAME` and slot cooling after an
unclean loss takes one slot; a request waits in line while all N are taken.
`--exclusive-lock NAME` and a `phase` lock take every slot, so they wait
until nobody else holds NAME. A name without a count has one slot and
behaves as a plain lock.

```toml
[resources.cargo-build]          # at most 2 cargo builds at once on this host
count = 2
labels = ["cargo build", "cargo test"]  # run labels starting with these take a slot

[resources.api-anthropic]        # at most 8 agent sessions on one API account
count = 8
lock_delay = 0
```

- **Build slots.** `run --lock cargo-build --label "cargo build" -- cargo
  build` takes a slot. With `labels`, a request whose label starts with one
  of them takes a slot without `--lock` (also on `check`).
- **Per-provider concurrency.** Agent sessions are not `run` leases, so the
  launcher (or pr-coord, before it dispatches an agent) takes a slot bound to
  the session's PID; the slot frees when the session exits, however it ends:

  ```sh
  #!/bin/sh
  # agent-claude: start a session only while an api-anthropic slot is free
  agent-coord lock api-anthropic --pid $$ --reason "claude session" || exit 75
  exec claude "$@"    # same PID, so the slot frees when the session exits
  ```

  `lock` doesn't wait; retry it, or wrap the session in
  `run --lock api-anthropic` if it should queue. Locking again with another
  `--pid` takes another slot; with the same `--pid` (or again without one) it
  is a new grant of your slot. A token bucket (requests per minute) is a
  different limit and is not provided.
- **Generations and unlock.** Every slot grant gets its own generation.
  `unlock NAME --gen N` frees that slot; `unlock NAME` frees your only slot
  and asks for `--gen` if you hold several. Each slot freed uncleanly cools
  on its own for `lock_delay`.
- **Status.** `status` lists each slot holder as a `lock` line and a
  summary (`slots  cargo-build  2/3 held`); `status --json` has
  `resources.NAME` with `count`, `held`, `cooling` and `holders`, and the
  holders after the first under `lock_slots`. `why`/`check --explain` show
  `cargo-build has 1 of 3 slots free` or `all 3 cargo-build slots are taken:
  held by ...`; the expected-start plan and backfill count slots, so a
  request behind others for a resource with free slots isn't held back.
- **Compatibility.** `locks` in `state.json` and `status --json` keep one
  holder per name, as before; older clients' `lock`/`unlock` keep working on
  names without a count. A service from before counted resources drops the
  extra slot holders if it rewrites the state.

## Private temp directories and core dumps

`run` gives the command a private temp directory: when the lease is granted
the service creates `/tmp/agent-coord/<lease id>` (mode 0700, in a root
owned by this user and closed to others; never followed through a link) and
the command sees `TMPDIR`, `TMP` and `TEMP` pointing at it (Python
`tempfile`, `mktemp`, Node's `os.tmpdir()` and Chromium honor them). The
service removes it when the lease ends for any reason: the command's exit,
failure, a kill at its memory cap, its runner dying, or a release. At start
it sweeps directories of leases that are no longer live, so a service restart
leaves nothing behind either. Jobs that must hand temp files to a later job
use `run --shared-tmp` (or `AGENT_COORD_PRIVATE_TMP=0` in the client's
environment). `AGENT_COORD_TMP_ROOT` moves the root; a trial instance
(`AGENT_COORD_STATE_DIR`) uses `tmp/` in its state directory. `hold` leases
get none.

On Linux, `run --tmpfs SIZE` (both plain `run` and `run --detach`) backs the
private `TMPDIR` with a size-capped `tmpfs` mounted via `bubblewrap` (`bwrap`
0.10+, which added `--size`), so writes past `SIZE` fail with `ENOSPC` inside
the job without filling `/tmp` for anyone else. The kernel charges `tmpfs`
pages to the lease's memory cgroup, so they count against `--mem` (and appear
in its recorded memory peak); `--tmpfs` larger than `--mem` or combined with
`--shared-tmp` is refused. The client probes `bwrap` once per host (cached in
`tmpfs-probe.json` in the state directory) and warns and falls back to the
regular private directory on non-Linux hosts or when `bwrap` is missing, older
than 0.10, or blocked by unprivileged user-namespace restrictions (such as
Ubuntu's AppArmor profile). `--tmpfs` is opt-in because running inside an
unprivileged user namespace has side effects: setuid binaries (including `sudo`
and `sudo-session`) do not work inside the leased command, files owned by other
users appear as `nobody`, and tools that create nested user namespaces may
refuse to nest.

Leased commands also run with a soft `RLIMIT_CORE` of 0, inherited by
everything they start, so a crashing or aborting worker writes no core file
(systemd-coredump honors it). `run --core-dumps` (or
`AGENT_COORD_CORE_DUMPS=1`) keeps the inherited limit for a job that wants
them. The job's exit signal is reported at release (`signal` on its `ended`
event, `sg` in its job record).

## Jobserver

`run --jobserver` makes the run client a [GNU make
jobserver](https://www.gnu.org/software/make/manual/html_node/POSIX-Jobserver.html)
for the lease (Linux and macOS), so nested builds share its cores instead of
each level starting N jobs or `nproc`: `make -j` that calls cargo or ninja, or
a test runner that starts several builds, no longer brings a compiler and a
linker per core per level (each with its own memory; many linkers are what run
hosts out of memory).

- The client makes a FIFO (mode 0600) in `.agent-coord-jobserver/` inside the
  private `TMPDIR` (or a new private directory in the usual temp directory with
  `--shared-tmp`) and writes N-1 tokens; the command holds the implicit Nth,
  as make's own convention has it. N is `COMPUTE_LEASE_CORES`.
- It exports `MAKEFLAGS` and `CARGO_MAKEFLAGS` as `-jN
  --jobserver-auth=fifo:PATH`, keeping other flags already there and
  replacing an enclosing make's `-j` and jobserver. GNU make 4.4+, cargo (as
  client, and as server to rustc and build scripts) and Ninja 1.13+ join it.
  Call them **without** `-j`: an explicit `make -jN` starts a jobserver of
  its own (make warns that it is resetting jobserver mode). GNU make before
  4.4 (macOS's `/usr/bin/make` is 3.81; `brew install make` gives `gmake`
  4.4) ignores the FIFO and uses the `-jN` beside it, per make instance.
  The older pipe style (`--jobserver-auth=R,W`) is not exported: it needs
  descriptors inherited through every process between `run` and make, which
  shells and wrappers do not reliably keep.
- Elastic leases: when the grant grows the client writes more tokens; when
  it shrinks it reads back and keeps tokens as clients return them, until the
  count matches. Tokens a job holds can't be taken back, so the budget
  converges as jobs finish (the scope's CPU cap applies at once regardless).
- A client killed with tokens (SIGKILL) loses them; nothing counts them as
  busy, and the FIFO goes when the lease ends however it ends: the client
  removes it, and the service removes the private `TMPDIR` around it if the
  client itself was killed.
- Windows: not served yet (make there uses a named semaphore); `--jobserver`
  says so and runs the command without one.

Tokens have no memory dimension, so memory still relies on the lease's cap.
Tools without a jobserver client still size from the environment: `go build`
(`-p "$COMPUTE_LEASE_CORES"`), JVM builds (`COMPUTE_LEASE_CORES`, and the heap
from `JAVA_TOOL_OPTIONS`), and Bazel, which takes its budget as flags, e.g. in
a wrapper or a `.bazelrc` line generated from the environment:
`bazel build --local_resources=cpu="$COMPUTE_LEASE_CORES"
--local_resources=memory="$COMPUTE_LEASE_MEM"` (`COMPUTE_LEASE_MEM` is the
lease's memory in MiB; every `run` sets it).

## Ports

Agents in different worktrees otherwise start dev servers, test databases and
browsers on the same defaults (`localhost:3000`, `5432`, `9222`): one fails, or
worse, talks to another worktree's server. agent-coord hands out blocks of TCP
ports from a pool (`[ports] range`, default 20000-29999, in blocks of
`block`, default 20; see "Configuration"):

- `agent-coord ports [--count N]` prints the first port of the calling agent's
  (worktree's) block of N ports (default: the block size). It is **sticky**:
  the same block comes back every time, so dev servers keep their URLs across
  sessions, until `agent-coord ports --release` or the agent goes unseen for 7
  days. Asking for a different `--count` replaces the block. `--json` prints
  base, count, agent and since; `--list` lists every block.
- `run --ports N` gives the lease a block of its own, freed when the lease
  ends (however it ends), and exports `AGENT_COORD_PORT_BASE`,
  `AGENT_COORD_PORTS` and, for N = 1, `PORT`. It is set aside when the
  request is made, so a request that would find none fails at once.
- A block starts at a multiple of the block size from the start of the range,
  never overlaps another block, and skips ports something already listens on:
  the service tries to bind each port on 127.0.0.1 and 0.0.0.0 (and ::1 and ::
  where IPv6 works). It cannot see a port a stopped server will want again;
  that is what sticky blocks are for.
- Blocks are kept in `state.json`, so they survive service restarts, and
  `status` lists them.

For several services in one worktree, offset each service's usual port into
the block, e.g. web on `BASE`, API on `BASE+1`, Postgres on `BASE+2`, or
`BASE + (default port % N)` when the defaults differ in their last digits.

## History

Every lease event is appended as one JSON line to
`~/.local/state/agent-coord/history.jsonl`, rotated at 8 MB (four older files,
`history.jsonl.1` .. `.4`, are kept). Events: `requested`, `waiting` (the head
of the line's reason, logged when its kind changes: `exclusive`, `lock:NAME`,
`cores`, `mem`, `available`, `disk`, `headroom`, `mem-pressure`,
`io-pressure`; later requests also log changed
backfill hold reasons), `started` (with `wait` seconds and any backfill reason),
`overrun` (with the delaying lease's notice), `ended` (with `wait`, `run` seconds
and the command's exit `code` when `run` reports it), `cancelled` (released or died while waiting),
`resized` (an elastic lease's grant changed: `from`, new `cores`, `kind`
`preempted`, `grew`, `idle` or `fixed`, and the `reason`, e.g. which request
preempted it), `unfair` (other projects' fixed leases keep a waiting project
below its share), `frozen` and `thawed` (paused and resumed for pressure; see
"Pressure"), and `penalty` (an agent's tier change, without lease fields). Each carries the lease id, agent, project, label, cores (and
`min_cores`/`max_cores` for MIN:MAX), mem, IO flag, locks, expected seconds and
estimate source, and exclusive mode
(`machine`, `lock` or null); never commands, paths or environment.
`restarting` and `resumed` describe tracking gaps. `exclusive-started` marks
phase acquisition, and `exclusive-idle` / `exclusive-overrun` record warnings.
Each `exclusive-ended` event reports the resource, total hold seconds,
seconds with usable samples, and approximate active seconds within those
samples. A zero observed duration means there was no utilization evidence.
`agent-coord history [--since 6h] [--json]` prints it (default: last 24 h).

`orphaned` marks a lease whose `run` process was killed while its command
went on: the command holds the lease, with its locks, temp directory and disk
slot, until it ends.

Once a minute the service also adds a line about the whole machine to
`host.jsonl` beside the history (rotated the same way): busy cores, cores used
by leases, by `agents.slice` and `leases.slice` (Linux), claimed cores,
available memory, requests waiting by reason, and CPU, memory and io pressure.
`agent-coord history --host [--since 6h] [--json]` prints it. Nothing is
learned from it; it shows whether cores were free while requests waited.

`agent-coord replay FILE --policy NAME` runs the jobs in a history file through
admission again on a simulated clock and compares the delay by run length with
what was recorded (`--cores`, `--mem` and `--outside` describe the machine when
the file is from another one). It leaves out disk and VMs, so use it to compare
policies, not to predict a wait.

`ended` events also carry the lease's measured peaks: `mem_peak` (bytes, the
largest sampled use as admission measures it), `mem_peak_scope` (the scope's
kernel `memory.peak`, which includes page cache, when `run` made the scope)
and `cores_peak` (CPU use smoothed over ~10 s). Samples come every 2 s, so a
shorter spike can be missed by `mem_peak`. A running lease's peaks (memory,
scope peak, CPU, disk growth and its cgroups' `oom_kill` count) are saved in
`state.json` and restored when the service restarts, so a lease that spans a
restart still records the highest value sampled before it. A lease restored
from an older state file without saved peaks takes its scope's kernel
`memory.peak` (Linux, kept across the restart; up to `--mem`) as its memory
peak at the first sample. To size `--mem` from them:

```sh
agent-coord history --peaks "gate:"          # labels starting with "gate:"
agent-coord history --peaks "gate:" --json   # {label: {runs, ok, mem_samples, oom_bumps,
                                             #   confidence_factor, suggest_mem, suggest_cores,
                                             #   suggest_disk, mem_peak_max, cores_peak_max, ...}}
```

It looks at each label's last 40 measured runs (`--last N`) in the last 30
days (`--since`) and suggests what the service learns from them (see
"Learned memory estimate" and "Learned CPU claims" above): `--mem` from the
successful runs' peaks and memory-kill bumps (`mem_samples` of them,
`oom_bumps` bumps, times `confidence_factor` below 5), `--cores` once there
are 5 successful runs, and `--disk` per mount from measured disk growth.

`run`, `hold` and `check` warn (on stderr) when `--mem` is over twice the
label's estimate, and at least 1G more, with the size it suggests, or under
it (see above). A request that then waits for memory but would start now at
the estimate is also told so once, in its agent's inbox.

A job measured elsewhere (another host, a cloud run) can pass `--peak SIZE`:
admission then counts that peak plus 15% instead of `--mem`, while `--mem`
stays the job's hard cap. `--peak` must not exceed `--mem`.

### Alerts

The service records stalls it can see from what it already measures, so
they don't wait for someone to notice (#20). Alerts are only recorded: in the
history, in `status` (text and `--json`, under `alerts`) and, where an agent
is affected, once in its inbox. Nothing is pushed or leaves the machine.

| Kind | Raised when | Told to |
| --- | --- | --- |
| `idle-with-queue` | requests wait, under a quarter of the cores are busy (measured) and nothing has started for 15 min | nobody (subject `host`) |
| `long-wait` | a request has waited 30 min | the waiting agent |
| `failing-unattended` | an unattended run (`run --unit`, `hold --unit` or `--pidfile`) ended with a non-zero exit or a signal twice in a row within a day (subject `unit NAME`, or `label LABEL` for PID files) | the lease's agent |
| `agents-outside` | agent CLIs (claude, codex, gemini, ...) have run outside `agents.slice` for 2 min or more (Linux), so no RAM ceiling or penalty reaches what they start | nobody; `status` shows it |
| `thaw-failed` | a paused lease could not be resumed 3 times in a row (it is retried) | the lease's agent |
| `state-recovered`, `state-unsaved` | `state.json` was unreadable at the last start and the previous copy was used, or it cannot be written | nobody; `status` shows it |
| `stalled-lease` | a lease's process tree used under 30 CPU seconds in 30 min held (not `--reserve`, `--io` or exclusive leases, which have their own warnings, nor leases paused for pressure) | the lease's agent |
| `pressure` | leases are paused for host memory or io pressure (subject `host`; see "Pressure") | nobody (each paused lease's agent is told when it is paused) |
| `disk-low` | a mount with running `--disk` leases has under the 20 GB margin free; the detail names the three leases whose measured growth there is largest (subject: the mount) | the agent of the lease that grew it most |

Each is raised once per kind and subject (`host`, a lease id, a unit or
label) as an `alert` history event (`kind`, `subject`, `detail`, `since`),
and logged as `alert-cleared` when its condition ends: the line moves or the
machine gets busy, the request starts or leaves, the lease uses CPU again or
ends, or the unattended run succeeds (or a day passes after its last
failure). Thresholds are constants in `config.go`.

```sh
agent-coord alerts                  # raised and cleared in the last 24 h
agent-coord alerts --since 7d --json
```

### What the service keeps

What the service learns from finished runs (run times and memory and CPU peaks
per agent and label, for `--expect` estimates and memory admission) is saved as
a small summary, `~/.local/state/agent-coord/learned.json` (written every 15
minutes and at shutdown), and loaded at startup. It is rebuilt from the history, one event at a time, only when it is
missing, unreadable or behind the history (a crash before its last save; then only the newer events are added), so
learning outlives rotated history files. Version 2 keeps each sample's
flags: a memory-kill bump or a capped CPU run is stored as
`{"v": ..., "t": time, "bump"|"cap": true}`, a plain sample as its value;
disk growth is kept per mount. Version 1 files are read and converted. Labels with no run in the 90 days
before the newest run are dropped (7 days for labels with numbers or hashes,
whose kind is kept).

`state.json.prev` is a copy of the state at most a minute old. When
`state.json` cannot be read at startup, the service keeps it as
`state.json.corrupt-TIME`, starts from the copy, and raises the
`state-recovered` alert. One service at a time owns a state directory
(`service.lock`).

`state.json` holds only the leases, the line, locks (with counted slots, each name's last
generation and any cooling), sessions (token hashes), watchers, inbox
positions, active alerts, unattended runs' recent failures, port blocks,
agents' penalty records and running leases' sampled peaks (under `peaks`, which older versions ignore).
It is written (temp file, then rename) outside the service's lock, one
write at a time: every request that changes something (`acquire`, `release`,
`lock`, `unlock`, `send`, ...) and any reply after a grant waits until the
change is on disk, so a crash never forgets a grant, a lock or a lease ID it
already handed out; what only reads (`poll`, `status`, `check`, `why`,
`ping`, `agents`) and the tick's own updates (reasons, projections, prunes,
samples) are written within 250 ms, and peaks at least every 10 s while
leases run. A crash in that window loses only what the next tick recomputes.
The service also trusts a holder it is watching for exit (pidfd, kqueue or a
process handle) as alive for up to 2 s between checks, so a request no
longer reads every holder's process. `profile` replies count requests by op
and state writes; the load test (`AGENT_COORD_LOAD=1 go test -run TestServiceLoad -v`) prints
latency percentiles and state writes per second. Messages are appended to
`messages.jsonl`, which is compacted once trimming leaves it half again as
long as what is kept. The agents seen go in `agents.json`, written when one
appears or changes directory, and last-seen times at most once a minute.
Older state files that still carry messages or agents are moved over on the
first save. Agents unseen for 7 days that hold nothing, messages older than 7
days, and those agents' inbox positions are dropped. The service runs with a 128 MiB soft memory limit
(`GOMEMLIMIT` overrides it). `status --json` reports its own memory under
`service`.

## Agent token usage and account quotas

`agent-coord usage` tracks token usage and estimated cost across local coding
agents (borrowing `bedside`'s incremental log-tailing and 15-minute UTC bucket
design) without touching credential files or making provider requests:

| Agent | Log source |
| --- | --- |
| `claude` | `~/.claude/projects` (`$CLAUDE_CONFIG_DIR`), `~/.config/claude/projects`, including subagents |
| `codex` | `~/.codex/sessions` (`$CODEX_HOME`) |
| `agy` | `~/.gemini/antigravity-cli/brain/*/.system_generated/logs/transcript_full.jsonl` |
| `grok` | `~/.grok/sessions/*/*/events.jsonl` and `usage.json` |
| `copilot` | `~/.copilot/session-state/*/events.jsonl` |
| `pi` | `~/.pi/agent/sessions` and `~/.omp/agent/sessions` |
| `opencode` | `~/.local/share/opencode/opencode.db` (read-only via `sqlite3`, 1.x and 2.x schemas) |
| `dsh` | `~/.dsh/sessions` (`$DSH_HOME/sessions`, `.jsonl` and `.jsonl.zstd`, including subagents and `cordis*.yml` provider routing) |

For multi-provider harnesses (`pi`, `opencode`, and `dsh`), the logger's provider ID
(`provider`/`providerID`, e.g. `github-copilot`, `openrouter`, `opencode-go`)
is stored with each bucket. Group with `--by provider` or cycle the TUI Usage
view with `v`; single-provider agents map to their provider (`claude` →
`anthropic`, `codex` → `openai`, `gemini` → `google`, `grok` → `xai`,
`copilot`/`vscode-copilot` → `github-copilot`). Older buckets without a
recorded provider count under `unknown`.

```sh
agent-coord usage                          # last 7d grouped by agent
agent-coord usage --since 30d --by model   # last 30d by model (also: provider, repo, day, pr)
agent-coord usage --by provider --agent pi # split a multi-provider harness by provider
agent-coord usage --agent pi --since 24h   # filter to one agent
agent-coord usage --live                   # active/recent sessions (last 1h)
agent-coord usage --sessions --since 7d    # linked session trees (subagents, coord jobs, PRs)
agent-coord usage --by pr --since 30d      # attribute tokens, subagents, jobs & certs per PR
agent-coord usage --bedside --since 365d   # merge historical buckets from bedside without double-counting
agent-coord usage --bedside-compare        # compare agent-coord vs bedside totals side by side
agent-coord usage --json                   # machine-readable report
```

**Linking sessions, subagents, coord jobs, PRs, and bedside:**

- **Subagent trees**: rolls up child subagent sessions into their parent
  (Claude `subagents/`, Codex `parent_thread_id`, Pi `parentSession`, Agy
  `invoke_subagent` child conversations, Copilot background subagents, DSH
  `parentSession`).
- **`agent-coord` jobs**: links overlapping compute leases from
  `jobs/YYYY-MM.jsonl` (by repository/worktree and time window) to report job
  count, core-hours, and OOMs alongside token spend.
- **`pr-coord` PRs**: discovers `pr-coord` `state.json` files
  (`$PR_COORD_DATA`, `~/.local/state/pr-coordinator/*/state.json`, or
  `pr_coord_dirs = [...]` in `config.toml`) and PR numbers in session branches
  and titles to attribute tokens, subagents, coord jobs, and `pr-coord`
  certs/runs per PR (`--by pr`).
- **`bedside` dataset**: reads `~/.local/state/bedside/agents/{days,state,journal}`
  (override via `--bedside-dir` or `bedside_dir` in `config.toml`) read-only to
  preserve historical buckets whose raw logs were rotated (`--bedside`) or to
  verify parity before migrating off bedside (`--bedside-compare`).

A window of 24 hours or less (`--since 6h`) counts back from now. A longer one
is whole local days ending today, so `7d` is today and the six days before it
and `36h` is yesterday and today; `usage`, the TUI and fleet totals all count
that way.

Costs use logged figures where recorded (`pi`, `grok`, `opencode`, `copilot` AI
credits) and OpenRouter generation receipts (`/api/v1/generation`) for
`dsh` OpenRouter calls when an OpenRouter API key is present; remaining
calls use list-price estimates resolved in order: `~/.config/agent-coord/prices.toml`
(`[models]`, `[long]`, `[providers.<name>]`), realized OpenRouter rates calibrated
from generation receipts, the cached live pricing catalog (`prices_catalog.json`
auto-refreshed daily from `models.dev` and OpenRouter `/api/v1/models`, or on
demand via `agent-coord usage --refresh-prices` / TUI `R`), and embedded
defaults in `usage_prices_data.go`.
A price applies to the model it names and its dated or reasoning-effort
variants. Other relatives, such as a `-mini`, are listed as unpriced until they
have a price; `"name*"` prices a whole family. Estimates follow the current
prices, also for calls already counted. Calls counted by a version that kept
only the resulting cost stay at that cost, as logged costs and exact OpenRouter
receipts do.
Offsets and 15-minute UTC buckets persist in `usage.json` in the state
directory so rescans read only appended bytes.

The service, the TUI and the command line share `usage.json`; a scan holds
`usage.json.lock`, and the others wait for it (up to 30 s) and continue from
its result. A damaged file is kept as `usage.json.bad-<time>`, one in an older
format as `usage.json.v<N>`, and the logs still on disk are counted again. One
that can't be read, or that a newer version wrote, is left alone with a
warning, and nothing is saved until it can be read.

`agent-coord quota` tracks remaining quota and reset times across accounts for
**`agy`**, **`claude`**, **`codex`**, **`grok`**, **`copilot`**, and
**`opencode-go`** by default, plus optional **`gemini`**, **`cursor`**, and
**`openrouter`** via `--provider` or `[quota.accounts.NAME]` in `config.toml`:

```sh
agent-coord quota                          # show cached or freshly fetched quotas (5m TTL)
agent-coord quota --refresh                # force live refresh in parallel
agent-coord quota --provider agy,codex     # filter providers or configured account names
agent-coord quota --cached --json          # instant cached JSON (zero network/subprocesses)
```

How each provider is queried:

- **`agy`**: `agy usage --json` (per model group: weekly and 5-hour limits).
- **`grok`**: `grok usage --json` (plan, weekly % used/remaining, reset time, pay-as-you-go status).
- **`codex`**: `codex app-server --stdio` JSON-RPC (`account/rateLimits/read`), falling back to the latest local `rate_limits` in `~/.codex/sessions`.
- **`copilot`**: `gh api /copilot_internal/user` (using `gh`'s existing login), falling back to the latest local `quotaSnapshots` in `~/.copilot/session-state`.
- **`claude`**: `claude auth status` for account/plan, plus `GET https://api.anthropic.com/api/oauth/profile` to read live subscription state (`organization_type`, `subscription_status`). A canceled or free-tier account is marked `free` / `subscription_status: canceled` instead of showing a stale cached paid plan or usage-endpoint 429 error; a rejected/expired OAuth grant is marked `subscription_status: expired` rather than presenting the cached paid plan as active. Active subscriptions then get live 5h/7d percentages from either:
  1. Claude Code's `statusLine` JSON piped into `agent-coord quota --ingest-claude [--account NAME]` (zero API calls, never rate-limited), or
  2. `GET https://api.anthropic.com/api/oauth/usage` when `$CLAUDE_CODE_OAUTH_TOKEN` or `~/.claude/.credentials.json` is present.
- **`opencode-go`**: `GET https://opencode.ai/inference/go/v1/usage` (with the API key) or `/zen/go/v1/usage` (with an OAuth token and `x-opencode-org-id`), returning 5-hour (`rolling`), weekly, and monthly percentages and reset times. Reads `$OPENCODE_GO_API_KEY` / `$OPENCODE_API_KEY` first, otherwise the active local credential in `~/.local/share/opencode/opencode.db` (or legacy `auth.json`); never prints or caches tokens.
- **`openrouter`**: `GET https://openrouter.ai/api/v1/key` (per-key spending limit and daily/weekly/monthly key spend) and `GET https://openrouter.ai/api/v1/credits` (wallet credits purchased/used), showing the remaining fraction of the key limit and account credits plus the recorded key spend. Reads `$OPENROUTER_API_KEY` first, then `[quota.accounts.openrouter] key_file` if configured, otherwise the `openrouter` credential in Pi/omp `auth.json` or OpenCode's credential DB/`auth.json`; `config_dir` narrows which local data directory is used. TUI rows show a `LEFT` dollar column and details show remaining/limit USD for each key limit and credit balance. Never prints or caches tokens. Optional because not every host uses OpenRouter: enable with `--provider openrouter` or a `[quota.accounts.openrouter]` entry.

Add `[quota.accounts.<name>]` tables in `~/.config/agent-coord/config.toml`
(`provider`, plus optional `config_dir`, `codex_home`, `grok_home`, `gh_host`, `key_file`)
to track multiple accounts side by side. Cached quotas also appear in
`agent-coord status` and `status --json` with zero added latency.
`[quota] hide_free`, `hide_canceled`, `hide_unavailable`, and
`hide_providers = ["codex", ...]` hide old/canceled accounts from quota views;
on the Quotas tab `H` temporarily toggles showing hidden accounts. The TUI
Quotas tab shows `free` / canceled subscription state for Claude instead of a
stale cached plan.

### Interactive TUI

Browse host capacity, active leases, AI account quotas, token usage, linked
sessions/subagents/jobs/PRs, and `bedside` parity comparisons interactively
(scales cleanly from mobile 36–60 column terminals to wide monitors):

```sh
agent-coord                                # launch interactive TUI on a TTY (help when piped)
agent-coord tui --tab sessions --since 30d # open directly on a tab and window
agent-coord tui --dump 44x28               # mobile-width plain-text snapshot
agent-coord tui --dump-ansi 120x35 --keys 4 # colored frame after keypresses
```

Keybindings: `1`–`6` / `Tab` switch views (`Overview`, `Usage`, `Quotas`,
`Sessions`, `Jobs`, `Inbox`), `j`/`k` or arrows scroll, `Enter`/`Space` drills
down (`Usage` by agent → models for that agent), opens the full-screen view of
a session or job, or opens the details of a quota or message, `i` toggles the
detail drawer (for a queued request it says what the request waits for), `Esc`
closes details or backs out of a drill-down, `w` cycles time window
(`24h`/`7d`/`30d`/`365d`), `v` cycles Usage grouping
(`agent`/`provider`/`model`/`repo`/`day`/`host`/`pr`), `H` on Quotas toggles hidden accounts, `a` cycles agent filter (on `Inbox`,
the message filter), `m` writes a message and `u` shows unread ones on `Inbox`, `f`
toggles fleet mode, `p` cycles privacy, `b` toggles `bedside` parity
comparison, `r` refreshes, `R` forces live quota refresh, `?` opens help, `q`
quits. On Usage, Enter/`i` opens Details with complementary breakdowns: for
example, selecting a provider splits it by harness (copilot, pi, agy, opencode,
etc.), model and repo.

Fleet mode runs one command per peer and refresh over SSH (`fleet-export`;
peers with an older version are asked through their separate subcommands). A
peer has 6 seconds; what arrived by then is shown, marked as partial. The
connection stays open for a minute for the next refresh, through a socket in
`ssh/` in the state directory (not on Windows).

## Job telemetry and report

`agent-coord report` ends with what jobs cost their agents: queue wait, run
time and the mean stretch ((wait + run) / run) by run length, and the agents
blocked longest.

When a lease ends, the service appends one compact record to
`~/.local/state/agent-coord/jobs/YYYY-MM.jsonl` (UTC month of its end). At
the first record of a new month the earlier months are gzipped
(`YYYY-MM.jsonl.gz`) and months older than 24 are deleted
(`AGENT_COORD_JOBS_KEEP_MONTHS`); `AGENT_COORD_JOB_TELEMETRY=0` turns it off.
A record is about 380 bytes (short keys, no spaces) and gzip shrinks it
about fivefold, so 500 jobs a day is under 6 MB for the current month and
about 15 MB a year compressed (about 20 MB on disk in all). Append-only JSON lines match the history,
survive crashes without a database, and read with `jq` or `zcat`.

Keys: `id`, `t` (end time), `as` (agent), `lb` (label), `repo` (the
repository's main folder name, shared by its worktrees), `c`/`m` (requested
cores, memory bytes), `io`, `lk` (locks), `ex` (exclusive mode), `hr`, `pr`,
`rs`, `hold`, `at` (attempt, from 2 for an `--oom-retry` retry), `xp` (expected seconds), `w` (queue wait s), `wk` (the reason it
waited longest: `cores`, `mem`, `available`, `headroom`, `disk`, `exclusive`,
`lock:NAME`, `backfill`, `priority` or `line`), `wq` (seconds per reason, when
several), `r` (run s), `x` (exit code), `sg` (signal that ended it: from the
runner, or exit codes 128+N for ILL, ABRT, BUS, FPE, KILL, SEGV, TERM),
`why`, `mu` (sampled unreclaimable memory peak), `cps` (smoothed peak cores, as
in history), and from the job's cgroup (its `run` scope, or a detached run's
service): `cu`/`cs` (user/system CPU seconds), `ca` (average cores: CPU time
over run time), `cp` (peak cores over 4 s windows), `mp` (`memory.peak`), `oo`/`ok`
(`memory.events` oom / oom_kill), `rb`/`wb` (`io.stat` bytes), `ps` (pressure
stall seconds, `{"c": [some, full], "m": [...], "i": [...]}`), `src` (`cg`, or
`tree` for holds measured by process-tree CPU time), `gu`/`gx`/`gm` (average and peak GPU utilization and peak GPU memory, from `bedside` per-PID `p <pids>` every ~8 s when available, else `nvidia-smi` every 30 s while the lease holds the `gpu` lock), `ew`/`ewc`/`ewg` (apportioned total, CPU, and GPU energy in Wh), `wa` (average apportioned watts), `cost`/`cur` (estimated electricity cost and currency using `bedside`'s `price_per_kwh`), `tb` (bytes left in its private temp directory
when it was removed), and `dp` (largest drop in free space per `--disk`
mount while it ran). The service reads the counters from its own tick (every
2 s, a few small files per lease) and once more at the end; a scope that is
already gone keeps its last reading.

When a local `bedside` daemon (Protocol 4) is running on `$BEDSIDE_SOCKET`
(default `$XDG_RUNTIME_DIR/bedside.sock`, else `~/.local/state/bedside/sock`,
or `\\.\pipe\bedside-<SID>` on Windows), `agent-coord` subscribes to live
power/CPU samples (`D`/`L`) and polls per-PID GPU/VRAM (`p <pids>`) only while
leases are active, attributing watts, Wh, cost, GPU %, and peak VRAM per lease
(`AGENT_COORD_BEDSIDE=0` disables it; absent `bedside` is a silent no-op).

```sh
agent-coord report                    # last 30 days, per label
agent-coord report --days 7 --by repo # or --by as (agent)
agent-coord report --json --top 0     # every group, machine-readable
agent-coord report --bedside          # merge historical bedside jobs/*.jsonl (deduped by lease ID)
agent-coord report --bedside-compare  # compare agent-coord vs bedside job totals side by side
agent-coord jobs --since 7d           # list completed jobs with CPU/mem/IO/GPU/VRAM/watts/Wh/cost
agent-coord jobs --overlay L42        # overlay host CPU/power/GPU/temp from bedside Protocol 4 history
```

Per group: jobs, total/average queue wait (and seconds per wait reason in
`--json`), average run time, requested vs average-used vs 90th-percentile
peak cores, requested vs 95th-percentile vs largest memory peak, OOM kills
(or exit 137 without cgroup data), crash signals, CPU efficiency (CPU time
over cores reserved times run time; peak over request without cgroup data)
and a suggested reservation: `--cores` once a label has 3 successful
measured runs, as the 90th-percentile peak plus 15% (at most the request: a
job at its cap cannot show it needs more), and `--mem` from the learned
memory estimate (above) over the group's successful runs and memory kills.
`mem_unused_gib_h` is the memory reserved but never used, the sum of
(requested - sampled peak) x run time in GiB-hours, and `mem_unused_frac`
that share of what was reserved; below the table, `MOST MEMORY RESERVED BUT
UNUSED` lists the five groups that waste the most. Leases that ended before job
telemetry are rebuilt from the history (no cgroup counters). Below the table,
`LONGEST WAITS` lists the five jobs that waited longest and what held them up
(minutes per reason: `cores`, `mem`, `exclusive`, `lock:NAME`, `line`, ...).
Without cgroups (macOS, or no systemd scope) a job's CPU time is its process
tree's, counting only increases, so a child leaving the tree never makes it
negative.

On Linux, `run` enforces the lease in a systemd user scope (a service when
detached) with
`CPUQuota` (N cores) and `MemoryMax` (exceeding it kills the command, exit 137),
and sees `COMPUTE_LEASE_CORES=N` to size its thread pools. Java programs (GATK,
Picard) get `JAVA_TOOL_OPTIONS=-XX:MaxRAM=SIZE -XX:MaxRAMPercentage=60`, so their
heap fits the lease (JVMs otherwise size it from the host's RAM and get killed). Without a systemd
user session it still runs, uncapped, at nice 19 / idle IO.

## Windows

The same program runs natively on Windows (`agent-coord.exe`; release binaries
ship for both `windows/amd64` and `windows/arm64`). Leasing,
admission, backfill, locks, messages and history behave as on Linux; only the
platform layer differs:

- **Service**: a background `agent-coord serve` process, not a systemd unit. It listens
  on a random loopback TCP port and writes the port and a random token to
  `%LOCALAPPDATA%\agent-coord\endpoint.json` (your profile, so only you can
  read it); requests without the token are refused. A lock file allows one
  server per endpoint. Any command starts the service if it isn't running.
  `agent-coord service install` also starts it at logon (an HKCU `Run` entry);
  `skill-dump install` does this and restarts it when the tool changes.
  `agent-coord service status|start|stop|restart|uninstall` manage it; its log
  is `%LOCALAPPDATA%\agent-coord\service.log`.
- **State and history**: `%LOCALAPPDATA%\agent-coord\` (`XDG_STATE_HOME` wins
  if set).
- **Measurement**: Win32 APIs instead of `/proc` (system times, memory status,
  process memory counters, a process snapshot for descendants). A process's
  footprint is the larger of its working set and private commit. QEMU guests
  and WSL2/Hyper-V `vmmem` processes count as VMs (queried via
  `NtQuerySystemInformation` so `vmmemWSL` is measured even without
  elevation). When a lease runs `wsl`/`wsl.exe` (or passes `--wsl`), `vmmemWSL`
  CPU and memory are attributed to the WSL lease(s) instead of sitting outside
  leases, stall detection tracks VM CPU, and admission credits the VM's
  existing footprint. Add `--lock wsl` as well when WSL runs should serialize.
  `status` shows no load average (Windows has none).
- **`run`**: the command starts suspended in a job object with a job memory
  limit of SIZE, idle priority (the counterpart of nice 19) and CPU rate
  control; the job dies with `agent-coord run`. Past the memory limit,
  allocations fail rather than the command being killed (out-of-memory
  errors rather than exit 137). Commands resolve through `PATHEXT`, so
  `npm`/`.cmd` work; run shell scripts as `bash script.sh`.
- **Mixed cores**: Windows can keep even a busy job on the slow cores. On
  machines with more than one efficiency class, `run` turns off execution-speed
  throttling for the command and each child as the job reports it. This lets
  Windows use fast cores without pinning. Ordinary and timing runs both keep
  idle priority so foreground applications go first. If the setting fails,
  `run` warns once and continues. Uniform machines keep the OS power policy.
- **CPU rate control**: ordinary leases are weight-based
  (`JOB_OBJECT_CPU_RATE_CONTROL_WEIGHT_BASED`), the work-conserving
  counterpart of `cpu.weight`: the job may use idle cores, and under
  contention gets a share by weight. The weight is
  `AGENT_COORD_WINDOWS_CPU_WEIGHT` (1–9, default 2; Windows' default for
  other work is 5), and 1 for `--idle`. While another lease is a timing run
  (`--exclusive`, `--exclusive-lock` or `--headroom`), `run` switches its job
  to a hard cap of N cores, and back once the timing run ends; it checks
  every 10 seconds. `AGENT_COORD_WINDOWS_CPU=hardcap` keeps the hard cap
  always (the previous behaviour; a lease of every core then has no cap).
  Weight, hard cap and min/max are mutually exclusive. Rates of nested jobs
  are relative to the nearest parent job with rate control: if `run` itself
  runs in such a job, a lease's share is of that job's, and jobs the command
  creates inside its lease share the lease's.
- **Memory warning**: a job notification limit at
  `AGENT_COORD_WINDOWS_MEM_WARN` (default 0.9) of `--mem` warns once on
  stderr and in the agent's inbox before allocations start failing, and
  reaching `--mem` itself is reported once the same way (0 turns the warning
  off). IO rate control is not used: only one is allowed per nested job
  hierarchy.
- **Disks**: `--disk` takes a path on a volume (`--disk D:\:150G`,
  `--disk C:\Users\me\work:20G`); reservations are per volume.
- **Archives**: no ZFS detection; set `AGENT_COORD_ARCHIVE` (paths separated
  by `;`) to protect archive shares the same way.

`AGENT_COORD_AS` sets the agent name on every platform. That helps when several
sessions share a folder, since they would otherwise share a name and its inbox
(`agent-coord session` sets it along with a session token).

## Operate

```sh
systemctl --user status agent-coord
journalctl --user -u agent-coord
go test ./...                               # in tools/agent-coord
agent-coord service status                  # Windows
```

`AGENT_COORD_RUNTIME_DIR`, `AGENT_COORD_STATE_DIR` and `AGENT_COORD_CONFIG` are
for tests and throwaway trial instances only: they point `serve` and the client
commands at another socket, lease files, state, history and config. Never set them in an agent's normal shell or
in the user manager's environment: clients would miss the shared service, and
the shared service itself would start from an empty state, forgetting every
live lease.
