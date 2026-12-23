# agent-coord

Tools for running many AI coding agents on your own machines at once.

| Tool | What it does |
| --- | --- |
| [`agent-coord`](tools/agent-coord/README.md) | A per-user offline service that shares a computer's CPU, RAM and disk between agents: leases with a FIFO + backfill queue and fair share across projects, elastic leases, RAM ceilings for agent processes (systemd/cgroups on Linux, process-tree sampling on macOS, job objects on Windows), named locks (GPU, VMs), multi-host placement over SSH, job sizing learned from history, detached runs and an agent message inbox. A single Go binary. |
| [`agent-meter`](tools/agent-meter/README.md) | Focused companion binaries split out of `agent-coord`: **`agent-meter`** (local coding-agent token, USD cost, live session, storage, and pricing ledger), **`agent-quota`** (multi-provider account quotas, org credits, provider status, and passive history recorder), and **`agent-top`** (interactive cockpit TUI and SSH fleet overview composing `bedside`, `agent-coord`, `agent-meter`, and `agent-quota`). |
| [`pr-coord`](tools/pr-coordinator/README.md) | Opt-in multi-host pull-request landing coordinator, merge train and test-evidence dashboards, with the [`pr-coordinator` skill](skills/pr-coordinator/SKILL.md) for the supervising agent. |

## Screenshots

![agent-coord fleet overview: leases, quotas, and token use across three hosts](docs/images/agent-coord-overview.png)

agent-coord shares CPU, RAM, and locks across the machines, and shows what the agents are spending.

![agent-coord usage: token totals by agent and a 30-day spend chart](docs/images/agent-coord-usage.png)

![pr-coord overview: pull-request pipeline, hosts, and runner load](docs/images/pr-coord-overview.png)

pr-coord shows the pull-request queue, the hosts working on it, and questions waiting on the owner.

![pr-coord hosts: machines, roles, and the job on each one](docs/images/pr-coord-hosts.png)

## Install

### skill-dump

[skill-dump](https://github.com/theontho/skill-dump) clones this repository to
`~/.local/share/agent-coord`, links the commands into `~/.local/bin`, installs
the service units and the agents' instructions (`tools/*/agents.md`), and
reinstalls on `skill-dump update`:

```sh
curl -fsSL https://raw.githubusercontent.com/theontho/skill-dump/main/install.sh | bash
```

Each tool describes its commands, units and requirements in
`tools/<name>/tool.conf`. Go programs (`RELEASE_BINS`) are cross-compiled by
CI (`.github/workflows/release.yml`) into a GitHub release tagged
`<tool>-<source hash>` (`scripts/release-tag`); install downloads the binary for
its platform, checks it against the release's `SHA256SUMS`, and falls back to a
local `go build`.

### Homebrew

[theontho/tap](https://github.com/theontho/homebrew-tap) builds a tagged module
version:

```sh
brew install theontho/tap/agent-coord
brew install theontho/tap/pr-coord
brew services start agent-coord   # optional
```

Skip `brew services` when skill-dump already runs the agent-coord service.
Both would listen on the same socket.

On Linux the agent-coord formula also installs `agents.slice` and
`leases.slice`, which hold the RAM ceilings. Link them once unless skill-dump
already installed them:

```sh
systemctl --user link "$(brew --prefix agent-coord)/lib/systemd/user/agents.slice"
systemctl --user link "$(brew --prefix agent-coord)/lib/systemd/user/leases.slice"
systemctl --user daemon-reload
```

The service unit is `agent-coord`, so logs are `journalctl --user -u agent-coord`.
A slice that is already running keeps its current limits until the user
manager restarts.

### Debian, Fedora, and Arch

Module-tag releases include `.deb`, `.rpm`, and Arch packages for amd64 and
arm64. Download them from the release:

- [agent-coord v0.1.1](https://github.com/theontho/agent-coord/releases/tag/tools/agent-coord/v0.1.1)
- [pr-coord v0.1.0](https://github.com/theontho/agent-coord/releases/tag/tools/pr-coordinator/v0.1.0)

agent-coord's package installs the user service and the `agents.slice`
and `leases.slice` units into `/usr/lib/systemd/user`, where systemd finds
them. The slice files hold the RAM ceilings.

```sh
# Debian / Ubuntu
sudo apt install ./agent-coord_0.1.1-1_amd64.deb
sudo apt install ./pr-coord_0.1.0-1_amd64.deb

# Fedora / RHEL
sudo dnf install ./agent-coord-0.1.1-1.x86_64.rpm
sudo dnf install ./pr-coord-0.1.0-1.x86_64.rpm

# Arch
sudo pacman -U ./agent-coord-0.1.1-1-x86_64.pkg.tar.zst
sudo pacman -U ./pr-coord-0.1.0-1-x86_64.pkg.tar.zst

systemctl --user enable --now agent-coord
```

arm64 packages use `arm64` in the `.deb` name and `aarch64` in the `.rpm` and
Arch names. Skip enabling the service when skill-dump already runs
agent-coord: a unit in `~/.config/systemd/user` overrides the packaged one,
and both would listen on the same socket. A slice that is already running
keeps its current limits until the user manager restarts.

`packaging/rpm`, `packaging/debian`, and `packaging/arch` are the source
packages. Rebuilding them needs Go 1.26 or newer. `scripts/distro-packages`
builds the release packages.

### Go

```sh
go install github.com/theontho/agent-coord/tools/agent-coord@latest
go install github.com/theontho/agent-coord/tools/pr-coordinator/cmd/pr-coord@latest
```

Homebrew, the distro packages, and `go install` install the commands.
skill-dump also installs the service units, agent instructions and skills.
A module tag looks like
`tools/agent-coord/v0.1.0` or `tools/pr-coordinator/v0.1.0`. Pushing one runs
`.github/workflows/module-release.yml`, which publishes a GitHub release and
updates the tap when the `HOMEBREW_TAP_TOKEN` secret is set. Without that
secret, update the formula from a checkout:

```sh
scripts/brew-formula agent-coord v0.1.0 --push
scripts/brew-formula pr-coordinator v0.1.0 --push
```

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
