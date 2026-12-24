# Agent usage, quotas, and fleet overview (agent-meter / agent-quota / agent-top)

- **Usage & sessions:** `agent-meter --since 7d` (by `agent`, `provider`, `model`, `repo`, `day`, `pr`), `agent-meter sessions`, `agent-meter storage`.
- **Quotas & org credits:** `agent-quota` (add `--refresh` for live probes, `--history`/`--events` for trends), `agent-quota credits`.
- **Cockpit & fleet:** `agent-top` (interactive TUI; `H`/`S` for Fleet Hosts settings to disconnect/reconnect peers), `agent-top fleet` (multi-host summary over SSH; respects `[hosts]` `machine = "..."` dual-boot groups and `disconnected = true`), `agent-top hosts [disconnect|reconnect|group|ungroup ...]`.
