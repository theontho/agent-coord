# Agents working in this repository

- `tools/agent-coord/` is a Go program. Run `go vet ./... && go test ./...` there
  (`gofmt -l .` must be empty). Its full test suite needs Linux for the cgroup paths.
- `tools/pr-coordinator/` is a Go program (`pr-coord`). Run `go vet ./... &&
  go test ./...` there (`gofmt -l .` must be empty; also vet with
  `GOOS=windows`). Keep command and flag names and the JSON field names in data
  files stable: deployments rely on them. A change to a data file's shape needs
  a step in `dataformat.go` (`pr-coord migrate-data`); loaders read only the
  current format. Flags go before positional arguments (Go `flag`).
  Unit tests run the CLI in-process (`Fixture.Run`) with Go fakes for every
  external program (`c.Handle("gh", ...)`) and a fake clock; tests that need
  real Git or several processes go in `integration_*_test.go`
  (`//go:build integration`, `go test -tags integration ./...`). Test landing
  changes with local Git and a fake `gh`, never a live project. Keep real project
  settings in `~/.config/pr-coordinator/` and datasets in
  `~/.local/state/pr-coordinator/`; only the example configuration belongs here.
- skill-dump (github.com/theontho/skill-dump) installs these tools from
  `tools/<name>/tool.conf`; keep that format. `scripts/release-tag` must keep
  matching skill-dump's `source_hash`.
- Never edit installed checkouts in `~/.local/share/agent-coord` or cached
  release binaries in `~/.local/state/skill-dump/bin/`; for signed releases,
  change this repository, push to `main`, and run `skill-dump update`.
- After completing a feature request or task in `tools/agent-coord/` (once
  `gofmt -l .`, `go vet ./...`, and `go test ./...` pass), if a gitignored
  `machines.toml` exists at the repository root, build and deploy dev binaries
  to every configured machine with `scripts/dev-deploy agent-coord` for fast
  live testing (see `machines.example.toml`).
- **Compute-efficient local workflow**: do not wrap routine `go test`,
  `go vet`, `go build`, thin Docker CLI calls (`docker ps`, `docker inspect`,
  `docker logs`), or light wrapper commands in `agent-coord run` leases (reserve
  leases for heavy/long jobs); iterate with targeted `go test -run <Pattern> .`
  before running the full `go test ./...` suite; and prefer
  `agent-quota --cached` when a cached quota snapshot suffices instead of
  triggering live network probes.
- **Fast pre-push checks and batched GitHub queries**: run
  `./scripts/check-fast [agent-coord|agent-meter|pr-coordinator|scripts|all]`
  before pushing to execute `gofmt -l`, cross-OS `go vet` (`darwin`, `linux`,
  `windows`), `staticcheck`, `actionlint`, and `shellcheck -S warning` in
  parallel with cached tool binaries; and batch GitHub lookups into
  `gh api graphql` queries instead of issuing sequential per-PR or per-issue
  `gh` CLI calls.
