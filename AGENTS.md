# Agents working in this repository

- `tools/agent-coord/` is a Go program. Run `go vet ./... && go test ./...` there
  (`gofmt -l .` must be empty). Its full test suite needs Linux for the cgroup paths.
- `tools/pr-coordinator/` is Python 3.11+ (basic pyright, see its
  `pyrightconfig.json`). Run `python3 -m unittest discover -q` there. Test landing
  changes with local Git and a fake `gh`, never a live project. Keep real project
  settings in `~/.config/pr-coordinator/` and datasets in
  `~/.local/state/pr-coordinator/`; only the example configuration belongs here.
- skill-dump (github.com/theontho/skill-dump) installs these tools from
  `tools/<name>/tool.conf`; keep that format. `scripts/release-tag` must keep
  matching skill-dump's `source_hash`.
- Never edit installed copies in `~/.local/bin` or `~/.local/share/agent-coord`;
  change this repository, push, then `skill-dump update`.
