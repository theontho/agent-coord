package meter

// defaultPricesTOML holds the embedded default model pricing table as a Go
// source constant rather than a //go:embed TOML file so scripts/release-tag
// and skill-dump's source_hash (which hash *.go inputs) always detect price
// updates without breaking older skill-dump installs.
const defaultPricesTOML = `# Default list prices for estimating coding-agent call cost when an agent's
# log does not record its own cost (Claude Code, Codex, Antigravity, OpenCode,
# and Copilot calls logged without AI credits). Pi, Grok Build, OpenCode (when
# recorded), and Copilot (AI credits) log their own cost, used instead.
#
# Override entries in ~/.config/agent-coord/prices.toml using the same format.
#
# A model matches its own name here, after dropping a "[...]" suffix and a
# provider prefix ("anthropic.", "openai/", ...), with "." and "-" treated as
# the same. A date, "latest", "preview" or a reasoning effort may follow the
# name. Any other model, such as a "-mini", is reported as unpriced; a name
# ending in "*" prices every model that starts with it.

[settings]
copilot_usd_per_credit = 0.01
web_search_usd = 0.01
us_only = 1.1
fast = 2.0

[models]
# USD per million tokens:
# "model" = [input, output, cache read, cache write (5 min), cache write (1 h)]
# Missing cache write prices default to 1.25x (5 min) and 2.0x (1 h) input.
"claude-fable-5-2" = [8.0, 40.0, 0.20, 10.0, 16.0]
"claude-mythos-5-2" = [8.0, 40.0, 0.20, 10.0, 16.0]
"claude-fable-5-1" = [10.0, 50.0, 0.25, 12.5, 20.0]
"claude-mythos-5-1" = [10.0, 50.0, 0.25, 12.5, 20.0]
"claude-fable-5" = [10.0, 50.0, 1.0, 12.5, 20.0]
"claude-mythos-5" = [10.0, 50.0, 1.0, 12.5, 20.0]
"claude-opus-5-5" = [4.0, 20.0, 0.20, 5.0, 8.0]
"claude-opus-5" = [5.0, 25.0, 0.50, 6.25, 10.0]
"claude-opus-4-8" = [5.0, 25.0, 0.50, 6.25, 10.0]
"claude-opus-4-7" = [5.0, 25.0, 0.50, 6.25, 10.0]
"claude-opus-4-6" = [5.0, 25.0, 0.50, 6.25, 10.0]
"claude-opus-4-5" = [5.0, 25.0, 0.50, 6.25, 10.0]
"claude-opus-4-1" = [15.0, 75.0, 1.50, 18.75, 30.0]
"claude-opus-4-0" = [15.0, 75.0, 1.50, 18.75, 30.0]
"claude-opus-4" = [15.0, 75.0, 1.50, 18.75, 30.0]
"claude-sonnet-5-5" = [2.0, 10.0, 0.10, 2.5, 4.0]
"claude-sonnet-5" = [2.0, 10.0, 0.20, 2.5, 4.0]
"claude-sonnet-4-6" = [3.0, 15.0, 0.30, 3.75, 6.0]
"claude-sonnet-4-5" = [3.0, 15.0, 0.30, 3.75, 6.0]
"claude-sonnet-4-0" = [3.0, 15.0, 0.30, 3.75, 6.0]
"claude-sonnet-4" = [3.0, 15.0, 0.30, 3.75, 6.0]
"claude-haiku-5-5" = [0.10, 0.50, 0.01, 0.125, 0.20]
"claude-haiku-4-5" = [1.0, 5.0, 0.10, 1.25, 2.0]
"claude-3-5-haiku" = [0.80, 4.0, 0.08, 1.0, 1.6]

"gpt-6.3-astra" = [8.0, 40.0, 0.40, 10.0]
"gpt-6.2-astra" = [8.0, 40.0, 0.40, 10.0]
"gpt-6.2-sol" = [2.0, 10.0, 0.10, 2.5]
"gpt-6.1-sol" = [2.0, 10.0, 0.10, 2.5]
"gpt-6.1-terra" = [0.70, 3.50, 0.035, 0.875]
"gpt-6-astra" = [10.0, 50.0, 1.0, 12.5]
"gpt-6-sol" = [2.0, 10.0, 0.20, 2.5]
"gpt-6-luna" = [0.10, 0.50, 0.01, 0.125]
"gpt-5.6-luna" = [0.20, 1.20, 0.02, 0.25]
"gpt-5-4" = [2.5, 15.0, 0.25, 3.125]
"gpt-5-3-codex" = [1.75, 14.0, 0.175, 2.1875]
"gpt-5-2-codex" = [1.75, 14.0, 0.175, 2.1875]
"gpt-5-1-codex-max" = [1.25, 10.0, 0.125, 1.5625]
"gpt-5-1-codex" = [1.25, 10.0, 0.125, 1.5625]
"gpt-5-1" = [1.25, 10.0, 0.125, 1.5625]
"gpt-5-codex" = [1.25, 10.0, 0.125, 1.5625]
"gpt-5" = [1.25, 10.0, 0.125, 1.5625]
"gpt-4-1" = [2.0, 8.0, 0.50, 2.0]
"o3" = [2.0, 8.0, 0.50, 2.5]
"o4-mini" = [1.10, 4.40, 0.275, 1.375]

# Gemini: no cache write charge
"gemini-helium" = [1.5, 7.5, 0.075, 0.0, 0.0]
"gemini-4-helium" = [1.5, 7.5, 0.075, 0.0, 0.0]
"gemini-4-argon" = [4.0, 20.0, 0.20, 0.0, 0.0]
"gemini-4-neon" = [3.0, 15.0, 0.15, 0.0, 0.0]
"gemini-4-carbon" = [4.0, 20.0, 0.20, 0.0, 0.0]
"gemini-4-hydrogen" = [1.5, 7.5, 0.075, 0.0, 0.0]
"gemini-3-8-flash" = [0.75, 3.75, 0.075, 0.0, 0.0]
"gemini-3-1-pro" = [2.0, 12.0, 0.20, 0.0, 0.0]
"gemini-3-pro" = [2.0, 12.0, 0.20, 0.0, 0.0]
"gemini-3-flash" = [0.50, 3.0, 0.05, 0.0, 0.0]
"gemini-2-5-pro" = [1.25, 10.0, 0.125, 0.0, 0.0]
"gemini-2-5-flash" = [0.30, 2.50, 0.03, 0.0, 0.0]

# xAI Grok (used when Grok Build Desktop omits costUsdTicks): no cache write charge
"grok-4-7" = [2.0, 6.0, 0.50, 0.0, 0.0]
"grok-4-5" = [2.0, 6.0, 0.50, 0.0, 0.0]

# DeepSeek: no cache write charge
"deepseek-v4-1-flash-1214" = [0.034, 0.60, 0.0165, 0.0, 0.0]
"deepseek-v4-1-flash-1017" = [0.098, 0.294, 0.00294, 0.0, 0.0]
"deepseek-v4-1-flash" = [0.05, 0.48, 0.018, 0.0, 0.0]
"deepseek-flash" = [0.15, 0.60, 0.003, 0.0, 0.0]
"deepseek-v4-flash-0731" = [0.06, 0.18, 0.015, 0.0, 0.0]
"deepseek-v4-flash" = [0.09, 0.18, 0.018, 0.0, 0.0]
"deepseek-v4-pro-0813" = [0.66, 1.98, 0.022, 0.0, 0.0]
"deepseek-v4-pro" = [0.66, 1.98, 0.022, 0.0, 0.0]
"deepseek-v3-2" = [0.26, 0.38, 0.13, 0.0, 0.0]
"deepseek-chat" = [0.28, 0.42, 0.028, 0.0, 0.0]
"deepseek-reasoner" = [0.28, 0.42, 0.028, 0.0, 0.0]

[long]
# Models priced by prompt length: [threshold tokens, input, output, cache read, write 5m, write 1h]
"claude-haiku-5-5" = [100000, 0.50, 2.50, 0.05, 0.625, 1.0]
"gpt-6.3-astra" = [272000, 16.0, 60.0, 0.80, 20.0]
"gpt-6.2-astra" = [272000, 16.0, 60.0, 0.80, 20.0]
"gpt-6.2-sol" = [272000, 4.0, 15.0, 0.20, 5.0]
"gpt-6-sol" = [272000, 4.0, 15.0, 0.40, 5.0]
"grok-4-7" = [200000, 4.0, 12.0, 1.0, 0.0, 0.0]
"grok-4-5" = [200000, 4.0, 12.0, 1.0, 0.0, 0.0]
`
