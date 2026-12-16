# Handoff: work items from the 2026-12-16 audit

For an agent picking this up. Each item names the report section that holds the evidence
and the mechanism; read that section before starting. The status table says what has been
done since; the item tables below are as first written.

## Status (2026-12-16)

Released and running on the three machines. Checked with the unit tests of both tools on
Linux, macOS and Windows, pr-coord's integration tests on Linux and macOS, and on a Linux
host with real cgroups: sizes chosen without `--cores` or `--mem`, jobs (also the old
version's, running and waiting) outliving a service restart, and a shared lease getting a
quota during a timing run and losing it after. **Not checked:** GitHub's own behaviour for
D5 (whether auto-merge stays armed across pushes), and D4 on a real remote host.

| Items | Status |
|---|---|
| A1, A2, A3, A5, A6, A11, A12, A17, A19 | Done. A5's samples are in `host.jsonl`, not the history. A17 only alerts; the agent adopts itself. A19 is `tools/agent-coord/examples/lease-heavy-hook.py`; experiment 5 was not run |
| A4, A9 | Done, **off by default** (`short_pass`, `share_cpu`), because the replay below shows little or no gain from turning them on everywhere |
| A7 | Partly: leases set the thread-count variables. CPU affinity is not done, so `nproc` still prints every core |
| A8 | Not changed. Nice has no effect across cgroups and the weight is already configurable (`lease_cpu_weight`); choosing a default needs a week of A5's samples |
| A10 | Done: `agent-coord replay FILE --policy current\|short-pass\|shortest-first\|shared` |
| A13 | Only the replay part. The runner and neighbour experiments need a Linux host to spare |
| A14 | `memory_high` is configurable (default 0.9, 0 turns it off). The comparison has not been run |
| A15 | Was already so: `scopeMemoryPIDs` leaves page cache out |
| A16 | The physical footprint was already used. The clamp's default and runnable time wait for experiment 6 |
| A18 | Not started; needs a design |
| B1–B11 | Done |
| B12 | Not started; needs a design |
| C1–C9, C12 | Done |
| C10, C11, E8 | Not started; C11 and E8 are one decision for the owner |
| D1–D9, D11, D12 | Done |
| D10 | Mostly: the supervisor does not reuse triage rows, the lifecycle cache is not keyed on the head, and Actions run lists still read the first 100 |
| E1, E2, E5, E6, E7, E11, E12 | Done |
| E3 | Done as "rerun once when a job has no steps" (`rerun-lost-runners.yml`) |
| E4 | Releases wait for the tests on three systems, except a macOS job that never got a machine. Requiring the checks before merge is a repository setting for the owner |
| E9 | Done: `service_windows_test.go` |
| E10 | A test fails when `--help` lacks an option; the README has a quick start. The help text is still written by hand |

### What the replay says about A4 and A9

Total delay when each host's recorded arrivals run again under another policy, with an
assumed number of cores used outside leases (the recordings predate A5, so it is a guess):

- Sharing CPU with report 06's gate of 0.7 was worse than the current rules in every case
  but an overloaded one. With a gate of 1.25 it is about even on the 12-core host (14–19 h
  against 15–19 h) and better on the 8-core host (13 h against 19 h with 1.5 cores used
  outside, 28 h against 248 h with 2.5).
- The short pass and shortest-first make next to no difference.

`share_cpu = true` has been on since 2026-12-16 on the 8-core host. After a week, compare
`report` and `history --host` from both hosts, and replay with the measured outside load.

## Before you start

- Repository rules are in `AGENTS.md`. For `tools/agent-coord`: `go vet ./... && go test ./...`,
  `gofmt -l .` empty, and vet with `GOOS=linux` and `GOOS=windows` as well. For
  `tools/pr-coordinator` the same, plus `go test -tags integration ./...`; keep command, flag
  and JSON field names stable, and put any data-file shape change through `dataformat.go`.
- One item per pull request unless items are marked as a pair.
- Statuses in the reports: VERIFIED means the code path was traced, not that the failure
  was reproduced. Reproduce in a test first where the item says "write the failing test".
  SUSPECTED items need that test before any fix.
- Line numbers are from commit `7a08236`.
- Do not test against the live service or a live project. `tools/agent-coord` tests must
  not read the developer's real configuration; see item E1.

## Suggested order

1. **A1, A5, E1** (small, and A5 makes later scheduler changes measurable).
2. **D1, D2, D3** (pr-coord can merge an unreviewed head, orphan its children, and park a PR
   for good on a network blip).
3. **B1, B5, C1** (state loss, and the two security items).
4. **A2, A6, A8** (sizes optional; agents inside the governed tree; even priorities).
5. **A10, A13** (replay and the three experiments), then **A4**, then **A7 with A9**.
6. The rest by severity.

## A. Sizing and contention (report 01)

| ID | Do | Where | Done when | Size |
|---|---|---|---|---|
| A1 | Record a short run's CPU sample as CPU seconds over run time, not as its request | `sizing.go:231` `endedCPUSample`; `CPULearnMinRun` in `config.go:231`; CPU seconds are `cu` + `cs` in the job record (`coordinator.go:1019`), and the ended event needs to carry them | A label with five 10-second runs that each used 0.2 cores gets a claim at the floor, not at `--cores`. Tests in `learncpu_test.go` | Hours |
| A2 | Make `--cores` and `--mem` optional on `run`, `hold` and `check`: use the label's learned claim and memory estimate, then the project's, then a small default; print what was chosen. Then change `tools/agent-coord/agents.md` to ask for a label and to give sizes only when known | `cli.go:1120` (the "needs both" check), `admission.go:62` `cpuClaim`, `sizing.go` `memEstimate`. The memory cap for a job with no history needs a decision: propose the project's 95th percentile plus the existing margin | `run --label X -- cmd` works with no sizes; an unknown label in an unknown project gets the default and a note | 1–2 days |
| A3 | Normalise labels for learning: when a label has under 5 samples, try the label with numbers and hex runs removed before the project fallback | `learned.go` (`learnedKey`), `sizing.go` `memSamples`, `admission.go` `cpuClaim` | `PR 2750 linux cert` and `PR 2751 linux cert` share history. Stored keys per host fall | 1 day |
| A4 | Short-job pass: a request whose label's history predicts under 2 minutes passes the line whatever its requested cores, within a bounded total, and not once the head has waited several windows | `schedule.go:1016` `mayPassCached` (the `tiny` rule near line 1097), `BackfillPassWindow` in `config.go:162`. Do it with scheduler finding 10.1 (B10) | A harness test with one long head and a stream of predicted-short jobs: the short jobs start, and the head still starts within the bound | 2–3 days |
| A5 | Append a host sample to the history each minute: busy cores, leased use, `agents.slice` use, other use, CPU, memory and IO pressure | `sampling.go` `Tick`; a new `host` event kind in `history.go`; keep it out of the learner | `history --json` shows the samples; rotation still bounds the file | Half a day |
| A6 | Agent CLIs must end up in `agents.slice` without being told. Add an alert when the service sees agent CLIs outside it, and document the launcher line for terminals. The hook or launcher change itself lives outside this repository | `agent.go`, `agent_adopt.go`, `alerts.go`, the README section "Adopting an agent that is already running" | `status` warns when agents run outside the slice; on a Linux host, new sessions land inside it | 1–2 days here |
| A7 | Give a lease a truthful CPU count: CPU affinity of `ceil(cores)` CPUs at start for leases that are not pinned already, plus the usual thread-count variables. First check, per runner in use (pytest-xdist, vitest, cargo, go, make), that it reads affinity | `cli_run.go` (environment), `platform_linux.go` `spawnLimited`, `delegate.go:498` `assignCPUPins` for the pinned case. Elastic resizes must update it | Per-job CPU pressure (`ps.c` in job records) falls on a host where it is on; a test shows `nproc` inside a 2-core lease prints 2 | 2–3 days |
| A8 | Even out priority between leased and unleased work. Decide which way with A5's data: raise `leases.slice` weight and drop nice 19, or lower unleased tool commands through the penalty tiers once A6 makes them reachable | `leases.slice` (`CPUWeight=20`), `slices.go:192`, `LeaseCPUWeight` in the config, where nice is set in `platform_linux.go` | Leased and unleased jobs of one agent get comparable CPU under contention | 1 day |
| A9 | Tier 1 behind a config flag, Linux only: leases without a guarantee flag get a weight and no `CPUQuota`, and CPU admission is a pressure gate that holds only jobs predicted long | `admission.go` (CPU rules), `slices.go:125` (scope properties), `elastic.go`. Needs A5, and A10 to compare policies | One host runs with the flag for a week; wait and stretch by run length are compared with the other | 1–2 weeks |
| A10 | `agent-coord replay FILE --policy NAME`: run recorded arrivals, sizes and run times through the admission code with the fake clock and report wait and stretch by run length | The harness in `harness_test.go` already drives a coordinator with a fake clock; lift what is needed into non-test code | Replaying a host's history under the current policy lands near its recorded total wait; a second policy can be compared | 3–5 days |
| A11 | Report blocked time: wait + run per agent, and mean (wait + run) / run by run-length band | `cli.go` near line 2787 (`report`), TUI Jobs tab | `report` prints the table in section 6 of report 01 | 1 day |
| A12 | One "has waited" message per request, then a digest | `alerts.go:149`, the holder-notification constants around `config.go:154` | Service messages per day fall by most; a test covers the dedup | 1 day |

### Added after the research (report 06)

Read report 06 before A4, A7, A8 and A9; it changes them:
- **A4** also needs demotion: a short-pass job that outruns its threshold is reclassified
  as long and counts against long-job headroom. Held jobs are released shortest-predicted
  first, and every hold has a maximum after which the job starts.
- **A7** must ship with A9, not after it. Runtimes read the quota and never a weight, so
  removing the quota without a replacement makes them start one worker per core. Report 06
  has the variables to export and the tools that only a flag reaches; verify the ones it
  marks unconfirmed.
- **A8** is about slice weight only; nice has no effect across cgroups, so drop nice 19.
- **A9**'s gate counts measured machine use plus recent grants plus the job's learned
  peak against a fraction of the cores (0.7 is the one published starting value). CPU
  pressure of the protected slice is a second trip, not the main signal.

| ID | Do | Where | Done when | Size |
|---|---|---|---|---|
| A13 | Run experiments 1 to 3 of report 06 before A9: per-minute host samples and a policy replay (A5, A10); fixed jobs alone, under today's quota, and under weights with 2, 4 and 8 neighbours; thread counts and peak memory of the ten commonest runners under quota, weights, weights plus variables, weights plus a CPU mask | A scratch harness on one Linux host; no policy change | A table per experiment in `docs/`; a decision on affinity and on which labels need tier 2 | 3–5 days |
| A14 | Remove `MemoryHigh` at 90% of `MemoryMax`, or keep it only with a watcher on `memory.events`. Try on one host first and compare kills, stalled jobs and per-job memory pressure | `slices.go:125` (scope properties), README "Leases in cgroups" | The comparison is recorded; the default follows it | 1 day plus a week of data |
| A15 | Admission should use the working set (`memory.current` minus `inactive_file`), and learned limits `memory.peak`; today both use peaks that include page cache charged to whichever job read a shared file first | `sampling.go`, `sizing.go` `endedMemSample`, `platform_linux.go` | A job that only reads a large shared file no longer inflates its label's estimate | 1–2 days |
| A16 | macOS: make the utility QoS clamp the default (never background); measure memory by physical footprint from `proc_pid_rusage`, not RSS; record runnable time as a starvation signal. Run experiment 6 of report 06 first | `caps.go`, `platform_darwin.go`, `AGENT_COORD_DARWIN_QOS` in `config.go` | Experiment 6 table recorded; defaults follow it | 2–3 days |
| A17 | Verify cgroup membership after launch and re-adopt, since one report (unverified) says an agent CLI can leave its scope at startup | `agent.go`, `agent_adopt.go` | A test with a child that moves itself out of the scope: the service notices and alerts | 1 day |
| A18 | Attach an identical in-flight run (same tree hash, same command, same label) to the first run's result; keep full output on disk and print its path | `cli_run.go`, `ops.go` acquire path. Design first: what "identical" means with uncommitted changes | Two agents starting the same test on the same tree produce one run | Design, then 3–5 days |
| A19 | A documented PreToolUse hook that wraps heavy shell commands in a lease, so leasing does not depend on the agent remembering. Run experiment 5 of report 06 to choose where holds sit and how long they may last | `agents.md`, a sample hook under `tools/agent-coord/`; the hook itself is agent-CLI configuration | The sample works with one agent CLI; the hold-length result is recorded | 2–3 days |

## B. Scheduler core (report 02)

| ID | Finding | Do | Size |
|---|---|---|---|
| B1 | 1 | Keep a bad `state.json` aside and recover from the previous good file; skip destructive sweeps after a recovery; fsync; add a version field; surface write failures. Write the failing test first: a truncated state file with a live lease directory | 1 day |
| B2 | 2 | Move disk-slot deletion out of the coordinator lock, as `FinishJobs` does for temp directories | Half a day |
| B3 | 3 | Read free space for reserved mounts outside the lock with a timeout, and cache it | Half a day |
| B4 | 4 | When a `run` client dies, do not free the lease's locks, temp directory and disk slot while its scope is still populated | 1–2 days |
| B5 | 5 | **Security.** `disk-pool setup` as root must not write or chown through user-controlled paths | Half a day |
| B6 | 6 | Retry a failed thaw; thaw everything on clean shutdown | Half a day |
| B7 | 7 | `flock` a service lock on Linux and macOS before reading state | 1–2 hours |
| B8 | 8 | Load a stale `learned.json` and replay only newer events | 2–3 hours |
| B9 | 9 (last bullet) | Put `--` before the ssh host and reject names starting with `-` | 15 minutes |
| B10 | 10 | Age limit on the tiny pass (do with A4); queued-request check in plain `lock` | Hours each |
| B11 | 11 | Long-poll for grants in place of the 3-second poll; one process snapshot per tick on macOS | 1–2 days; 2–3 hours |
| B12 | 9 | `run --hosts` with a short reservation, so placement is not check-then-race. Design first | 1–2 weeks |

## C. TUI, usage and fleet (report 03)

| ID | Finding | Do | Size |
|---|---|---|---|
| C1 | C1 | **Security.** Strip control bytes and escape sequences from every string that did not originate in the TUI before it reaches the terminal. pr-coord's `tuiSanitizeText` (`tools/pr-coordinator/tui.go:2586`) is the model | Half a day |
| C2 | C3 | `recover` in every TUI goroutine, restoring the terminal | Hours |
| C3 | A4 | The Jobs drawer reads `why`; the service sends `reason`. Fix, and build the fixture from a real status reply | 1 hour |
| C4 | C2 | Make "7d" mean one thing in `Query` and `QueryRollup` | Half a day |
| C5 | C4 | Redact lock names at `--privacy 1`; one redaction function | Half a day |
| C6 | A1 | One function that derives the shown snapshot from local and fleet sources, used by all four call sites | 1–2 days |
| C7 | B1, B2 | One SSH session and one remote command per peer per refresh; enforce the timeout and keep partial results | 2–3 days |
| C8 | B3 | Do not silently replace an unreadable `usage.json`; lock it across processes | 1 day |
| C9 | C5 | Exact-match prices before prefix; price at query time | 1 day |
| C10 | A2 | Split `cmdTUI`: a `Source` runner and a `Tab` interface, then the tabs issue #95 asks for. Design is in the finding | 1–2 weeks |
| C11 | A6 | Decide whether the TUI and the service should ship as one binary, since any TUI change restarts the service on every machine | Decision first |
| C12 | E2 | README tab list and order | Minutes |

## D. pr-coord (report 04)

| ID | Finding | Do | Size |
|---|---|---|---|
| D1 | 1 | Write an exact-head admission record for every PR at ready time and require it at enqueue; park an active train entry when the head changes. Write the failing test first | 1 day |
| D2 | 2 | `run` handles SIGINT and SIGHUP; children exit when the parent's pipe closes. Integration test that interrupts it | Half a day |
| D3 | 3, 6 | Unparsable `gh` output and ssh exit 255 are errors, not strikes; add `retry-reset` and expiry | 1–2 days |
| D4 | 5 | Kill the remote process group on timeout or cancel before releasing the lock. Confirm the survival first with the `sleep 600` test in the finding | 1 day |
| D5 | 4 | Watch armed auto-merge: head change, closed PR, time limit. Confirm GitHub's behaviour on a scratch repository first | Half a day |
| D6 | 7 | `cancel-stale`: list runs before PRs, or cancel only ancestors of the head | 2 hours |
| D7 | 8 | Expire a stale `locks/yield` marker and raise an event for a long pause | 2 hours |
| D8 | 10 | Table-driven unit tests for `trainLandOnce` and `trainWaitMergedOrRemoved` through the existing package variables. Do before or with D1, D3 and D5 | 2 days |
| D9 | 9 | Agent liveness from the launcher, not self-report; stale `working` rows stop counting as busy | 1 day |
| D10 | P1, P2, P3 | Batch triage queries; fetch before taking the state lock; do not truncate at 100 PRs | 2–3 days |
| D11 | P5 | A prune step in the collect loop | 1 day |
| D12 | 12 | A repository-side lease so two machines cannot both run `--landing` | Half a day |

## E. Tests, CI and release (report 05)

| ID | Finding | Do | Size |
|---|---|---|---|
| E1 | 12 | **Done on branch `audit-2026-12-16`** (`tools/agent-coord/platform_test.go`). `TestMain` points every path derived from the home directory at a temporary directory, clears per-tool variables and turns the bedside client off. Before it, `go test` read the developer's real `config.toml` and contacted the fleet hosts over SSH, and `TestTuiInboxTriStateLoadingErrorEmptyAndPrivacyGeometry` failed on any machine with a fleet configured | Done |
| E2 | 12 | Make leaks loud: in tests, default the package's HTTP client and command runner to functions that fail the test, so each test must install its fake | Half a day |
| E3 | 1 | macOS CI goes red when GitHub has no runner (5 job attempts in the last 40 runs; no test has timed out). Rerun a failed job once when it has no steps, or move macOS to a self-hosted runner, or run it only on main. The owner chooses | 1–2 hours |
| E4 | 2 | Release only after the three-OS tests pass for the same commit; require those checks before merge. Do E3 first | Half a day |
| E5 | 3 | Compile all five release targets with the release flags on pull requests | 1–2 hours |
| E6 | 14 | Give the macOS launchd service a stderr log path | 1 hour |
| E7 | 15 | A test that `scripts/release-tag` and skill-dump's `source_hash` agree on a fixture tree | 2–3 hours |
| E8 | 17, 20 | Stop restarting the scheduler for changes that cannot affect it: split the service from the accounting and TUI code (packages first, then decide on binaries). Same decision as C11 | Design first |
| E9 | 9 | A Windows CI test of the service and the client-server path | 1–2 days |
| E10 | 21, 22 | Generate `--help` from the option table; add a quick start to the README; fix the tab list | 1–2 days |
| E11 | 4, 5, 23 | staticcheck, govulncheck, dependabot, actionlint; a fast format job that the others wait for | Half a day |
| E12 | 18 | Version handshake between client and service | Half a day |

Finding 13 of report 05 is the same defect as B1.

## Shared between both tools

The two TUIs share about 1,900 copied lines that have drifted (report 03 finding A3, report
04 finding E1). A shared module changes what `scripts/release-tag` must hash, and skill-dump's
`source_hash` must keep matching it (`AGENTS.md`). Until that is designed, add a test that
fails when the files meant to be identical differ.
