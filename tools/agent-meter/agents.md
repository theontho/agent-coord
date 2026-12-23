# Agent usage, quotas, and fleet overview (agent-meter / agent-quota / agent-top)

- **Usage & sessions:** `agent-meter --since 7d` (by `agent`, `provider`, `model`, `repo`, `day`, `pr`), `agent-meter sessions`, `agent-meter storage`.
- **Quotas & org credits:** `agent-quota` (add `--refresh` for live probes, `--history`/`--events` for trends), `agent-quota credits`.
- **Cockpit & fleet:** `agent-top` (interactive TUI), `agent-top fleet` (multi-host summary over SSH).
