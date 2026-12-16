# macOS and Windows mechanisms for limiting, deprioritising and accounting process trees without root (cgroup substitutes)

Scope and reading notes:

- Researched 2026-12-16. Sources are Apple/Microsoft documentation, xnu source, man pages, Howard Oakley (eclecticlight.co), and one field report (Blake Crosley).
- "Local check" means something I read or ran on the research host (macOS 27.2.1 build 26B131, Apple M1 Pro, 8 P + 2 E cores, unprivileged user, Command Line Tools SDK). The brief names macOS 15/26; the host and the Crosley article are both on macOS 27.2.1, so local checks are one release newer than the brief. Local checks are single observations, not benchmarks.
- "PRIVATE" marks interfaces that are not in the public SDK or that need an Apple-private entitlement. "UNCONFIRMED" marks things I could not verify from a source I read.
- Apple Developer Forums pages returned HTTP 429 during this session, so two relevant threads are listed only by title under Gaps.

## 1. macOS QoS classes, taskpolicy, PRIO_DARWIN_BG, I/O policy and inheritance

### Takeaway
On Apple silicon the big cliff is between background (QoS 9 / `PRIO_DARWIN_BG` / `taskpolicy -b`) and everything else: background is confined to E cores at scheduler priority 4 and can wait minutes under load, while a utility clamp (`taskpolicy -c utility`) stays at priority 20, may use P cores, and in the only load measurement found stayed within about 2-3x of default. All of these are settable by an unprivileged process on itself and on same-UID processes, and are inherited by children.

### Cited Findings

QoS classes and what they control
- Apple's four primary classes, highest to lowest: user-interactive ("virtually instantaneous"), user-initiated ("a few seconds or less"), utility ("a few seconds to a few minutes", "balances responsiveness, performance, and energy efficiency"), background ("minutes or hours", "focuses on energy efficiency"). Default sits between user-initiated and utility and "is not intended to be used to classify work"; unspecified means "an environmental QoS should be inferred". — [Apple, Energy Efficiency Guide for Mac Apps: Prioritize Work at the Task Level (archived)](https://developer.apple.com/library/archive/documentation/Performance/Conceptual/power_efficiency_guidelines_osx/PrioritizeWorkAtTheTaskLevel.html)
- "The system uses QoS information to adjust priorities such as scheduling, CPU and I/O throughput, and timer latency." — [Apple, Energy Efficiency Guide (archived)](https://developer.apple.com/library/archive/documentation/Performance/Conceptual/power_efficiency_guidelines_osx/PrioritizeWorkAtTheTaskLevel.html)
- Numeric values: background 9 (0x09), utility 17 (0x11), userInitiated 25, userInteractive 33; default lies between 17 and 25. — [Howard Oakley, "What is Quality of Service, and how does it matter?", 9 May 2025](https://eclecticlight.co/2025/05/09/what-is-quality-of-service-and-how-does-it-matter/); 0x09 and 0x11 confirmed in the local SDK `sys/qos.h`, same file as [apple-oss-distributions/libpthread `include/sys/qos.h`](https://github.com/apple-oss-distributions/libpthread/blob/main/include/sys/qos.h)
- `QOS_CLASS_BACKGROUND` header text: "Such work is requested to run at a priority below other work ... should be run in the most energy and thermally-efficient manner." — local SDK `sys/qos.h`; upstream [libpthread `include/sys/qos.h`](https://github.com/apple-oss-distributions/libpthread/blob/main/include/sys/qos.h)

P-core vs E-core placement (Howard Oakley's measurements)
- On a 4E+4P chip, QoS 9 threads run only on E cores and "can't be promoted to run on P cores, even when there are inactive P cores"; QoS 17 and above run preferentially on P cores and overflow to E cores when P cores are full. E cores run at lower frequency for background work and at higher frequency when taking overflow high-QoS work. — [Oakley, 9 May 2025](https://eclecticlight.co/2025/05/09/what-is-quality-of-service-and-how-does-it-matter/)
- Measured cost of background QoS (10 GB compression, QoS 33 vs QoS 9): M1 Pro 1.73 GB/s vs 0.20 GB/s (12%, about 8.6x slower) for compression and 5.55 vs 1.26 GB/s (23%) for decompression; Intel iMac Pro only 75-80%. High QoS used all ten cores; QoS 9 used only the two E cores. — [Oakley, "How macOS controls performance: QoS on Intel and M1 processors", 7 Jan 2022](https://eclecticlight.co/2022/01/07/how-macos-controls-performance-qos-on-intel-and-m1-processors/)
- `taskpolicy -b -p PID` confines all threads of a process to the E cluster; `-B` reverses that only for threads whose own QoS is higher. `taskpolicy` and `setpriority()` "can demote higher-QoS threads to E cores" but cannot promote threads that set themselves to low QoS. — [Oakley, "Tune for Performance: Core types", 17 Dec 2024](https://eclecticlight.co/2024/12/17/tune-for-performance-core-types/)
- Oakley (comment reply, same article) reports `nice` "made no detectable difference" to core allocation on Apple silicon. — [Oakley, 9 May 2025](https://eclecticlight.co/2025/05/09/what-is-quality-of-service-and-how-does-it-matter/)
- Oakley's stated rationale for the hard confinement: if background work ran on P cores "the distinction between foreground and background, P and E cores would start to fall apart". — [Oakley, "Last Week on My Mac: Why E cores make Apple silicon fast", 8 Feb 2026](https://eclecticlight.co/2026/02/08/last-week-on-my-mac-why-e-cores-make-apple-silicon-fast/)
- Utility as a middle ground: Oakley's 2022 article did not measure it; a reader reported intermediate values "seemed to behave like high QoS on a quiet M1" and the author had not examined them closely. — [Oakley, 7 Jan 2022](https://eclecticlight.co/2022/01/07/how-macos-controls-performance-qos-on-intel-and-m1-processors/)

Load measurement of nice vs utility vs background (the article the scheduler's current design cites)
- Correct URL is `blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled` (the slug with "-on-" returns 404). Title "28 Claude Code Sessions on One Mac: What Stalled", Blake Crosley, published 1 Dec 2026, updated 2 Dec 2026. Hardware M2 Max (8P+4E), 96 GB, macOS 27.2.1. — [Crosley](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)
- Probe: 150 rounds of a single-threaded 30-million-integer loop (about 2.5 s CPU) under default, `nice -n 10`, `taskpolicy -c utility`, `taskpolicy -b`. Median seconds by load average at round start:

  | Load | Default | nice 10 | Utility clamp | Background (-b) |
  |---|---|---|---|---|
  | under 150 (4 rounds) | 3.8 | 5.7 | 8.7 | 17.8 |
  | 150-300 (100) | 2.7 | 6.1 | 6.7 | 28.8 |
  | 300-500 (33) | 3.1 | 3.3 | 6.5 | 60.6 |
  | 500+ (13) | 3.2 | 8.3 | 9.8 | 668.2 |

  Background runs ranged up to 5,186 s; 13 of 150 took 5 minutes or more; background was slower than default in all 150 rounds. — [Crosley](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)
- Scheduler priority of the probe thread: 4 under `-b`, 20 under the utility clamp, 18-28 at default or under nice. In a 1 Dec sample, 80% of 4,000 runnable-thread observations were at priority 4 or lower (i.e. the background band was itself heavily contended). — [Crosley](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)
- A launchd job with `ProcessType Background`, `Nice 10`, `LowPriorityIO` had 101 of 1,538 starts with no completion and a longest gap of 178 min; after switching to `Interactive`, an 11-check pass at load >= 300 had median 103.5 s vs 320 s for `Standard` (author says not a matched comparison). — [Crosley](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)
- Author's stated limits: single-threaded work only, one Mac, no idle baseline, core assignment and QoS class were not measured (E-core confinement is offered as explanation, citing Oakley, not verified). — [Crosley](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)
- Local check (M1 Pro, macOS 27.2.1, idle-ish): `ps -o pri` shows 31 at default, 4 under `taskpolicy -b`, 20 under `taskpolicy -c utility`, 4 under `taskpolicy -c background`, and 31 (nice 19) under `nice -n 19`. Grandchild shells showed the same 4 and 20, so both the BG state and the clamp are inherited. Matches Crosley's 4 / 20 numbers. — man page for the tool: [taskpolicy(8)](https://keith.github.io/xcode-man-pages/taskpolicy.8.html)

taskpolicy flags (man page dated 4 Dec 2025 on the host)
- "uses the setiopolicy_np(3) and setpriority(2) APIs ... All children of the specified program also inherit these policies." — [taskpolicy(8)](https://keith.github.io/xcode-man-pages/taskpolicy.8.html)
- `-b`: runs after `setpriority(2)` with `PRIO_DARWIN_BG`. `-B`: moves the target out of `PRIO_DARWIN_BG`. `-c clamp`: QoS clamp of "utility", "background" or "maintenance". `-d policy`: `setiopolicy_np` `IOPOL_TYPE_DISK`, process scope ("default", "throttle", or an integer). `-g policy`: same with `IOPOL_SCOPE_DARWIN_BG` (the I/O policy applied only while the process is in the Darwin-BG state). `-t` / `-l`: set throughput tier / latency tier (no tier values or semantics documented). `-p pid`: apply `-b|-B|-t|-l` to a running process. `-a`: "resource management policies given to applications". `-s`: start suspended. — [taskpolicy(8)](https://keith.github.io/xcode-man-pages/taskpolicy.8.html)
- Also listed: `-m limit` "Run the program with specified memory limit (in MiB)", `-j pri` jetsam priority, `-P pcontrol` action on resource exhaustion ("kill", "throttle", "suspend"). — [taskpolicy(8)](https://keith.github.io/xcode-man-pages/taskpolicy.8.html) (see section 2 for a local test in which `-m` did not stop an unprivileged process)

setpriority / PRIO_DARWIN_BG
- Man page: in the background state "the scheduling priority is set to the lowest value, disk IO is throttled (with behavior similar to using setiopolicy_np(3) to set a throttleable policy), and network IO is throttled for any sockets opened after going into background state ... Any thread or process can set itself into background state." It also says only `who == 0` is supported. — local `man 2 getpriority`; mirror [setpriority(2)](https://keith.github.io/xcode-man-pages/setpriority.2.html)
- xnu contradicts the "who must be 0" text for processes: `setpriority(PRIO_DARWIN_PROCESS, pid, ...)` calls `do_background_proc(curp, p, prio)`, which returns `EPERM` only for a non-root caller whose UID differs from the target's, runs the MACF `mac_proc_check_sched` hook, checks no entitlement, and applies `proc_set_task_policy(task, TASK_POLICY_EXTERNAL or INTERNAL, TASK_POLICY_DARWIN_BG, enable)`. `PRIO_DARWIN_THREAD` is current-thread only and strips any existing QoS from the thread. — [xnu `bsd/kern/kern_resource.c`](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/kern/kern_resource.c)
- `PRIO_DARWIN_BG` (0x1000) header comment: "lowers CPU, disk I/O, and network priority until the thread exits or the state is revoked". — [xnu `bsd/sys/resource.h`](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/resource.h)

posix_spawnattr_set_qos_class_np
- Public API in `<pthread/spawn.h>`: "The QOS class specified at the time of process spawn determines both the initial requested QOS class of the main thread in the new process, and the interpretation by the system of all QOS class values requested by threads in the process." The parameter list begins with `QOS_CLASS_UTILITY`. — local SDK header; upstream [libpthread `include/pthread/spawn.h`](https://github.com/apple-oss-distributions/libpthread/blob/main/include/pthread/spawn.h)

Disk I/O policy (setiopolicy_np)
- Levels, high to low: `IOPOL_IMPORTANT` (default, unrestricted), `IOPOL_STANDARD` (may be delayed slightly), `IOPOL_UTILITY` (short background work, throttled), `IOPOL_THROTTLE` (long-running I/O-heavy background work such as backups and indexing), plus `IOPOL_PASSIVE` (ignored by other policies' throttling). — [setiopolicy_np(3)](https://keith.github.io/xcode-man-pages/setiopolicy_np.3.html)
- Mechanism: if a throttleable request occurs within a small window after a higher-priority request, "the issuing thread is put to sleep briefly"; large throttled reads are split. The effective policy is the lower of thread and process policy. "A newly created process inherits its I/O policy from its parent." — [setiopolicy_np(3)](https://keith.github.io/xcode-man-pages/setiopolicy_np.3.html)
- No privilege check on the disk I/O policy type in `iopolicysys`; several VFS policy types need private entitlements (not relevant to throttling). — [xnu `bsd/kern/kern_resource.c`](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/kern/kern_resource.c)

Timer coalescing
- launchd.plist `LegacyTimers`: timers are coalesced by default since OS X 10.9; the opt-out "may have no effect unless ProcessType is Interactive". — [launchd.plist(5)](https://keith.github.io/xcode-man-pages/launchd.plist.5.html)

### Inferences
- Three separable knobs exist and the scheduler can pick them independently: CPU band (default / utility clamp / Darwin-BG), disk I/O policy (`-d`), and nice. The published starvation is specific to the Darwin-BG band, where jobs compete only with other priority-4 threads on the E cluster (2 E cores on M1 Pro/Max, 4 on M2 Max, so the worse the more agents use `-b`).
- `taskpolicy -c utility` (priority 20, P cores still allowed) plus `-d utility` or `-d throttle` is the best-supported "below interactive, not starved" setting: in Crosley's data it never exceeded a 9.8 s median for a 2.5 s job even at load 500+, versus 668 s for `-b`. nice 10 measured slightly better than the utility clamp in that data set but affects only decay within the same band.
- Because `do_background_proc` works on any same-UID pid, a supervisor can move an already-running job tree into or out of Darwin-BG at runtime (e.g. demote only while the user is actively typing, restore afterwards). That is a cleaner throttle than SIGSTOP duty cycling for "yield to the user" purposes, though it is not a cap.
- New children inherit the state, but changing a parent later does not obviously retro-apply to existing children; a supervisor would have to walk the tree (same as it does for signals).

### Gaps
- No published measurement of a multi-threaded build under utility clamp vs nice vs default on Apple silicon; Crosley's probe is single-threaded and from one machine.
- Throughput/latency tier values for `-t` / `-l` and their effect are undocumented in the man page; not investigated in xnu.
- The exact mapping of each QoS class to timer-coalescing windows and I/O tiers was not confirmed from source (Apple only states that QoS affects them).
- Whether `posix_spawnattr_set_qos_class_np` accepts only utility and background (I saw only the first list entry in the header) is UNCONFIRMED.
- macOS 26-specific scheduler changes (if any) to E-core confinement: nothing found; Oakley's Feb 2026 article describes the same behaviour.

## 2. macOS CPU and memory limits, monitors, launchd keys, jetsam and accounting without root

### Takeaway
macOS offers an unprivileged tool good accounting (`proc_pid_rusage` with footprint, energy, per-QoS and P-core time) but no reliable unprivileged hard cap on a process tree's CPU or memory: rlimits are per-process and the memory ones are ineffective, the CPU usage monitor is a per-process tripwire, and jetsam limits are root/entitlement-gated. Userspace enforcement (sample and signal/kill) remains necessary.

### Cited Findings

setrlimit
- `RLIMIT_AS` is value 5 and `RLIMIT_RSS` is a source-compatibility alias for it; rlimits here are per process, with no tree or group scope. — [xnu `bsd/sys/resource.h`](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/resource.h)
- `dosetrlimit`: `RLIMIT_AS` calls `vm_map_set_size_limit` and `RLIMIT_DATA` calls `vm_map_set_data_limit` (returning `EINVAL` on failure, no signal); `RLIMIT_CPU` arms a task vtimer and delivers `SIGXCPU`; raising a hard limit needs root. — [xnu `bsd/kern/kern_resource.c`](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/kern/kern_resource.c)
- Field reports that the memory rlimits do not work as caps: on arm64 macOS 12.3 `setrlimit(RLIMIT_DATA)` fails with `EINVAL` for values below 418301149184 bytes (about 390 GB) — [Apple Developer Forums thread 702803](https://developer.apple.com/forums/thread/702803); the same floor is reported for `RLIMIT_RSS` on M1 Ventura/Sonoma — [Apple Developer Forums thread 742328](https://developer.apple.com/forums/thread/742328); Go's tracker notes `RLIMIT_AS` has not worked on macOS "in the last few years" — [golang/go issue 63338](https://github.com/golang/go/issues/63338). (Search-result summaries; threads not read in full.)
- launchd-dev (2007, Apple engineer reply): "Not all limits are enforced on Mac OS X at the moment". — [launchd-dev list](https://lists.macosforge.org/pipermail/launchd-dev/2007-July/000022.html)

proc_rlimit_control and monitors
- Flavors (in the public header, not under `PRIVATE`): `RLIMIT_WAKEUPS_MONITOR` 0x1, `RLIMIT_CPU_USAGE_MONITOR` 0x2, `RLIMIT_THREAD_CPULIMITS` 0x3, `RLIMIT_FOOTPRINT_INTERVAL` 0x4. — [xnu `bsd/sys/resource.h`](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/resource.h)
- Kernel side: target may be self or another pid; non-root callers get `EACCES` unless UIDs match; no entitlement check. `RLIMIT_CPU_USAGE_MONITOR` calls `task_cpu_usage_monitor_ctl`. `RLIMIT_WAKEUPS_MONITOR` is now a no-op ("Ignore requests silently here, no longer supported"). `RLIMIT_THREAD_CPULIMITS` works only on the calling thread (pid -1), percent 1-99, and uses `THREAD_CPULIMIT_BLOCK` (the thread is blocked when over its percentage). — [xnu `bsd/kern/kern_resource.c`](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/kern/kern_resource.c)
- `CPUMON_MAKE_FATAL` (0x1000) flag exists for the CPU monitor. — [xnu `resource.h` diff (xnu-2422, old)](https://git.saurik.com/apple/xnu.git/blobdiff/b7266188b87f3620ec3f9f717e57194a7dd989fe..15129b1c8dbb3650c63b70adb1cad9af601c6c17:/bsd/sys/resource.h)
- `proc_rlimit_control` is declared in xnu's libsyscall wrapper source but is absent from the public SDK `libproc.h` on the host (local grep shows only `proc_pid_rusage`, `proc_setpcontrol`, `proc_track_dirty`, `proc_set_dirty`, `proc_clear_dirty`, `proc_set_no_smt`, `proc_set_csm`), so it is callable SPI rather than supported API. PRIVATE/SPI. — [xnu `libsyscall/wrappers/libproc/libproc.c`](https://git.saurik.com/apple/xnu.git/blob/HEAD:/libsyscall/wrappers/libproc/libproc.c)

launchd keys
- `ProcessType`: "If left unspecified, the system will apply light resource limits to the job, throttling its CPU usage and I/O bandwidth. This classification is preferable to using the HardResourceLimits, SoftResourceLimits and Nice keys." Values: `Background` (limits "intended to prevent them from disrupting the user experience"), `Standard` (same as unset), `Adaptive` (moves between Background and Interactive on XPC activity), `Interactive` (no resource limits, like apps). — [launchd.plist(5)](https://keith.github.io/xcode-man-pages/launchd.plist.5.html)
- `LowPriorityIO`: kernel treats the job's filesystem I/O as low priority. `LowPriorityBackgroundIO`: same, only while "throttled with the Darwin-background classification". `Nice`: nice value. — [launchd.plist(5)](https://keith.github.io/xcode-man-pages/launchd.plist.5.html)
- `SoftResourceLimits` / `HardResourceLimits` map to `setrlimit(2)`: Core, CPU (seconds per process), Data, FileSize, MemoryLock, NumberOfFiles, NumberOfProcesses, ResidentSetSize ("Under memory pressure, the system prefers reclaiming memory from processes exceeding this size" — advisory, not a cap), Stack. The man page has no CPU-percentage or jetsam memory-limit key. — [launchd.plist(5)](https://keith.github.io/xcode-man-pages/launchd.plist.5.html)
- `AbandonProcessGroup`: by default launchd kills remaining processes in the job's process group when the job dies. — [launchd.plist(5)](https://keith.github.io/xcode-man-pages/launchd.plist.5.html)
- Field evidence that the default (`Standard`) and `Background` process types cost real time under load: see Crosley's monitor numbers in section 1. — [Crosley, 1 Dec 2026](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)

Jetsam / memorystatus
- xnu defines `MEMORYSTATUS_ENTITLEMENT` as `"com.apple.private.memorystatus"`; `MEMORYSTATUS_CMD_SET_JETSAM_HIGH_WATER_MARK` (5) sets active and inactive limits, non-fatal; `MEMORYSTATUS_CMD_SET_JETSAM_TASK_LIMIT` (6) sets both, fatal; `MEMORYSTATUS_CMD_SET_MEMLIMIT_PROPERTIES` (7) sets them independently. PRIVATE. — [xnu `bsd/sys/kern_memorystatus.h`](https://git.saurik.com/apple/xnu.git/blob/refs/heads/master:/bsd/sys/kern_memorystatus.h)
- An xnu test notes `MEMORYSTATUS_CMD_xxx` "requires root (in the absence of entitlement)". — [xnu `tools/tests/memorystatus/memorystatus.c` (xnu-2782, old)](https://opensource.apple.com/source/xnu/xnu-2782.1.97/tools/tests/memorystatus/memorystatus.c.auto.html)
- Local check: `taskpolicy -m 100 python3 -c "x=bytearray(b'\1')*(400*1024*1024)"` as an unprivileged user completed normally with exit 0, i.e. a 100 MiB limit did not stop a 400 MB allocation. Whether the limit was rejected, applied as non-fatal, or ignored was not determined. — tool doc: [taskpolicy(8)](https://keith.github.io/xcode-man-pages/taskpolicy.8.html)

Accounting: proc_pid_rusage
- `int proc_pid_rusage(int pid, int flavor, rusage_info_t *buffer)` is public in `libproc.h` (macOS 10.9+). — local SDK header; [xnu `libsyscall/wrappers/libproc/libproc.h`](https://github.com/apple-oss-distributions/xnu/blob/main/libsyscall/wrappers/libproc/libproc.h)
- `RUSAGE_INFO_V6` is the current flavor. V4 fields include `ri_user_time`, `ri_system_time`, `ri_pkg_idle_wkups`, `ri_interrupt_wkups`, `ri_pageins`, `ri_wired_size`, `ri_resident_size`, `ri_phys_footprint`, `ri_diskio_bytesread/written`, per-QoS CPU time (`ri_cpu_time_qos_default/maintenance/background/utility/legacy/user_initiated/user_interactive`), `ri_billed_system_time`, `ri_serviced_system_time`, `ri_logical_writes`, `ri_lifetime_max_phys_footprint`, `ri_instructions`, `ri_cycles`, `ri_billed_energy`, `ri_serviced_energy`, `ri_interval_max_phys_footprint`, `ri_runnable_time`, and child totals (`ri_child_user_time`, etc.). V5 adds `ri_flags`. V6 adds `ri_user_ptime`, `ri_system_ptime` (P-core time), `ri_pinstructions`, `ri_pcycles`, `ri_energy_nj`, `ri_penergy_nj`, `ri_secure_time_in_system`, and neural footprint fields. None of these are under the `PRIVATE` guard. — [xnu `bsd/sys/resource.h`](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/resource.h)

### Inferences
- `ri_runnable_time` and the per-QoS CPU time fields are directly useful to the scheduler: runnable-but-not-running time is a per-job starvation signal (the thing Crosley measured externally), and `ri_cpu_time_qos_background` shows whether a job's own threads are self-demoting.
- `ri_user_ptime`/`ri_system_ptime` against total CPU time gives the P/E split per job without `powermetrics` (which needs root).
- `ri_interval_max_phys_footprint` with `RLIMIT_FOOTPRINT_INTERVAL` gives a kernel-tracked peak between samples, which would close the gap a 1 Hz sampler has for short spikes; but `proc_rlimit_control` is SPI, so treat as optional.
- `RLIMIT_THREAD_CPULIMITS` is not usable for containment (current thread only). `RLIMIT_CPU_USAGE_MONITOR` is per process, so it cannot express a tree-wide percentage.
- There is no supported launchd key that caps CPU share or memory for a job; `ProcessType` selects a QoS-like band rather than a quantity.

### Gaps
- UNCONFIRMED: what exactly happens when the CPU usage monitor trips for a non-fatal configuration on macOS (believed to be an EXC_RESOURCE diagnostic report rather than throttling); the handler is outside the file I read.
- UNCONFIRMED: the precise privilege check in current `memorystatus_control` (root or entitlement for all set commands, and whether a process may set its own limit). Only an old test comment and the entitlement constant were found.
- UNCONFIRMED: whether `proc_pid_rusage` on another user's process needs root (same-UID use is what the scheduler needs and is what works today).
- Coalitions and ledgers: I did not reach a source on `coalition_info` or on creating coalitions; launchd creates them for jobs and the creation/reaping calls are understood to be private and privileged, but this is from memory, not a cited source. No evidence found of an unprivileged way to place a process tree in its own coalition other than by making each job a launchd job (e.g. `launchctl submit`/a per-job agent plist), and no confirmation that an unprivileged reader can query coalition resource usage.
- `process_policy` / `proc_set_cpumon_params`: not found in the sources read.
- Could not read: Apple Developer Forums thread 860168 "Is there a public API for hard physical-memory limits on macOS XPC services?" (https://developer.apple.com/forums/thread/860168) and thread 856401 "RLIMIT_AS across posix_spawn and exec on Apple silicon: documented guarantees?" (https://developer.apple.com/forums/thread/856401). Both returned HTTP 429. They are the most relevant Apple-engineer statements and should be read before finalising the memory-limit conclusion.

## 3. macOS memory pressure signals and footprint vs RSS

### Takeaway
Use `phys_footprint` (not RSS) for per-job accounting and admission, and treat the system pressure level (`kern.memorystatus_vm_pressure_level` or a `DISPATCH_SOURCE_TYPE_MEMORYPRESSURE` source) plus compressor/swap growth as the global back-pressure signal. All are readable without privileges.

### Cited Findings
- RSS falls when macOS compresses or swaps a process's dirty pages, while footprint keeps attributing them to the process; a write-up documents a process with far more footprint than the machine has RAM. — [Alexey Pelykh, "The RSS illusion: 63 GB process on a 32 GB machine" (dev.to)](https://dev.to/alexey-pelykh/the-rss-illusion-63-gb-process-on-a-32-gb-machine-298n) (anecdotal, single author)
- WebKit and Mozilla both moved to `phys_footprint` as the "resident plus swapped/compressed" measure. — [WebKit bug 165533](https://www2.webkit.org/show_bug.cgi?id=165533); [Mozilla bug 1786860](https://bugzilla.mozilla.org/show_bug.cgi?id=1786860)
- `ri_phys_footprint`, `ri_lifetime_max_phys_footprint` and `ri_interval_max_phys_footprint` are available per process through `proc_pid_rusage`. — [xnu `bsd/sys/resource.h`](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/resource.h)
- Hypervisor/Virtualization guests can distort footprint: a 2025 forum report says guest RAM can be "counted twice in phys_footprint after both host and guest write a page". — [Apple Developer Forums thread 851651](https://developer.apple.com/forums/thread/851651) (title/summary only)
- xnu's memorystatus notification doc describes levels Normal, Warning and Critical (search summary reports Warning = 1, Critical = 3 in that doc, and five levels in total); a Bazel source file maps the `notify_get_state` values 0/1/2 to Normal/Warn/Critical. The two disagree on the integer for Critical. — [xnu `doc/vm/memorystatus_notify.md`](https://cs.iossec.tech/xnu/latest/source/doc/vm/memorystatus_notify.md); [Bazel `system_memory_pressure_jni.cc`](https://bazel.googlesource.com/bazel/+/62c5357ca3e70c19f415100dfe1142227d4e7ae6/src/main/native/darwin/system_memory_pressure_jni.cc)
- Apple documents `DISPATCH_MEMORYPRESSURE_NORMAL`, `_WARN` and `_CRITICAL` for the dispatch source; critical means the app should release as much memory as possible. — [Apple, DispatchSource memory pressure](https://developer.apple.com/documentation/dispatch/dispatchsourcememorypressure)
- Local check: `sysctl kern.memorystatus_vm_pressure_level` (returned 1), `kern.memorystatus_level` (returned 66, a percent-available style figure), and `vm.swapusage` (total/used/free) are all readable unprivileged on macOS 27.2.1. — related tool doc: [memory_pressure(1)](https://keith.github.io/xcode-man-pages/memory_pressure.1.html)
- `memory_pressure` can apply real pressure or simulate it: `-l warn|critical`, `-S` to simulate for `-s` seconds, `-p percent_free` to allocate down to a target. Useful for testing a scheduler's reaction. — [memory_pressure(1)](https://keith.github.io/xcode-man-pages/memory_pressure.1.html) (the simulate mode may need root; not tested)
- Evidence that heavy swap and compression can coexist with no visible failure: Crosley's 96 GB Mac held 37.5 GB in the compressor and 8.75 GB of 10 GB swap with 28 agent sessions and "no memory failure was found". — [Crosley, 1 Dec 2026](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)

### Inferences
- Summing `ri_phys_footprint` over a job's tree is the closest macOS equivalent of cgroup `memory.current`; the current "kill past 1.2x" rule should be evaluated against footprint, since RSS under-reports exactly when the machine is under pressure.
- Footprint sums double-count nothing shared in the common case (it is a private-dirty-plus-compressed measure), but VM-backed jobs may over-report.
- For admission, a three-state gate on the pressure level (normal: admit; warn: stop admitting; critical: suspend or shed the lowest-priority job) is implementable with the dispatch source and needs no polling.
- Use the dispatch constants rather than hard-coded sysctl integers, given the conflicting integer mappings above.

### Gaps
- The exact numeric values of `kern.memorystatus_vm_pressure_level` and the thresholds that produce each level were not confirmed (the xnu doc fetch failed with a network error; only a search summary was available).
- `host_statistics64` / `vm_stat` field semantics (compressor pages, swapins/outs) were not sourced in this session; they are well-known public Mach APIs but no citation is given here.
- No source found that recommends specific thresholds (e.g. swap growth rate) for a job scheduler.

## 4. Process-tree containment on macOS, CPU affinity, and virtualization as the route to hard caps

### Takeaway
macOS has no unprivileged tree-scoped container: containment is process groups/sessions plus tree walking, there is no CPU affinity on Apple silicon, and the only way to get kernel-enforced CPU-count and memory caps for a job is to run it in a VM (Virtualization.framework, e.g. Apple's `container`), at the price of memory that is not returned to the host while the VM runs.

### Cited Findings
- Thread affinity: xnu's `thread_policy_set` returns `KERN_NOT_SUPPORTED` for `THREAD_AFFINITY_POLICY` when `thread_affinity_is_supported()` is false. — [xnu `osfmk/kern/thread_policy.c` (xnu-7195)](https://opensource.apple.com/source/xnu/xnu-7195.101.1/osfmk/kern/thread_policy.c.auto.html)
- An Apple engineer states thread affinity "is not implemented / supported for Apple Silicon"; developers see error 46 (`KERN_NOT_SUPPORTED`). — [Apple Developer Forums thread 703361](https://developer.apple.com/forums/thread/703361); [thread 699925](https://developer.apple.com/forums/thread/699925) (search summaries)
- The only cluster-steering lever is QoS: background confines to E cores and nothing confines to P cores; `taskpolicy`/`setpriority` can demote but not promote. — [Oakley, 17 Dec 2024](https://eclecticlight.co/2024/12/17/tune-for-performance-core-types/)
- launchd's default cleanup is process-group based (kills remaining members of the job's process group unless `AbandonProcessGroup`), which shows the platform's own notion of a job tree is the pgid. — [launchd.plist(5)](https://keith.github.io/xcode-man-pages/launchd.plist.5.html)
- Inheritance that does follow the tree: Darwin-BG/clamp ("All children of the specified program also inherit these policies") and disk I/O policy ("A newly created process inherits its I/O policy from its parent"). — [taskpolicy(8)](https://keith.github.io/xcode-man-pages/taskpolicy.8.html); [setiopolicy_np(3)](https://keith.github.io/xcode-man-pages/setiopolicy_np.3.html)
- macOS VMs on Apple silicon "are automatically given high QoS and run preferentially on P cores"; from the host all their threads are high QoS, so low-QoS work inside a VM runs on P cores ("the only known method" to do so). — [Oakley, 17 Dec 2024](https://eclecticlight.co/2024/12/17/tune-for-performance-core-types/)
- Apple `container`: "run a lightweight VM for each container that you create"; boot times "comparable to containers running in a shared VM"; uses a `container-apiserver` launch agent plus XPC helpers and a `container-runtime-linux` helper per container; memory set per run (e.g. `--memory 16g`). Requires macOS 26 features; runs on macOS 15 with networking limitations. — [apple/container `docs/technical-overview.md`](https://github.com/apple/container/blob/main/docs/technical-overview.md)
- Ballooning: "The macOS Virtualization framework implements only partial support for memory ballooning"; pages freed inside the guest are not relinquished to the host, so memory-heavy containers may need periodic restarts. — [apple/container `docs/technical-overview.md`](https://github.com/apple/container/blob/main/docs/technical-overview.md)
- Defaults reported by third parties: 1 GiB RAM and 4 CPUs per container, overridable with `--memory` and `--cpus`; the newer "container machine" feature defaults to half of system memory and holds what it has used until stopped. — [Better Stack guide, "Apple Container Machines: Linux VMs on macOS"](https://betterstack.com/community/guides/tools/apple-container-machines/) (secondary source)

### Inferences
- A VM gives a hard vCPU count and a hard memory ceiling, but it inverts the priority problem: the VM's threads are high QoS on the host, so a VM-contained build competes with interactive work on P cores and cannot be pushed to E cores by guest-side niceness. Host-side demotion of the VM process (utility clamp on the helper) would be needed and is untested.
- Because guest memory is not returned, a per-job VM must be sized at its peak and torn down after the job; a long-lived shared VM behaves like a fixed reservation. That fits an admission-control scheduler (reserve N GiB per job) better than an elastic one.
- VMs only help Linux-targeted jobs; Xcode/simulator/macOS-native builds cannot be moved into a Linux VM, and macOS guest VMs are heavyweight and licence-limited.
- For native jobs the practical design remains: new session/process group per job, kernel-inherited policy (clamp + I/O policy) set at spawn, and a supervisor that walks the tree for accounting and enforcement. Daemonised escapees (double-fork with `setsid`) keep the inherited policy but leave the pgid.

### Gaps
- Responsible-process tracking (`responsibility_spawnattrs_setdisclaim`, `proc_pidinfo` responsible pid) was not researched; no source cited.
- No measurements found of Virtualization.framework CPU/IO overhead for builds, or of `container` start-up time in seconds.
- Whether memory is returned to macOS when a container stops is asserted by a secondary source only; UNCONFIRMED from Apple documentation.
- Whether `container` needs admin rights at install or for networking was not stated in the technical overview.

## 5. macOS features that interfere with or help background builds

### Takeaway
The measurable interference found is XProtect scanning of freshly built executables (large for test suites that run many new binaries) and Spotlight indexing of build output; both have user-level mitigations. Evidence on App Nap, Low Power Mode, thermal state and Time Machine for CLI builds is thin.

### Cited Findings
- XProtect scans each executable on first launch, when it changes, and when signatures update; the scanning daemon is single-threaded so many new binaries queue. Measured: Rust build scripts 0.48-3.88 s each before vs 0.06-0.14 s after exempting the terminal; rustc `tests/ui` suite 9m42s vs 3m33s with XProtect disabled (measured by Mads Marquart); a plain `cargo build` barely changed (25.9 s vs 25.0 s). — [Nicholas Nethercote, "Faster Rust builds on Mac", 4 Sep 2025](https://nnethercote.github.io/2025/09/04/faster-rust-builds-on-mac.html)
- Mitigation: add the terminal app as a "developer tool" in System Settings (Privacy & Security > Developer Tools) and restart it; this disables a security check for processes launched from that terminal, and there is "no programmatic way to disable XProtect from the terminal". — [Nethercote, 4 Sep 2025](https://nnethercote.github.io/2025/09/04/faster-rust-builds-on-mac.html); the nextest docs note the setting affects both Gatekeeper and XProtect — [cargo-nextest, macOS installation notes](https://nexte.st/docs/installation/macos/)
- Spotlight: excluding the object directory stopped CPU spikes during incremental builds; naming a directory with a `.noindex` suffix is an alternative to the Spotlight privacy list. — [Mozilla bug 844204 (2013)](https://bugzilla.mozilla.org/show_bug.cgi?id=844204)
- Third-party endpoint security agents are a known cause of slow Xcode builds, with vendor guidance to add exclusions. — [Broadcom KB, Carbon Black Cloud: Xcode build times are slow on macOS](https://knowledge.broadcom.com/external/article/292220/carbon-black-cloud-xcode-build-times-are.html); [Apple Developer Forums thread 109641, "Antivirus exclusions to keep Xcode speedy"](https://developer.apple.com/forums/thread/109641)
- Game Mode: enabled automatically for apps in a game category when full screen; gives the game "highest priority access" to CPU cores (particularly E cores) and GPU, and doubles Bluetooth sampling rate. — [Oakley, 17 Dec 2024](https://eclecticlight.co/2024/12/17/tune-for-performance-core-types/)
- App Nap: Apple's guidance is that declaring user-initiated activity prevents deferral and App Nap; a Firefox bug reports the OS napping a parent GUI process "but not child processes". — [Apple, Energy Efficiency Guide: Prioritize Work at the App Level (archived)](https://developer.apple.com/library/archive/documentation/Performance/Conceptual/power_efficiency_guidelines_osx/PrioritizeWorkAtTheAppLevel.html); [Mozilla bug 1551990](https://bugzilla.mozilla.org/show_bug.cgi?id=1551990)
- Process counts and shared singletons matter more than raw CPU for many-agent Macs: Crosley found most collisions involved "a simulator service, a process name, a build folder, a disk, a keyboard, a working copy", with 2,442 processes against a 10,666 per-user limit. — [Crosley, 1 Dec 2026](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)

### Inferences
- Game Mode is the one case where background work on E cores is actively squeezed further, so a scheduler that relies on Darwin-BG would do worst exactly while the user games; utility-clamped jobs on P cores are less exposed.
- A scheduler can cheaply help by placing job scratch/build directories under a `.noindex` path and documenting the Developer Tools exemption; neither needs root (the Developer Tools toggle needs the user's consent in System Settings and may prompt for admin).
- App Nap targets GUI apps; a headless scheduler daemon and its job children are unlikely to be napped, but a job supervised by a GUI terminal that is occluded could see its parent napped. Not verified.

### Gaps
- Low Power Mode on Apple silicon (effect on P-core frequency and on build times): no source found in this session.
- `NSProcessInfo.thermalState` / thermal pressure notifications as a scheduling input: no source read; no published build-time correlation found.
- Time Machine interference and recommended exclusions: nothing found.
- Whether the Developer Tools exemption applies to processes launched by a launchd agent (as opposed to a terminal) is unknown; it is keyed on the responsible app.

## 6. Windows: Job Objects, priority, background mode, EcoQoS, memory signals, Dev Drive, WSL2

### Takeaway
Windows gives an unprivileged tool nearly the full cgroup feature set through nested Job Objects (tree membership, kill-on-close, commit caps, CPU weight / hard cap / min-max rate, guaranteed notifications, accounting); the remaining choices are which deprioritisation layer to stack on top (priority class, background mode, EcoQoS), and those differ in how they treat hybrid CPUs.

### Cited Findings

Job Objects: membership and tree control
- Child processes created with `CreateProcess` join the parent's job by default (not those created via `Win32_Process.Create`/WMI); "After a process is associated with a job, the association cannot be broken." Nested jobs exist since Windows 8. — [Microsoft Learn, Job Objects (updated 2025-07-16)](https://learn.microsoft.com/en-us/windows/win32/procthread/job-objects)
- Breakaway: with `JOB_OBJECT_LIMIT_BREAKAWAY_OK` a child created with `CREATE_BREAKAWAY_FROM_JOB` escapes; with `JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK` all children escape. Setting neither lets the tool "monitor the entire process tree". — [Microsoft Learn, Job Objects](https://learn.microsoft.com/en-us/windows/win32/procthread/job-objects)
- `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`: closing the last handle terminates all processes; for a nested job it also terminates processes in child jobs. — [Microsoft Learn, Job Objects](https://learn.microsoft.com/en-us/windows/win32/procthread/job-objects)
- Accounting: the job "records basic accounting information for all its associated processes, including those that have terminated" (`JOBOBJECT_BASIC_ACCOUNTING_INFORMATION`, `JOBOBJECT_BASIC_AND_IO_ACCOUNTING_INFORMATION`); child-job accounting aggregates into the parent. — [Microsoft Learn, Job Objects](https://learn.microsoft.com/en-us/windows/win32/procthread/job-objects)
- Completion-port messages are not guaranteed to arrive, except those for limits set via `JobObjectNotificationLimitInformation`, which are guaranteed. — [Microsoft Learn, Job Objects](https://learn.microsoft.com/en-us/windows/win32/procthread/job-objects)

CPU rate control
- `JOB_OBJECT_CPU_RATE_CONTROL_ENABLE` (0x1) is required with any mode. `WEIGHT_BASED` (0x2): `Weight` 1-9, default 5, share relative to other jobs. `HARD_CAP` (0x4): with `CpuRate` in units of 1/10,000 (20% = 2,000; 0 is invalid), "no threads associated with the job will run until the next interval" after the cap is reached. `MIN_MAX_RATE` (0x10): `MinRate`/`MaxRate` as percent x 100; sum of all jobs' minimum rates must not exceed 10,000; threads stop for the rest of the interval at `MaxRate`. `NOTIFY` (0x8): message when the rate is exceeded during the tolerance interval. — [Microsoft Learn, JOBOBJECT_CPU_RATE_CONTROL_INFORMATION (updated 2024-02-22)](https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-jobobject_cpu_rate_control_information)
- Mutual exclusions: `WEIGHT_BASED` cannot be combined with `MIN_MAX_RATE`; `HARD_CAP` cannot be combined with `MIN_MAX_RATE`. (`CpuRate` and `Weight` share a union, so weight plus a rate cap cannot be expressed in one job.) — [Microsoft Learn, JOBOBJECT_CPU_RATE_CONTROL_INFORMATION](https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-jobobject_cpu_rate_control_information)
- Nesting: a nested job's rates are a portion of its immediate parent's CPU allocation; without a rate-controlled ancestor they are a portion of the whole system. Not usable under Remote Desktop Services when Dynamic Fair Share Scheduling is active. Windows 8+. — [Microsoft Learn, JOBOBJECT_CPU_RATE_CONTROL_INFORMATION](https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-jobobject_cpu_rate_control_information)

Memory and other basic/extended limits
- `JOB_OBJECT_LIMIT_JOB_MEMORY` limits "the job-wide sum of their committed memory. When a process attempts to commit memory that would exceed the job-wide limit, it fails" and `JOB_OBJECT_MSG_JOB_MEMORY_LIMIT` is posted. `JOB_OBJECT_LIMIT_PROCESS_MEMORY` is the per-process commit limit; in nested jobs the most restrictive applies. — [Microsoft Learn, JOBOBJECT_BASIC_LIMIT_INFORMATION (updated 2024-02-22)](https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-jobobject_basic_limit_information)
- `JOB_OBJECT_LIMIT_WORKINGSET` sets the same min/max working set for each process (a physical-memory trim target, not a commit cap); nested: smallest wins. — [Microsoft Learn, JOBOBJECT_BASIC_LIMIT_INFORMATION](https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-jobobject_basic_limit_information)
- `JOB_OBJECT_LIMIT_PRIORITY_CLASS`: all processes use the same priority class and "cannot modify their priority class"; nested: lowest class wins. The doc adds "The calling process must enable the SE_INC_BASE_PRIORITY_NAME privilege." `JOB_OBJECT_LIMIT_SCHEDULING_CLASS`: 0-9, default 5, above 5 needs `SE_INC_BASE_PRIORITY_NAME`. — [Microsoft Learn, JOBOBJECT_BASIC_LIMIT_INFORMATION](https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-jobobject_basic_limit_information)
- `JOB_OBJECT_LIMIT_AFFINITY`: one affinity mask for all processes, must be a subset of the parent job's; `JOB_OBJECT_LIMIT_SUBSET_AFFINITY` lets processes pick a subset. `JOB_OBJECT_LIMIT_ACTIVE_PROCESS` caps process count; `JOB_OBJECT_LIMIT_JOB_TIME`/`PROCESS_TIME` cap user-mode CPU time. — [Microsoft Learn, JOBOBJECT_BASIC_LIMIT_INFORMATION](https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-jobobject_basic_limit_information)
- Attempts by a job member to raise its working set or priority above the job's limit "succeed but are silently ignored". — [Microsoft Learn, Job Objects](https://learn.microsoft.com/en-us/windows/win32/procthread/job-objects)

Notification (soft) limits
- `JOBOBJECT_NOTIFICATION_LIMIT_INFORMATION`: soft thresholds for job commit (`JobMemoryLimit`), I/O read/write bytes, job user time, and CPU rate-control tolerance (Low/Medium/High = may exceed for 20/40/60% of the interval; interval Short/Medium/Long = 10 s / 1 min / 10 min). On breach the job gets `JOB_OBJECT_MSG_NOTIFICATION_LIMIT` and "Processes in the job continue to run"; the monitor must call `QueryInformationJobObject(JobObjectLimitViolationInformation)` before another message is sent. Windows 8+. — [Microsoft Learn, JOBOBJECT_NOTIFICATION_LIMIT_INFORMATION](https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-jobobject_notification_limit_information)

CPU sets
- CPU Sets "declare application affinity in a 'soft' manner that is compatible with OS power management"; `SetProcessDefaultCpuSets` applies to all threads without a thread-level selection; `SYSTEM_CPU_SET_INFORMATION.EfficiencyClass` distinguishes faster from more efficient cores (higher value = faster, less efficient). — [Microsoft Learn, CPU Sets](https://learn.microsoft.com/en-us/windows/win32/procthread/cpu-sets); [SYSTEM_CPU_SET_INFORMATION](https://learn.microsoft.com/windows/win32/api/winnt/ns-winnt-system_cpu_set_information)

Priority classes and background mode
- `IDLE_PRIORITY_CLASS`: "threads run only when the system is idle ... The idle-priority class is inherited by child processes." `BELOW_NORMAL_PRIORITY_CLASS` sits between idle and normal. — [Microsoft Learn, SetPriorityClass (updated 2026-12-04)](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-setpriorityclass)
- "even an idle CPU priority process can easily interfere with system responsiveness when it uses the disk and memory. Processes that perform background work should use the PROCESS_MODE_BACKGROUND_BEGIN and PROCESS_MODE_BACKGROUND_END values to adjust their resource scheduling priorities". — [Microsoft Learn, SetPriorityClass](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-setpriorityclass)
- `PROCESS_MODE_BACKGROUND_BEGIN` "can be specified only if hProcess is a handle to the current process"; new threads inherit it; "a thread in background processing mode may not be scheduled promptly, but it will never be starved". — [Microsoft Learn, SetPriorityClass](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-setpriorityclass)
- Memory priority: `SetProcessInformation(ProcessMemoryPriority)` lowers the default page priority so those pages are trimmed from the working set first; needs only `PROCESS_SET_INFORMATION` on the handle (so a parent can set it on a child). — [Microsoft Learn, SetProcessInformation (updated 2025-07-01)](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-setprocessinformation)

EcoQoS / Efficiency mode
- Enabling `PROCESS_POWER_THROTTLING_EXECUTION_SPEED` classifies the process as EcoQoS: "The system will try to increase power efficiency through strategies such as reducing CPU frequency or using more power efficient cores ... EcoQoS should not be used for performance critical or foreground user experiences." Settable on any handle with `PROCESS_SET_INFORMATION`. `ControlMask=EXECUTION_SPEED, StateMask=0` explicitly opts out (HighQoS); `ControlMask=0` returns to system heuristics. — [Microsoft Learn, SetProcessInformation](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-setprocessinformation)
- QoS table: Eco "Always selects most efficient CPU frequency and schedules to efficient cores" (Windows 11); Utility (background services, 22H2) and Low (non-visible windowed apps) do so only "On battery"; High is "Standard high performance". "scheduling priority remains the main metric ... QoS can influence core selection and processor power management"; on heterogeneous CPUs QoS "may restrict scheduling to a subset of processors, or indicate a preference". — [Microsoft Learn, Quality of Service (updated 2025-12-09)](https://learn.microsoft.com/en-us/windows/win32/procthread/quality-of-service)
- Heuristic classification: threads not otherwise classified are assigned a QoS automatically, and "threads running with reduced thread priority can imply a lower QoS level". — [Microsoft Learn, Quality of Service](https://learn.microsoft.com/en-us/windows/win32/procthread/quality-of-service)
- `PROCESS_POWER_THROTTLING_IGNORE_TIMER_RESOLUTION` makes the system ignore the process's timer-resolution requests. — [Microsoft Learn, SetProcessInformation](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-setprocessinformation)

Memory pressure and commit
- `CreateMemoryResourceNotification(LowMemoryResourceNotification | HighMemoryResourceNotification)` returns a waitable, system-wide handle signalled when available physical memory is low/high; there is a middle range where neither is signalled; poll with `QueryMemoryResourceNotification`. — [Microsoft Learn, CreateMemoryResourceNotification (updated 2025-07-01)](https://learn.microsoft.com/en-us/windows/win32/api/memoryapi/nf-memoryapi-creatememoryresourcenotification)
- The commit limit is physical memory plus paging-file sizes; the paging file grows by default as commit charge nears the limit. — [Mark Russinovich, "Pushing the Limits of Windows: Virtual Memory" (archived blog)](https://learn.microsoft.com/en-us/archive/blogs/markrussinovich/pushing-the-limits-of-windows-virtual-memory)
- Commit can be exhausted while physical memory is still available. — [TechNet wiki, "PerfGuide: Out of System Committed Memory"](https://learn.microsoft.com/en-us/archive/technet-wiki/2248.perfguide-out-of-system-committed-memory)
- Failure code at the commit limit is 1455 `ERROR_COMMITMENT_LIMIT`. — [golang/go issue 70558](https://golang.org/issue/70558)
- A job-level commit limit makes `VirtualAlloc` fail inside the job even when the system has commit to spare. — [Raymond Chen, The Old New Thing, 19 Apr 2017](https://devblogs.microsoft.com/oldnewthing/20170419-00/?p=95995)

Dev Drive and Defender
- Dev Drive is a ReFS volume for repositories, package caches and build output; needs Windows 11 build 22621.2338+, 50 GB minimum, and local administrator rights to create; C: cannot be one. By default all filter drivers except antivirus are detached. Block cloning (copy-on-write file copies) is supported from 24H2. — [Microsoft Learn, Set up a Dev Drive on Windows 11 (updated 2026-11-13)](https://learn.microsoft.com/en-us/windows/dev-drive/)
- Defender performance mode on a trusted Dev Drive defers scans "until after the open file operation has completed" (open now, scan later) instead of scanning synchronously, and is described as "significantly better protection than ... folder exclusions, which block security scans altogether". It needs real-time protection on, and designating trust (`fsutil devdrv trust D:`) needs elevation. It does not address high CPU in `MsMpEng.exe`; for that Microsoft points to Performance Analyzer and exclusions. — [Microsoft Learn, Protect Dev Drive using performance mode (updated 2026-12-05)](https://learn.microsoft.com/en-us/defender-endpoint/microsoft-defender-endpoint-antivirus-performance-mode)
- Package caches can be relocated per tool (`npm_config_cache`, `NUGET_PACKAGES`, `PIP_CACHE_DIR`, `CARGO_HOME`, `GRADLE_USER_HOME`, `VCPKG_DEFAULT_BINARY_CACHE`, Maven `-Dmaven.repo.local`). — [Microsoft Learn, Dev Drive](https://learn.microsoft.com/en-us/windows/dev-drive/)

WSL2
- `.wslconfig` (per user, `%UserProfile%`): `memory` default 50% of Windows RAM; `processors` default all logical processors; `swap` default 25% of RAM rounded up to a GB; `vmIdleTimeout` 60,000 ms. One utility VM serves all WSL2 distros. — [Microsoft Learn, Advanced settings configuration in WSL (updated 2026-10-16)](https://learn.microsoft.com/en-us/windows/wsl/wsl-config)
- `[experimental] autoMemoryReclaim` default is `dropCache` (cached memory reclaimed immediately); `gradual` reclaims slowly; `disabled` turns it off. `sparseVhd` default false. — [Microsoft Learn, WSL config](https://learn.microsoft.com/en-us/windows/wsl/wsl-config)
- `wsl.conf` `[automount] cgroups` defaults to `v2`, and `.wslconfig` `isolateDistroCgroup` defaults to true ("per-distribution cgroup isolation. Requires cgroup v2"). — [Microsoft Learn, WSL config](https://learn.microsoft.com/en-us/windows/wsl/wsl-config)
- WSL project files on a Dev Drive get no benefit: "for the best performance files should be stored on the Linux file system". — [Microsoft Learn, Dev Drive](https://learn.microsoft.com/en-us/windows/dev-drive/)

### Inferences
- The documented statement that `JOB_OBJECT_LIMIT_PRIORITY_CLASS` requires `SE_INC_BASE_PRIORITY_NAME` conflicts with the scheduler's existing unprivileged use of an idle priority class in jobs; in practice the privilege is understood to matter only for raising priority, but the documentation does not say so. Worth a defensive fallback (set the class at `CreateProcess` time, which children inherit for idle class).
- Weight-based control is the right default (work-conserving, relative shares, cannot starve) and hard cap is correct for timing runs; because weight and `CpuRate` share a union and cannot combine with min/max, "weighted share plus ceiling" needs two nested jobs (outer hard cap, inner weight), which the nesting rule permits.
- `MIN_MAX_RATE` with a small `MinRate` is the documented way to guarantee a floor (anti-starvation) for a job, at the cost of managing the 10,000 total across jobs.
- `JOB_OBJECT_LIMIT_JOB_MEMORY` caps commit, not resident memory; since Windows does not overcommit, a commit cap is a true hard limit and produces allocation failures rather than an OOM kill. The notification limit at, say, 80% gives a guaranteed early warning without failing the job, mirroring the macOS "1.2x then kill" policy with a soft stage.
- Background mode cannot be imposed from outside (current-process handle only), so the supervisor can only get it via a small launcher shim that calls `SetPriorityClass(PROCESS_MODE_BACKGROUND_BEGIN)` then execs the job. Memory priority and EcoQoS can be set by the parent on the child handle directly.
- EcoQoS is the Windows analogue of macOS background QoS on hybrid CPUs: it "always" steers to efficient cores and lowest frequency. By analogy with the macOS starvation result, applying it to all agent builds on a machine with few E cores risks the same pile-up; Microsoft publishes no starvation guarantee for EcoQoS equivalent to the "never be starved" sentence for background mode.
- The QoS heuristic that lower thread priority "can imply a lower QoS level" means idle priority class may already push builds toward E cores on battery; to keep low-priority builds on P cores the supervisor may need to explicitly set HighQoS (`ControlMask=EXECUTION_SPEED, StateMask=0`) while keeping the low priority class.
- If agents run in WSL2, the scheduler should use real cgroups v2 inside the VM (the host-side Job Object cannot see inside it) and cap the VM with `.wslconfig memory`; `dropCache` reclaim trades guest page cache (rebuild speed) for host memory.

### Gaps
- Exact I/O priority and page priority values applied by `PROCESS_MODE_BACKGROUND_BEGIN` (commonly described as very-low I/O priority and memory priority 1) are not stated on the page read; UNCONFIRMED here.
- No job-level CPU-set information class was found in documentation; only job affinity masks (hard) and per-process/thread CPU sets (soft). UNCONFIRMED whether newer builds added one.
- No published measurement found of build-time impact of EcoQoS or idle priority on Intel hybrid (Thread Director) or Snapdragon X machines.
- Default low/high memory notification thresholds are not given on the current doc page.
- I/O rate control for jobs (`JOBOBJECT_IO_RATE_CONTROL_INFORMATION`) and per-process I/O priority APIs were not researched.
- Dev Drive build-time improvement percentages live in a linked blog post (aka.ms/vsdevdrive) that was not read.
- 24H2/25H2-specific changes to Job Objects or QoS: none found beyond the "user inactivity lowers foreground QoS to Medium" feature (2025.05) on the QoS page.

## 7. Recommended recipes: "low priority without starving it and without hurting interactive latency"

### Takeaway
macOS: spawn each job with a utility QoS clamp plus throttled disk I/O (never Darwin-BG as the steady state), keep userspace footprint accounting and kill thresholds, and gate admission on memory pressure. Windows: one nested Job Object per job with weight-based CPU, a commit cap with a soft notification, below-normal or idle priority class and low memory priority, with EcoQoS left off unless the goal is energy rather than throughput.

### Cited Findings
- macOS, measured: under a utility clamp a 2.5 s CPU job had medians of 6.5-9.8 s across load bands up to 500+, and under nice 10 3.3-8.3 s, versus 17.8-668.2 s under `taskpolicy -b`; default priority stayed at 2.7-3.8 s. — [Crosley, 1 Dec 2026](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)
- macOS, mechanism: utility clamp runs at scheduler priority 20 vs 4 for background, and QoS 17+ may use P cores while QoS 9 is E-core only. — [Crosley](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled); [Oakley, 9 May 2025](https://eclecticlight.co/2025/05/09/what-is-quality-of-service-and-how-does-it-matter/)
- macOS, cost of the background band on Apple silicon when uncontended: 4.4-8.6x slower on an M1 Pro (2 E cores). — [Oakley, 7 Jan 2022](https://eclecticlight.co/2022/01/07/how-macos-controls-performance-qos-on-intel-and-m1-processors/)
- macOS, policies inherit to the whole tree and disk throttling is a separate, inheritable knob (`taskpolicy -c utility -d throttle CMD`). — [taskpolicy(8)](https://keith.github.io/xcode-man-pages/taskpolicy.8.html); [setiopolicy_np(3)](https://keith.github.io/xcode-man-pages/setiopolicy_np.3.html)
- macOS, same-UID processes can be moved in and out of Darwin-BG at runtime with no entitlement. — [xnu `bsd/kern/kern_resource.c`](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/kern/kern_resource.c)
- macOS, launchd-run supervisors and monitors should not be `ProcessType Background`; unset/`Standard` is itself lightly throttled. — [launchd.plist(5)](https://keith.github.io/xcode-man-pages/launchd.plist.5.html); [Crosley](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)
- Windows, Microsoft's own statement of the recipe for background work: CPU priority class alone is "not sufficient"; use background mode for I/O and memory priority, and background-mode threads "will never be starved". — [Microsoft Learn, SetPriorityClass](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-setpriorityclass)
- Windows, weight-based job CPU shares (1-9, default 5) are relative and nestable; hard caps stop all job threads for the rest of each interval. — [Microsoft Learn, JOBOBJECT_CPU_RATE_CONTROL_INFORMATION](https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-jobobject_cpu_rate_control_information)
- Windows, EcoQoS "always" selects the most efficient frequency and efficient cores and "should not be used for performance critical" work. — [Microsoft Learn, Quality of Service](https://learn.microsoft.com/en-us/windows/win32/procthread/quality-of-service); [SetProcessInformation](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-setprocessinformation)
- Windows, Defender performance mode on a Dev Drive is Microsoft's recommended alternative to folder exclusions for build trees. — [Microsoft Learn, Defender performance mode](https://learn.microsoft.com/en-us/defender-endpoint/microsoft-defender-endpoint-antivirus-performance-mode)

### Inferences

macOS recipe (all unprivileged)
1. Spawn: new session/process group; `posix_spawnattr_set_qos_class_np(QOS_CLASS_UTILITY)` or equivalently exec via `taskpolicy -c utility`; disk policy `IOPOL_UTILITY` (or `IOPOL_THROTTLE` for I/O-heavy jobs); keep a modest nice (e.g. 5-10) for ordering among jobs. This replaces "nice 19 only": nice 19 leaves the job in the default QoS band competing directly with interactive default-QoS work, while the clamp puts it one band down (priority 20) without the E-core cliff.
2. Do not use Darwin-BG as a steady state. Optionally use it as a short, reversible "user is busy" throttle via `setpriority(PRIO_DARWIN_PROCESS, pid, PRIO_DARWIN_BG)` across the tree, with a time bound, since it is the only lever that frees P cores entirely. This is a gentler replacement for SIGSTOP duty cycling when the aim is yielding rather than a quota.
3. Keep SIGSTOP/SIGCONT duty cycling only where a real CPU quota is required (timing runs); the kernel offers no unprivileged tree-wide CPU cap.
4. Memory: account by summed `ri_phys_footprint`, keep the kill threshold in userspace, and add admission back-pressure from the memory-pressure dispatch source (stop admitting at warn, shed at critical). `ri_lifetime_max_phys_footprint` gives a per-process peak for sizing history.
5. Starvation watchdog: track `ri_runnable_time` growth versus CPU time per job; a job that is runnable but not running for long should be promoted (drop the clamp) rather than left to stall.
6. Hygiene: job scratch under a `.noindex` directory; document the Developer Tools exemption for XProtect for test-heavy workloads; run the scheduler's own agent as `ProcessType Interactive` or `Adaptive`, not `Background`.
7. Hard caps only via per-job Linux VMs (`container --cpus --memory`) for Linux-targeted work, sized at peak and torn down per job.

Windows recipe (all unprivileged)
1. One Job Object per job, nested under a scheduler root job; no breakaway flags; `KILL_ON_JOB_CLOSE`; completion port attached before the first process is assigned.
2. CPU: `WEIGHT_BASED` with weight below 5 for background jobs (keeps the system work-conserving); for timing runs wrap in an outer job with `HARD_CAP`; consider `MIN_MAX_RATE` with a small `MinRate` if a guaranteed floor is wanted.
3. Memory: `JOB_OBJECT_LIMIT_JOB_MEMORY` as the hard commit cap plus a `JobObjectNotificationLimitInformation` `JobMemoryLimit` at a lower threshold for a guaranteed early warning; system-wide back-pressure from `LowMemoryResourceNotification` and commit charge versus commit limit.
4. Priority: `BELOW_NORMAL_PRIORITY_CLASS` as the default (idle class only for truly deferrable work), low `ProcessMemoryPriority` set by the parent, and background mode via a launcher shim if I/O-heavy.
5. Hybrid CPUs: leave EcoQoS off for builds; if low priority alone is observed to push builds onto E cores, explicitly set HighQoS on the job's processes. Use EcoQoS only as an explicit "quiet/energy" mode.
6. Storage: put worktrees, caches and build output on a trusted Dev Drive (one-time admin setup) rather than adding Defender exclusions.
7. WSL2 agents: enforce with cgroups v2 inside the guest and bound the VM with `.wslconfig`.

### Gaps
- No published head-to-head measurement of interactive latency (e.g. UI frame or keystroke latency) under each macOS setting; the recommendation rests on priority bands and Crosley's throughput data, which measured the job, not the foreground.
- No published Windows measurements of build throughput or foreground latency for weight-based jobs vs priority classes vs EcoQoS.
- The proposed "Darwin-BG as a temporary throttle" and "utility clamp on a VM helper" are untested designs, not documented practice.
- The current design's choice of nice 19 over QoS is supported for avoiding `-b`, but nothing found compares nice 19 specifically (Crosley tested nice 10).
