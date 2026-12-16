# Linux CPU control with cgroup v2: hard caps (cpu.max) versus weight sharing (cpu.weight) and a PSI gate

Notes compiled 2026-12-16. Target: a rootless per-user scheduler on a systemd user session (cgroup v2, 8-12 cores) that today runs each leased job in a scope with CPUQuota = requested cores, nice 19, in a slice with CPUWeight=20, behind a FIFO queue. "Unverified" marks statements I could not confirm against a primary source in this session; they are confined to the Gaps subsections.

## 1. Kubernetes practice on CPU requests vs limits

### Takeaway
The mainstream Kubernetes position since about 2019-2022 is "always set accurate CPU requests (which map to cgroup weights), do not set CPU limits (CFS quota) for latency-sensitive work"; limits survive for benchmarking/capacity tests, multi-tenant quota policy, deliberate throttling of batch work, and as the precondition for Guaranteed QoS with exclusive pinned cores. The well-known throttling bug was fixed in kernel 5.4, but the fix does not remove the basic property that a quota throttles a group even when CPUs are idle.

### Cited Findings
- "In most cases, Kubernetes CPU limits do more harm than help"; advice is (1) CPU requests for everything, (2) make them accurate, (3) no CPU limits; memory is treated differently (requests = limits) because memory is not compressible. The post says Tim Hockin "has recommended the same for years" but gives no quote. Natan Yellin, Robusta, 24 Aug 2022 — [Robusta](https://home.robusta.dev/blog/stop-using-cpu-limits)
- The Hockin statement usually cited is a 2019 tweet; a 2025 paper cites it as its source for the maintainer position — [x.com/thockin/status/1134193838841401345](https://x.com/thockin/status/1134193838841401345) (cited in [arXiv 2510.10747](https://arxiv.org/html/2510.10747v1)). I could not fetch the tweet text itself.
- Datadog (Ara Pulido, 7 Dec 2023): under contention CFS divides CPU in proportion to requests; limits are enforced with quota/period (default period 100 ms; `cpu.max` on cgroup v2); "CPU limits can throttle your application even when there are spare CPU cycles". Datadog does not say "never": it lists benchmarking/staging (limits = requests to expose throttling early), multi-tenant clusters with ResourceQuota, predictability, and Guaranteed QoS/static policy as reasons to set limits. Metrics to watch: throttled time and throttled periods against latency — [Datadog](https://www.datadoghq.com/blog/kubernetes-cpu-requests-limits/)
- Shetty et al. (UIUC + IBM Research), "CPU-Limits kill Performance: Time to rethink Resource Control", arXiv 12 Oct 2025: "c.limits is unnecessary and not the right tool for CPU resource management"; adding a limit to one of 19 pods (utilisation unchanged) degraded end-to-end tail latency 5x; meeting tail latency with limits needed 25-45% more requested CPU than observed utilisation; removing limits alone saved 38% on average in their prototype. Interview quote: "A service with 16 CPUs didn't utilize more than 10 CPUs due to throttling." — [arXiv 2510.10747](https://arxiv.org/html/2510.10747v1)
- The same paper lists where limits remain justified: background/batch jobs when hardware isolation (CAT/MBA) is unavailable ("setting the lowest request or SCHED_IDLE may not be enough"), offline benchmarking for worst-case capacity planning, integer limits to enable CPU pinning, power capping, and intentional throttling (paid tiers) — [arXiv 2510.10747](https://arxiv.org/html/2510.10747v1)
- The CFS quota bug: commit 512ac999d275 ("sched/fair: Fix bandwidth timer clock drift condition", kernel 4.18, also backported to stable and distro kernels) made unused per-CPU 1 ms slice remainders expire at period end. An application using under 0.5 CPU with a 4.1 CPU allocation was heavily throttled; on an 88-core machine up to 87 ms per 100 ms period could be stranded. Fixing it took one Indeed application's worst-case latency from over 2 s to 30 ms. Dave Chiluk, Indeed, 5 and 18 Dec 2019 — [part 1](https://engineering.indeedblog.com/blog/2019/12/unthrottled-fixing-cpu-limits-in-the-cloud/), [part 2](https://engineering.indeedblog.com/blog/2019/12/cpu-throttling-regression-fix/)
- The fix removed expiration of CPU-local slices: mainline 5.4; backports in stable 4.14.154+, 4.19.84+, 5.3.9+, Ubuntu 4.15.0-67+/5.3.0-24+, RHEL 7 3.10.0-1062.8.1+, RHEL 8 4.18.0-147.2.1+. Residual behaviour: a group may burst about 1 ms per CPU run queue above quota in a period; the average is still enforced over a longer window — [Indeed part 2](https://engineering.indeedblog.com/blog/2019/12/cpu-throttling-regression-fix/); same caveat in the kernel doc — [sched-bwc](https://docs.kernel.org/scheduler/sched-bwc.html)
- Burst: a group can accumulate unused quota and spend it later; "This feature borrows time now against our future underrun, at the cost of increased interference". cgroup v2 file `cpu.max.burst` (default 0, range [0, $MAX]); `cpu.stat` reports `nr_bursts`/`burst_usec` — [sched-bwc](https://docs.kernel.org/scheduler/sched-bwc.html), [cgroup-v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)
- Kubernetes static CPU manager policy (stable since v1.26): only containers in a Guaranteed pod (requests = limits) with integer CPU requests get exclusive CPUs; everything else shares a pool. The docs say default CFS-quota enforcement makes workloads move between cores "depending on whether it is throttled", which hurts workloads sensitive to cache affinity or scheduling latency. Policy options as of late 2026: `full-pcpus-only` GA (1.33), `strict-cpu-reservation` GA (1.35), `prefer-align-cpus-by-uncorecache` GA (1.36), `distribute-cpus-across-numa` beta — [kubernetes.io](https://kubernetes.io/docs/tasks/administer-cluster/cpu-management-policies/)
- Kubernetes now exposes PSI as a first-class signal: KEP-4205 alpha v1.33, beta v1.34, GA v1.36 (blog 12 May 2026; `KubeletPSI` gate locked on). A follow-up KEP-5394 proposes PSI-based node conditions — [KEP-4205](https://www.kubernetes.dev/resources/keps/4205/), [v1.36 blog](https://kubernetes.io/blog/2026/05/12/kubernetes-v1-36-psi-metrics-ga/), [KEP-5394](https://www.kubernetes.dev/resources/keps/5394/)

### Inferences
- The agent-coord design today is the Kubernetes "Guaranteed-style limits = requests" shape without the benefit that justifies it there (exclusive pinned cores). It pays the non-work-conserving cost (a 2-core job cannot use 10 idle cores) without getting cache/latency isolation.
- The reasons the Kubernetes world keeps limits map onto a workstation only narrowly: benchmark/timing runs (keep a cap or, better, a cpuset) and deliberately throttled background work.
- A job's "requested cores" is the analogue of a Kubernetes request and translates naturally into a `cpu.weight` proportional to the request, not into a `cpu.max`.

### Gaps
- Hockin's exact wording: tweet not fetchable; only the URL is confirmed via the arXiv citation.
- Henning Jacobs/Zalando material (KubeCon 2019-era talks, "Kubernetes failure stories") was not retrieved; no citation.
- `DisableCPUQuotaWithExclusiveCPUs` (dropping CFS quota for pinned containers): unverified recollection that it arrived around v1.33; not confirmed in the fetched page.
- The task-based throttle rework (below, section 2) may further reduce throttling tail latency; I found no measurements for it in Kubernetes settings.

## 2. How cpu.weight and the other cgroup v2 CPU knobs behave; what a rootless systemd user manager can do

### Takeaway
`cpu.weight` is a work-conserving proportional share between sibling cgroups; nice only ranks tasks inside one cgroup, so "nice 19 in its own scope" does nothing against tasks in other cgroups. By default systemd delegates only `cpu`, `memory` and `pids` to the user manager, so CPUWeight, CPUQuota, `CPUWeight=idle` and cpu.pressure work rootless, while cpuset (AllowedCPUs, partitions) and io need a one-time administrator drop-in, and cpuset partitions cannot be delegated at all.

### Cited Findings
Weights and nice
- `cpu.weight`: default 100, range [1, 10000]; `cpu.weight.nice`: default 0, range [-20, 19], an alternative interface to the same weight using nice values — [cgroup-v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)
- With group scheduling, the nice value "has an effect for scheduling decisions only relative to other threads in the same task group"; task groups come from cgroups, else autogroups. Each nice step is a factor of 1.25 in weight. Placing processes in non-root CPU cgroups "overrides the effect of autogrouping". man-pages 6.20, 8 Feb 2026 — [sched(7)](https://man7.org/linux/man-pages/man7/sched.7.html)
- systemd: `CPUWeight=` range 1-10000, kernel default 100 (added v232). If no unit in a slice has CPU settings, the cpu controller is not enabled for the children and "CPU resources would be further allocated using other mechanisms, e.g. based on nice levels"; systemd enables a controller for a unit's siblings only when some unit configures it — [systemd.resource-control](https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html)
- cgroup v1's cpu controller mapped nice levels and cgroup weights into one space, which broke when thread counts changed; v2 separates them (weights between cgroups, nice within) — [cgroup-v2, "Issues with v1"](https://docs.kernel.org/admin-guide/cgroup-v2.html)

Idle cgroups
- `cpu.idle` (default 0): 1 gives "the cgroup-level equivalent of SCHED_IDLE"; such a group reports weight 0 — [cgroup-v2](https://docs.kernel.org/admin-guide/cgroup-v2.html). Patch by Josh Don (Google), merged to tip Aug 2021; SCHED_IDLE groups get minimum weight plus special wakeup-preemption handling (non-idle siblings preempt them) and count toward treating a CPU as idle for placement — [lore](https://lore.kernel.org/lkml/20210608231132.32012-1-joshdon@google.com/), [v2 series](https://lore.kernel.org/all/YQwcIpnKq3TYYIIL@mtj.duckdns.org/T/)
- systemd exposes it as `CPUWeight=idle`: the cgroup "will get CPU resources only when there are no processes not marked in this way to execute in this cgroup or its siblings" — [systemd.resource-control](https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html)
- Per-task `SCHED_IDLE` is lower than nice +19 and ignores nice; `SCHED_BATCH` makes the scheduler "always assume that the thread is CPU-intensive" (small wakeup penalty) — [sched(7)](https://man7.org/linux/man-pages/man7/sched.7.html)

Quota
- `cpu.max` "$MAX $PERIOD", default "max 100000"; `cpu.max.burst` default 0. `cpu.stat` adds nr_periods, nr_throttled, throttled_usec, nr_bursts, burst_usec (fair-class tasks only; non-hierarchical); `cpu.stat.local` reports throttled_usec including throttling inherited from ancestors — [cgroup-v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)
- systemd: `CPUQuota=` (v213, percentage of one CPU), `CPUQuotaPeriodSec=` (v242, default 100 ms) — [systemd.resource-control](https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html)
- A child is throttled when its own quota or any ancestor's quota is exhausted; default slice handed to each CPU is 5 ms (`sched_cfs_bandwidth_slice_us`) — [sched-bwc](https://docs.kernel.org/scheduler/sched-bwc.html)
- Kernel 6.18 switched CFS bandwidth to a task-based throttle model: throttled tasks are dequeued when they return to user space instead of the whole run queue being frozen at once (Valentin Schneider, Aaron Lu; tip sched/core 3 Sep 2025; a 2 Dec 2025 list message confirms "arrived in 6.18"). This targets tasks being throttled while holding kernel locks — [tip-bot](https://lkml.iu.edu/hypermail/linux/kernel/2509.0/04201.html), [confirmation thread](https://lkml.iu.edu/hypermail/linux/kernel/2512.0/02104.html), [LWN](https://lwn.net/Articles/1016950)

uclamp, cpuset
- `cpu.uclamp.min` (default 0) and `cpu.uclamp.max` (default "max") clamp utilisation for frequency/placement decisions; they are hints to schedutil/EAS, not shares — [cgroup-v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)
- `cpuset.cpus` requests CPUs subject to the parent; `cpuset.cpus.partition` (member/root/isolated) "is owned by the parent cgroup and is not delegatable"; a local partition root needs a parent that is itself a valid partition root; `cpuset.cpus.exclusive` CPUs must not overlap siblings — [cgroup-v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)
- systemd `AllowedCPUs=` (v244), cgroup v2 only — [systemd.resource-control](https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html)

Delegation and rootless limits
- systemd's shipped `user@.service` has `Delegate=pids memory cpu` and `DelegateSubgroup=init.scope` (plus, in current main, `MemoryPressureWatch=skip`, `CPUPressureWatch=skip`, `IOPressureWatch=skip`). cpuset and io are not delegated by default — [user@.service.in](https://raw.githubusercontent.com/systemd/systemd/main/units/user%40.service.in)
- The user manager "will repeat the same logic" as the system manager and enable controllers for user units that have limits configured; `Delegate=` (v218) accepts cpu, cpuset, io, memory, pids; delegation to less privileged code "is only safe on the unified control group hierarchy" — [systemd.resource-control](https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html)
- Kernel containment: a delegatee can build sub-hierarchies and redistribute what it received, but cannot move processes in or out of its subtree (needs write access to cgroup.procs of source, destination and common ancestor) — [cgroup-v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)
- "No internal process" rule: a non-root cgroup with domain controllers enabled for children cannot itself hold processes — [cgroup-v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)
- Realtime caveat: "cgroup2 cpu controller doesn't yet support the (bandwidth) control of realtime processes"; with `CONFIG_RT_GROUP_SCHED` the cpu controller "can only be enabled when all RT processes are in the root cgroup" — [cgroup-v2](https://docs.kernel.org/admin-guide/cgroup-v2.html); Meta's guide repeats this and notes management software may have put RT processes in non-root cgroups at boot — [Meta cgroup2 CPU controller](https://facebookmicrosites.github.io/cgroup2/docs/cpu-controller.html)
- Threaded mode: cpu, cpuset, perf_event and pids are threaded controllers; switching a cgroup to "threaded" is one-way; cgroup.procs reads fail with EOPNOTSUPP there — [cgroup-v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)
- systemd 263 (in development, NEWS dated 11 Dec 2026): the user manager now sets `user.invocation_id`/`user.delegate` xattrs on its cgroups, places XDG-named units in `app-<AppID>.slice` by default, and reports per-unit PSI; `RestrictRealtime=yes` now also denies `sched_setattr()` "even when the call would only change non-realtime parameters". systemd 262 added `ActivatingConcurrencyMax=` on slices — [systemd NEWS](https://raw.githubusercontent.com/systemd/systemd/main/NEWS)

### Inferences
- In today's layout, nice 19 inside a per-job scope is inert against everything outside that scope once the cpu controller is enabled among the siblings; the effective knob is the slice's CPUWeight=20 against weight 100 (a 1:5 ratio under contention, shared by all leased jobs together), and the job's own scope weight against sibling job scopes. Nice only still matters between processes of the same job, or where the cpu controller is not enabled for a level.
- A weight-only design that is fully rootless on a stock distro: per-job scope with `CPUWeight=` proportional to requested cores, inside a jobs slice with a low weight or `CPUWeight=idle`. No administrator step is needed for cpu weights, quota, or reading `cpu.pressure`.
- Needs administrator one-time setup: a drop-in for `user@.service` adding `cpuset` (and `io`) to `Delegate=`; anything involving `cpuset.cpus.partition` (root-owned by definition); RT handling on `CONFIG_RT_GROUP_SCHED` kernels.
- `RestrictRealtime=yes` denying `sched_setattr()` in systemd 263 would also block EEVDF slice hints (section 3) for units that set it; relevant if jobs are launched as hardened services.
- `CPUWeight=idle` for the leased-jobs slice is the strongest rootless "never disturb interactive work" setting, but an idle group can be starved for long stretches under sustained foreground load, so it suits opportunistic work better than jobs with deadlines.

### Gaps
- Exact `cpu.weight` value that corresponds to nice 19 (kernel weight 15 against 1024, i.e. roughly cpu.weight 1-2): unverified arithmetic, no source fetched.
- Whether newer kernels (6.16+) let the v2 cpu controller coexist with RT group scheduling at run time: unverified.
- systemd 255-261 NEWS entries were not read (file too large for the fetch); only 262/263 items and per-setting "added in" notes are confirmed.
- First kernel with `cpu.idle` is very likely 5.15 (merge date Aug 2021) but no source states the release explicitly.

## 3. EEVDF (kernel 6.6+) versus CFS

### Takeaway
EEVDF keeps weight-proportional fairness (nice and cpu.weight mean the same share as before) but adds a principled latency dimension: a task with a shorter slice gets an earlier virtual deadline and runs sooner without getting more CPU. From 6.12 an unprivileged task can request its slice (100 us to 100 ms) with `sched_setattr()`, giving a rootless "interactive vs batch" hint that is independent of share.

### Cited Findings
- CFS had no way to express latency needs: nice changes share, not responsiveness; EEVDF (Peter Zijlstra, from a 1995 paper) picks, among tasks with non-negative lag, the one with the earliest virtual deadline (eligible time + slice); fair share is still scaled by nice. Zijlstra: "there's a bunch of wins and losses, but nothing that indicates a total fail." Jonathan Corbet, LWN, 9 Mar 2023 — [LWN 925371](https://lwn.net/Articles/925371/)
- EEVDF merged in 6.6. The follow-up series: sleeping tasks keep their lag (an ineligible sleeper stays queued via deferred/delayed dequeue until lag recovers, so short sleeps cannot launder negative lag); a waking task with an earlier deadline can preempt; a non-realtime task can set its slice via `sched_setattr()` `sched_runtime`, allowed range 100 us to 100 ms; too short a slice costs throughput. Corbet noted cgroup interaction was not yet investigated at that time. LWN, 11 Apr 2024 (indexed under 6.12) — [LWN 969062](https://lwn.net/Articles/969062/)
- Kernel doc: "tasks can request specific time slices using the new sched_setattr() system call", which lets latency-sensitive tasks with shorter slices be prioritised — [sched-eevdf](https://docs.kernel.org/scheduler/sched-eevdf.html)
- SCHED_BATCH and SCHED_IDLE semantics are unchanged in the man page (batch = assumed CPU-bound, mildly disfavoured on wakeup; idle = below nice 19) — [sched(7)](https://man7.org/linux/man-pages/man7/sched.7.html)

### Inferences
- For the proposal, EEVDF changes nothing about how much CPU a weight buys; it mainly improves how quickly a lightly loaded interactive task gets on CPU when build jobs saturate the machine, which weakens the case for hard caps as a responsiveness tool.
- Cheap rootless levers per job, in increasing strength: SCHED_BATCH for job processes (no wakeup preemption advantage), a long slice hint (e.g. tens of ms) for batch, `CPUWeight=idle`/`cpu.idle` for the whole job slice. Interactive agents could conversely request short slices.

### Gaps
- No measured desktop-under-build comparison of EEVDF vs CFS was found in this session.
- Which EEVDF follow-ups landed in which of 6.13-6.18 (lazy preemption, slice propagation through cgroup hierarchies) was not verified.
- sched(7) (man-pages 6.20) still documents `sched_runtime` only for SCHED_DEADLINE; the EEVDF usage is documented only in kernel docs/LWN.

## 4. sched_ext (kernel 6.12+)

### Takeaway
sched_ext is mainline since 6.12 and has desktop-oriented schedulers (scx_lavd, scx_bpfland) with credible interactivity results for gaming, but loading one needs root and it replaces the scheduler for the whole machine, so it is an optional administrator-level tuning, not something a rootless per-user scheduler can depend on.

### Cited Findings
- LPC 2024 report (Corbet, LWN, 26 Sep 2024): sched_ext slated for 6.12 with basic cgroup support; scx_lavd (latency-criticality aware, gaming, Steam Deck, "autopilot" mode by utilisation, handles big/little cores) gives higher frame rates and fewer stutters than EEVDF at slightly less power; scx_bpfland targets minimal response time on personal machines ("promising"); scx_rustland does decisions in user space; scx_rusty balances load on complex topologies; scx_layered is Meta's partitioning scheduler "deployed on over a million machines". Tejun Heo called sched_ext early in development; distro support listed: CachyOS, Arch, Ubuntu, Fedora, Nix, openSUSE (a commenter disputed Fedora) — [LWN 991205](https://lwn.net/Articles/991205/)
- cgroup integration: `cpu.weight` callback since the 2024 cgroup support patches; `cpu.max`/`cpu.max.burst` support via `sched_ext_ops.cgroup_set_bandwidth()` merged for 6.17 — [6.17 merge](https://code.googlesource.com/linux/torvalds/linux/+/6a68cec16b647791d448102376a7eec2820e874f%5E1..6a68cec16b647791d448102376a7eec2820e874f), [patch](https://lists.openwall.net/linux-kernel/2025/06/14/58)
- scx_flatcg is the in-tree example that implements hierarchical weight-based cgroup CPU control by flattening the hierarchy — [scx_flatcg source](https://sources.debian.org/src/linux/6.12.8-1/tools/sched_ext/scx_flatcg.bpf.c)
- scx_lavd lists cgroup v2 `cpu.max` support in an April 2026 Igalia OSPM deck — [Igalia slides](https://www.igalia.com/downloads/slides/scx_lavd-ospm2026.pdf)
- Igalia tests on 6.9-rc1: scx_lavd equal or better than EEVDF on average FPS and 1% lows (Phoronix, Apr 2024) — [Phoronix](https://phoronix.com/news/LAVD-Scheduler-Linux-Gaming)
- Availability: Arch has `scx-scheds` in the official extra repo — [Arch](https://archlinux.org/packages/extra/x86_64/scx-scheds/); CachyOS ships it with a GUI manager and profiles (Gaming, Power save, Low latency) — [CachyOS wiki](https://wiki.cachyos.org/configuration/sched-ext/); Fedora has official packages for individual schedulers (e.g. `scx_layered` for Fedora 44, `scx_c_schedulers`) alongside third-party COPRs — [Fedora packages](https://packages.fedoraproject.org/pkgs/rust-scx_layered/scx_layered), [COPR](https://copr.fedorainfracloud.org/coprs/sirlucjan/scx-scheds-cargo)

### Inferences
- A sched_ext scheduler that honours `cpu.weight` (and from 6.17, `cpu.max`) would keep agent-coord's cgroup settings meaningful, but behaviour differs per scheduler; a scheduler that ignores cgroup weights would silently void the design. agent-coord should treat a loaded scx scheduler as an environment fact to detect (`/sys/kernel/sched_ext/`), not a mechanism to rely on.
- The evidence for desktop benefit is about games and frame times, not about build-load responsiveness with correct cgroup weights already in place.

### Gaps
- No kernel-compile or "desktop under make -j" benchmark for scx_lavd/scx_bpfland against EEVDF found (searched Phoronix and LWN).
- Ubuntu 25.10/26.04 official packaging: not confirmed (only a 2024 PPA reference found).
- Which scx schedulers honour cpu.weight hierarchically as of late 2026 (beyond scx_flatcg and scx_lavd's stated cpu.max support): not verified.
- Root requirement for loading BPF struct_ops schedulers is standard but I did not fetch a source stating it.

## 5. Google Borg/Autopilot, Kubernetes VPA, and "throttling as a signal"

### Takeaway
Large fleets do not ask users for accurate CPU numbers; they learn them from usage history with decaying statistics and a safety margin, and they overcommit. The directly reusable pattern is the VPA recommender: a decaying histogram of usage, a high percentile as target, a margin on top, and bounds.

### Cited Findings
- Autopilot (Rzadca, Findeisen, Swiderski, Zych, Broniek, Kusmierek, Nowak, Strack, Witusowski, Hand, Wilkes; EuroSys 2020): operators set limits too high because exceeding them gets a job throttled or killed; Autopilot adjusts task count and per-task CPU/memory limits from historical data using ML plus tuned heuristics; autopiloted jobs have 23% slack vs 46% for manually managed jobs; jobs severely affected by OOM drop by a factor of 10; over 48% of fleet-wide usage was autopiloted — [Google Research](https://research.google/pubs/autopilot-workload-autoscaling-at-google-scale/)
- Kubernetes VPA recommender defaults: target CPU percentile 0.9; lower bound 0.5; upper bound 0.95; `recommendation-margin-fraction` 0.15; CPU histogram decay half-life 24 h; confidence interval 24 h; history length 8 d; minimum CPU recommendation 25 millicores; OOM bump-up ratio 1.2; memory uses peaks over 8 x 24 h aggregation intervals — [VPA flags](https://github.com/kubernetes/autoscaler/blob/master/vertical-pod-autoscaler/docs/flags.md)
- Go 1.25 is one example of a runtime that reads limits but not requests: "If a Go process is running inside a container with a CPU limit, GOMAXPROCS will default to the CPU limit if it is less than the core count", rounded up, re-checked periodically; disabled if GOMAXPROCS is set explicitly — [Go blog](https://go.dev/blog/container-aware-gomaxprocs)
- Throttling counters are the standard "limit too low" signal in Kubernetes monitoring (throttled time, throttled periods vs latency) — [Datadog](https://www.datadoghq.com/blog/kubernetes-cpu-requests-limits/); Indeed's advice is "monitor your throttled percentage" — [Indeed part 2](https://engineering.indeedblog.com/blog/2019/12/cpu-throttling-regression-fix/)

### Inferences
- agent-coord already learns sizes per label (`history --peaks`). The VPA shape (P90 of a decaying histogram + 15% margin, bounded by P50/P95) is a ready-made recipe for turning observed CPU use per label into a weight and into a parallelism hint, instead of a user-declared hard core count.
- With weights instead of quotas, `nr_throttled` disappears as a signal; the replacement "job is being squeezed" signal is the job cgroup's `cpu.pressure` (section 6), which also reflects quota throttling if any cap remains.

### Gaps
- Autopilot's exact recommender formulas (moving-window half-lives, which percentile for batch vs serving CPU) and Borg's overcommit/"CPU is compressible, throttle batch first" policy (Borg, EuroSys 2015): from memory only, not re-fetched; unverified here.
- Meta's fleet practice on CPU overcommit: only the Laser cpu.weight case (section 6) was confirmed.

## 6. PSI for CPU: semantics, throttling, thresholds, use for admission and load shedding

### Takeaway
CPU "some" is the share of wall time in which at least one runnable task was waiting for a CPU, which is a latency signal, not a utilisation signal. Since 2020 a cgroup's cpu.pressure includes time lost to cpu.max throttling and to competing cgroups. Unprivileged processes can read and poll it. Published sources give no canonical CPU threshold; the nearest defaults are systemd's 200 ms per 2 s window (10%) and Android lmkd's 70 ms/s partial stall for memory.

### Cited Findings
- "some": "the share of time in which at least some tasks are stalled on a given resource"; "full": all non-idle tasks stalled simultaneously. "CPU full is undefined at the system level, but has been reported since 5.13" (zero for compatibility). avg10/avg60/avg300 plus cumulative `total` in microseconds — [psi.rst](https://docs.kernel.org/accounting/psi.html)
- Triggers: window 500 ms to 10 s; "Unprivileged users can also create monitors, with the only limitation that the window size must be a multiple of 2s"; notifications at most once per window; per-cgroup `cpu.pressure` works the same way — [psi.rst](https://docs.kernel.org/accounting/psi.html)
- Quota is counted: Johannes Weiner's 2020 patch "psi: Fix cpu.pressure for cpu.max and competing cgroups" redefined CPU pressure as runnable tasks exceeding on-CPU tasks, so a single `stress -c 1` under a 50% quota shows about 50% pressure; before that, visibly throttled services read near zero — [lore thread](https://lore.kernel.org/lkml/20200210180431.GB1588@cmpxchg.org/T/), [patch](https://lkml.org/lkml/2020/3/20/382)
- 2021 `PSI_CPU_FULL`: at cgroup level, full means all non-idle tasks in the cgroup are delayed on CPU "either by other cgroups or by throttling under cpu.max"; wording still in 6.18 source — [tip-bot](https://lore.kernel.org/lkml/161484895253.398.14987019739451674581.tip-bot2@tip-bot2/), [psi.c 6.18](https://sources.debian.org/src/linux/6.18.5-1/kernel/sched/psi.c)
- `cgroup.pressure` (default 1) lets PSI accounting be switched off per cgroup because aggregation in deep hierarchies has a cost; `irq.pressure` also exists — [cgroup-v2](https://docs.kernel.org/admin-guide/cgroup-v2.html). PSI needs kernel 4.20+; some distributions ship it disabled and need `psi=1` on the kernel command line (a root/boot-time step) — [Meta PSI overview](https://facebookmicrosites.github.io/psi/docs/overview)
- Meta: "`some` is indicative of added latency due to lack of resources"; "A high `full` number indicates a loss of overall throughput"; metrics "are cheap to read"; uses include oomd and load shedding. The kernel doc itself (Weiner) names "load shedding, migrating jobs to other systems or data centers, or strategically pausing or killing low priority or restartable batch jobs" as intended uses. No numeric CPU thresholds are published in either — [Meta PSI overview](https://facebookmicrosites.github.io/psi/docs/overview), [psi.rst](https://docs.kernel.org/accounting/psi.html)
- Meta fbtax2 case: workload.slice prioritised over system.slice; system.slice memory `full` pressure spiked to 50% while workload.slice stayed under 10% and throughput held at 500-600 rps. Laser case: per-instance CPU set with cpu.weight, not cpu.max — [Meta pressure metrics](https://facebookmicrosites.github.io/cgroup2/docs/pressure-metrics.html), [Meta CPU controller](https://facebookmicrosites.github.io/cgroup2/docs/cpu-controller.html)
- resctl-demo (Tejun Heo, announced 15 Oct 2020) packages what Facebook learned deploying cgroup2, PSI and oomd — [LKML](https://lkml.iu.edu/hypermail/linux/kernel/2010.1/07699.html)
- systemd: `MemoryPressureWatch=`/`MemoryPressureThresholdSec=` (v254, default 200 ms per 2 s window); `CPUPressureWatch=`/`CPUPressureThresholdSec=` and `IOPressureWatch=`/`IOPressureThresholdSec=` (added in v261, default 200 ms per 2 s; auto mode turns CPU pressure monitoring on when CPUWeight= or CPUQuota= is set). systemd-oomd acts on memory pressure and swap only (`ManagedOOMMemoryPressure=`, v247; duration override v257) — [systemd.resource-control](https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html)
- Android lmkd (memory): `ro.lmk.psi_partial_stall_ms` default 70 ms (200 ms on low-RAM devices), `ro.lmk.psi_complete_stall_ms` default 700 ms, evaluated per 1 s window — [AOSP lmkd docs](https://source.android.com/docs/core/perf/lmkd), [defaults commit](https://gitlab.e.foundation/e/os/android_system_core/-/commit/19d1d9fc3c252cd05b1f413212d0d116dc81e297)
- Desktop experience with PSI as a trigger: "PSI is inherently slow (>10 s)" but "good at identifying thrashing workloads" (Benjamin Berg, Red Hat, LPC, 25 Aug 2020, about memory) — [LPC slides](https://lpc.events/event/7/contributions/649/attachments/546/965/2020-lpc-resource-management.pdf)

### Inferences
- CPU `some` on a workstation rises as soon as runnable tasks exceed cores, including when the waiting task is a low-weight batch job. System-wide `/proc/pressure/cpu` therefore reads high whenever leased jobs oversubscribe, even if interactive work is unaffected. A useful gate must read pressure of the cgroup it wants to protect (the interactive/agent slice, or `app.slice`/`session.slice`) and, separately, of the jobs slice to measure how squeezed the jobs are.
- A PSI admission gate is rootless: read `cpu.pressure` in the user's own delegated cgroups, or poll with a trigger whose window is a multiple of 2 s. Reaction time is therefore seconds, not milliseconds; avg10 is the fastest averaged value and `total` deltas allow custom shorter sampling.
- Candidate starting thresholds, by analogy only: admit new jobs while protected-slice CPU some stays below about 10% over 2 s windows (systemd's default); treat the jobs slice's own `some`/`full` as a queueing indicator (if jobs are already stalled most of the time, adding more only adds contention). These need local measurement.
- If any cpu.max remains on jobs, their cpu.pressure will include throttling time, so "pressure" would be self-inflicted by the cap and must not be read as machine saturation.
- Because `CPUPressureWatch=` auto-enables for units with CPUWeight=/CPUQuota= from systemd 261, job processes on new systems may receive `$CPU_PRESSURE_WATCH`-style environment; harmless, but explains new env/fds.

### Gaps
- No Meta/Facebook source with numeric CPU PSI thresholds or a documented "PSI-based admission control" design for CPU was found; the published material is memory-centred (oomd, senpai). Not confirmed: senpai, oomd CPU plugins.
- Kernel release in which unprivileged 2 s polling arrived (recollection: about 6.5): unverified.
- systemd-oomd default limits (commonly quoted 60% for 30 s, swap 90%) were seen only in a third-party blog, not verified against oomd.conf(5).
- Exact kernel releases of the 2020 cpu.max fix (about 5.7) and PSI_CPU_FULL (5.13 per psi.rst) were not cross-checked beyond the cited text.

## 7. Desktop responsiveness under build load: what distributions and desktops do

### Takeaway
The desktop consensus is weights and slices, never quotas: put each application in its own cgroup under `app.slice`, keep the compositor in `session.slice`, push indexers and backups to `background.slice`, and boost the active user's weights. No project in this survey caps builds with cpu.max to protect the desktop.

### Cited Findings
- systemd user-slice convention (v247): `session.slice` for essential session services where "latency affects interactivity" (display server, D-Bus, portals); `app.slice` default for user services and interactively launched apps; `background.slice` for "low-priority background tasks" such as indexing and backups. systemd assigns no default weights to them — [systemd.special](https://www.freedesktop.org/software/systemd/man/latest/systemd.special.html)
- GNOME/Fedora (Benjamin Berg, LPC 2020): goals are treat users equally, treat applications equally, keep the desktop responsive; VTE/gnome-terminal creates a scope per tab; uresourced enables the CPU and IO controllers for applications, sets `CPUWeight=500, IOWeight=500` for the active user and reserves 250 MiB `memory.low` (capped at 10% of RAM) forwarded to session.slice — [LPC slides](https://lpc.events/event/7/contributions/649/attachments/546/965/2020-lpc-resource-management.pdf); Fedora change proposal — [Fedora wiki](https://www.fedoraproject.org/wiki/Changes/Reserve_resources_for_active_user_WS)
- uresourced is still shipped in 2026 and still pushes CPUWeight/IOWeight to app scopes: Fedora bug 2559321 (uresourced 0.5.4, systemd 259.10, Fedora 44) reports `systemd --user` at about 90% CPU because uresourced keeps re-sending weights when scopes carry `ManagedOOMPreference` drop-ins; workaround is masking uresourced (losing the app CPU/IO boost) — [RH bugzilla 2559321](https://bugzilla.redhat.com/show_bug.cgi?id=2559321)
- KDE: Plasma 5.19 spawns every application in its own cgroup under app.slice (scopes named `app-org.kde.gwenview-<id>.scope`); David Edmundson: "A modern sysadmin doesn't deal in processes, but cgroups"; he demonstrated a foreground-window weight booster — [Edmundson blog](https://blog.davidedmundson.co.uk/blog/modern-process-management-on-the-desktop/), [LWN 834329](https://lwn.net/Articles/834329)
- Autogroup (2.6.38, on by default where `CONFIG_SCHED_AUTOGROUP`): one task group per session (setsid), so a ten-process build and a video player on one CPU each get 50% rather than the player getting about 9%. It is overridden once processes sit in non-root CPU cgroups, and it makes plain `nice` effective only within the session — [sched(7)](https://man7.org/linux/man-pages/man7/sched.7.html)
- systemd warns not to confuse cpu-controller distribution with the kernel's session-id autogrouping — [systemd.resource-control](https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html)

### Inferences
- On a systemd desktop where the cpu controller is enabled under `user@.service` (uresourced, or agent-coord itself setting CPUWeight on any unit), autogroup no longer applies and terminals/builds/agents compete by cgroup weight per scope/slice. agent-coord enabling the cpu controller therefore changes how unleased terminal work is shared too: each sibling unit under the same parent gets weight 100 by default regardless of how many processes it holds.
- Conforming to the convention means leased jobs belong under `background.slice` (or a child slice of it) with a low or idle weight, and agent CLIs under `app.slice`; that composes with uresourced and desktop boosters instead of fighting them.
- Per-scope weights naturally solve the "make -j64 vs one interactive process" problem the way autogroup did, without a quota.

### Gaps
- No controlled measurements (input latency, frame drops) of app.slice/background.slice weighting under build load were found; the evidence is design documents and demos.
- ananicy-cpp and GameMode: not researched in this session (no sources fetched); known in general as per-process renice/ionice/sched-policy rule daemons, unverified here.
- Whether current GNOME (47-49) and Plasma 6 launch apps as scopes or transient services by default: not verified.
- Current default weights shipped by uresourced 0.5.x: only the 2020 values (500/500) are sourced.

## 8. Pitfalls of removing hard caps, and of keeping them

### Takeaway
Removing cpu.max makes the system work-conserving and removes throttling stalls, but it also removes the only signal that tells runtimes to limit their thread count and the only bound on memory-bandwidth/cache interference, so parallelism hints and a pressure gate must replace it. Keeping caps wastes idle cores and adds throttle-induced tail latency.

### Cited Findings
Keeping caps
- A quota throttles even with idle CPUs: "CPU limits can throttle your application even when there are spare CPU cycles" — [Datadog](https://www.datadoghq.com/blog/kubernetes-cpu-requests-limits/); worked example: a 26 ms request throttled for 40 ms takes 66 ms — [arXiv 2510.10747](https://arxiv.org/html/2510.10747v1)
- Multi-threaded programs burn a quota quickly across many cores and then stall the whole group until the next period; the effect scaled with core count in the 4.18-5.3 bug and after the fix a group can still be descheduled for the remainder of each 100 ms period — [Indeed part 2](https://engineering.indeedblog.com/blog/2019/12/cpu-throttling-regression-fix/)
- Before 6.18 a task could be throttled while holding kernel resources; the task-based throttle model defers throttling to return-to-user — [tip-bot](https://lkml.iu.edu/hypermail/linux/kernel/2509.0/04201.html)
- Quota-enforced workloads move between cores as they are throttled, hurting cache affinity — [kubernetes.io](https://kubernetes.io/docs/tasks/administer-cluster/cpu-management-policies/)
- `cpu.max.burst` softens this by borrowing against future underrun "at the cost of increased interference" — [sched-bwc](https://docs.kernel.org/scheduler/sched-bwc.html)

Removing caps
- Runtimes size thread pools from the quota, not from weights: Go 1.25+ sets GOMAXPROCS from the cgroup CPU limit and ignores requests/weights; without a limit it uses the core count — [Go blog](https://go.dev/blog/container-aware-gomaxprocs)
- Weights give no isolation from memory-bandwidth or cache contention; the 2025 paper concedes limits (or hardware CAT/MBA) may still be needed for bursty batch jobs because "setting the lowest request or SCHED_IDLE may not be enough" — [arXiv 2510.10747](https://arxiv.org/html/2510.10747v1)
- Benchmark and capacity-test consistency is the main retained use of limits; pinning needs integer CPUs — [Datadog](https://www.datadoghq.com/blog/kubernetes-cpu-requests-limits/), [arXiv 2510.10747](https://arxiv.org/html/2510.10747v1)
- CPU pressure only says that tasks waited; on an oversubscribed weight-shared machine `some` is high by construction — [psi.rst](https://docs.kernel.org/accounting/psi.html)

### Inferences
- Thread explosion is the main new risk: today a job leased 2 cores sees `cpu.max` = 200% and Go/JVM/Rust-style runtimes size themselves to 2; with weights only, every job sees all 8-12 cores and N concurrent jobs spawn N x cores runnable threads. Mitigation without a cap: export the lease size as parallelism hints (`COMPUTE_LEASE_CORES` already exists; also GOMAXPROCS, `-j`, `NPROC`-style variables, RAYON/OMP thread counts). An alternative that keeps runtime auto-detection but stays mostly work-conserving is a generous cap (e.g. 2-3x the lease or all cores) plus weights.
- Timing-sensitive tests and benchmarks should keep an explicit isolation mode (existing `--exclusive-lock`/headroom); weights make run time depend on neighbours, a cap alone does not fix that either, and true isolation needs cpuset, which needs an administrator-enabled delegation.
- Memory, not CPU, remains the resource that needs hard admission: CPU is compressible and degrades gracefully under weights, memory does not. A PSI gate for CPU can be lenient; the queue's real job becomes memory headroom.
- Replacing FIFO queue + quota with weights + PSI gate trades predictable per-job speed for higher throughput and no idle waste; the failure mode moves from "job waits in queue while cores idle" to "many jobs all run slowly", so a ceiling on concurrent jobs (or on total requested cores as a multiple of real cores) is still needed alongside the pressure gate.
- SMT: weights do not distinguish a sibling hyperthread from a real core; oversubscription beyond physical cores gives diminishing returns for builds.

### Gaps
- No measurements of build/test throughput with weights vs quotas on an 8-12 core workstation were found; the quantitative evidence is from microservice latency studies.
- Rust `available_parallelism`, JVM and `nproc` behaviour with respect to cgroup quota vs weights was not sourced in this session (Go only).
- Memory-bandwidth/LLC contention magnitude for concurrent compilers on desktop CPUs: no source.
