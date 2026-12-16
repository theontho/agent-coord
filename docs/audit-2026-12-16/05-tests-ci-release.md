# agent-coord repository: engineering infrastructure audit

Date: 2026-12-16. Commit `7a08236` plus the first version of the `platform_test.go` change. Read-only audit; the scratch data it mentions was not kept.

Sizes measured: `tools/agent-coord` has 198 Go files in one `package main`, 78,141 non-test lines and 39,671 test lines (88 test files, 759 top-level tests). `tools/pr-coordinator` has 101 Go files, 52,601 lines, with two small internal packages (`internal/config`, `internal/state`).

Each finding is marked VERIFIED (read in the files or measured) or SUSPECTED (says which link is unconfirmed).

## Correction to a starting assumption

The macOS CI "timeout" is not slow tests. See finding 1: the macOS job never received a runner. The macOS test step itself has never come within 2.5x of its limit in the last 40 runs.

---

## A. CI

### 1. macOS CI failures are GitHub runner shortages, not test timeouts

- Category: CI. Severity: **high**. One in ten runs goes red (2 of the last 11 pushes to main) for a reason no code change can fix, and each costs a 15 minute wait plus a manual rerun.
- Where: `.github/workflows/agent-coord.yml:28-33` (matrix with `macos-latest`, `timeout-minutes: 15`).
- Mechanism: the cancelled macOS jobs have zero steps, no log and no runner name. Their check-run annotation reads "The job was not acquired by Runner of type hosted even after multiple attempts", with a notice "Due to capacity constraints, jobs targeting macOS arm64 runners may experience longer queue times". Each was cancelled 900-904 s after creation.
- Measured over the last 40 runs of `agent-coord.yml` (14-15 Dec):
  - 5 macOS job attempts never got a runner, in 4 runs: 49406377288 (attempt 1 and the rerun), 49416407412 (push to main), 49605468757 (attempt 1; the rerun passed after queueing 305 s, which is why that run shows 8m47s), 49610710758 (push to main).
  - 0 macOS test-step timeouts and 0 test failures on any OS. The only other red runs were two `gofmt` failures on one PR.
  - `go test` step duration, successful macOS jobs (n=30): 139-237 s, median 174 s in the first half and 198 s in the second (about +14% over two days of feature merges). Ubuntu 113-165 s, Windows 45-89 s. The step limit is 600 s.
  - 5 of 30 successful macOS jobs waited 5 minutes or more for a runner (305, 307, 304, 306, 605 s after run creation).
- Status: VERIFIED (`gh run view --json jobs`, `gh api .../actions/jobs/<id>`, `.../check-runs/<id>/annotations`, `.../attempts/1/jobs`). SUSPECTED detail: that the 15 minute cancel is this workflow's `timeout-minutes: 15` rather than a GitHub-side limit; the durations match it exactly but I could not confirm which clock fired.
- Fix (pick one; 1-2 hours each):
  1. Add a small `workflow_run` workflow that reruns failed jobs once when the failed job has no steps (`gh run rerun --failed`). It keeps macOS coverage and removes the manual step.
  2. Run macOS on a self-hosted runner. The owner already has Macs in an agent-coord fleet, and the suite needs only Go.
  3. Keep macOS on pushes to main and nightly, and drop it from pull requests, so PR feedback does not depend on the scarcest runner.
  Raising the timeout does not help: the job is not running.

### 2. Releases ship on every push to main without waiting for macOS or Windows tests

- Category: CI / release. Severity: **high**. A change that breaks macOS or Windows reaches every machine at its next `skill-dump update`, because the release needs only the Linux test pass.
- Where: `.github/workflows/release.yml:11-14` (trigger: push to main), `:62-64` (its own `go vet ./... && go test ./...` on Ubuntu, no `-race`), no `workflow_run` or `needs` on `agent-coord.yml` / `pr-coordinator.yml`. `main` has no branch protection and no rulesets (`gh api .../branches/main/protection` returns "Branch not protected").
- Mechanism: the release workflow and the test workflows start independently on the same push. Release `agent-coord-df0ac47cd438d9e5` was published for `7a08236` while that commit's CI run on main (49610710758) ended red with no macOS result.
- Measured: 55 releases in 3 days (43 agent-coord, 12 pr-coordinator), all 40 recent release runs succeeded, every release has all 6 assets.
- Status: VERIFIED.
- Fix: gate the `release` job on the test workflows for the same SHA (trigger release from `workflow_run` of both test workflows with `conclusion == success`, or move the cross-OS test matrix into a reusable workflow that `release.yml` calls). Add a ruleset requiring the three `go (...)` checks before merge. Half a day. Do finding 1 first or this gate will block one release in ten.

### 3. Three of the five release targets, and the release build settings, are never compiled before merge

- Category: CI. Severity: **medium**. A compile break on linux/arm64 or darwin/amd64 is found only by the release workflow on main; hosts on that platform then fall back to a local `go build` or keep their old binary.
- Where: `release.yml:76-82` builds linux/amd64, linux/arm64, darwin/amd64, darwin/arm64, windows/amd64 with `CGO_ENABLED=0 -trimpath -ldflags "-s -w -X ..."`. `agent-coord.yml` and `pr-coordinator.yml` only build natively (linux/amd64, darwin/arm64, windows/amd64) with cgo on and no ldflags. `release.yml` itself runs only on main or by hand, so a change to it is first exercised after merge.
- Mechanism: per-architecture code exists (`caps_test.go:343` skips on non-64-bit layouts; `golang.org/x/sys` and `purego` are architecture-sensitive).
- Status: VERIFIED as a gap. Today all targets build and vet cleanly: I cross-built and vetted both tools for the five targets plus windows/arm64 in a scratch copy (agent-coord 73 s in total, pr-coordinator 13 s, all exit 0).
- Fix: add one Ubuntu job per tool that runs the release build loop for all targets without publishing (factor the loop into `scripts/build-release` used by both workflows), plus `GOOS=x GOARCH=y go vet ./...`. About 1.5 minutes of CI, 1-2 hours of work.

### 4. No static analysis, vulnerability scan, dependency updates or workflow lint

- Category: CI. Severity: **low**. Missed nil/err/unused-result bugs and stale actions; the dependency surface is small.
- Where: workflows run `gofmt`, `go vet`, `go test` only. No `staticcheck`, `govulncheck`, `actionlint`, `shellcheck`; no `.github/dependabot.yml`. Actions are referenced by major tag (`actions/checkout@v4`, `actions/setup-go@v5`), including in the `release` job that holds `contents: write` (`release.yml:52-58`).
- Status: VERIFIED absent. `shellcheck scripts/release-tag tools/agent-coord/e2e_elastic.sh` is clean today (two info-level notes), so a shellcheck step would pass as is. `staticcheck` and `govulncheck` are not installed here, so I have no finding counts for them.
- Fix: add a `lint` job (staticcheck, govulncheck, shellcheck, actionlint), a dependabot file for `gomod` in both tool directories and `github-actions`, and pin the two actions by commit SHA in `release.yml`. 2 hours, plus triage of whatever staticcheck reports on 130k lines.

### 5. A format error costs a full three-OS run

- Category: CI. Severity: **low**. Two of the last 40 runs failed on `gofmt` on all three OSes while the 110 s e2e job ran anyway.
- Where: `agent-coord.yml:41-46` runs gofmt inside each matrix leg; `e2e-elastic` has no `needs`.
- Status: VERIFIED (runs 49513604756, 49515640009).
- Fix: one Ubuntu `lint` job (gofmt + vet) that the matrix and e2e `needs`. 20 minutes.

---

## B. Test suite: speed, flakiness, coverage by OS

### 7. Four tests are 65% of local suite time; none is wasteful, two are tunable

- Category: tests. Severity: **low**. The suite is not slow: 47.2 s wall locally (M1 Pro, 10 cores, no `-race`), 759 tests, 0 failures, 3 skips.
- Measured from one `go test -json ./...` run (`gotest.json`):

  | Test | Elapsed | Why |
  | --- | --- | --- |
  | `TestDarwinCapsThrottlesASpinningTreeTowardItsCores` (`platform_darwin_test.go:68`) | 12.0 s | two fixed `time.Sleep(6 * time.Second)` around a real CPU-rate measurement of spawned spinners (`:79`, `:81`) |
  | `TestMeasuredRandomWorkloadsBeyondTheModel` (`coordinator4_test.go:474`) | 7.2 s | CPU-bound simulation, 12 seeds x 2 modes (`:430-437`) |
  | `TestMeasuredRandomWorkloadsKeepTheFloorAndStartMore` (`coordinator4_test.go:464`) | 7.0 s | the same simulation with `inModel=true` |
  | `TestRealMakeSharesTheLeaseCores` (`jobserver_test.go:179`) | 3.3 s | real GNU make, recipes `sleep 0.1` |
  | 4 more at about 1.0 s each | 4.1 s | 1 s profile ops and a 1 s sleep (`server_test.go:54`, `cli_test.go:588`) |

  Eight tests of one second or more total 33.7 s of the 45.8 s summed test time. The remaining 751 tests take 12 s.
- Mechanism for CI: the two simulations are pure CPU and run under `-race` on a 3-core runner, so they are likely the bulk of the 174-198 s macOS step (SUSPECTED: CI does not print per-test times; I did not run `-race` locally).
- Status: VERIFIED locally; the CI share is SUSPECTED.
- Fix: `simTotals` already reads `AGENT_COORD_SIM_SEEDS`; run 3 seeds under `-race` and 12 in one non-race leg. Share one simulation run between the two tests (they differ only in `inModel`, so this needs both runs, but the `measured=false` baseline could be cached). Add `go test -json | summary` to CI so per-test time and skips are visible. 1-2 hours. Zero `t.Parallel()` calls exist in the package; package-level hook variables swapped by tests (`cli.go:342-353`, and the path variables) rule it out until those are passed in.

### 8. Timing-dependent tests: few, and none has failed in 30 CI runs

- Category: flakiness. Severity: **low**.
- Where (22 `time.Sleep` calls in 39.6k test lines; the ones that assert after a fixed wait):
  - `cli_test.go:588` `TestServiceRunForwardsSignals`: sleeps 1 s, then sends SIGTERM and requires exit code 9 from `sh -c "trap 'exit 9' TERM; ..."`. If the re-executed test binary has not obtained its lease and started `sh` within 1 s (race build, loaded runner), the signal arrives before the trap is set.
  - `server_test.go:141` and `:158`: 30 ms for the accept loop to register a connection, 150 ms for a request to be in flight before cancel.
  - `server_test.go:55`: 200 ms before two pings that must land inside a 1 s profile.
  - `platform_darwin_test.go:79-92`: measured CPU rate must be under 1.2 cores; load on the runner pushes the rate down, so this errs towards passing.
- Status: SUSPECTED as flake sources (read in code; 0 observed failures in the 30 CI runs where tests executed).
- Fix: replace the fixed waits with a readiness signal (child prints a line once the trap is installed; poll the server's connection count). 1-2 hours. Not urgent.

### 9. Windows: the service and client-server path have no test that runs on Windows

- Category: test coverage by OS. Severity: **medium**. Windows ships a different transport (authenticated loopback TCP), its own service manager integration and job objects; a regression there is invisible to CI.
- Where: `startTestService` skips on Windows (`cli_test.go:454-456`), as do `server_test.go:16`, `:118`, `loadtest_test.go:171`, `liveness_test.go:74`, `pressure_test.go:259`, `agent_test.go:82`, `:226`, `agent_adopt_test.go:48`. `bedside_client_test.go` is `//go:build !windows`. `service_windows.go` (184 lines: HKCU Run key install, start/stop, single-instance claim at `:167`) is referenced by no test. `platform_windows_test.go` has 3 tests for 756 lines of `platform_windows.go`. The Windows test step takes 45-89 s against 113-165 s on Ubuntu.
- Status: VERIFIED by reading the skips; I did not measure Windows coverage numerically.
- Fix: make `startTestService` use the TCP endpoint on Windows instead of skipping (the server already supports it), and add a Windows-only test that drives `claimInstance` and `commandLine`. 1 day.

### 10. macOS: no end-to-end test of the launchd service, and the plist is never validated

- Category: test coverage by OS. Severity: **low**.
- Where: `e2e_elastic.sh:31` requires Linux; `com.theontho.agent-coord.plist` is rendered by the installer and not linted anywhere. macOS-specific tests are 161 lines (`platform_darwin_test.go`).
- Status: VERIFIED absent.
- Fix: a `plutil -lint` step on the macOS leg after substituting the two placeholders, and `systemd-analyze --user verify` for the three unit files on Ubuntu. 30 minutes.

### 11. Silent skips: the real-make jobserver test probably runs on no CI runner

- Category: test coverage. Severity: **low**.
- Where: `jobserver_test.go:157-183` needs GNU make 4.4 or newer as `gmake` or `make`.
- Mechanism: `ubuntu-latest` (24.04) ships GNU make 4.3, macOS ships 3.81, Windows has no jobserver support. `go test` without `-v` does not report skips.
- Status: SUSPECTED (I did not read a runner's `make --version`; it ran locally because Homebrew make is installed here).
- Fix: `brew install make` on the macOS leg, and print skipped tests from `-json` output so a skip is a visible decision. 30 minutes. The same summary would show whether the two `sqlite3`-dependent files run on Windows.

### 12. Remaining real-machine leaks in the tests after the TestMain fix

> **Update, same day:** the one-block fix proposed at the end of this finding is now in `TestMain` (`platform_test.go`): home directory, XDG directories, per-tool variables and the bedside daemon are redirected or cleared, and the suite passes. The guard that makes a stray HTTP call or command fail the test is not done (HANDOFF item E2).

- Category: test hermeticity. Severity: **medium**. Tests can still talk to a live daemon on the developer's machine, read other tools' state, and in one case send a real OAuth token to a provider if a common environment variable is exported.
- Method: static trace only (the suite was run once, before this analysis, and I did not instrument it). A sub-agent traced call chains; I re-read the chains for 12a, 12b and the Gemini case in 12c myself. The remaining items in 12c and 12d are the sub-agent's reading and are marked as such. The uncommitted TestMain redirects `RuntimeDir`, `SocketPath`, `ServiceLog`, `StateFile`, `HistoryFile`, `ConfigFile` and `XDG_CONFIG_HOME`; it does not set `HOME`, `USERPROFILE`, `XDG_STATE_HOME`, `XDG_DATA_HOME` or clear any per-tool variable.

**12a. In-process service tests connect to the real bedside daemon. VERIFIED.**
- Tests: everything that goes through `startTestService` (`cli_test.go:452`: `TestServiceMessagesRoundTrip`, `TestServiceIODefaultsAndHistoryRoundTrip`, `TestServiceRunReturnsTheCommandsExitCode`, `TestServiceRunForwardsSignals`, `TestServiceRunNotifiesOnFailure`, `TestPortsCLI`, `TestServiceRunWithPortsAndJobserver`) and the two tests in `server_test.go` (`:14`, `:116`).
- Chain: `serveContext` is called with no `Options.Bedside`; `server.go:92-93` then calls `newBedsideClient("")` because `BedsideEnabled` defaults to true (`config.go:369`); the client's live loop dials `$BEDSIDE_SOCKET`, else `$XDG_RUNTIME_DIR/bedside.sock`, else `~/.local/state/bedside/sock` (`bedside_dial_unix.go:14-29`).
- Touches: a unix-socket connection and telemetry subscription to the developer's own bedside daemon. `~/.local/state/bedside/` exists on this machine.

**12b. Two usage tests read the real pr-coordinator datasets. VERIFIED in code.**
- Tests: `TestLinkedSessionsSubagentsCoordJobsAndPRCoord` (`usage_link_test.go:86`) and `TestGeminiUsageSubagentLinkingAndEnvOverride` (`usage_gemini_test.go:315`).
- Chain: `BuildLinkedReport` (`usage_link.go:718`) calls `discoverPRCoordStates` (`:740`), which adds `$PR_COORD_DATA` and `$XDG_STATE_HOME/pr-coordinator`, defaulting to `~/.local/state/pr-coordinator` (`usage_link.go:213-220`), and reads every `*/state.json` there. `usage_link_test.go` sets none of these variables.
- Touches: read-only. The first test asserts exactly one linked PR, so real datasets could also make it fail. That directory does not exist on this machine, so nothing was read here; it is where `AGENTS.md` says real datasets live.

**12c. Tests that redirect HOME still follow per-tool environment variables. VERIFIED for Gemini; the rest as read by the sub-agent.**
- `geminiDirWithOverride` prefers `$GEMINI_CLI_HOME` over the home it is given (`usage_gemini.go:36-41`). `TestGeminiQuotaSuccessRefreshAndFallback` sets `HOME` and `USERPROFILE` (`quota_gemini_test.go:30-31`) but installs its fake `quotaGeminiHTTPDo` only at `:84`, after earlier `fetchGeminiQuota` calls. With `GEMINI_CLI_HOME` exported, those calls would read the real `oauth_creds.json` and use the default HTTP client.
- Same shape, not re-read by me: `CLAUDE_CONFIG_DIR` and `CODEX_HOME` in `UsageTracker.Scan` (`usage.go:290`, `:298`), `XDG_DATA_HOME` (`usage.go:334`), `AMP_DATA_DIR`, `HERMES_HOME` (`usage_grok_amp_hermes.go:603`, `:970`), `GROK_HOME` (`quota.go:527`), `GH_CONFIG_DIR` (`quota.go:1829`), `BEDSIDE_DATA_DIR` (`jobs_bedside.go:115-120`).
- None of these variables is set in this shell, so the run here was not affected. A developer or CI agent that uses a non-default Claude or Codex directory is.

**12d. Windows: three quota tests set HOME but not USERPROFILE. As read by the sub-agent.**
- `quota_test.go:18`, `:110`, `:209`. On Windows `os.UserHomeDir` uses `USERPROFILE`, so `claudeOAuthToken("")` and `grokAuthAccount("")` look in the real profile (`quota.go:1269-1279`, `:530`).

- One fix covers all four (1-2 hours): in TestMain, point `HOME`, `USERPROFILE`, `XDG_STATE_HOME`, `XDG_DATA_HOME` and `XDG_RUNTIME_DIR` at the temp directory; set `BedsideEnabled = false` and `AGENT_COORD_BEDSIDE=0`; unset `CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `GROK_HOME`, `GEMINI_CLI_HOME`, `GEMINI_OAUTH_CLIENT_ID`, `GEMINI_OAUTH_CLIENT_SECRET`, `AMP_DATA_DIR`, `HERMES_HOME`, `GH_CONFIG_DIR`, `PR_COORD_DATA`, `BEDSIDE_SOCKET`, `BEDSIDE_DATA_DIR`, `CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_ADMIN_API_KEY`, `OPENAI_ADMIN_KEY`, `GEMINI_API_KEY`. Then add a guard that makes regressions loud: default the package's HTTP client and command runner in tests to functions that fail the test, so a test must opt in to a fake.
- The three opt-in live tests are properly gated: `TestFleetRealReadOnly` (`AGENT_COORD_FLEET_LIVE_TEST`, real SSH), `TestServiceLoad` (`AGENT_COORD_LOAD=1`), `TestCursorLiveLocalReadOnly` (`AGENT_COORD_LIVE_CURSOR_TEST=1`, reads `~/.cursor` and may call cursor.com).
- Traced and found isolated (sub-agent, with the seam named): quota subprocesses behind `quotaRunCmd` / `quotaCodexRPC` (`quota.go:166-176`); OAuth endpoints pointed at `httptest` servers (`auth_http_test.go:254-331`); `quotaCursorAPI`, `orgCreditsRunCmd` / `orgCreditsHTTPDo`, `providerStatusHTTPDo` (`provider_status_test.go:275`); SSH behind `fleetSSHRunFn`; launchd and systemd behind `fakeDetach` (`cli_test.go:194`); all caches and history files derive from `StateFile`; the shared `/tmp/agent-coord` sweep is used only when the state file is the default (`coordinator.go:361`); re-executed CLI children inherit the redirected `XDG_CONFIG_HOME`.

---

## C. Release and install supply chain

How it works, as read: `scripts/release-tag` hashes a tool's non-test `*.go`, `go.mod` and `go.sum` into the tag `TOOL-<16 hex>`. `release.yml` builds five targets with `CGO_ENABLED=0 -trimpath`, stamps `main.buildTag` and `main.buildCommit`, writes `SHA256SUMS`, creates the tag and publishes with `gh release create --verify-tag`. skill-dump (`~/.local/share/skill-dump/bin/skill-dump:491-607`) computes the same hash from its checkout, downloads `SHA256SUMS` and the asset from that tag, compares, and otherwise falls back to a local `go build` or keeps the previous binary.

### 13. An unreadable state.json is replaced by an empty state without a trace, and the format has no version

- Category: state durability. Severity: **medium**. One truncated or incompatible `state.json` makes the service forget every lease, queue entry, lock, session and port block on that host, and the next save overwrites the evidence.
- Where: `coordinator.go:429-437` (if `json.Unmarshal` fails, `c.State` stays `newState()`; nothing is logged, the file is not kept aside). `types.go:189-210` (`State` has no version field). `coordinator.go:593-611` (`writeState`: `os.WriteFile` to `state.tmp` then `os.Rename`, no `Sync`, unlike `atomic_file.go:38`). `coordinator.go:452-487` (`normalize` only fills nil maps).
- Mechanism, three cases:
  1. Power loss or a full disk between write and rename-commit can leave an empty or short file on filesystems that do not order data before rename; the load path then silently starts empty.
  2. Rollback: an older binary reading a newer file drops unknown fields (Go's decoder ignores them) and writes the file back without them.
  3. A future change of a field's type fails `Unmarshal` for the whole file, which is case 1 again.
- For comparison: `history.jsonl` records carry `"v": 1` with a converter for v0 (`coordinator.go:925`, `history.go:335`); `usage.json` has `usageStateVersion = 3` and is discarded on mismatch, which is fine for a cache (`usage.go:26`, `:198`); pr-coord has `dataformat.go` and `migrate-data`. `state.json` is the only authoritative file with neither.
- Status: VERIFIED in code. I did not reproduce a corruption.
- Fix: add `"version"` to `State`; on a parse failure or a newer version, rename the file to `state.json.bad-<time>`, log to stderr and raise an alert; refuse to overwrite a newer version; `Sync` the temp file before rename (or reuse `atomicWriteFile`). Half a day with tests.

### 14. On macOS the service's stderr goes nowhere

- Category: operations. Severity: **medium**. State write errors, panics and crash loops on a Mac leave no log to read.
- Where: `com.theontho.agent-coord.plist` has `KeepAlive` true and no `StandardOutPath` / `StandardErrorPath`. `ServiceLog` is opened only in `service_windows.go:30-33`. README "Operate" (`README.md:1815-1822`) gives `journalctl` for Linux and `service status` for Windows, nothing for macOS.
- Status: VERIFIED in the files. (launchd discards a job's output when no path is set.)
- Fix: set `StandardErrorPath` to a file under the state directory in the plist (with the size-capped rotation `service_windows.go:30-31` already does, moved to shared code), and add the macOS line to "Operate". 1 hour.

### 15. The tag hash is implemented twice with nothing checking that the copies agree

- Category: release. Severity: **medium**. If either copy changes, every host computes a tag that has no release and silently builds locally or keeps its old binary.
- Where: `scripts/release-tag:13-16` and skill-dump `bin/skill-dump:491-501`. The only link is a sentence in `AGENTS.md` and comments. The two are identical today (compared by reading).
- Related, sound: `usage_test.go:323-340` fails the build if any file uses `//go:embed`, because embedded files would not be hashed.
- Not covered by the hash: the build recipe in `release.yml` (flags, target list). A change there produces no new tag, and the plan step skips tags that already have a release (`release.yml:38-44`).
- Status: VERIFIED.
- Fix: a CI step in this repository that fetches skill-dump's script and asserts `skill-dump source-hash TOOL` equals `scripts/release-tag TOOL` for both tools; or publish the hash function as one file that both repositories vendor. Include a short recipe version string in the hash input. 1-2 hours.

### 16. Checksums prove a complete download, not who built it

- Category: supply chain. Severity: **low** for a personal fleet, medium if others install it.
- Where: `SHA256SUMS` is uploaded to the same release as the binaries (`release.yml:84`, `:124-125`) and fetched from the same URL (`skill-dump:576-586`). No signature or provenance attestation. Actions in the job with `contents: write` are pinned by tag (finding 4).
- Reproducibility: good as far as it goes. `-trimpath`, `CGO_ENABLED=0`, and the toolchain is fixed by `go 1.26.0` in `go.mod` through `setup-go`'s `go-version-file`. Two caveats: `buildCommit` and Go's embedded VCS stamp tie the bytes to one commit, and the tag can be placed on a different commit with the same source hash (`release.yml:107-112`), so rebuilding from the tagged commit may not reproduce the published bytes. The local fallback build (`skill-dump:599`) passes no ldflags, so such a binary reports itself as a dev build.
- Status: VERIFIED by reading; I did not rebuild a release to compare bytes.
- Fix: add `actions/attest-build-provenance` for `dist/*` and verify with `gh attestation verify` in the installer when `gh` is present; add `-buildvcs=false` and stamp only the tag if byte-for-byte rebuilds matter. 2-3 hours across both repositories.

### 17. Every merge restarts the scheduler on every host, including merges that touch only the TUI

- Category: release / code organisation. Severity: **medium**. The process that holds leases and enforces limits is restarted about 14 times a day at the current merge rate, for changes that cannot affect it.
- Where: one binary serves `serve`, the CLI and the TUI; `tool.conf` sets `RESTART_ON_CHANGE`; skill-dump restarts when the release tag changes (`skill-dump:747-777`, `:859-863`, `:792-803`). Any non-test `.go` change gives a new tag.
- Measured: 43 agent-coord releases in 3 days. The last five commits on main are TUI, quota-display and cost-display features.
- Mitigation that exists: state survives restarts, held leases get a two-minute grace, clients retry for two minutes (`README.md:15-17`, `:600-601`).
- Status: VERIFIED mechanism; I did not observe a restart cause harm.
- Fix: see finding 20. Short of a split, the service could compare a hash of only the files it links semantically (not possible in one package), so the real fix is the package split.

### 18. Clients and the service have no version handshake

- Category: release. Severity: **low**. After an update, long-running `agent-coord run` clients from the old binary talk to the new service (and during the window before restart, new clients talk to the old service).
- Where: `ops.go:923-934` (`ping` returns only `pid`). Skew is handled per operation by matching the error text "unknown op" (`explain.go:416`, `ports.go:312`, `ops.go:71`).
- Status: VERIFIED that no version is exchanged (grep for a protocol or version field in requests and replies found none). Whether any current operation changed meaning incompatibly is not checked.
- Fix: return `buildTag` and a small integer protocol version from `ping`, and have the client print one warning on mismatch. 1-2 hours.

### 19. Partial releases, rollback, retention

- Partial release: sound. `gh release create` with assets after an explicit tag step; a failed publish leaves a tag without a release, and the next run rebuilds and publishes (the plan checks for the release, the tag step tolerates an existing tag). All 55 releases have 6 assets. SUSPECTED residual: if `gh` ever left a published release with missing assets, the plan step would treat it as done forever (`release.yml:38`); checking for `SHA256SUMS` in the plan step would close that. 15 minutes.
- Rollback: reverting a commit restores the previous source hash, whose release still exists, so `skill-dump update` reinstalls the old binary. This works only while old releases are kept, and state written by the newer version is then read by the older one (finding 13, case 2). Not documented anywhere. VERIFIED by reading.
- Retention: nothing prunes releases. At about 75 MB per agent-coord release (5 binaries, the darwin/arm64 one is 17 MB unstripped locally) and 14 a day, that is on the order of 1 GB a day. Low; decide a policy (keep 30 days) and write it down, since rollback depends on it.
- windows/arm64 is not built (`release.yml:76`) though skill-dump maps arm64 hosts to that asset name (`skill-dump:510-513`); such a host always builds locally. Low.

---

## D. Code organisation

### 20. Two thirds of agent-coord is accounting and TUI code compiled into the scheduler's package

- Category: architecture. Severity: **medium**. Impact is on release coupling (finding 17), test isolation (finding 12) and reuse, not on build time.
- Measured (file-name grouping, approximate):

  | Group | Files | Non-test lines | Test lines |
  | --- | --- | --- | --- |
  | accounting: `usage*`, `quota*`, `org_credits`, `provider_status`, `fleet`, `bedside*` | 26 | 30,307 | 13,707 |
  | TUI: `tui*` (`tui.go` alone is 10,263 lines) | 10 | 21,174 | 11,067 |
  | scheduler core: coordinator, schedule, ops, history, sizing, locks, ports | 30 | 12,371 | 9,204 |
  | platform: cgroups, caps, per-OS files, agent, diskpool | 38 | 9,551 | 4,827 |
  | CLI and client | 6 | 4,738 | 866 |

  Accounting plus TUI is 51.5k of 78k lines (66%). By a rough identifier scan, references run in every direction, including the wrong ones: accounting uses TUI renderers (for example `RenderBrailleGraphWithCursor`, `LoadRecentJobsForTUIWithTotals`), core uses accounting types (`BedsideClient`, `LiveSnapshot`), platform and core use CLI helpers (`Args`, `callFn`). The counts are noisy (method and field names collide) so I report direction, not numbers.
- Build and vet time is not a reason to split. Measured in a scratch copy with a fresh `GOCACHE` on an M1 Pro:

  | | agent-coord | pr-coordinator |
  | --- | --- | --- |
  | `go build`, cold cache (includes stdlib) | 7.5 s | 1.7 s |
  | `go vet ./...`, after build | 2.1 s | 0.5 s |
  | test binary compile and link (`go test -run NONE`) | 5.1 s | 2.3 s |
  | `go build` after a one-file edit | 2.4 s | 1.5 s |
  | `go vet` after a one-file edit | 0.9 s | 0.4 s |
  | test compile after a one-file edit | 4.4 s | 2.5 s |

  A split would save a few seconds per edit-test cycle at most.
- Dependencies are minimal and not a concern: agent-coord needs `purego` and `x/sys`; pr-coord needs `BurntSushi/toml` and `x/sys`. Both TUIs are hand-written with no TUI library.
- Duplicated code between the tools (separate modules, nothing shared): 94 functions have the same name in both; 26 are byte-identical (432 lines); the rest have diverged. They sit in `tui.go` (20), `tui_braille.go` (13), `tui_interact.go` (13), `version.go` (12) and terminal handling (4). The same-named TUI functions total about 2,270 lines on the agent-coord side. A fix to mouse decoding or Braille rendering (as in commit `35394b2`) has to be made twice.
- Status: VERIFIED measurements; the grouping is a heuristic.
- What a staged move would look like:
  1. (1-2 days) A shared module `tools/internal-shared` or a top-level `go.work` with a `tuikit` package holding the Braille graph, terminal raw mode, mouse and key decoding and the version/dev-banner code. Both tools import it. Because skill-dump's hash covers only files under `tools/<name>`, either vendor the package into each tool with a CI check that the copies are identical, or extend the hash to shared directories (a change in both repositories; finding 15 applies).
  2. (2-3 days) `internal/usage` for the log parsers and price tables: they already take a `HomeDir` option and have no need of the coordinator. This removes the largest block and makes its tests hermetic by construction.
  3. (2-3 days) `internal/quota` and `internal/fleet` behind small interfaces (HTTP doer, command runner, clock) instead of package-level function variables.
  4. (1 week) `internal/sched` for the coordinator with the platform layer behind the interface that `Options` already sketches (`coordinator.go:367-428` injects measure, capacity, cgroup and clock functions). The TUI then talks to it only through the client protocol.
  5. Optional: build `serve` plus the lease CLI and the TUI as two binaries from one module, with the service restart keyed to the first one's hash. This is what removes finding 17.
- What it buys: hermetic tests per package and `t.Parallel()`; a compiler-enforced rule that the scheduler cannot import accounting or TUI code; one TUI toolkit for both tools; scheduler restarts only when scheduler code changes. What it does not buy: noticeable build time.

---

## E. Documentation

### 21. `--help` and the README are maintained by hand and both lag the option table

- Category: documentation. Severity: **medium**. The help text is what agents read (`AGENTS.md` sends them to `agent-coord --help`), so an undocumented or misdescribed flag is effectively missing.
- Where: `cli.go:20-339` is one 320-line string constant; the accepted options are defined separately in `optionsFor` (`cli.go:647-928`). Nothing checks one against the other.
- Spot check of five commands, help text against `optionsFor` against README:
  1. `tui`: help says `--tab overview|usage|quotas|sessions|leases` and "Keys: 1-5/Tab views" (`cli.go:306`, `:314`). The code accepts `jobs`, `inbox`, `messages` and `1`-`6` (`cli.go:904`) and the tabs are Overview, Usage, Quotas, Sessions, Jobs, Inbox (`tui.go:34-39`). README says `1`-`5` with "Overview, Usage, Sessions, Quotas, Leases" (`README.md:1672-1673`): wrong count, wrong order, wrong last name. Help also omits `--local`, `--bedside-dir`, `--bedside-compare` and `--by host` (`cli.go:906-911`). Help says the minimum width is 32 columns, README says 36.
  2. `inbox`: help `[--wait D] [--all]` (`cli.go:238`), README `[--wait 10m]` (`README.md:513`); the code also takes `--peek`, `--everyone`, `--json` (`cli.go:816-818`), which appear in neither.
  3. `fleet`: help `--by agent|model|repo|day` (`cli.go:291`); code also accepts `host` and `--local` (`cli.go:872-874`).
  4. `quota`: synopsis omits `--account` and `--ingest-claude` (`cli.go:294` against `:879-882`); `--ingest-claude` is described in the body, `--account` only in the README (`README.md:1651`).
  5. `run`: `--reserve`, `--from-reservation`, `--disk`, `--lock`, `--max-wait` and `--allow-archive` are described in the body but missing from the synopsis (`cli.go:39-42`); `--managed-unit` (`cli.go:718`) is undocumented (possibly internal). `usage --limit` (`cli.go:858`) and `disk-pool --base-projid` (`cli.go:847`) are undocumented.
- Status: VERIFIED by reading `cli.go`, `tui.go` and the README; the binary was not run.
- Fix: add a help string to each `option` and generate each command's synopsis and flag list from `optionsFor`, keeping the prose paragraphs by hand; add a test that every option name returned by `optionsFor` appears in `helpText` and in the README (that test alone is 30 lines and would have caught all of the above). 1 day for generation, 1 hour for the test only.

### 22. The 1,829-line README has no quick start

- Category: documentation. Severity: **low**.
- Where: `tools/agent-coord/README.md`. The first section after the 26-line introduction is "Sampled caps (macOS)" (`:27`), then cgroup internals; "Use" starts at `:445`, configuration at `:1221`, "Operate" at `:1815`. The best short introduction in the repository is `tools/agent-coord/agents.md` (11 bullets), which the README does not link.
- Status: VERIFIED from the heading list.
- Fix: a 30-line "Quick start" at the top (install, `run`, `status`, `inbox`, where the service logs on each OS), and move the reference sections into `docs/` files linked from a contents list. Half a day. Check with skill-dump first: the systemd unit's `Documentation=` points at this README path.

---

## F. Repository hygiene

### 23. No repository meta files

- Category: hygiene. Severity: **low**.
- Absent: `.github/dependabot.yml`, `CODEOWNERS`, issue and PR templates, `SECURITY.md`, a changelog (release notes are "Built from SHA by Release tools"), `.gitattributes` (the workflows set `core.autocrlf false` by hand on Windows instead, `agent-coord.yml:35-37`).
- Status: VERIFIED by `find`.
- Fix: dependabot (finding 4) and a `.gitattributes` with `* text=auto eol=lf` are the two with practical value; 15 minutes. The others matter only if outside contributors arrive.

### 24. Two Python scripts in pr-coordinator are not exercised by anything

- Category: hygiene. Severity: **low**.
- Where: `tools/pr-coordinator/bench.py` (768 lines; referenced by no document, workflow or Go file) and `browser_smoke.py` (210 lines; mentioned once at `tools/pr-coordinator/README.md:621`). Neither runs in CI.
- Status: VERIFIED by grep. `tools/pr-coordinator/__pycache__/` exists locally but is ignored and untracked; it is not a problem.
- Fix: run `python3 -m py_compile` on both in CI and mention `bench.py` in the README, or delete it. 15 minutes.

---

## Checked and found sound

- `gofmt` is enforced for both tools on every OS leg; `go vet` runs natively on Linux, macOS and Windows for both tools, and pr-coord's integration-tag suite is vetted and run on Linux and macOS (`pr-coordinator.yml:45-51`). These were listed as possible gaps; they are covered.
- Workflow permissions are `contents: read` by default, with `contents: write` only on the `release` job. Concurrency groups cancel superseded PR runs and never cancel a release in progress.
- `setup-go` caches modules and build output keyed on each tool's `go.sum`; the Go version comes from `go.mod`.
- Release publishing is idempotent and self-healing after a failed publish; the tag step's handling of the workflow-file permission case is documented in place. 40 of 40 recent release runs succeeded and 55 of 55 releases have all six assets.
- The installer verifies each download against `SHA256SUMS`, installs by rename, and refuses a mismatch (`skill-dump:580-589`).
- The `//go:embed` guard test keeps the source hash honest (`usage_test.go:323-340`).
- Service restarts are designed for: state persists, clients retry for two minutes, held leases keep their IDs through a grace period, and slices are never restarted by the installer (`skill-dump:764`).
- `history.jsonl` records are versioned with a converter for the old shape.
- `e2e_elastic.sh` uses its own socket, state, history and config under `mktemp -d`, cleans up in a trap and dumps logs on failure; `shellcheck` reports no warnings on it or on `scripts/release-tag`.
- Dependency footprint: two direct dependencies per tool, no cgo.
- The test suite is fast and quiet where it runs: 759 tests in 47 s locally, 0 failures, and 0 flaky test failures in the last 30 CI runs that reached the test step.
- Licence: MIT at the root; per-file headers are not needed.
- `.gitignore` covers the built binaries, `dist/`, `out/` and Python caches; `git ls-files --others --exclude-standard` is empty.
