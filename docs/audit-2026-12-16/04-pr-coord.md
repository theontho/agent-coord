# pr-coord audit (tools/pr-coordinator)

Read-only audit of `tools/pr-coordinator` at commit `7a08236`.
Paths below are relative to that directory. Line numbers are from that commit.

How to read the status labels:

- **VERIFIED**: I traced the code path end to end. Nothing was run against GitHub or a host, so "verified" means verified in code.
- **SUSPECTED**: the code path is confirmed, but the trigger depends on GitHub, OpenSSH or tmux behaviour that I could not exercise. The test that would settle it is named.

What was run: `go test -coverprofile ./...` once (all three packages pass; 72.1% / 87.3% / 79.5% statements) and a few benchmarks. The `-tags integration` suite was not run, so coverage figures are unit-test only.

Two sections (remote execution, and performance/engineering) were first surveyed by helper agents; I re-opened the code for every finding of theirs that is reported here as VERIFIED.

## Summary table

| # | Finding | Category | Severity | Status |
|---|---------|----------|----------|--------|
| 1 | A head pushed after readiness lands without exact-head review | Landing safety | High | VERIFIED |
| 2 | `run` leaves its landing children running after Ctrl-C or a closed terminal | Landing safety | High | VERIFIED (not executed) |
| 3 | A short GitHub blip permanently refuses a head; retry records never expire and cannot be reset | Landing correctness | Medium | VERIFIED |
| 4 | Armed auto-merge is not watched: no head, closed-PR or time check after enqueue | Landing safety | Medium | VERIFIED code, SUSPECTED trigger |
| 5 | Remote commands survive a controller timeout or cancel while locks are released | Remote execution | High | VERIFIED code, SUSPECTED remote survival |
| 6 | ssh exit 255 is recorded as a test failure and counts toward the retry limit | Remote execution | Medium | VERIFIED |
| 7 | `cancel-stale` can cancel the current head's CI run | Landing safety | Medium | VERIFIED ordering, SUSPECTED frequency |
| 8 | A stale `locks/yield` marker pauses landing forever | Landing correctness | Medium | VERIFIED |
| 9 | Self-reported agent status never expires, so a dead agent hides an idle host | Design | Medium | VERIFIED |
| 10 | The train's state machine has 0% unit coverage | Engineering | Medium | VERIFIED |
| 11 | Priority jump is dequeue-then-enqueue with no recovery | Landing safety | Low | VERIFIED code |
| 12 | Nothing stops two coordinators on two machines | Design | Low | VERIFIED |
| 13 | Smaller remote-execution defects | Remote execution | Low | mixed |

| P1 | Loops are N+1 against GitHub and never back off | Performance | Medium | VERIFIED (volume estimated) |
| P2 | `sync` holds the state lock across GitHub calls | Performance | Medium | VERIFIED |
| P3 | `gh pr list --limit 100` silently truncates | Performance | Medium above 100 open PRs | VERIFIED |
| P5 | Nothing is pruned: tracked PRs, logs, retries, markers, refs | Performance | Medium | VERIFIED |
| P7 | Smaller performance items | Performance | Low | VERIFIED |
| E1 | About 1,900 lines of TUI code forked from agent-coord; `tui.go` has no seams | Engineering | Medium | VERIFIED |
| E2 | Data-format migration weaknesses | Engineering | Low to medium | mixed |
| E3 | Python around a Go tool | Engineering | Low | VERIFIED |

Findings are numbered by priority, so the numbers are not consecutive within a section.

**If only three things get fixed:** finding 1 (exact-head admission for every PR), finding 2 (signal handling in `run`), and finding 3 together with 6 (stop counting GitHub and ssh blips as strikes, and add a reset).

---

## 1. Landing correctness and safety

### 1. A head pushed after readiness lands without exact-head review

- **Category:** landing safety. **Severity: high.** An implementer that pushes a late fix to a ready PR gets that new, unreviewed commit merged as soon as CI is green.
- **Where:** `train.go:1337-1348` and `train.go:1401-1414` (`l.Head` is overwritten with the current head), `landing.go:670-700` (enqueue gates), `landing.go:327-336` (`landingBotAdmitted`), `loops.go:291-371` (`loopsSuperviseOne`), `internal/state/train.go:30-37` (`Ticket`).
- **Mechanism:**
  - Exact-head review (`certPolicyReviewState`, a bot review whose `commit_id` equals the head) is checked only on the draft-to-ready path (`drafts.go:704-731`) and in `cert-pr`.
  - A train entry records the handed-off head (`TrainEntry.Head`), but an active entry never compares it with the PR's current head. `trainLandAttempt` and `trainLandOnce` assign `l.Head = info.HeadRefOid`, and the registration ticket is the token alone, so a new head does not withdraw the entry. Only waiting-capacity entries compare heads (`train.go:1235`).
  - At enqueue the only review check is `landingReviewed` (`landing.go:369-383`): no unresolved threads and no `CHANGES_REQUESTED`/`REVIEW_REQUIRED`. A head with no review at all passes.
  - The supervisor loop goes further: it enqueues any ready, owner-authored PR that is not in the train once GitHub-side checks pass (`loops.go:311-370`), so train registration is not a gate either.
  - The tool already treats a new head as needing review elsewhere: its own refresh returns the PR to draft before pushing (`train.go:1021`), and allowlisted bot PRs need a local exact-head admission record (`bot-admissions/PR.json`). Owner PRs skip that record because `landingBotAdmitted` returns true for non-bots.
- **What still protects you:** certification is carried by commit statuses, which are per commit, so a stale certification cannot satisfy a new head if those contexts are in `required_checks` or the `pr_checks_ready` gate. The gap is the review, and certification when the project gate accepts hosted coverage instead.
- **Status:** VERIFIED. I found no test that asserts a head change parks an active entry (`train_test.go` covers head changes only for the settle wait and the queue-rebuild retry).
- **Fix (about 1 day):** write the admission record for every PR at `gh pr ready` time, not only for bots (rename `bot-admissions` to `admissions`, one `dataformat.go` step). Require it in `landingEnqueueResult`, which both the train and the supervisor use. In `trainLandOnce`, park the entry when the current head differs from a non-empty `entry.Head`. A PR made ready outside the tool then needs `finish-draft`, which is what the README already says for bots.

### 2. `run` leaves its landing children running after Ctrl-C or a closed terminal

- **Category:** landing safety. **Severity: high.** Stopping the foreground `run --landing` does not stop landing: `supervise`, `train run` and `collect --mutate` keep enqueueing, pushing and cancelling runs with no parent, and a restarted `run` cannot start.
- **Where:** `main.go:530-532` (`context.Background()`), `main.go:267-296` (children started with `NewSession: true`), `main.go:276-277` (only SIGTERM is caught), `main.go:279-291` (teardown is a `defer`), `platform_unix.go:38-40` (`Setsid`).
- **Mechanism:**
  - `runStack` receives a plain background context and registers a handler for SIGTERM only. SIGINT and SIGHUP keep Go's default action, which ends the process without running deferred functions.
  - Each child is started in its own session, so the terminal's Ctrl-C and the hang-up from a closed tmux pane or SSH session never reach it.
  - Children do not watch their parent (no `Getppid` or pdeathsig anywhere).
  - On restart the new `run` takes `stack.lock` (the dead parent released it), but its children fail their own non-blocking locks (`collect.lock`, `supervise.lock`, `train-daemon.lock`), so the stack exits with "collect exited with status 1; stopping stack" while the orphans carry on.
- **Contradicts:** README lines 47-48 ("stops its children on Ctrl-C or SIGTERM"). SIGKILL or an OOM kill of the parent has the same effect and cannot be handled in-process.
- **Status:** VERIFIED by reading; not executed, because running the real binary was out of scope. The integration test at `integration_events_test.go:20` starts `run` but I did not find one that interrupts it.
- **Fix (about half a day):** use `signal.NotifyContext(ctx, os.Interrupt, SIGTERM, SIGHUP)` in `runStack`. Give each child a pipe from the parent and have loops exit when it closes, which also covers SIGKILL. Add an integration test that sends SIGINT and asserts no child survives.

### 3. A short GitHub blip permanently refuses a head

- **Category:** landing correctness. **Severity: medium.** A GitHub API hiccup of about 15 seconds at the wrong moment parks a PR for good; the only ways out are a new head (another review and certification round) or deleting files under `retries/` by hand.
- **Where:** `landing.go:238-246` (`landingChecks`), `train.go:336-400` (`trainEnqueueChecked`), `train.go:1574-1616` (`trainAwaitChecks`), `retries.go:52-96`.
- **Mechanism:**
  - `landingChecks` returns "not ready, not pending, no error" when `gh pr checks` prints anything that is not a JSON array, which is what a rate limit, a 502 or "no checks reported" produces. The exit status is not consulted on that path.
  - In `trainAwaitChecks`, "not ready and not pending" is treated as failed checks: it records `failed-checks` and parks the PR with "PR checks failed on the current head".
  - In `trainEnqueueChecked` the same result is `EnqueueRecheck`/`readiness-gate`. It is recorded, retried once after `enqueue_retry_seconds` (15 by default), recorded again, and then `action.Check()` refuses. `Mergeable == UNKNOWN` takes the same route.
  - A retry record is keyed by command, PR, head and landing settings. It has no timestamp, no expiry and no reset command (the only code touching `retries/` is `retries.go`). Two entries in any class refuse every later attempt, including `train retry`, even when CI is green by then.
  - The same applies to real flakes: two `failed-checks` records on one head and `trainAwaitChecks` refuses at its first line (`train.go:1577`) before looking at the checks, although the README allows reruns for infrastructure loss.
- **Status:** VERIFIED. `TestTrainRechecksTransientEnqueueRejectionAndParksAfterTwo` shows the two-strike park is intended; the problem is what counts as a strike.
- **Fix (about 1 day):**
  - Make `landingChecks` return an error when the output is unparsable or `gh` failed without JSON, so the train's transient-error retry handles it and no strike is recorded.
  - Add the observable input to the fingerprint for check failures (the failing run IDs and attempt numbers), so a rerun is a changed input.
  - Add `pr-coord retry-reset PR` that logs who reset what, and stamp records so they can age out.

### 4. Armed auto-merge is not watched after enqueue

- **Category:** landing safety. **Severity: medium.** If `gh pr merge --auto` arms auto-merge instead of queueing at once, a later push by anyone with write access can merge unverified commits, and the train reports "landed by the train".
- **Where:** `landing.go:454-461` (`BLOCKED` and `BEHIND` accepted), `landing.go:757-773` (`--auto --match-head-commit`), `train.go:503-582` (`trainWaitMergedOrRemoved`).
- **Mechanism:**
  - `--match-head-commit` is checked when auto-merge is enabled, not when the merge happens. GitHub keeps auto-merge armed across pushes by users with write access.
  - The wait loop looks only for `MERGED`, a queue entry, or a removal event newer than `since`. It never compares `info.HeadRefOid` with the enqueued head (except inside the cancellation-retry branch) and never verifies the merged commit.
  - The same loop has no deadline and no `CLOSED` case. A PR closed while armed, or armed and never queued, leaves a worker polling every 180 seconds with stage `queued` forever; `trainSettleParked` skips PRs that have a running worker (`train.go:1847`).
- **Status:** the missing checks are VERIFIED. That a push keeps auto-merge armed is GitHub's documented behaviour for write-access pushers, but I did not exercise it: SUSPECTED. Settle it on a scratch repository: arm auto-merge on a PR with a pending required check, push, and see whether it merges.
- **Fix (about half a day):** in the wait loop, on a head change run `gh pr merge --disable-auto` and park; treat `CLOSED` as terminal; park after a configurable time armed without a queue entry; on `MERGED`, confirm the PR's final head equals the enqueued head and raise a question if not.

### 7. `cancel-stale` can cancel the current head's CI run

- **Category:** landing safety. **Severity: medium.** A push that lands between two API calls gets its fresh CI run cancelled, which costs a rerun and uses up the train's one cancellation retry for that head.
- **Where:** `cancel_stale.go:107-148`.
- **Mechanism:** the open PR list (with head SHAs) is read first, the queued and in-progress runs second. A run is cancelled when its branch matches an owner PR and its `head_sha` differs from the PR head read earlier. If the push happens between the two reads, or the PR list lags the Actions API, the newest run is the one that differs.
- **Status:** ordering VERIFIED. How often it bites is SUSPECTED: the window is about a second per minute-long cycle plus any API lag. The unit test (`TestCancelStaleHostedAndLocalCerts`) uses a fixed snapshot and cannot show it.
- **Fix (about 2 hours):** list runs first and PRs second, so a late push can only make an old run look stale, which is correct. Better: cancel only when the run's SHA is an ancestor of the PR head, as the local-certification half of the same function already does (`cancel_stale.go:172-183`).
- **Also here:** `gh run cancel` (`:137`) and `git fetch` (`:174`) run with no timeout, unlike their neighbours.

### 8. A stale `locks/yield` marker pauses landing forever

- **Category:** landing correctness. **Severity: medium.** After a restart without `--mutate`, or while `yield-runners` keeps failing, the train sits in "waiting" indefinitely with nothing reporting why.
- **Where:** `landing.go:471-478` (`landingPaused` checks existence only), `yield_runners.go:226-232` (written), `yield_runners.go:266` (the only removal), `train.go:1465-1483` and `train.go:1525-1538` (unbounded wait loops).
- **Mechanism:** the marker is created by `yield-runners` when a priority PR is starved and removed only by a later successful `yield-runners` pass. Every earlier return in that function (any failed `gh` call) leaves it in place, and `yield-runners` runs only under `collect --mutate`. No reader looks at the marker's age, and no event is raised for a long pause.
- **Status:** VERIFIED.
- **Fix (about 2 hours):** have `yield-runners` refresh the marker's mtime each pass and have `landingPaused` ignore a `yield` marker older than a few collect intervals (logging once). Emit an event when landing has been paused longer than a threshold. Leave `hold` as a manual, non-expiring marker.

### 11. Priority jump is dequeue-then-enqueue with no recovery

- **Category:** landing safety. **Severity: low.** A collaborator's `priority` PR can be dropped from the merge queue by the tool and never put back.
- **Where:** `loops.go:203-224`, `loops.go:168-171`.
- **Mechanism:** to move a queued priority PR to the front, the supervisor dequeues it and then enqueues it with `jump:true`. If the second mutation fails, the function returns an error that is only printed to stderr. On the next cycle the PR has no queue entry; unless it carries `land-asap`, `loopsPriorityPr` returns at line 170 without re-enqueueing. No marker, question or event records the drop.
- **Status:** code path VERIFIED; a failing second mutation was not reproduced.
- **Fix (about 2 hours):** on failure, enqueue again without `jump`, and if that fails too raise an owner question naming the PR. `loopsPriorityPr` is 42.9% covered and this branch is not.

### 12. Nothing stops two coordinators on two machines

- **Category:** design. **Severity: low.** Two machines running `run --landing` for one repository both pass every check, because all locks are `flock`s in the local data directory.
- **Where:** `runtime.go:284-294`, `train.go:1727`, `loops.go:417`, `landing.go:793-804` (`assertOwner` is the only cross-machine check, and both pass it).
- **Mechanism and impact:** GitHub-side operations are mostly safe to repeat (exact-head enqueue, fast-forward-only pushes), so the damage is limited to duplicate reruns, duplicate cancellations, and two lanes that each think they hold the generated-files slot. "Keep one coordinator per project" exists only as a sentence in `SKILL.md`.
- **Status:** VERIFIED.
- **Fix (about half a day):** take a lease on the repository itself, for example a `refs/coord/leader` ref updated with a compare-and-swap push carrying host and expiry, renewed by the collector, and refuse `--landing` when another holder's lease is live.

---

## 2. Remote execution

Quoting and option handling are sound (see the last section). The gaps are in process lifetime and error classification.

### 5. Remote commands survive a controller timeout or cancel

- **Category:** remote execution. **Severity: high.** A timed-out or interrupted `rt` or certification leaves the test running on the worker, holding its lease there, while the controller frees its lock; the next `rt` then runs `rsync --delete` into the directory still in use.
- **Where:** `system.go:189-196` (`exec.CommandContext`, no process group), `config.go:236-242` (ssh argv has no `-tt`), `remote.go:130-151` (`onHost`), `remote.go:375` (deferred `release()`), `remote.go:383-405` (`rsync -as --delete`), `remote.go:1015-1030` (certification cleanup under `context.WithoutCancel`).
- **Mechanism:** a timeout or signal cancels the context, which kills the local `ssh` only. Without a pty, sshd does not signal the remote command. There is no remote pid record, no kill over ssh and no remote lease release. The same holds locally: `remote_command` runs on the controller with a 6-hour timeout and no process group, so its own children survive too.
- **Status:** the code is VERIFIED. That the remote process survives is standard no-pty OpenSSH behaviour but was not exercised: SUSPECTED. Settle it with `sleep 600` as an `rt` gate, kill `pr-coord`, then `pgrep` on the worker. A remote test that keeps writing output will usually die on SIGPIPE; a quiet one will not.
- **Fix (about 1 day):** start the remote argv in its own session and record its process group in the remote worktree; on timeout or cancel, send a bounded second ssh that kills the group before releasing the lock or running cleanup. Run long local commands in their own process group and signal the group on cancel.

### 6. ssh exit 255 is recorded as a test failure

- **Category:** remote execution. **Severity: medium.** Two dropped connections make the tool refuse a third `rt` or certification for that head and host, the same permanent refusal as finding 3.
- **Where:** `remote.go:427-434` (`test-exit-%d`), `remote.go:401-416` (prepare and provision), `retries.go:156-157`, `remote.go:1396-1399` (admission).
- **Mechanism:** `onHost` returns ssh's own exit status. 255 (connection failure) is recorded as `test-exit-255` or `prepare-exit-255` and counts as a strike. In admission, 255 from the admission hook is read as "declined", so routed certification waits up to `cert_host_wait` (2700 seconds) for a host that is actually offline.
- **Status:** VERIFIED. Tests cover 255 only for the reachability probe.
- **Fix (about half a day):** in `onHost`, turn 255 from an ssh-wrapped command into a typed connection error; class it `ssh-connection`, keep it out of the retry limit, and treat it as offline in admission.
- **Related (about 1 hour):** the ssh argv sets `BatchMode` and `ConnectTimeout=8` but no `ServerAliveInterval`, so a worker that sleeps mid-command holds `rt-HOST.lock` or a certification slot until the Go timeout (up to 90 minutes for the `rt` gate) unless the user's ssh_config sets keepalives. `tests_reports.go:917` builds the same argv a second time; share one helper.

### 13. Smaller remote-execution defects

All low severity.

- **`run.sh` writes a literal `\n` after `EXIT`** (`remote_agents.go:260`). The `printf 'EXIT %s\\n'` sits in a Go raw string, so the shell prints backslash-n and no newline. VERIFIED. One-character fix.
- **POSIX `agent-env` can leave a session without the credential** (`remote_agents.go:47-63`). The tmux session is created before the credential is loaded; if the load fails the session stays, and the next `agent-env` reports "already running" and exits 0 without reading the token. Rotating a credential is silently ignored the same way. Control flow VERIFIED; whether `tmux source-file -` fails on the fleet's tmux is SUSPECTED. About 1 hour: kill the session in a trap, and exit nonzero when it already exists.
- **Windows `~\` checkout** (`remote_agents_win.go:594`, `:1181`, `:967-972`). The validator and README allow it, but only the agent root is tilde-expanded, so the wrapper's `Process.Start` fails after "started agent" was printed. VERIFIED by the helper's reading; I did not re-trace the PowerShell. About 30 minutes.
- **POSIX agent names allow `.`** (`remote_agents.go:227`, `config.go:23`), which tmux rewrites in session names, so the "already running" guard can miss a live agent. SUSPECTED. Use the stricter Windows rule.
- **`busy_retries` is capped at 1** (`remote.go:948`, `min(1, cert.BusyRetries)`), so a configured 3 behaves as 1. Make the key a boolean or honour it.
- **Host probes are serial** (`collect_hosts.go:237-258`): one offline host adds up to about 40 seconds to every other host's snapshot. Bounded, but it is why the stale-observation allowance is `40 × hosts` (`host_activity.go:14-15`).

---

## 5. Design: prose the tool could enforce

### 9. Self-reported agent status never expires

- **Category:** design. **Severity: medium.** An implementer that crashes without reporting `done` keeps its host "busy" indefinitely, so the idle-host and supervisor-idle alerts that the whole issue-queue phase depends on never fire for it.
- **Where:** `host_activity.go:24-28`, `coord.go:296-307`, `collect_hosts.go` (no agent probe).
- **Mechanism:** a host is busy if any agent row with that machine is `working` or `waiting`. Rows are written only by the agent calling `pr-coord agent ... working`. `applyAgent` drops only `done` rows from earlier days. The host collector never asks tmux or the Windows launcher whether the agent it started is alive, although `remote-agent --list` already can on Windows.
- **Status:** VERIFIED.
- **Fix (about 1 day):** have `remote-agent` record host and name when it starts an agent; have the host collector check liveness (tmux `has-session`, or the Windows `pid.json` check) and mark dead agents `lost`. Independently, ignore `working` rows older than a configurable age when computing busy hosts, and show them as stale on the dashboard.

### Other rules that rest on prose

| Rule in SKILL.md / agents.md | What the tool does today | What would enforce it |
|---|---|---|
| "Never push while a PR is enqueued or in the train" | Nothing detects it (finding 1) | Park on head change; optionally install a `pre-push` hook in train worktrees that refuses while a train entry is active |
| "Keep one coordinator per project" | Local locks only (finding 12) | Repository-side lease |
| "Run `agent supervisor heartbeat` at the start of every turn" | Detects absence after 30 minutes | Count `events --wait` returning a batch, and any mutating `pr-coord` call by the supervisor, as a heartbeat; the README currently rules this out on purpose, which makes every missed heartbeat a false incident |
| "If interrupted after readiness, rerun `finish-draft`" | Supervisor enqueues the ready PR anyway | Write an intent record before `gh pr ready` and have `train run` complete it on start |
| "Rerun CI only for confirmed infrastructure loss; file a flake issue" | Train reruns cancelled-only runs itself; other reruns are invisible | Record rerun-only passes from run attempts (the efficiency report already computes them weekly) and raise an event at the time |
| "Report progress with `pr-coord agent`/`pr`" | Trusts the report (finding 9) | Derive what can be derived: liveness from the launcher, PR stage from GitHub |

A more robust shape for the landing side: make the train entry a small explicit state machine persisted in `train.json` (`registered(head) → checks → enqueued(head) → merged`), where every transition re-reads GitHub and compares the recorded head, and where a restart resumes from the recorded state instead of re-deriving it. Today the stage field is display text; the worker re-derives everything from GitHub each attempt, which is why a mid-refresh crash leaves a draft PR that the next attempt reports as "not an eligible ready owner PR" (`train.go:1428-1430`) with no hint that the train itself drafted it.

---

## 4. Engineering

### 10. The train's state machine has 0% unit coverage

- **Category:** engineering. **Severity: medium.** The code that decides what merges is exercised only by five integration tests, so findings 1, 3 and 4 had no test that could have caught them.
- **Evidence** (`go test -coverprofile`, unit tests only):

| File | Statements covered | Functions at 0% |
|---|---|---|
| `loops.go` | 36.0% | `loopsSuperviseCycle`, `loopsCollectCycle`, `loopsLoop`, `loopsRefreshTriage`; `loopsSuperviseOne` 32.7%, `loopsPriorityPr` 42.9% |
| `train.go` | 41.1% | `trainLandOnce`, `trainLandImpl`, `trainAwaitChecks`, `trainRerunCancelled`, `trainRefresh`, `trainRefreshToDraftImpl`, `trainAdmitWaiting`, `trainRunStep`, `trainLatestRequirements`, `trainUnresolvedSourceConflicts` |
| `landing.go` | 72.5% | `landingEnqueue` |
| `stack_landing.go` | 75.1% | none (`stackAPI` 58.8%, `stackResponse` 55.6%) |
| `remote.go` | 79.6% | `remoteCertMain`, `recordFailure` |
| `worktrees.go` 76.4%, `drafts.go` 77.9%, `cert_policy.go` 78.4%, `yield_runners.go` 79.0%, `retries.go` 81.2%, `wt_clean.go` 81.9%, `cancel_stale.go` 82.6%, `reconcile.go` 83.9% | | |

- **Context:** the integration suite has 5 landing tests and 6 remote tests and runs in CI (`.github/workflows/pr-coordinator.yml:49-51`), so real coverage of `train.go` is higher than 41%. It still cannot reach the GitHub-side branches (head change mid-wait, closed PR, API failure), because those need a scripted `gh`.
- **Fix (about 2 days):** `trainLandOnce` already takes its collaborators through package variables (`trainPrInfo`, `trainReview`, `trainSh`, `trainSleep`). Add a table-driven test that scripts those for each exit of `trainLandOnce` and `trainWaitMergedOrRemoved`: head changed, PR closed, checks unparsable, paused, withdrawn mid-wait, stack member out of order. Remote shell scripts (`run.sh`, the `agent-env` script) are asserted as substrings only; run them under a fake `tmux` on PATH.

### E1. About 1,900 lines of terminal code are a forked copy of agent-coord's TUI, and `tui.go` has no internal seams

- **Category:** engineering. **Severity: medium.** Fixes land in one copy only, and the copies have already drifted.
- **Duplication, measured:** the two tools are separate Go modules with no `go.work`, so the code was copied.

| pr-coord file | agent-coord file | Overlap |
|---|---|---|
| `tui_term_unix.go` (59 lines) | `tui_unix.go` | byte-identical |
| `tui_term_windows.go` (65) | `tui_windows.go` | byte-identical |
| `tui_termios_darwin.go`, `tui_termios_linux.go` (10 each) | same names | byte-identical |
| `tui_braille.go` (631) | `tui_braille.go` (614) | 312 of 423 distinct lines shared |
| `tui_interact.go` (974) | `tui_interact.go` (1,371) | 143 of 680 distinct lines shared, including `parseSGRMouse` and `parseX10Mouse` |
| `tui.go` (5,285) | `tui.go` | 548 of 3,558 distinct lines shared: key decoder, fit, box and select helpers |

  The helper's function-level diff puts the total at about 1,870 duplicated lines and 55 same-named functions; my line-set comparison above agrees in scale.
- **Drift:** agent-coord's copy later gained allocation-free SGR writers and key-event coalescing (PRs #78 and #97, the latter fixing mouse-drag and split-escape decoding). pr-coord still formats escapes with `fmt.Sprintf` (`tui_braille.go:17`, `:22`) and lacks the coalescing fix.
- **Structure of `tui.go`:** one snapshot type built by `tuiLoadLocalSnapshot` (`:387-565`), one flat model of about 45 fields (`:1502-1546`), `handleKey` (`:1912-2165`), and one render function per tab. Three things make it hard to change:
  - Rendering is not pure. It rebuilds the hit zones and clamps scroll, so `handleMouse` depends on the previous frame.
  - `tuiLaunch` (`:4842-5285`) is a 440-line function holding the event loop and three closure-based workers.
  - Action handling is written twice (dump path `:4891-4922`, live loop `:5238-5278`), as is the "keep issues across reload" block (`:5183-5195`, `:5260-5272`).
- **Status:** VERIFIED (byte comparison and line-set comparison run by me; structure from the helper's reading, spot-checked).
- **Fix:**
  - Inside pr-coord (1 to 2 days, mechanical): split `tui.go` into snapshot, model and update, one file per tab, and the run loop, with a single `applyAction` used by both paths.
  - Across tools (2 to 3 days): a third module, for example `tools/termui`, for raw mode, the key and mouse decoder, width and box helpers and braille. This touches `scripts/release-tag` and skill-dump's `source_hash`, which must hash the shared directory for both tools. If that is too invasive, add a test that fails when the identical files differ.

### E2. Data-format migration: three real weaknesses

The mechanism itself is sound: `format.json` holds a version, every command but `migrate` and `migrate-data` refuses older or newer data (`dataformat.go:88-100`), steps rewrite each owned file through a rename and bump the version after each step.

- **`migrate-data` does not exclude running services. Severity: low today, medium for the next step.** It takes only `locks/migrate.lock`, which nothing else takes, and rewrites `state.json`, `train.json`, the journal and the question queues without their own locks. A concurrent `updateState` between its read and its rename is lost. "Stop the services first" is a hint in an error message. Fix (2 to 3 hours): probe the `supervise`, `collect`, `event-collect` and `train-daemon` locks non-blocking and refuse if held; take each file's lock while rewriting.
- **`migrate --from` into an already-stamped directory hides old-format data. Severity: low.** Any earlier command stamps an empty data directory at the current version (`dataformat.go:93-94`). `migrate` skips the format check (`main.go:655`), copies files, and never writes `format.json` (`main.go` has no reference to it). `SKILL.md` step 2 tells the reader to run `status` first and `migrate` second, which is exactly this order. The mis-stamp is VERIFIED; whether loaders then misread Python-era files is SUSPECTED. Fix (2 hours): when the source has no `format.json`, run the steps over the copied files.
- **A resumable record is out of the migration's reach. Severity: low.** `logs/` is skipped wholesale (`dataformat.go:183`), yet `logs/stack-merge-*.json` is read back to resume a merge (`stack_landing.go:442`). A future change to that record's shape cannot go through `ownDataFiles`. Move it out of `logs/`.
- **Smaller:** nothing asserts that the steps reach `dataFormatVersion`; a one-line test would.

### E3. Python around a Go tool

- `python_imports.go` is a pure-Go tokenizer for the managed project's Python test files (called from `tests_metrics.go:246`). The binary does not run Python locally for it.
- The binary does run `python3` on remote POSIX hosts: the embedded JUnit scanner (`tests_reports.go:922`) and remote agent launch (`remote_agents.go:35-39`). `tool.conf` says `REQUIRES="git gh"` and README lines 622-623 say the tool does not need Python. **Severity: low**; it fails only on a worker without `python3`. VERIFIED. Document the worker requirement.
- `bench.py` (768 lines) is referenced nowhere: not in the README, CI, `scripts/` or `tool.conf`. `browser_smoke.py` appears only at README line 621 and is not in CI. By static check neither is stale; neither was run. They will rot unnoticed. Either run them in a non-gating CI job or move them to `scripts/` with a line saying how.

---

## 3. Performance

### GitHub call volume per cycle (traced by the helper, spot-checked)

N is the number of tracked open PRs.

| Loop | Interval | `gh` processes per cycle |
|---|---|---|
| `supervise` | 300 s | about 5 + 3N to 6N: triage is one `gh pr list` plus one GraphQL and one REST stack probe per PR (`triage.go:188`, `stack_landing.go:181`); then `landingReview` again for every PR (`loops.go:292`), plus queue event, `gh pr checks` and a paginated files call when passable |
| `collect` every tick | 60 s | hosts over ssh; with `--mutate`, `yield-runners` makes 3 list calls plus one jobs call per queued or in-progress run (`yield_runners.go:184`), and `cancel-stale` makes 3 |
| `collect` every 5th tick | 300 s | `lifecycle`: about N/6 batched timeline queries plus about 3 REST calls per PR; `graph`: N sequential `git fetch` and up to N(N-1)/2 `merge-tree`, no `gh` |
| `event-collect` | 90 s | 3 |
| train worker | 180 s per PR | 1 to 3 |
| `status`, TUI tick, dashboard | — | none; local files only |

### P1. The loops are N+1, refetch what they just fetched, and never back off

- **Category:** performance. **Severity: medium.** At a few dozen PRs the loops spend on the order of 1,500 to 3,000 API calls an hour, and a rate-limited cycle retries at full volume at the next interval.
- **Mechanism:** triage issues one GraphQL query per PR although `lifecycle.go:119-131` already batches six PRs per query by alias. The supervisor then fetches largely the same fields per PR seconds later. Lifecycle refetches every open PR on a 240-second TTL whether or not its head moved. `yield-runners` fetches the job list of every active run every minute. There is no ETag use, and `Retry-After` is honoured only in `stack_landing.go:335` and `tests_inventory.go:341`; the loops sleep their normal interval after any failure (`loops.go:436-447`).
- **Interaction with finding 3:** rate limiting is exactly when `gh pr checks` fails without JSON.
- **Status:** VERIFIED by tracing; the hourly total is an estimate, not a measurement.
- **Fix (1 to 2 days):** batch triage by alias; let the supervisor reuse triage rows and call `landingReview` only before a mutation; key lifecycle TTLs on an unchanged head; skip a cycle when `gh` reports a rate limit and honour `Retry-After`.

### P2. `sync` holds the state lock across GitHub calls

- **Category:** performance. **Severity: medium.** Every other writer of `state.json` (`pr`, `agent`, `cert-state`, `log`, the host collector) blocks while `gh pr list` runs, up to 90 seconds each when GitHub is slow. Train workers call `pr-coord pr` and `log` for every status change, so they stall too.
- **Where:** `coord.go:206` opens `updateState`; the `sync` case at `coord.go:238-243` calls `coordSync` inside the callback, which runs `gh pr list` (`:395`) and one `gh pr view` per missing PR (`:426`).
- **Status:** VERIFIED.
- **Fix (1 to 2 hours):** fetch first, then take the lock and apply.

### P3. `gh pr list --limit 100` silently truncates

- **Category:** performance and correctness. **Severity: medium for large repositories, none below 100 open PRs.** Tracked PRs beyond the first 100 open ones drop out of triage, so the supervisor never visits them, and `yield-runners` and `cancel-stale` do not see them either.
- **Where:** `triage.go:274`, `coord.go:395`, `yield_runners.go:148`, `cancel_stale.go:110`. The list is repository-wide and filtered by author afterwards. `coordSync` then treats truncated PRs as missing, looks each up, and overwrites its stage with `open` (`coord.go:415-438`). The Actions run lists (`per_page=100`, first page only) have the same shape.
- **Status:** VERIFIED by reading.
- **Fix (under 1 hour):** filter in `--search`, or raise the limit and warn when the result length equals it.

### P5. Nothing is pruned

- **Category:** growth. **Severity: medium.** After months, the 5-minute lifecycle run and the `/lifecycle` page carry every PR ever tracked, and `logs/`, `retries/` and `locks/` only grow.
- **The costly chain:** `state.json`'s `prs[]` is the one list in that file with no cap (`coord.go:31-34` caps log, certs, agents and runs). `lifecycle.go:469-479` feeds every entry into the timeline cache, which marks it used, and `Save` keeps every used key (`:299-313`), so the 7-day eviction never applies. The cache is loaded and rewritten whole every run.
- **Other unpruned paths:** `logs/retry-*.log`, `retries/*.json`, `locks/retry-*.lock`, certification logs, `logs/stack-merge-*.json`, `cert-plans/`, per-PR and per-run marker files in `locks/` (`rerun-*`, `jumped-*`, `lane-sim-*`, `land-pr-*.lock`), the `tests_inventory_*` cache directories, `archive/`, and the refs `refs/coord/{graph,lane,train}/N` in the main checkout, which pin merged PR heads against gc. `train.json` rows leave only by `train remove`.
- **Events journal:** compaction drops at most up to the slowest consumer's cursor, and nothing deletes a consumer (`events.go:111-121`), so one abandoned `--consumer NAME` pins the journal for good. The TUI and dashboard parse it on every load.
- **Status:** VERIFIED (writers traced; the only `os.Remove` calls in the tool target markers and admissions).
- **Fix (about 1 day):** a `prune` step in the collect loop: drop merged and closed `prs[]` rows after about 14 days, delete logs, retry records, plans and markers older than 30 days, delete refs of closed PRs, and expire event consumers idle for N days.

### P7. Smaller performance items

All low severity, all VERIFIED by reading.

- **The TUI re-parses every data file every 2 seconds** with no mtime check (`tui.go:5182-5202`, `:440-509`), including a full decode of `lifecycle.json`. `lifecycle_page.go:21-56` already has the stat-and-skip pattern. 2 to 3 hours.
- **Graph does one `git fetch` per PR** (`graph.go:123-124`); one fetch with N refspecs would do. 1 hour.
- **One unresolvable PR number fails its whole lifecycle batch of six** (`lifecycle.go:145-146` discards partial data when `errors` is present). The discard is VERIFIED; the trigger is SUSPECTED. 1 hour.
- **Each state update from a loop spawns a full `pr-coord` child** (`loops.go:27`, `train.go:133`, `:162`) that re-reads the config and rewrites `state.json` with an fsync (about 6.5 ms). `trainStatusImpl` also ignores that child's exit status (`train.go:162`).

### Benchmarks

One iteration each on this machine, with the unit tests running at the same time, so indicative only.

| Benchmark | Time |
|---|---|
| Dashboard `/` (30-PR fixture) | 1.43 ms, 1.0 MB allocated |
| Dashboard `/state.json` | 0.42 ms |
| Events journal poll, 500 / 5,000 events | 0.39 ms / 2.34 ms |
| State load / save | 0.55 ms / 6.5 ms (fsync) |

Dashboard request cost is fine: `/` re-reads six small files per request, `/lifecycle` and `/tests` are cached on file mtimes, and no handler reads whole logs. `perf_bench_test.go` and `bench.py` cover dashboard rendering, journal reads and end-to-end `status`/`lifecycle`/`tests` against a stub `gh`. Nothing measures what actually scales badly: `gh` call counts per cycle, `graph`, TUI reload, or large histories. CI runs no benchmarks.

---

## Checked and found sound

- **State files are written atomically.** `state.WriteFileAtomic` writes a temporary file in the same directory, fsyncs and renames (`internal/state/state.go:452-479`). `train.json`, `state.json`, the question queues, retry records and the lane holders are all read-modify-written under an `flock` (`train.go:141-157`, `runtime.go:343-357`, `retries.go:116`, `lane.go:152`).
- **One daemon per role per data directory.** `train run`, `supervise`, `collect` and `run` each take a non-blocking lock; the train worker and the supervisor share `land-pr-N.lock`, so they cannot enqueue the same PR at once.
- **Native stack landing.** Lower members must be merged before submission and are re-read in the preflight (`landing.go:558-607`); auto-merge on a stack member stops landing; unknown membership stops landing instead of falling back. The merge-async journal writes `submitting` before the PUT and never repeats an indeterminate submission (`stack_landing.go:442-501`); a pending operation is verified against action, head and method before it is followed.
- **Certification cannot go stale by construction.** Verdicts are commit statuses on the exact SHA; `reconcile` reads statuses for the recorded SHA only; `cert-pr --head` declines on a changed head.
- **Refresh does not destroy work.** `trainRefresh` refuses a dirty worktree (except leftover generated files), keeps unpushed local commits that build on the remote branch, refuses a diverged or wrong branch, pushes without force, and re-checks head and eligibility immediately before pushing (`train.go:642-869`). It returns the PR to draft before pushing a new head.
- **Worktree cleanup.** `worktree-clean` is a dry run by default, takes only explicitly named paths under the managed root, skips anything with a live train entry, any dirty tree (untracked included), any HEAD not reachable from a remote-tracking ref and any tree another worktree links into, and uses `git worktree remove` without `--force` (`wt_clean.go:224-271`). The certification worktree's `reset --hard` runs only when index and files still equal the tip the tool prepared (`worktrees.go:129-158`).
- **Yielding runners.** Only owner-authored, same-repository, `pull_request` runs at the current head whose jobs have all not started are cancelled; merge-group runs are never touched; cancelled runs are remembered and rerun (`yield_runners.go:206-217`, `:269-301`).
- **Merge flags.** `--admin` and `--disable-auto` are refused and `--auto` required (`landing.go:757-760`); the configured check gate fails closed when no required checks are configured (`landing.go:277`).
- **Shell quoting.** One helper (`shell.go:13-39`) is used for every POSIX remote command; placeholders are expanded per argv element before quoting. ssh aliases must match a pattern that cannot start with `-` (`internal/config/config.go:26`, `:781-785`). The Windows agent path sends a constant bootstrap and passes every value as base64 JSON on stdin. `rsync --delete` always targets `rt-<basename>` with a validated basename and a mandatory `.git` exclude.
- **Credential path.** The `agent-env` token travels on stdin only and never appears in argv, logs or error text on either platform.
- **Dashboard answers.** The POST handler requires a per-process token compared in constant time (`dashboard.go:233`), and answers are off unless `dashboard.allow_answers` is set.
