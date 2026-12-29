# Shared CPU, RAM and agent messages (agent-coord)

Ordinary tests, lint, builds, browser runs and dev servers need **no lease**. Lease heavy jobs (more than 2 cores or 2 GB for more than a few minutes), timing or GPU work, VMs and big disk use. Details: `agent-coord --help` and the README in `{{SKILL_DUMP_HOME}}/tools/agent-coord`.

- **Run:** `agent-coord run --label "kind of job" [--expect 10m] -- COMMAND` waits its turn, then caps the command; give its tools `COMPUTE_LEASE_CORES` threads. Leave sizes out: they are chosen from what that label, or the project, used before, and printed. Give `--cores N --mem SIZE` only when you know the job needs something else. Keep labels stable per kind of job, because sizes and run times are learned from them. `--cores MIN:MAX` lets the lease grow and shrink with the project's fair share (Linux).
- **Size from measurements:** `agent-coord history --peaks LABEL-PREFIX` shows what a label used; pass `--peak SIZE` for a peak measured elsewhere. Heed sizing warnings.
- **Check first:** `agent-coord check [--label "kind of job"] [--cores N --mem SIZE] [--hosts H1,H2,local]` says whether (and where) a job could start now; `agent-coord status` shows who holds what and any stall alerts (`agent-coord alerts` for past ones).
- **Timing runs:** `--exclusive-lock gpu --headroom N` rather than whole-machine `--exclusive` (under an hour only). Unattended runs: `run --detach --unit NAME --notify-on-fail AGENT|all`.
- **Ports:** `PORT=$(agent-coord ports)` gives this worktree its own sticky block of ports (`run --ports N` one per lease), so dev servers in different worktrees don't collide on 3000.
- **Own what can't be shared** (a VM, the GPU, the NAS link) with `agent-coord lock NAME --reason "…"` until `unlock NAME`; reserve big outputs with `--disk PATH:SIZE`.
- **Messages:** read `agent-coord inbox` when you start and when a lease waits long; `agent-coord [--as NAME] send --to AGENT|all "…"` for things that affect others. Your name is your worktree folder's name (`--as NAME` before the subcommand to change it, e.g. `agent-coord --as NAME run ...`).
- **Completed jobs:** `agent-coord jobs [--since 7d] [--by label|as|repo] [--json]` (use `--by as` for agent identity; `history` is raw lease events).
- **Agent CLIs on Linux:** start them (in wrappers, aliases, panes) as `agent-coord agent -- CLI ARGS...` so they run in `agents.slice` under the shared RAM ceiling.
- **At session start on Linux:** `agent-coord agent --status || agent-coord agent --adopt` moves your own CLI into `agents.slice` if it was started outside it (harmless elsewhere).
- **If a command is stopped** (Linux RAM ceilings), check the inbox. If the service is down, start it (`systemctl --user start agent-coord`, `launchctl kickstart "gui/$(id -u)/com.theontho.agent-coord"`, or `agent-coord service start` on Windows); don't work around it.
