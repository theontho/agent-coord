# agent-coord audit: observability half (TUI, usage, quota, fleet)

Scope: `tools/agent-coord/` files `tui.go`, `tui_*.go`, `usage*.go`, `quota*.go`, `fleet.go`, `org_credits.go`, `provider_status.go`, `sessions.go`, `bedside_*.go`, `jobs_bedside.go`, `auth_http.go`, `sampling.go`, `explain.go`, `plan.go`, `cli.go`. Read-only. Line numbers are from the working tree on branch `fix-test-hermetic-paths` (HEAD 7a08236).

Depth was uneven. I read `tui.go` (model, event loop, render frame, redaction), `usage.go`, `usage_rollup.go`, `usage_prices*.go`, the Claude and Codex parsers, the fleet collector and cache, `auth_http.go` and the bedside SSH setup closely. I only skimmed `quota.go`, `org_credits.go`, `quota_history.go`, `tui_jobview.go`, `sampling.go`, `explain.go`, `plan.go`, `sessions.go` and the Cursor/Gemini/Copilot/Grok/Amp/Hermes parsers, so the absence of findings there is not a clean bill.

Context that shapes several findings: `tui.go` was first committed on 2026-12-13 and has had 22 commits in three days. It is 10,263 lines, in a flat `package main` of about 78k non-test lines.

Each finding is marked VERIFIED (traced in code) or SUSPECTED (plausible, needs a test).

---

## A. Engineering and maintainability

### A1. The fleet/local projection rules are written out four times

- **Category:** maintainability, stale-data risk
- **Severity:** high. Every new data source or tab must be added to four hand-written copies of the same decision table, and the copies already differ.
- **Status:** VERIFIED (read all four sites and compared them).
- **Where:**
  - `tui.go:1193-1298` (`applyUsageMsg`)
  - `tui.go:2225-2317` (the `f` fleet toggle in `handleKey`)
  - `tui.go:9250-9318` (`applyDumpFleet` in the `--dump` path)
  - `tui.go:9979-10012` (the `r` refresh handler)
  - smaller variants in `applyQuotaMsg` (1484), `applyOrgCreditsMsg` (1528) and `applyInboxMsg` (`tui_inbox.go:589`)
- **Mechanism:** The model holds raw sources (`local*` fields, `snap.fleet`, disk caches) and also a derived `snap` that is what gets rendered. The rule for deriving `snap.{linked, recentJobs, jobsPower, quotas, orgCredits, inboxMessages, alerts}` and their `loaded*`, `*Fleet` and `*Err` flags from (fleet on/off, include-local, all-offline, sources) is re-implemented at every place a source changes.
- **Differences between the copies:**
  - `applyUsageMsg` only merges local quotas `if incLocal && m.localLoadedQuotas`; the dump path merges `if incLocal`.
  - The dump path passes `includeFleetLocal=true` to `tuiMergeFleetAndLocalQuotas`; the refresh handler passes `false`.
  - `applyUsageMsg` has an `else if !allOffline` fallback to local linked sessions and jobs; the dump path has none.
- **Consequence for tests:** dump-based tests exercise a different projection from the interactive loop.
- **Fix:** Make the snapshot a pure function of the sources.
  - Keep `sources{local, fleet, caches}` and `view{tab, window, group, agent, fleetEnabled, hostFilter}` in the model.
  - Write one `project(sources, view) tuiSnapshot`.
  - Handlers only assign into `sources` and mark the model dirty.
  - Redaction becomes the next stage of the same pipeline (sources, project, redact, render), which removes the need for `bumpSnapGen` calls scattered at 12 sites.
- **Effort:** 2-3 days. The existing dump tests act as a regression net.

### A2. The event loop lives inside a 1,026-line function and cannot be tested

- **Category:** maintainability, testability
- **Severity:** high. The logic that decides what is fetched when is the part most likely to regress and has no test.
- **Status:** VERIFIED.
- **Where:** `tui.go:9142-10168` (`cmdTUI`).
- **Mechanism:**
  - Twelve `start*Refresh` closures (9605-9899), `processKeyEvent` (9941-10056) and the `select` loop (10059-10166) all capture `m`, `tr`, `cfg`, ten channels and several loop-local variables (`usageReqSeq`, `usageCancel`, `lastScanAt`, `orgCreditsTTL`).
  - The function returns early unless stdin and stdout are TTYs (9401), so none of the closures is reachable from a test.
  - Tests cover `handleKey`, `apply*Msg` and `renderFrame`, but not scheduling: in-flight guards, sequence numbers, tick cadence, cancel behaviour.
  - The `--dump` branch (9156-9399) is a second, synchronous implementation of the same loading.
  - The pattern "guard flag, goroutine, typed message, channel, apply function, bump generation, draw" is written out by hand ten times.
- **Cost of adding a tab (relevant to issue #95):** the touchpoints I counted are:
  - `tuiTab` constant plus two name arrays (`tui.go:21-48`) and `parseTuiTab` (1628)
  - `tuiSnapshot` data field plus `loaded*`, `*Err`, `*Fleet` flags (154-216), and matching `local*` fields on the model
  - a new message type, channel, `start*` closure, `select` case and tick hook inside `cmdTUI`
  - the same load again in the dump branch
  - the four projection sites from A1
  - `redactCacheKey` (406) and a new section in the 621-line `tuiRedactSnapshotWithPeers` (`tui_interact.go:684`)
  - the `renderFrame` switch (4263), `activateSelected` (2343), two footer switches (4693, 4712), `rowCount` (2764), per-tab branches in the 518-line `handleKey`, and the help text
  - for fleet support: the remote shell script (`fleet.go:614`), `fleetRemotePayload`, `fleetHostResult`, a `Merge*` function and `FleetSnapshot`
  - That is about 15 edits across 4 files, most of them in `tui.go`. There are 41 `m.tab ==` or `switch m.tab` sites today.
- **Target structure (stays inside `tools/agent-coord/` so `scripts/release-tag` hashing is unaffected):**
  1. `internal/tuikit/`: terminal raw mode, key and mouse decoder, frame flusher, `Fit`/`Box`/`SideBySide`/viewport, braille charts, palette. No knowledge of agent-coord. This is also the unit shared with pr-coordinator (see A3).
  2. A `Source` abstraction, one per dataset:
     ```go
     type Source[T any] struct {
         Name  string
         TTL   time.Duration
         Fetch func(ctx context.Context, view View) (T, error)
     }
     ```
     A generic runner owns the in-flight guard, sequence number, context, timeout, the loaded/cached/refreshing/error state and delivery to the loop. That replaces the ten hand-written closures and the roughly 30 `loaded*`/`refreshing*`/`*Err`/`*FromCache` booleans with one `SourceState[T]` per dataset. The "Loading / Error / Cached+Refreshing / True Empty" contract in #95 is then enforced by the type.
  3. A `Tab` interface:
     ```go
     type Tab interface {
         ID() string
         Title() (long, short string)
         Sources() []SourceID
         Rows(snap *Snapshot) int
         Render(ctx RenderCtx, snap *Snapshot) []Block
         HandleKey(ev KeyEvent, snap *Snapshot) Action
         FooterHints() string
         Redact(snap *Snapshot, r *Redactor)
     }
     ```
     One file per tab (`tab_overview.go`, `tab_usage.go`, `tab_quotas.go`, `tab_sessions.go`, `tab_jobs.go`, `tab_inbox.go`) registered in a slice. Adding Ports or Disk-pool becomes one new file plus one registry line plus, optionally, one `Source`.
  4. `loop.go`: `func runLoop(io TermIO, clock Clock, m *Model, sources *Runner)`. `cmdTUI` builds the real `TermIO`; `--dump` and tests build a fake one and drive the same loop with scripted keys and a fake clock.
  5. `Action` values returned from `HandleKey` (`Requery`, `Refresh`, `ForceQuota`, `OpenSession{...}`, `RunCommand{...}`) instead of the current `(requery, refresh, forceQuota bool)` triple plus side-channel flags such as `inboxNeedsRefresh`, `sessionViewNeedsFetch`, `quotaHistNeedsFetch`. `RunCommand` is the hook the interactive lease controls in #95 need (see B4).
- **Effort:** about 1.5-2 weeks done incrementally. Suggested order: extract `tuikit`; add the `Source` runner and move one source at a time; do A1; then split tabs. Each step is separately shippable.

### A3. The two TUIs are copy-paste and have already diverged in both directions

- **Category:** duplication
- **Severity:** medium. Fixes land in one tool only, and one of the missed fixes is a security hardening (C1).
- **Status:** VERIFIED (per-function diff of the two trees).
- **What is identical:** `tui_termios_darwin.go`, `tui_termios_linux.go`, `tui_unix.go` vs `tui_term_unix.go`, `tui_windows.go` vs `tui_term_windows.go` (0 differing lines), and the functions `tuiSideBySide`, `tuiFormatAge`, `tuiSelectRow`, `parseSGRMouse`, `parseX10Mouse`, `hitTab`.
- **What has diverged:**
  - `tui_braille.go` (614 vs 631 lines, about 340 differing lines): agent-coord has allocation-free SGR writers that pr-coordinator lacks.
  - `tuiFit`, `tuiVisibleWidth`, `stripANSI`: pr-coordinator's versions drop non-SGR escapes, strip C0/C1 controls and measure wide runes with `tuiRuneWidth`. agent-coord's do not.
  - `tuiDecodeKeysStream` (130 differing lines): agent-coord has the split-escape flush timer and `tuiFrameFlusher` diff rendering from #97. Neither `tuiEscFlushDelay` nor `tuiFrameFlusher` exists in `pr-coordinator/tui.go`.
  - The privacy redactor's `scrubText`.
- **Is a shared package feasible?** Not as an ordinary shared module.
  - The tools are separate Go modules.
  - `scripts/release-tag` hashes only `tools/<tool>/**/*.go`, `go.mod` and `go.sum`, and must match skill-dump's `source_hash`.
  - A third module with a `replace` directive would change a binary without changing its tag.
- **Fix:** keep one canonical copy and generate the second.
  - Put the canonical source in `tools/agent-coord/internal/tuikit/`.
  - Add `scripts/sync-tuikit` that copies it to `tools/pr-coordinator/internal/tuikit/` with a "Code generated, DO NOT EDIT" header.
  - Add a `--check` mode run by both CI workflows.
  - Both copies stay inside their tool directory, so hashing and skill-dump need no change.
  - Start with the leaf helpers (terminal, decoder, flusher, fit/box/viewport, braille, redactor core); that is roughly 2,000 lines per tool.
- **Effort:** 2-3 days, including reconciling the diverged functions by taking the stricter of each.

### A4. Status is an untyped `map[string]any`, and a fixture hides a dead field

- **Category:** correctness, maintainability
- **Severity:** medium. The Jobs detail drawer never explains why a queued lease is waiting, which is one of the items #95 asks for.
- **Status:** VERIFIED.
- **Where:** `tui.go:8815` reads `l["why"]`. The coordinator sets `m["reason"] = c.queueReason(x)` at `ops.go:1060`, and `Lease.Reason` is tagged `json:"reason"` (`types.go:62`). No status producer emits `why` on a queue item.
- **Why tests did not catch it:** the fixture at `tui_fleet_all_tabs_test.go:184` hand-builds a queue item with `"why": "waiting for gpu"`.
- **Mechanism:** the TUI, `cmdStatus` (285 lines, `cli.go:1754`), redaction and the fleet merge each index the status map by string key. Nothing ties those keys to what `opStatus` emits. The redactor works the same way, as an allow-list of known keys (`tui_interact.go:723-806`), so a new status field is unredacted by default.
- **Fix:**
  - Immediate: read `reason`.
  - Structural: define `StatusView`, `LeaseView`, `QueueItem`, `LockView` structs, decode the status reply once at the client boundary, and build test fixtures by marshalling the coordinator's own types.
- **Effort:** one line for the bug; 1-2 days for the typed view.

### A5. Function-variable seams make tests serial and have leaked into production code

- **Category:** testability
- **Severity:** medium. The suite cannot run in parallel, and one production code path now behaves differently when a test hook is installed.
- **Status:** VERIFIED (counts by grep).
- **Numbers:** 37 package-level `*Fn` variables in non-test code (`callFn`, `nowFn`, `fleetSSHRunFn`, `tuiFetchInboxFn`, `sqlite3RunFn`, `jobBrailleRenderFn` and others); 138 reassignments in tests; zero `t.Parallel()` calls in 88 test files (39.6k lines).
- **The leak:** `tui_inbox.go:105` uses `reflect.ValueOf(readHistoryFn).Pointer() != reflect.ValueOf(readHistory).Pointer()` to detect that a test replaced the seam and bypass the stat cache. The cache path is therefore the one path those tests do not exercise.
- **Related global state:** `alertHistoryCache`, `remoteBedsideCache`, `fleetPeerQuotaMem`, `fleetConfigHostsCache`, `fleetHostnameCache`, each with a `reset*` helper that tests must remember to call.
- **Fix:** pass an explicit dependency struct:
  ```go
  type Deps struct {
      Coord   CoordClient
      SSH     SSHRunner
      Clock   Clock
      FS      fs.FS
      History HistoryReader
  }
  ```
  held by `tuiModel`, `FleetCache` and `UsageTracker`. Caches become fields of those owners. This falls out naturally from the `Source` runner in A2, so do it per source as each is migrated rather than as a separate project.
- **Effort:** incremental; about 0.5 day per seam family.

### A6. Any TUI change restarts the scheduler daemon on every machine

- **Category:** operations
- **Severity:** medium. A cosmetic TUI fix restarts the lease daemon fleet-wide at the next `skill-dump update`.
- **Status:** VERIFIED from the config and the hash script. I did not observe an actual update.
- **Where:** `tools/agent-coord/tool.conf` sets `RESTART_ON_CHANGE="agent-coord.service"`. `scripts/release-tag` hashes every non-test `.go` file. Daemon, CLI and the roughly 50k lines of TUI/usage/quota/fleet code are one `package main` and one binary.
- **Fix options:**
  - Compute a second "daemon hash" over the files the server path needs (after the `internal/` split in A2, hash everything except `internal/tui*` and `internal/usage*`) and restart only when it changes. This needs a matching skill-dump change.
  - Or have the unit compare the running daemon's embedded daemon hash before restarting.
- **Effort:** 1 day after the package split.

---

## B. Performance

Per-frame render cost is not a problem. Measured on this machine with `go test -bench ... -benchtime 3x`:

| Benchmark | Time per op |
| --- | --- |
| `TUIRenderFrame` Overview 130x32, privacy 0 | 57 µs |
| `TUIRenderFrame` Overview 130x32, privacy 2 | 105 µs |
| `SessionViewScrubRedraw` | 66 µs |
| `UsageTrendHoverRedraw` | 37 µs |
| `QueryRollup` 365d by day | 0.7 ms |
| `BuildUsageRollup` | 2.5 ms |
| `UsageTrackerScan` warm, unchanged | 1.0 ms |
| `UsageTrackerScan` cold, 16 files, 4,000 lines | 12.9 ms |

The costs are in I/O and process fan-out.

### B1. A fleet pull runs about ten CLI processes per peer over a fresh SSH connection, all or nothing

- **Category:** performance, resilience
- **Severity:** high for fleets with a slow or loaded peer. A host that needs more than 6 s shows as offline even though it is reachable, and every refresh waits for the slowest host.
- **Status:** VERIFIED for the mechanism. I did not measure against a real peer.
- **Where:** `fleet.go:614-679` (script), `fleet.go:566-589` (SSH), `fleet.go:2735-2748` (fan-out), `fleet.go:30` (`DefaultFleetTimeout = 6s`).
- **Mechanism:**
  - The remote script runs, in sequence: `status`, `usage --rollup`, `usage --live`, sometimes `usage --by repo`, `quota --cached`, `credits --cached`, `usage --sessions` (with a retry), `jobs`, `inbox`, `alerts`.
  - Each of the three or four `usage` invocations is a new process that re-reads and re-parses `usage.json` (3.7 MB on this machine), re-globs and stats every agent log, and rewrites the state file if anything changed.
  - Output is one `printf` at the very end. A context kill at 6 s yields nothing, so the host is reported offline rather than partial.
  - SSH has no `ControlMaster`/`ControlPersist`, so every pull pays a full handshake. The same is true of the peer-quota pull, the quota-history pull, the bedside stream and inbox send.
  - `CollectFleet` does `wg.Wait()` over all hosts, so fast hosts' data is held until the slowest answers or times out.
- **Fix:**
  1. Add one subcommand on the peer, `agent-coord fleet-export --since S --json`, that loads state once, scans once and emits a versioned payload. Keep the shell script as a fallback for old peers.
  2. Add `-o ControlMaster=auto -o ControlPath=<state>/ssh-%C -o ControlPersist=60` through a single `sshArgv()` helper (see D1).
  3. Deliver per-host results as they arrive so the UI fills in progressively and a slow host only delays its own rows.
- **Effort:** 3-4 days.

### B2. The usage refresh timeout is checked after the work, not enforced, and cancelling throws away fleet work

- **Category:** performance, UX
- **Severity:** medium. It can show "refresh timed out" while holding a complete result.
- **Status:** VERIFIED for the logic. SUSPECTED for how often it bites; that needs a test with a slow fake scan and a slow `fleetSSHRunFn`.
- **Where:** `tui.go:9605-9693`, `fleet.go:3501-3517`.
- **Mechanism:**
  - `startUsageRefresh` creates an 8 s context, but `tuiFetchUsageData` (scan, query, linked report) takes no context. The goroutine checks `ctx.Err()` only after it returns (9636). If the scan took longer, the finished report is discarded and a timeout error is sent, at whatever time the scan happened to finish. The next attempt is the 60 s tick.
  - This machine has 1.8 GB of Claude logs and 2.0 GB of Codex logs, so a cold first scan is the likely trigger.
  - The 8 s budget also covers the fleet pull that follows the local work. The fleet flight allows 6 s per host plus 2 s. So local work over about 2 s plus one slow peer converts a partial fleet result into a total timeout.
  - When the caller's context ends, `waitFlight` drops the waiter count to zero and cancels the flight. The SSH processes are killed and nothing is cached, so the next refresh starts from zero.
  - Key-driven refreshes on the non-instant paths (group by PR, bedside compare, sub-24h windows, legacy peers) call `startUsageRefresh` unconditionally (`tui.go:9953`). Each one cancels the previous one's fleet flight.
- **Fix:**
  - Split into independent sources: local scan, local linked, fleet. Give each its own deadline. Keep whatever finished.
  - Let fleet flights run to completion and populate the cache even with zero waiters (detach from the caller's cancel).
  - Pass a context into `Scan` so the worker loop stops at file boundaries, and surface progress ("scanning 412/1327 files") instead of a timeout on first run.
- **Effort:** 2 days, or free with the `Source` runner in A2.

### B3. `usage.json` is one monolithic file, rewritten whole, shared by several processes without a lock, and discarded silently if unreadable

- **Category:** performance, data durability
- **Severity:** medium. The steady-state cost is small; the failure mode is irreversible loss of history.
- **Status:** VERIFIED for the mechanism. I did not reproduce a loss.
- **Where:** `usage.go:187-217` (`ensureLoaded`), `usage.go:849-1093` (`Scan`), `usage.go:583-617` (`discoverLogFiles`).
- **Mechanism (cost):**
  - Every scan globs 11 patterns and stats every match (1,327 files here), then five more surface scanners run.
  - If any file grew, the whole state (per-file offsets and parse contexts, dedup keys, all 15-minute buckets for 365 days) is marshalled and rewritten, plus the rollup.
  - The TUI does this every 60 s. Each `agent-coord usage` call does it. Each fleet pull from each viewer does it three or four times on each peer (B1).
  - There is no cross-process lock. Writes are atomic, so the result is last-writer-wins and wasted rescans rather than corruption.
- **Mechanism (loss):** `ensureLoaded` treats a read error, a JSON error or `Version != usageStateVersion` identically: start from empty, with no message. The next scan then overwrites the file. Buckets are retained for 365 days, but the vendors rotate their raw logs much sooner (Claude Code's default cleanup is about 30 days). A version bump or one truncated file therefore silently discards up to 11 months of usage that cannot be rebuilt. `--bedside` can recover some of it only if bedside was also running.
- **Fix:**
  - On unmarshal failure or version mismatch, rename the old file to `usage.json.bad-<ts>` or `.v<N>` and print one warning.
  - Add a migration step for version bumps.
  - Split the state: an append-only `usage-buckets/YYYY-MM.jsonl` (immutable history) and a small `usage-offsets.json` (hot, rewritten). A scan then writes kilobytes.
  - Take an advisory lock around scan and save so concurrent processes reuse each other's work.
- **Effort:** 0.5 day for the backup and warning; 3 days for the split.

### B4. Sending an inbox message blocks the UI goroutine on SSH

- **Category:** responsiveness
- **Severity:** low today, but it is the template for the interactive lease controls in #95.
- **Status:** VERIFIED.
- **Where:** `tui_inbox.go:1003` calls `tuiSendInboxToHostFn` from inside `handleKey`. `defaultTuiSendInboxToHost` (`tui_inbox.go:535-553`) runs `ssh` with an 8 s timeout. The local path goes through `callFn`, which has a 30 s dial and deadline (`client.go`).
- **Mechanism:** nothing is drawn and no key is processed until the call returns. There is no "sending..." state.
- **Fix:** add a `RunCommand` action (A2 item 5) executed off-loop, with pending, ok and error states shown in the footer, and a confirmation step for destructive commands. Build this once before adding `release`, `unlock` and `demote` to the TUI.
- **Effort:** 1 day.

---

## C. Correctness

### C1. Untrusted strings reach the terminal with escape sequences intact

- **Category:** security, correctness
- **Severity:** high in principle (terminal escape injection into the operator's terminal). Exploiting it needs an agent or peer that emits control bytes.
- **Status:** VERIFIED by reading the code. I did not build a proof of concept.
- **Where:** `tui.go:3391-3427` (`tuiFit`), `tui.go:3369` (`tuiVisibleWidth`). Only inbox text and alert detail are cleaned (`sanitizeInboxControl`, `tui_inbox.go:1147`). I found no validation of labels or agent names on the coordinator side (grep for sanitise/printable/control in `ops.go`, `reqargs.go`, `cli.go`).
- **Mechanism:**
  - `tuiFit` copies any `ESC [ ... <letter>` sequence through verbatim and writes all other bytes, including `ESC ]` (OSC), BEL, CR and C1 controls.
  - Fields rendered raw include: session and PR titles (model-generated `ai-title`/`custom-title` from logs, `tui.go:6103`, `6922`, `6947`), lease labels (`8811`), lock names and reasons (`8899-8912`), agent names, branch and repo names, and everything a fleet peer returns in its JSON payload.
  - A lease started with a label containing an OSC 52 sequence, or a peer returning one in a title, can write to the clipboard, retitle the window, or repaint parts of the screen.
  - An embedded `\n` breaks the frame's line accounting, because the frame is split on newlines (`tui.go:3324`).
  - Width is counted in runes, not cells. CJK and emoji titles overflow their column and wrap the row.
- **Evidence it is a known problem:** `tools/pr-coordinator/tui.go`'s `tuiFit` already drops every non-SGR escape, strips C0/C1 and uses `tuiRuneWidth`. That fix never reached this tool (A3).
- **Fix:** port pr-coordinator's `tuiFit`, `tuiVisibleWidth` and `stripANSI`. Also sanitise once at ingestion in the snapshot projection, so `--json` and plain CLI output benefit.
- **Effort:** 0.5 day, plus a fuzz test that asserts no output byte below 0x20 other than the renderer's own SGR.

### C2. The same "7d" window means two different things depending on which code path produced the number

- **Category:** correctness (window boundaries)
- **Severity:** medium. Totals and costs for 7d, 30d and 365d change by up to a day's usage when a background refresh lands, and the TUI disagrees with `agent-coord usage --since 7d`.
- **Status:** VERIFIED (read both query functions and both call paths).
- **Where:** `usage.go:1556` versus `usage_rollup.go:192-203`.
- **Mechanism:**
  - `UsageTracker.Query` uses a rolling window: `fromTS = now - sinceSec`.
  - `QueryRollup` uses local calendar days: `ceil(sinceSec/86400)` days ending today, that is today plus the six previous days for 7d.
  - In local mode the TUI uses the rollup for instant re-queries (`tryInstantUsageRequery`, `tui.go:5290`) and `tr.Query` for the background refresh (`tuiFetchUsageData`, `tui.go:1705`, applied at `1337`).
  - Pressing `w` shows the calendar figure. The 60 s tick then replaces it with the rolling one.
  - Fleet mode always uses rollups (`fleet.go:1235`), so toggling `f` also changes the local host's total.
- **Fix:** pick one definition and use it everywhere. Calendar days match the daily chart. Either make `Query` take the same day bounds for windows of 24h or more, or route all such TUI queries through `QueryRollup`. Label the header accordingly ("7d, since Mon 00:00").
- **Effort:** 0.5-1 day plus test updates.

### C3. A panic in any background goroutine leaves the terminal in raw mode with mouse tracking on

- **Category:** terminal state
- **Severity:** medium. After a crash the shell echoes nothing and every mouse movement prints escape codes until the user runs `reset`.
- **Status:** VERIFIED that there is no protection. I did not trigger a panic.
- **Where:** `tui.go:9405-9421` sets up `defer restore()` and the leave sequence in `cmdTUI`. There is no `recover()` anywhere in `tui*.go`, `usage*.go`, `fleet.go` or `quota*.go`.
- **Mechanism:**
  - Deferred functions in the main goroutine do not run when another goroutine panics.
  - `cmdTUI` starts about a dozen goroutines that parse other vendors' log formats and do unchecked work on `map[string]any`.
  - The TUI enables `?1003h` any-motion mouse reporting, which makes the aftermath noisy.
  - SIGHUP and SIGQUIT are also not handled; only SIGTERM and Interrupt are.
- **Fix:**
  - Start every goroutine through a `tuiGo(name, fn)` helper that recovers, restores the terminal through a shared `sync.Once`, then re-panics or reports the error on a channel so the loop exits cleanly with the stack trace printed after the alt screen is left.
  - Add SIGHUP and SIGQUIT to `signal.Notify`.
  - Redirect `os.Stderr` writes during the TUI: `usage.go:261`, `265`, `1062`, `1080` print to stderr from the scan goroutine straight into the alt screen.
- **Effort:** 0.5 day.

### C4. Privacy mode leaves lock names in clear, and redaction is a deny-list with three copies

- **Category:** privacy
- **Severity:** low to medium. One confirmed leak at `--privacy 1`, and a structure that makes the next one likely.
- **Status:** VERIFIED for lock names and for the duplication. I did not find a leak of host, repo, path, email or session title in the paths I traced.
- **Where:** `tui_interact.go:783-806` (local locks), `tui_interact.go:1134-1175` (`redactMapList`), `tui.go:8899-8912` (render).
- **Mechanism (the leak):** lock redaction aliases `host`, `agent` and `reason`. The lock's name is the map key locally and the `name` field in fleet data. It is copied through and rendered. Lock names are user-chosen identifiers such as a VM or device name.
- **Mechanism (the structure):**
  - Redaction is applied after the fact to a copy of the snapshot, field by field. Anything not listed is shown.
  - Three further layers patch the remainder: a regex scrub for emails, home paths and private-suffix hostnames; string replacement on the footer notice (`tui.go:4522-4570`); a currency-symbol regex over rendered lines at level 2.
  - The same record types are redacted by separate hand-written copies: linked sessions inline at `tui_interact.go:933-996` and again in `RedactLinkedSession` (`tui_sessionview.go:1317`); quotas and org credits once for local and once for fleet (`1020-1070` versus `1183-1225`).
  - The copies already differ. The fleet quota copy does not scrub `Payable.Summary`. The fleet PR copy does not alias `Agents`.
- **Fix:**
  - Immediate: alias lock names.
  - Structural: have each type implement `Redact(r *Redactor)` once, next to its definition. In the tab structure from A2, make a tab receive only a snapshot that has already passed through `Redact`, so a new field or tab is hidden unless someone opts it in.
  - Add a property test: fill every string field of a snapshot with a unique sentinel, render every tab at 150x42 and 44x24 at privacy 1 and 2, and assert that no sentinel appears.
- **Effort:** 1 hour for lock names; 2 days for the per-type `Redact` and the sentinel test.

### C5. Cost estimates use prefix matching, so unknown variants are priced as their family, and costs are frozen at scan time

- **Category:** cost accuracy
- **Severity:** medium. Wrong numbers are shown with no "unpriced" flag, and correcting the price table does not correct history.
- **Status:** VERIFIED for the mechanism. The specific list prices in the examples are from my own knowledge and should be checked.
- **Where:** `usage_prices.go:202-224` (`Match`), `usage_prices_data.go`; estimation sites such as `usage_parse.go:668` and `1002`; aggregation at `usage.go:1590-1598`.
- **Mechanism (prefix matching):** `Match` takes the longest table key that is a prefix of the normalised model name. Any variant not in the table silently inherits its family's rate:
  - `gpt-5-mini` and `gpt-5-nano` match `gpt-5` (1.25/10 per million tokens, about five times the mini rate).
  - `o3-mini` and `o3-pro` match `o3` (2/8; `o3-pro` is roughly ten times that).
  - `gemini-2.5-flash-lite` matches `gemini-2-5-flash`.
  - A future `claude-opus-4-9` would match `claude-opus-4` at 15/75 although its nearest neighbours are 5/25.
  - Rows priced this way are not marked as estimated.
- **Mechanism (frozen costs):**
  - `Estimate` runs when a log line is parsed and the result is stored in the 15-minute bucket. `Query` and the rollups only sum stored costs.
  - Updating the binary or `prices.toml` re-prices nothing.
  - Buckets scanned while a model was unknown stay unpriced. The CLI hint at `usage.go:2005` ("add to prices.toml") therefore does not fix the rows it is printed under.
  - The only reset is deleting `usage.json`, which loses rotated history (B3).
- **Mechanism (no freshness signal):** the table is an embedded Go constant with no "as of" date. Nothing in CI or at runtime says it is stale.
- **Fix:**
  - Store tokens only in buckets (they already carry model and the token classes) and price at query time. Keep logged costs where the agent recorded its own (pi, grok, opencode, copilot credits) in a separate `logged_cost` field. That needs a 1h-cache-write and long-prompt token split in the bucket to stay exact.
  - Require an exact key or an explicit wildcard entry (`"gpt-5-*"`) for a match. Report family fallbacks in a `price_fallbacks` list beside `unpriced_models`.
  - Add `prices_as_of = "YYYY-MM-DD"` to the table and show "prices as of ..." in the Usage footer once it is older than about 60 days.
- **Effort:** 2-3 days including a state migration.

### C6. Fleet rollups are keyed by each host's local date

- **Category:** time zones
- **Severity:** low, and only for fleets that span time zones.
- **Status:** SUSPECTED (read the code; no multi-zone test exists that I could find).
- **Where:** `usage_rollup.go:97-158` (build), `usage_rollup.go:289-308` and `399-410` (merge).
- **Mechanism:** each peer buckets by its own `Local()` calendar day and sends `Day` as a string. The viewer merges rows by comparing that string with its own `today` and `startDate`. A peer ahead of the viewer sends rows dated "tomorrow", which `BuildDailySeriesFromRollups` drops (`row.Day > endDate`). The same wall-clock hour lands on different chart days per host.
- **Fix:** put the UTC offset or zone in the rollup and re-bucket on the viewer, or send hourly UTC rows for the last 35 days and let the viewer assign days.
- **Effort:** 1-2 days. Start by adding a test with two rollups built under different `TZ` values.

---

## D. Security

### D1. SSH targets are validated three different ways

- **Category:** security hygiene
- **Severity:** low. Host strings come from the user's own config, `--hosts`, or the `AGENT_COORD_FLEET_HOSTS` environment variable.
- **Status:** VERIFIED.
- **Where and what:**
  - `bedside_remote.go:61-80` and `256-266`: full validation (leading dash, whitespace, control and shell metacharacters) and `--` before the host.
  - `tui_inbox.go:540`: rejects only a leading dash and whitespace.
  - `fleet.go:566-570` (used for the fleet pull, peer quotas, quota history and inbox send): no validation and no `--`. A host value beginning with `-o` is parsed by `ssh` as an option. `hosts.go:115` is the same.
- **Fix:** one `sshArgv(target string, remoteCmd string) ([]string, error)` that validates, adds `--` and carries the ControlMaster options from B1. Use it at all four call sites.
- **Effort:** 2 hours.

### D2. Credential handling is mostly sound; one item to decide deliberately

- **Category:** security, fragility
- **Severity:** low.
- **Status:** VERIFIED for what I read; `org_credits.go` and `quota_gemini.go` were only skimmed.
- **What is sound:**
  - `auth_http.go` has explicit dial, TLS, header and total timeouts.
  - It refuses HTTPS-to-HTTP redirects, strips `Authorization`, `Cookie`, `X-Api-Key` and tenant headers on any cross-origin hop, and refuses cross-origin redirects that carry a body.
  - Tokens are read at call time and not written to caches. I found no logging of them by grep.
  - The data pulled from peers is `quota --cached --json`, which carries account names and percentages, not tokens.
  - `sqlite3` is run with `-readonly -bail`, an empty environment and a 10 s timeout.
- **The item to decide:** `quota.go:1265-1303` reads the Claude Code OAuth token from `.credentials.json` or, on macOS, from the login Keychain via `security find-generic-password`. `quota.go:1310-1344` sends it to `api.anthropic.com/api/oauth/usage` with a hard-coded `User-Agent` of `claude-cli/2.1.0 (external, cli)`.
  - The endpoint and the header are not a published interface, so this can break or be refused without notice.
  - The Keychain read may prompt, depending on the item's access list.
  - The statusLine ingest path (`quota --ingest-claude`) avoids both.
- **Suggestion:** make the OAuth probe opt-in per account (`oauth_probe = true`) and default to the statusLine path. Send an honest `agent-coord/<version>` user agent.
- **Effort:** 0.5 day.

---

## E. Data-source fragility

### E1. A vendor format change produces silent zeros

- **Category:** observability of the observer
- **Severity:** medium. When Claude Code, Codex, Cursor or another agent changes a field name, usage for that agent quietly drops to zero and nothing says why.
- **Status:** VERIFIED that there is no accounting (grep for malformed/skipped/unrecognised counters across `usage*.go`, and read of `executeFileScanTask` and the Claude and Codex line parsers).
- **Mechanism:**
  - Parsers pre-filter lines by byte substring (for example `"type":"assistant"` within the first 512 bytes, `usage_parse.go:423-465`) and return silently on any mismatch.
  - File open errors are ignored (`usage.go:488`).
  - The README says `agent-coord usage` works "without touching credential files or making provider requests", which is true of usage but not of quota. The distinction is easy to miss.
- **Fix:**
  - Keep per-source counters in the tracker: files seen, bytes read, lines read, usage events emitted, lines that looked like usage but failed to parse, newest event time.
  - Expose them in `usage --json` under `sources`, and in a small "Sources" panel or warning badge.
  - Warn when a source has recently modified files but zero events ("claude: 14 files changed in the last 24h, 0 usage events parsed; log format may have changed").
  - Add a golden-file test per vendor with a version-stamped sample, so a format bump is one fixture update.
- **Effort:** 1-2 days.

### E2. README and help have drifted from the TUI

- **Category:** documentation
- **Severity:** low.
- **Status:** VERIFIED.
- **Where:** `README.md:1672` lists keys `1`-`5` for Overview, Usage, Sessions, Quotas, Leases. The code has six tabs in a different order: Overview, Usage, Quotas, Sessions, Jobs, Inbox (`tui.go:23-40`), and `tuiUsageGroups` includes `host`.
- **Fix:** generate the key table from the tab registry proposed in A2 item 3, or correct by hand.

---

## Checked and found sound

- **Render cost.** Sub-0.2 ms frames. The diff flusher only writes changed lines. Synchronized-output markers are used. Status ticks skip the redraw when nothing changed (`tuiStatusEqual`).
- **Claude streaming dedup.** The parser keeps the first line seen per `(message.id, requestId)`. I checked the 40 most recent Claude logs on this machine: 8,834 messages, 5,346 of them written as several lines, and first-seen output tokens equalled the maximum in every case. Only aggregate numbers were read.
- **Codex token accounting.** Uses deltas of `total_token_usage`, falls back to `last_token_usage` when totals go backwards, and subtracts cached and cache-write tokens from input (`usage_parse.go:971-1001`).
- **Incremental scan design.** Per-file offset, size and mtime; only appended bytes are read; partial last lines are not consumed; parallel file parsing merges in deterministic order.
- **Redaction cache invalidation.** Every snapshot mutation in `handleKey` and the `apply*Msg` functions that I checked is followed by `bumpSnapGen()`. Redaction runs on a copy and the live snapshot is restored by `defer`.
- **Fleet cache flight sharing.** `f.snap` is written before `close(f.done)`. Generation is checked before publishing. Stale rollups are kept readable after `Invalidate`.
- **HTTP client hardening** in `auth_http.go` (details in D2).
- **Bedside SSH target validation** and the cap on its in-memory cache (64 entries).
- **Quota de-duplication across hosts** (`MergeFleetQuotas`, `sameQuotaSubscription`). Read but not verified. When no account ID is available it infers identity from plan plus weekly-reset timestamps within 120 s. That is reasonable, but it can merge two accounts on the same plan whose anchors coincide. I could not confirm or rule that out without real multi-account data.
- **Not checked:** `tuiDecodeKeysStream` edge cases beyond confirming that the split-escape timer exists; Windows paths; `quota_history.go` event detection; `sampling.go`, `explain.go`, `plan.go`.
