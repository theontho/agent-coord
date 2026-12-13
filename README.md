# agent-coord

Tools for running many AI coding agents on your own machines at once.

| Tool | What it does |
| --- | --- |
| [`agent-coord`](tools/agent-coord/README.md) | A per-user service that shares a computer's CPU, RAM and disk between agents: leases with a FIFO + backfill queue and fair share across projects, elastic leases, RAM ceilings for agent processes (systemd/cgroups on Linux, process-tree sampling on macOS, job objects on Windows), named locks (GPU, VMs), multi-host placement over SSH, job sizing learned from history, detached runs and an agent message inbox. A single Go binary. |
| [`pr-coord`](tools/pr-coordinator/README.md) | Opt-in multi-host pull-request landing coordinator, merge train and test-evidence dashboards, with the [`pr-coordinator` skill](skills/pr-coordinator/SKILL.md) for the supervising agent. |

## Install

These tools are installed and kept up to date by
[skill-dump](https://github.com/theontho/skill-dump), which clones this
repository to `~/.local/share/agent-coord`, links the commands into
`~/.local/bin`, installs the service units and the agents' instructions
(`tools/*/agents.md`), and reinstalls on `skill-dump update`:

```sh
curl -fsSL https://raw.githubusercontent.com/theontho/skill-dump/main/install.sh | bash
```

Each tool describes its commands, units and requirements in
`tools/<name>/tool.conf`. Go programs (`RELEASE_BINS`) are cross-compiled by
CI (`.github/workflows/release.yml`) into a GitHub release tagged
`<tool>-<source hash>` (`scripts/release-tag`); install downloads the binary for
its platform, checks it against the release's `SHA256SUMS`, and falls back to a
local `go build`.

## Develop

```sh
cd tools/agent-coord && go vet ./... && go test ./...
cd tools/pr-coordinator && go vet ./... && go test ./...
cd tools/pr-coordinator && go test -tags integration ./...
```

agent-coord's tests run on Linux, macOS and Windows; the elastic-lease
end-to-end test (`e2e_elastic.sh`) needs a systemd user session. pr-coord's
unit tests run the CLI in-process with fake programs and a fake clock (no
external programs; Linux, macOS and Windows); its integration suite
(`-tags integration`, Linux and macOS) runs the real binary against local Git
repositories, plus `python3` for the hosts' JUnit scanner.

The history of both tools before December 2026 was carried over from
skill-dump; `theontho/skill-dump#N` in older commit messages refers to pull
requests there.

## Licence

[MIT](LICENSE)
