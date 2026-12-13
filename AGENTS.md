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
- Never edit installed copies in `~/.local/bin` or `~/.local/share/agent-coord`;
  change this repository, push, then `skill-dump update`.
