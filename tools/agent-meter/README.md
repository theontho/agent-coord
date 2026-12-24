# agent-meter, agent-quota, and agent-top

Focused Unix tools split out of `agent-coord` so token usage accounting,
provider quota tracking, and the multi-host cockpit TUI evolve independently
from the local compute scheduler (`agent-coord`):

| Command | Role |
| --- | --- |
| `agent-meter` | Local coding-agent token, USD cost, live session, storage, and pricing ledger (plus optional `agent-meter serve` background scanner). |
| `agent-quota` | Multi-provider account quotas, reset timers, burn-rate pace, org credits (Copilot AIC, Claude, OpenAI, Google), provider status, and optional `agent-quota serve` passive history recorder. |
| `agent-top` | Interactive terminal cockpit TUI and SSH fleet aggregator composing `bedside`, `agent-coord`, `agent-meter`, and `agent-quota`. |

## Quick start

```sh
agent-meter --since 7d                           # token & cost summary by agent
agent-meter --since 30d --by model --json        # model breakdown as JSON
agent-meter sessions --live                      # currently active coding-agent sessions
agent-meter storage                              # local session log disk usage
agent-meter export --since 7d                    # compact rollup JSON for fleet peers

agent-quota                                      # cached account quotas & provider health
agent-quota --refresh                            # live probe across configured providers
agent-quota credits                              # org / API spend & Copilot AI Credits
agent-quota --history --events --since 7d        # quota history & reset/spike events

agent-top                                        # interactive cockpit TUI
agent-top fleet --since 7d                       # aggregate usage & quotas across SSH peers
agent-top hosts                                  # list configured hosts & multi-boot groups
agent-top hosts disconnect rpi4-hermes           # persist disconnected = true in config.toml
agent-top hosts reconnect rpi4-hermes            # clear disconnected in config.toml
agent-top hosts group win-minipc minipc          # assign multi-boot machine group
agent-top hosts ungroup win-minipc               # clear multi-boot machine group
```

## TUI keys (`agent-top`)

- `1`–`6` / `Tab` switch views (`Overview`, `Usage`, `Quotas`, `Sessions`, `Jobs`, `Inbox`)
- `v` cycles Usage groupings (`agent`/`provider`/`model`/`repo`/`day`/`host`/`pr`)
- `w` cycles time windows, `f` toggles fleet mode, `H` (or `S` from any tab) opens **Fleet Hosts Settings** to disconnect/reconnect remote hosts, `o` expands/hides standby & disconnected hosts, `p` cycles screenshot privacy redaction, `r` refreshes, `R` forces live quota/credit refresh, `?` help, `q` quit.

## Configuration

Reads `~/.config/agent-meter/config.toml` or `~/.config/agent-quota/config.toml`
when present, and automatically falls back to `~/.config/agent-coord/config.toml`
so existing `[fleet]`, `[hosts]`, `[quota]`, `[quota.accounts.*]`, and `[org.credits.*]`
sections continue working with zero migration.

Multi-boot machines and temporarily offline hosts follow the same `[hosts]`
conventions as `bedside`:

```toml
[hosts]
mac-m1-pro  = { ssh = "mac@mac-m1-pro.taile584c3.ts.net" }
lin-minipc  = { ssh = "mac@lin-minipc.taile584c3.ts.net", machine = "minipc" }
win-minipc  = { ssh = "mac@win-minipc.taile584c3.ts.net", machine = "minipc" }
rpi4-hermes = { ssh = "mac@rpi4-hermes.taile584c3.ts.net", disconnected = true }
```

- `machine = "..."` groups dual/multi-boot OS profiles sharing hardware: once
  one sibling is online (or local), inactive siblings stay in standby with zero
  wasted SSH probes and no error alerts, failing over automatically if the
  active OS reboots into another OS.
- `disconnected = true` keeps a host in your configuration without probing it
  or raising offline alerts until you reconnect it via `H`/`S` in `agent-top`
  or `agent-top hosts reconnect <host>`.
