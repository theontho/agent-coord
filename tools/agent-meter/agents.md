# Agent usage, quotas, and fleet overview (agent-meter / agent-quota / agent-top)

- **Usage & sessions:** `agent-meter --since 7d` (`--by` accepts `agent`, `provider`, `model`, `repo`, `day`, `pr`; add `--json` for JSON), `agent-meter sessions`, `agent-meter storage`.
- **Quotas & org credits:** `agent-quota --cached` (add `--json` for JSON; add `--refresh` only for live probes, `--history`/`--events` for trends), `agent-quota credits --cached`.
- **Cockpit & fleet:** `agent-top` (interactive TUI; `H`/`S` for Fleet Hosts settings to disconnect/reconnect peers), `agent-top fleet [--since 7d] [--by agent|provider|model|repo|day|host] [--json]` (multi-host summary over SSH; `--by host` lives here; respects `[hosts]` `machine = "..."` dual-boot groups and `disconnected = true`), `agent-top hosts [disconnect|reconnect|group|ungroup ...]`.
