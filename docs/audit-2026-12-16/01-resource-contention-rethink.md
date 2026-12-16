# Lease sizing, and whether leases are the right frame

Audit date 2026-12-16. Based on the job history of all three machines, not on the code alone.

Revised the same day after the literature review in
[report 06](06-research-state-of-the-art.md). What changed is listed under
[Revisions after the research](#revisions-after-the-research); the measurements did not.

## Answer

1. **Sizing is the main problem on the Mac and a minor one on Linux.** On the Mac, 72% of
   the time jobs spent waiting for cores would not have happened if each job had been
   counted at what it really used. On the two Linux machines that figure is 14–17%: when a
   job waits there, the machine really is full.
2. **Leases govern a minority of the load.** Since the last boot (5 days), leased jobs burned
   31% of all CPU time on the big Linux machine and 14% on the small one. The rest ran
   outside the queue. When a job is told to wait for cores, about 4 cores on each Linux
   machine (7 of 10 on the Mac) are busy with work that no lease accounts for.
3. **The polite work is treated worst.** A leased job waits in line, then runs
   under a hard CPU cap, in a slice with CPU weight 20. Unleased work starts at once with
   weight 100 and no cap. The system delays and throttles exactly the jobs that cooperate
   with it. (Leased jobs also run at nice 19, but nice only ranks tasks inside one cgroup,
   so it adds nothing here.)
4. **The queue lands on short jobs.** On the big machine, jobs shorter than 2 minutes are 59%
   of jobs and 8% of run time, but carry 44% of all waiting. A job under 30 seconds takes on
   average 17 times its own run time to complete.
5. **Memory is not the constraint.** It causes about a fifth of the waiting that cores do,
   memory pressure is near zero, and memory kills are rare.

So: fix the sizing defects below, because they are cheap and they are most of the Mac's
problem. But the larger gain is to stop treating CPU as something to reserve. Running jobs
should divide CPU by weight, with no hard cap. Whether a job may start should depend on
measured headroom and on how long the job is expected to run, not on declared cores. The
recommended design is in [A different frame](#a-different-frame).

## Data

| | Mac | Big Linux | Small Linux |
|---|---|---|---|
| Cores / RAM for leases | 10 / 28 G | 12 / 58.7 G | 8 / 26.7 G |
| History span | 6 days | 39 days | 39 days |
| Jobs run | 923 | 20,461 | 10,237 |
| Run hours | 42 | 1,850 | 1,051 |
| Wait hours | 7 | 918 | 249 |
| Jobs that waited over 5 s | 20% | 49% | 29% |
| Jobs that waited longer than they ran | 111 | 5,539 | 1,503 |

Sources: `history.jsonl` and its rotations (lease events), `jobs/2026-12.jsonl` (per-job
cgroup telemetry, December only: exact CPU seconds, memory peak, pressure), `learned.json`,
`messages.jsonl`, and one reading of cumulative cgroup CPU counters on each Linux machine.
The scripts are in `analysis/`; they read copies of those files from a scratch directory and
are kept for the method, not as a tool.

## What the data shows

### 1. Most CPU is spent outside leases

Cumulative CPU time per cgroup since boot (119 hours), read from `cpu.stat`:

| | Big Linux | Small Linux |
|---|---|---|
| All CPU used on the machine | 684 core-h | 354 core-h |
| `leases.slice` (leased jobs) | 215 (31%) | 49 (14%) |
| `agents.slice` (agent CLIs under the RAM ceiling) | 19 (3%) | 0 |
| The terminal service that hosts the agents | 78 | 64 |
| Everything else in the user's sessions | about 370 | about 240 |

Two things follow.

- `agents.slice` is almost unused. It held no processes on either machine when sampled. The
  agent CLIs run inside the terminal's own service instead, so the RAM ceiling and the
  penalty tiers, which act on `agents.slice`, do not reach them. That service's memory peak
  on the big machine was 46 G of 62 G. The instruction to run `agent --adopt` at session
  start is evidently not being followed.
- Process listings at sampling time showed unleased `python` and `node` processes at 50–130%
  CPU each at nice 0, beside leased ones at nice 19. This is by design: the agents'
  instructions say ordinary tests and builds need no lease.

### 2. When jobs wait, the machine is full, but not with leased work

Each `waiting` event records the measured free cores. Joined to what the running leases were
using at that moment:

| At the moment a job is told to wait for cores | Mac | Big Linux | Small Linux |
|---|---|---|---|
| Free cores (median) | 2.6 | 0.8 | 1.0 |
| Cores the job asked for (median) | 4 | 4 | 2 |
| Cores leased jobs were really using (median) | 0.1 | 7.0 | 3.4 |
| Cores reserved by leases (median) | 4.0 | 12.0 | 8.0 |
| Busy cores not explained by leased use (median) | 7.2 | 3.8 | 3.9 |

The last row is unleased work, plus short bursts and the first-minute claim of new leases;
the history does not record them separately (see [Gaps](#gaps-in-the-data)). It agrees with
the live `status` output, which showed 3.5 cores of "work not leased" on the big machine and
8 of 8 on the small one with nothing leased at all.

On the big machine, at least one job was waiting for cores 28% of the time (64 hours in 9.5
days). In 77% of those minutes leased jobs were using under three-quarters of the machine.

### 3. How much waiting would correct sizing remove?

For each job that waited for cores, compare the free cores at its first wait with what the
job turned out to use:

| Share of core-wait hours | Mac | Big Linux | Small Linux |
|---|---|---|---|
| Job would have fitted at its measured peak | 72% | 17% | 14% |
| Would have fitted at its average use only | 10% | 8% | 10% |
| No room even at its real use | 17% | 75% | 76% |

This is an upper bound taken at one moment per job, not a replay. It is enough to show the
two regimes: the Mac waits because of sizes; Linux waits because it is full.

How well jobs use what they reserve, December telemetry:

| | Mac | Big Linux | Small Linux |
|---|---|---|---|
| CPU used / CPU reserved (core-hours) | 9% | 57% | 61% |
| Memory peak / memory reserved (GiB-hours) | 42% | 65% | 49% |
| Median memory peak / request | 0.09 | 0.34 | 0.12 |
| Median peak cores / request, jobs over 30 s | 0.25 | 0.90 | 0.78 |
| Most common request | 4 cores, 4 G (56%) | 4 cores, 9 G (23%) | 2 cores, 4 G (38%) |

The Mac's agents copy one size onto everything. The Linux agents size CPU reasonably and
their jobs run at their cap.

### 4. Short runs teach the size learner the wrong thing

`endedCPUSample` (`sizing.go:231`) records a run shorter than 30 seconds at its full
requested size, on the reasoning that a short run never reaches its smoothed peak. Short
runs are the commonest kind:

| | Mac | Big Linux | Small Linux |
|---|---|---|---|
| Jobs under 30 s | 64% | 34% | 47% |
| Their real average cores (median) | 0.05 | 1.03 | 0.90 |
| What the learner stores | the request (mostly 4) | the request | the request |

On the Mac, 463 of 755 successful runs were stored at full size. The exact figure is
available: the job record already holds cgroup CPU seconds (`cu` + `cs`) on Linux, and the
process-tree CPU time on macOS.

### 5. Label history is thinner than it looks

A learned CPU claim needs 5 successful runs of the label. In the last 10 days the share of
job starts whose label had that many was 74% on the big machine, 39% on the small one and
17% on the Mac. `learned.json` holds about 4,700 labels on each Linux machine, of which 2%
have 5 CPU samples; the rest are one-off names. The trend is good on the big machine (2,240
distinct labels for 2,827 jobs in the first week, 355 for 3,744 in the last), and the
opposite on the small one (1,304 labels for 1,766 jobs last week).

### 6. The queue falls on short jobs

Big Linux, last 21 days:

| Run length | Jobs | Run hours | Wait hours | Mean wait | Mean (wait + run) / run |
|---|---|---|---|---|---|
| Under 30 s | 5,032 (34%) | 17 | 120 | 86 s | 17.1 |
| 30 s to 2 min | 3,599 (25%) | 63 | 121 | 121 s | 3.3 |
| 2 to 10 min | 4,785 (33%) | 374 | 211 | 159 s | 1.7 |
| 10 to 60 min | 1,147 (8%) | 347 | 87 | 273 s | 1.3 |
| Over 1 h | 59 | 201 | 14 | 869 s | 1.2 |

A run-time estimate from history exists for 75% of jobs there. It is rough as a number
(within a factor of two for half of them) but reliable as a class: of jobs predicted to take
under 2 minutes, 88% did, and 1.9% took over 10 minutes (Mac 98% and 0.3%; small Linux 92%
and 0.5%). Those predicted-short jobs carried 125 wait-hours on the big machine.

The existing "tiny pass" lets a request of at most 1 core and 1 GiB through. Almost no
request is that small, because agents ask for 2 to 4 cores whatever the job is.

### 7. Jobs do not see their cap

On Linux the median job peaks at 90% of its requested cores, and a quarter of jobs over 30
seconds spent more than 25% of their time with threads waiting for CPU inside their own
cgroup (16% spent more than half). A lease tells its job the core count only through
`COMPUTE_LEASE_CORES`; a test runner that asks the system how many CPUs there are still
hears 12. So a job capped at 2 cores can start 12 workers. `AllowedCPUs` is set only for
timing leases when cpuset is delegated.

Failure rate did not rise with CPU pressure in this data (7%, 3%, 4%, 7% across pressure
bands on the big machine). That is a correlation across different jobs, so it does not show
contention is harmless, only that the history gives no sign that it breaks jobs.

### 8. Memory

| December | Big Linux | Small Linux |
|---|---|---|
| Wait hours for cores | 156 | 38 |
| Wait hours for memory (size or pressure) | 45 | 4 |
| Jobs killed for memory | 17 of 7,871 | 3 of 4,151 |
| Memory pressure in job cgroups, 90th percentile | 2.2% | 1.3% |

Memory admission is doing its job at low cost. Requests are two to three times the peak,
but the measured-use rule already admits past them.

### 9. Trends on the big machine

| Week of | Jobs | Wait / run | Waited | Failed | Elastic |
|---|---|---|---|---|---|
| 11-07 | 2,827 | 0.40 | 44% | 37% | 0% |
| 11-21 | 1,437 | 0.53 | 58% | 30% | 0% |
| 11-28 | 4,222 | 0.54 | 63% | 14% | 0% |
| 12-05 | 6,173 | 0.63 | 52% | 10% | 1% |
| 12-12 | 3,744 | 0.50 | 36% | 8% | 51% |

Waiting grew with volume until elastic leases were adopted. In the last 10 days elastic
leases waited 31% of the time (mean 61 s) against 49% (mean 133 s) for fixed ones. The two
groups run different jobs, so this is suggestive, not a measurement of the feature. Under
contention every elastic lease sits at its minimum, which is the behaviour of weight-based
sharing reached by a longer road.

Also on the big machine: 1,240 requests were cancelled by `--max-wait`, most of them at once
because the estimated start was already too far away, and 1,885 of 22,915 requests (8%)
were cancelled in all. What the agent did next is not recorded.

### 10. Messages

Of the messages kept, the service wrote 95% on the Mac and 95% on the big machine, mostly
"X has waited N min". An earlier fleet snapshot showed 180 of 200 unread.

## A different frame

### What the lease model assumes

Leases with a queue come from batch computing. Compare its assumptions with these machines:

| Batch scheduling assumes | Here |
|---|---|
| Jobs are long, so waiting is small beside running | Median job 18–60 s; a third under 30 s |
| Submitters know their sizes | Sizes are copied; the Mac's median job uses 9% of its memory request |
| All work goes through the queue | 14–31% of CPU does |
| The queue's order is the product | Agents give up, retry, or run it unleased |
| Utilisation is the goal | The goal is how long agents are blocked |

### CPU and memory are different problems

- **CPU is compressible.** Give two jobs half each and both finish, later. The kernel
  already shares CPU by weight between cgroups, continuously, without a queue, and never
  leaves a core idle while something wants it. A queue for CPU cannot add capacity on a full
  machine; it only chooses who is delayed, and first-come order with reservations delays
  short jobs most (table 6). With job lengths this uneven, sharing beats queueing on average
  completion time by a wide margin: it is why a 20-second job should not sit behind a
  40-minute one.
- **Memory is not compressible.** Over-admit and something is killed or the machine swaps.
  Memory needs admission, and the current rules handle it well.
- **A few jobs need a guarantee**, not a share: timing runs, benchmarks, flake reproduction.
  These need reservation, and already have it (`--exclusive-lock`, `--headroom`).

### What contention needs preventing

1. Running out of memory. Handled; keep it.
2. The desktop and the agent CLIs becoming unresponsive. A weight question, not a queue
   question.
3. Thread explosion: N jobs each starting one worker per machine core. Fix by making each
   job see its share.
4. Timing-sensitive runs being disturbed. Reservation, for those runs only.

None of these needs ordinary CPU-bound jobs to wait in line.

### Proposed model: three tiers

**Tier 0: everything is governed, without opting in.** Every agent and everything it starts
runs in a cgroup of its own with a CPU weight and inside the RAM ceiling. Fairness is then
between agents, not between threads: an agent running a 12-worker test suite gets the same
share as one running a single compiler. This needs the agent CLIs to be in the tree, which
today they are not. Make the terminal start them through `agent-coord agent --`, or adopt
them from a session-start hook that runs a command, in place of a sentence in the
instructions.

**Tier 1: the default lease starts at once.** `agent-coord run --label X -- cmd` with no
sizes:
- Memory: admitted against the learned estimate (falling back to the project's, then a
  small default), as now.
- CPU while running: a weight and no hard quota, plus a thread-count hint (see step 7).
- CPU at start: a gate on measured headroom, not on declared cores. Jobs predicted short
  pass it, within a bounded share of the machine. Jobs predicted long are held while
  measured use, plus recent grants, plus the job's learned peak exceed a set fraction of
  the cores, and are released shortest-predicted first. A job that outruns its "short"
  prediction is reclassified as long: it keeps running, and counts against the long-job
  headroom from then on. Every hold has a maximum, after which the job starts anyway.
- The job still gets its private temp directory, its record, its memory cap, and its place
  in the report. A lease becomes mostly an accounting and memory-safety wrapper, which is
  why it can be the default for everything an agent runs.

**Tier 2: guaranteed leases.** `--cores N` fixed with a reservation, pinned CPUs and
headroom, for timing work. This is today's lease, kept for the jobs that need it.

On macOS there are no cgroups, so tier 1 keeps the sampled cap and a queue. There the gain
comes from sizing (steps 1 to 4 below), which the data says is most of the Mac's problem
anyway.

### What this is expected to change

- The 44% of waiting carried by jobs under 2 minutes on the big machine mostly disappears,
  since they no longer queue.
- Long jobs run somewhat slower while short ones pass, in exchange. Total work is unchanged.
- Unleased work loses its priority advantage, so there is no longer a reason to avoid
  leasing.
- Sizing stops mattering for CPU. It keeps mattering for memory, where it is learned.

## Steps, smallest first

Each step is useful alone. The first four are sizing fixes within the current model.

| # | Change | Evidence | Effort |
|---|---|---|---|
| 1 | Learn short runs from CPU seconds / run time instead of the request (`sizing.go:231`) | 34–64% of runs are stored at full size | Hours |
| 2 | Make sizes optional: `run --label X` uses the learned claim and memory estimate, then the project's, then a small default. Change `agents.md` to say "give a label; give sizes only when you know better" | 56% of Mac requests are one copied size | 1–2 days |
| 3 | Fall back sooner when a label is new: normalise labels (strip numbers and hashes) before the project fallback | 2% of stored labels have 5 samples | 1 day |
| 4 | Widen the tiny pass into a short-job pass: predicted run under 2 minutes by label history, any requested size, within a bounded total (say 25% of cores), with the age limit that finding 10 of the scheduler report asks for | Predicted-short is right 88–98% of the time; 125 wait-hours on the big machine | 2–3 days |
| 5 | Record a host sample each minute in the history: busy cores, leased use, `agents.slice` use, other use, pressure | The central number in this report had to be inferred | Half a day |
| 6 | Get agent CLIs into `agents.slice` by mechanism (terminal launcher or hook) and alert when agents are seen outside it | `agents.slice` empty on both machines | 1–2 days, plus the terminal side |
| 7 | Give each lease a truthful CPU count: set CPU affinity to its grant at start (needs no delegation), and export the usual thread variables. Check each common test runner honours it before relying on it | Peak at 90% of cap; a quarter of jobs CPU-starved inside their own cgroup | 2–3 days |
| 8 | Even out priorities: leased jobs at the same weight as unleased work, or unleased tool commands moved to low weight by the penalty tiers once step 6 makes those reach them | Leased slice weight 20; unleased 100 | 1 day |
| 9 | Tier 1 on Linux behind a flag: weight in place of `CPUQuota`, a measured-headroom gate for predicted-long jobs in place of fitting declared cores, for leases without a guarantee flag. Run it on one Linux machine for a week against the other | Sections 2, 6 and 9 | 1–2 weeks |
| 10 | A replay tool: feed `history.jsonl` to the admission code under a chosen policy and report wait and stretch. Makes every later policy change measurable before it ships | No policy change so far could be evaluated offline | 3–5 days |
| 11 | Report blocked time: total wait + run per agent and mean stretch by run length, in `report` and the TUI | Utilisation and efficiency columns do not show table 6 | 1 day |
| 12 | Quieter messages: one "has waited" per request with a later digest, and delivery through a hook, not a command the agent must remember | 95% of messages are from the service; most unread | 1 day |

Order: 1, 2 and 5 first (cheap, and 5 makes the rest measurable). Then 6 and 8, which fix
coverage. Then 4 and 7. Step 9 is the real change and should wait for 5 and 10 so its effect
can be measured.

## Revisions after the research

Report 06 tested this design against the literature and production practice. It supports
weights over quotas, the short-job pass, memory admission from learned sizes, and tier 2.
It changed five things here.

1. **Keep a gate at the start; do not rely on sharing alone.** The first version said "no
   CPU queue". One study of coding agents (a November 2026 preprint, evaluated by replay on
   a server) found that holding a command before it starts did not disturb the agent, while
   slowing commands mid-run performed about like plain overcommit. Queueing results agree
   that the damage comes from first-come order and low limits, not from having a gate.
   Tier 1 above now holds long jobs on measured headroom. Note that agent-coord's hold sits
   inside the wrapped command, so it counts against the agent's shell timeout: holds must
   be bounded and explained on stderr.
2. **Demote a job that outruns its prediction.** Priority by estimate has an unbounded
   worst case when a long job is labelled short. Added to tier 1 and to step 4.
3. **The quota was doing useful work.** Go 1.25+, Rust, Node 22.12+, the JVM and .NET size
   their worker pools from the cgroup quota and never from a weight. Remove the quota and
   those tools start one worker per machine core, which also raises memory peaks, so sizes
   learned under quotas will understate need. Step 7 therefore has to land with step 9, not
   after it, and it is larger than "set affinity": report 06 lists the variables to export
   and the tools that only a flag reaches.
4. **Pressure is a trip wire, not the main signal.** System-wide CPU pressure is high by
   construction on a weight-shared machine, and a job's own pressure includes throttling
   by its own cap, so the "quarter of jobs CPU-starved" figure in section 7 is partly
   self-inflicted. Gate on measured use; read pressure for the slice being protected.
5. **Nice 19 is not part of the penalty** (corrected in the answer above); step 8 is about
   the slice weight only.

It also added items outside the original twelve, now in `HANDOFF.md`: remove `MemoryHigh`
at 90% (kernel guidance since 2023 is that an unwatched `memory.high` stalls jobs); on
macOS make the utility QoS clamp the default and measure memory by physical footprint;
attach identical in-flight test runs to one result; and verify cgroup membership after
launch.

Nothing in the literature measures build and test jobs on an 8–12 core workstation, so
every threshold is a starting value. Report 06 ends with seven experiments; the first
three need no policy change.

## What not to do

- Do not add more precise CPU sizing on Linux. Three-quarters of the waiting there is not a
  sizing problem.
- Do not add a learned model for sizes or run times. The existing recent-run estimates are
  good enough as classes, which is all the short-job pass needs (and matches the decision
  recorded in issue #28, section 10).
- Do not extend fair share between projects until agents are inside the governed tree; it
  currently divides a third of the machine.

## Gaps in the data

- Unleased load is not recorded over time. "Busy cores not explained by leased use" is
  capacity minus measured free cores minus the leases' average use, so it also contains
  bursts above average and the first-minute claims of new leases. The cumulative cgroup
  counters and the live `status` lines support its size independently.
- The cgroup counters cover 5 days since boot; per-job telemetry covers 6–16 December; the
  Mac has 6 days of history. Cgroups that had already been removed are counted only in
  their parents, which is why two rows of the first table are approximate.
- The sizing counterfactual looks at one moment per job. A replay (step 10) would give a
  proper figure.
- Elastic versus fixed, and failure versus pressure, compare different jobs.
- Nothing here measures how often contention makes a timing-sensitive test fail. If that is
  common, more jobs belong in tier 2.
