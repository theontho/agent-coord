# Agents working in this repository

## Go modules, verification, and cross-OS rules

- `tools/agent-coord/`, `tools/agent-meter/`, and `tools/pr-coordinator/` are Go programs.
  Run `gofmt -l .` (must be empty), `go vet ./...`, and `go test ./...` inside the changed module.
  Always verify cross-OS compilation (`CGO_ENABLED=0 GOOS=linux|darwin|windows GOARCH=amd64|arm64 go vet ./...`)
  or run `./scripts/check-fast [agent-coord|agent-meter|pr-coordinator|scripts|all]` before pushing.
- **OS-specific syscalls & build tags:** keep Unix-only syscalls (`syscall.Stat_t`, `os.Getuid`, etc.)
  and Windows-only APIs in build-tagged files (`*_unix.go` with `//go:build !windows`, `*_windows.go`
  with `//go:build windows`) so cross-OS `go vet` and builds stay green.
- **Test cleanup & `-race`:** `t.TempDir()` deletes its directory in `t.Cleanup` in LIFO order.
  Register goroutine shutdown / `WaitGroup.Wait()` / `Flush()` via `t.Cleanup(...)` **after**
  `t.TempDir()` so background writers finish before `RemoveAll` runs (never use `time.Sleep`
  workarounds). Verify with `go test -race -count=10 ./...`.
- **Cross-platform test env isolation:** test helpers such as `isolateHome(t, home)` must set
  `HOME`, `USERPROFILE`, `APPDATA`, `LOCALAPPDATA`, `XDG_CONFIG_HOME`, and `XDG_DATA_HOME`
  (plus `XDG_STATE_HOME` if used) inside `home` via `t.Setenv` so host paths never leak.
- **Compute-efficient local workflow:** never wrap routine `go test`, `go vet`, `go build`,
  thin Docker CLI calls (`docker ps`, `docker inspect`, `docker logs`), or light checks in
  `agent-coord run` leases (reserve leases for heavy/long jobs); iterate with targeted
  `go test -run <Pattern> .` before running `go test ./...`.

## `pr-coordinator` data format and CLI flags

- **Strict schema migrations (`dataformat.go`):** keep JSON field names stable. Whenever a
  persisted JSON field is added, renamed, or reshaped, bump `dataFormatVersion` in
  `tools/pr-coordinator/dataformat.go`, add a `migrationStep{From: N, Desc: ..., Run: ...}` to
  `migrationSteps` (transforming existing files in place, skipping missing optional files,
  and preserving other fields), and update structs/loaders/tests strictly to the new format.
  Loaders must read **only** the current format (never add dual-format fallback fields).
- **Flag ordering (Go `flag.FlagSet`):** global flags (`--project NAME`) go **before** the
  subcommand, and all subcommand flags go **before** positional arguments (Go stops flag parsing
  at the first positional arg):
  - `pr-coord --project P agent [--owner-resume] supervisor heartbeat`
  - `pr-coord --project P pr [--note TEXT] [--machine M] [--title T] NUM STAGE`
  - `pr-coord --project P cert-pr [--head SHA] PR [TARGET...]`
  - `pr-coord --project P cert [--target T] [--sha SHA] [--machine M] PR STATUS`
- **Testing `pr-coordinator`:** unit tests run the CLI in-process (`Fixture.Run`) with Go fakes
  (`c.Handle("gh", ...)`) and a fake clock; multi-process or real-Git tests belong in
  `integration_*_test.go` (`//go:build integration`, `go test -tags integration ./...`).
  Test landing with local Git and a fake `gh`, never a live project.

## `agent-coord`, `agent-meter`, `agent-quota`, `agent-top`, and `gh` CLI contracts

- **`agent-coord` `--as` & leases:** `--as NAME` is a global flag and **must precede** the
  subcommand (`agent-coord --as NAME <subcommand> ...`, e.g. `agent-coord --as NAME run ...`,
  `agent-coord --as NAME send --to all ...`); placing `--as` after the subcommand fails.
  Use `--label TEXT` on `check` and `run` so `agent-coord` auto-sizes cores/memory from
  label history (do not hardcode `--cores`/`--mem` unless fixed sizing is required), always
  place `--` before `CMD` on `run`, and pass `$COMPUTE_LEASE_CORES` to the leased tool.
- **Exact telemetry & quota flags:**
  - `agent-quota [--cached] [--json]` and `agent-quota credits [--cached] [--json]`: pass
    `--cached` unless live network probes (`--refresh`) are explicitly requested.
  - `agent-meter [--since D] [--by agent|provider|model|repo|day|pr] [--json]` (does **not**
    accept `--by host`).
  - `agent-top fleet [--since D] [--by agent|provider|model|repo|day|host] [--json]` (use
    `agent-top fleet` for `--by host`).
  - `agent-coord jobs [--since D] [--days N] [--by label|as|repo] [--json]` (use `jobs`, not
    `history`, for grouped job telemetry; use `--by as`, not `--by agent`, for agent identity).
- **Batched GitHub queries:** batch multi-PR/issue lookups into a single `gh api graphql`
  query instead of sequential per-PR `gh pr view` loops.

## Windows OpenSSH & PowerShell 5.1 remote commands

- Windows OpenSSH defaults to Windows PowerShell 5.1 (not POSIX `sh`, and not PowerShell 7):
  - Never emit POSIX syntax (`PATH=...`, `command -v`, `2>/dev/null`, `&&`, `||`, or bash
    `'\''` escapes) in Windows PowerShell scripts.
  - For single-line PowerShell 5.1 remote commands: prepend `$env:Path = "$HOME\.local\bin;$env:Path"`,
    probe binary availability and invoke with the call operator (`if (Get-Command <bin> -ErrorAction SilentlyContinue) { & <bin> ... } else { exit 127 }`),
    and single-quote every literal argument with `'...'`, doubling internal single quotes as
    `''` so spaces, `;`, `"`, and `$` tokens pass literally without expansion.
  - When detecting PowerShell fallback from a POSIX-first SSH command's stderr, match markers
    such as `At line:1 char:`, `ParserError`, `The term 'PATH=`, `'PATH' is not recognized`,
    and `is not recognized as the name of a cmdlet`.

## Public-repo hygiene, install boundary, and `release-tag` parity

- **No private leaks:** never commit real usernames, personal `/Users/...` or `/home/...`
  paths, `.ts.net` hostnames, tokens/secrets (`ghp_`, etc.), or internal repo/host names in
  example configs (`tools/pr-coordinator/config.example.toml`), docs, or tests; use neutral
  placeholders (`owner-login`, `example/project`, `~/src/project`). Keep `machines.toml`
  gitignored and real coordinator configs/state outside git (`~/.config/pr-coordinator/`,
  `~/.local/state/pr-coordinator/`).
- **Install & deploy boundaries:** `skill-dump` (`github.com/theontho/skill-dump`) installs
  tools from `tools/<name>/tool.conf`. Never edit `~/.local/share/agent-coord` or
  `~/.local/state/skill-dump/bin/`; make changes here, push to `main`, and run `skill-dump update`.
  After completing `tools/agent-coord/` changes (once `gofmt -l .`, `go vet ./...`, and
  `go test ./...` pass), if a gitignored `machines.toml` exists at repo root, deploy dev
  binaries with `scripts/dev-deploy agent-coord` (see `machines.example.toml`).
- **`scripts/release-tag` parity & shell linting:** `scripts/release-tag` must match
  `skill-dump`'s `source_hash`: hash only non-test Go build inputs (`*.go` excluding `*_test.go`,
  `go.mod`, `go.sum`, excluding `testdata/`), sorted with `LC_ALL=C sort`, and strip `\r`
  (`tr -d '\r'`) before hashing so Windows CRLF checkouts match LF checkouts. Validate shell
  scripts with `bash -n` and `shellcheck -S warning`.
