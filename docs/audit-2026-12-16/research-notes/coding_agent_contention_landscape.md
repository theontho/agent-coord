# Coding-agent resource contention on one machine or a small fleet: 2025-2026 landscape

Research date: 2026-12-16. Verification levels used below:

- **[read]** = I fetched and read the primary page or PDF.
- **[snippet]** = known only from a search-result summary; the primary page was not opened (or could not be). Treat as a lead, not a fact.
- "Measured" and "opinion" are labelled where the distinction matters.

## 1. AgentCgroup in detail (methodology, findings, mechanisms, results, limits, follow-ups)

### Takeaway
AgentCgroup's characterization (one harness, Claude Code, on 144 SWE-rebench tasks) shows memory, not CPU, limits agent density, and that 1-2 second tool-call bursts of up to 15.4x the average are what a controller must handle; its controller is a trace-replay proof of concept that depends on unmerged kernel patches. The most important follow-up is TideSand (UC Berkeley, Nov 2026), which ported AgentCgroup as a baseline and found throttling competing tool calls performs about like plain overcommit; delaying the tool call before it starts (admission) worked far better than slowing it once running.

### Cited Findings

**Paper identity and status**
- "AgentCgroup: Understanding and Controlling OS Resources of AI Agents", Yusheng Zheng, Jiakun Fan, Quanzhi Fu, Yiwei Yang, Wei Zhang, Andi Quinn. arXiv cs.OS. v1 10 Feb 2026, v2 21 Feb 2026, v3 22 Jul 2026. [read] — [arXiv abs](https://arxiv.org/abs/2602.09345)
- Repo eunomia-bpf/agentcgroup: 90 stars, created 2026-01-31, last push 2026-11-14, GPL-2.0. Contains a Python daemon (`agentcgroupd.py`), a per-tool-call `bash_wrapper.sh`, an `scx_flatcg` sched_ext scheduler and a `memcg_priority` memcg_bpf_ops controller. Requires kernel 6.12+ with sched_ext. Sister project eunomia-bpf/agentsight (observability): 834 stars, pushed 2026-12-15. [read, via GitHub API on 2026-12-16] — [agentcgroup repo](https://github.com/eunomia-bpf/agentcgroup), [agentsight repo](https://github.com/eunomia-bpf/agentsight)

**Methodology (measured study)**
- Hardware: Intel Core Ultra 9 285K (24 cores), 128 GB DDR5, Ubuntu 24.04, Linux 6.15.11, cgroup v2. Each task in its own Podman container using official SWE-rebench images, with no resource limits; Claude Code bind-mounted from host. [read] — [arXiv HTML](https://arxiv.org/html/2602.09345)
- Agent/models: Claude Code only, with Claude Haiku 4.5 (cloud API) and GLM-4.7-Flash (local GPU). 144 tasks: 111 GLM, 33 Haiku (a subset of the 111). CPU and memory sampled at 1 s; each tool call's type and timestamps logged. [read] — [arXiv HTML](https://arxiv.org/html/2602.09345)

**Findings (all measured, same source)** — [arXiv HTML](https://arxiv.org/html/2602.09345)
- Task length 5-11 min (GLM mean 10.8, Haiku mean 5.8, median 8.1).
- Time split: LLM reasoning 40-45%; initialization 31-48%; tool execution 13-24%; OS-level work (init + tools) 55-60% of end-to-end time.
- Tool share of active time: Haiku 19.8% mean, GLM 34.9%; per task 0% to 86%.
- Bash dominates tool time: 80.6% (Haiku, plus 17.3% sub-agent calls), 98.8% (GLM). Test execution is 73.3% of Bash time for Haiku and 44.5% for GLM; package installs about 10%.
- CPU is not the bottleneck: mean CPU 13.2% (Haiku) and 7.6% (GLM) of one core. With 2-4 GB peaks, 128 GB supports 32-64 instances while CPU stays under 36%.
- Agent framework baseline about 185 MB (183 Haiku / 188 GLM); tool subprocesses add bursts of 500 MB-2 GB. 64 instances need about 12 GB for baselines alone.
- Per-command peak memory varies 13.7x. Test-execution P95 spikes 518 MB (Haiku) / 234 MB (GLM); package installs about 233 MB; file exploration 4.5 MB; git 13.5 MB.
- 98.5% of memory bursts (>300 MB) occur during tool calls for Haiku (tool calls are 28.5% of samples). For GLM, 35.8% of samples hold 67.3% of bursts.
- Bursts last 1-2 s; memory can move 2.9 GB within one second (max rate 3 GB/s); peak-to-average up to 15.4x (pydicom#2022: 4060 MB peak vs 264 MB average). 1.7-3.8% of 1 s intervals change by more than 100 MB.
- Memory peaks cluster at about 65% of task progress, not at the start.
- Retry loops: 85% of Haiku tasks and 97% of GLM tasks contain retry groups; GLM up to 56 consecutive retries; retries consume 7.4% (Haiku) / 20.5% (GLM) of time; up to 502 MB unreleased memory.
- Unpredictability: same task took 402 s, 222 s, 259 s on three runs (1.8x) with different solutions; peak memory across tasks 197 MB to 4 GB (CV 147%); conversation rounds correlate with duration (r 0.57-0.82) but not with peak memory (r < 0.11). CPU-memory correlation averages -0.39.
- Images average 3.5 GB (2.9-17.3 GB across 114 images).

**Three mismatches named** — [arXiv HTML](https://arxiv.org/html/2602.09345)
- Granularity: container-level limits cannot follow tool-call-level dynamics.
- Responsiveness: bursts are 1-2 s; user-space PSI reactions take tens of ms or more and VPA-style controllers act on minutes.
- Adaptability: history-based prediction fails; "kill-and-restart destroys accumulated LLM context."

**Mechanisms proposed** — [arXiv HTML](https://arxiv.org/html/2602.09345)
- cgroup v2 tree with an ephemeral child cgroup per tool call, created by a transparent bash wrapper (no harness changes).
- CPU: sched_ext BPF scheduler prioritising latency-sensitive tool calls, reverting to the default scheduler on error.
- Memory: memcg_bpf_ops hooks apply throttle delays on `memory.high` breach; graduated enforcement (throttle, then `cgroup.freeze`) rather than OOM kill.
- Intent channel: agent may declare needs through an environment variable (example `AGENT_RESOURCE_HINT`), advisory only. When a call is killed or throttled past recovery, the wrapper writes feedback to stderr with peak usage and a suggestion to reduce scope, so the model can adapt.
- Depends on memcg_bpf_ops patches that were still under upstream review at time of writing.

**Evaluation (trace replay, not live agents)** — [arXiv HTML](https://arxiv.org/html/2602.09345)
- Different machine: Intel Core Ultra 7 258V (4 cores, 16 GB), kernel 6.19.0-rc5 with bpf-next plus memcg struct_ops patches. Real memory traces replayed at 50x speed: one HIGH-priority trace (421 MB peak) with two LOW traces (406 MB each, `memory.high` = 400 MB).
- Tight memory (1100 MB for about 1233 MB demand): baseline survival 66% (one LOW process OOM-killed); BPF controller 100% survival with 239 throttle events and +2.8% overhead for HIGH.
- Moderate memory (1300 MB): HIGH P95 allocation latency down 29% (70.97 ms to 50.14 ms). P50 +0.3%; total completion time -1.1%.

**Limitations stated by the authors** — [arXiv HTML](https://arxiv.org/html/2602.09345)
- "our current evaluation is limited to trace replay with a proof-of-concept prototype"; one framework, one benchmark; CPU and memory only; init overhead, large images and retry-driven accumulation left open.

**Follow-up and citing work**
- TideSand: Performance-Accurate Sandbox Multiplexing for LLM Agents. Shulu Li, Hanchen Li, et al., with Joseph Gonzalez and Ion Stoica (UC Berkeley, Harbor Framework, Georgia Tech, Stanford). arXiv 2611.31118, 23 Nov 2026. Code at github.com/TideSand/tidelet. [read, PDF pp. 1-12] — [arXiv 2611.31118](https://arxiv.org/abs/2611.31118)
  - Its characterization: sandbox CPU is bursty while memory stays resident between bursts; peak-to-mean CPU of 25x on AlgoTune with Sonnet, 4-16x on the other workloads.
  - Key design idea: delay the tool call, do not slow it. "Delaying the LLM response slightly has no effect on the agent, since this is indistinguishable from slower LLM inference." An LLM proxy (set via the agent's base-URL) holds the model response that carries a heavy tool call until the scheduler admits it; lightweight tools (file reads, edits) bypass admission. Claude Code runs unmodified.
  - Admission: a call's reservation is predicted from the largest peak of the sandbox's last three calls; calls predicted at half the limit or more reserve the whole limit. Released when measured use + pending reservations (calls released in the last 10 s) + this reservation fit under 0.7 of host cores (and 0.8 of memory bandwidth). Queue is oldest-first with backfill (a younger call passes if it fits and the older does not). New sandboxes admitted while memory in use stays under 0.8 of capacity.
  - Speculative swapping: past 90% memory, it picks sandboxes that are waiting on inference with the largest resident sets and asks the kernel to reclaim 80% of each (cgroup reclaim and `process_madvise`); prefetches when the next tool-bearing response arrives at the proxy.
  - Selective rollback: CRIU checkpoint of selected calls; roll back when CPU or memory traffic stays above 85% of capacity for three seconds. Fewer than 3% of calls checkpointed, at most 0.44% rolled back, CPU overhead under 2%.
  - Evaluation: AWS c7g.metal (64 cores, 128 GB, 64 GB swap, Linux 6.17), Claude Code 2.1.300-2.1.309 with Sonnet 5.5 and DeepSeek V4.1 Flash, recorded runs replayed with real tool execution. Results: 3.8-10x the throughput of strict reservation at similar fidelity; 7-44% higher tool-call fidelity than overcommit at similar throughput. On AlgoTune, overcommit changed task reward by +77% (std 278%) versus the strict run; TideSand by -4% (±14%); a second strict run differs by +1% (±5%).
  - What it says about AgentCgroup: it "handles contention in oversubscription by throttling competing tool calls, but it comes at the cost of slowing down tool calls for too long." Ported as a baseline, "AgentCgroup's performance is close to overcommit-1.0 on every workload: its throughput stays within 11% of overcommit-1.0's, and its fidelity ranges from 52% to 84%, 9-42% below TideSand's."
  - Under strict reservation the host averaged 23% CPU and never exceeded a fifth of its memory, which is the waste that motivates multiplexing.
  - Its own limits: no ready-made way to isolate memory bandwidth between sandboxes; checkpoint cost; CPU/RAM only.
  - Sandbox cost context from the same paper: CPU + memory is 16.4%, 33.5% and 74.2% of total per-attempt cost for three models on Terminal-Bench 4.0 as token prices fall (cheapest capable model fell from $4.50 to $0.111 per million tokens between Nov 2025 and Jul 2026 cohorts).
- TideSand's related-work table places AgentCgroup beside DSec (DeepSeek Elastic Compute, arXiv 2609.22978), SpecBox and AgentZip (arXiv 2609.11294, memory compression for sandboxes); only TideSand claims "fidelity-preserving". [read] — [arXiv 2611.31118](https://arxiv.org/abs/2611.31118)
- DSec: production unit of about 160 nodes, about 3 million sandboxes a day, over 380,000 concurrent; a secondary source says 90% of sandboxes use at most 5% of allocated CPU. [snippet; the 90%/5% figure is from secondary coverage] — [arXiv 2609.22978](https://arxiv.org/pdf/2609.22978)
- AgentsOS (arXiv 2612.15688) and an "Agent Operating Systems" architecture paper (arXiv 2606.01508) cite or echo AgentCgroup in related work; neither is a direct follow-up. [snippet] — [arXiv 2612.15688](https://arxiv.org/pdf/2612.15688), [arXiv 2606.01508](https://arxiv.org/pdf/2606.01508)

### Inferences
- A lease taken per heavy command (the authors' design) sits at the same granularity both papers argue for; a lease taken per agent session would not.
- TideSand's result supports queue-then-run over run-then-throttle: a wait before a command starts is invisible to the model, while a slowed command produces misleading timings and can trip the agent's own timeouts. A RAM ceiling that throttles (memory.high) is the AgentCgroup behaviour; a queue in front of the command is the TideSand behaviour. The evidence favours making the queue the primary control and the ceiling the backstop.
- "Largest peak of the last three calls" is a cheap predictor that worked in TideSand; AgentCgroup found history across tasks does not predict peak memory (r < 0.11). These are compatible: predict per sandbox and per command kind from recent history, not from task features.
- A pending-reservation term (count leases granted in the last N seconds even if their usage has not shown up yet) guards against releasing a burst of queued jobs against the same apparent headroom.
- Writing a plain-text explanation to stderr when a command is throttled, queued for long or killed is cheap and gives the model something to act on; both papers treat the agent as able to adapt.
- Neither paper covers macOS, interactive desktops, or mixed human-plus-agent machines; both use containers on Linux servers.

### Gaps
- No evidence that AgentCgroup's memcg_bpf_ops dependency has merged upstream; I did not check LKML. No Linux Plumbers, KubeCon or eBPF Summit talk on it was found in these searches.
- What changed in AgentCgroup v3 (Jul 2026) versus v2 was not determined.
- TideSand appendix B (exact AgentCgroup port) and pages 13+ were not read.
- No live-agent (non-replay) evaluation of AgentCgroup was found.

## 2. Other measurements of agent workloads on local machines

### Takeaway
The agent CLI itself is small (roughly 150-300 MB peak for a headless run); the damage comes from what it leaves behind or starts: orphaned MCP servers and subagents, headless browsers, simulators, stuck search processes and builds. The one careful single-Mac study (28 sessions, 96 GB) found no memory failure at all; what stalled was CPU scheduling of background-priority work, shared working copies and rate limits.

### Cited Findings

**Blake Crosley, "28 Claude Code Sessions on One Mac: What Stalled" (1 Dec 2026, updated 2 Dec)** [read; measured unless noted] — [blakecrosley.com](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)
- M2 Max, 8P+4E cores, 96 GB, macOS 27.2.1; 28 Claude Code sessions plus 3 booted iOS simulators.
- 2,442 processes; 393 MCP-pattern process matches across the 28 session trees (9-23 per session, median 14; pattern matches, not confirmed servers); each simulator tree 260-323 processes.
- Memory: compressor 37.5 GB, swap 8.75 of 10 GB, `memory_pressure` 44-61% free; no memory-related failure in measurements or notes.
- Load average over 600 samples in about 14.7 h: median 276, peak 1,024 on 12 cores.
- Priority probe (about 2.5 s of CPU work): default priority took 2.7-3.8 s regardless of load; under `taskpolicy -b` it took 17.8 s at load <150, 28.8 s at 150-300, 60.6 s at 300-500 and 668 s at 500+; worst case 5,186 s.
- A 5-minute launchd monitor run as `Background` with `Nice` 10 and `LowPriorityIO`: 1,538 starts, 101 with no completion, longest gap 178 min. After switching to `Interactive`: 124 of 125 completed (median 44 s).
- Cause tally over 519 notes passages (Jun-Nov 2026; the sessions' own accounts, not controlled tests): shared working copy 75; rate/usage limits 60; simulators 40; git collisions 31; CPU load 29; process counts 13; disk 9; MCP 7; memory 0.
- Author's open items (opinion): no machine-wide build or simulator queue yet; shared derived-data folders; shared working copies. Author did not find the breaking point as sessions were added.

**Agent CLI footprint**
- AgentsRoom (vendor of a multi-agent desktop app; one run per version, not a benchmark; 8 Dec 2026): `claude -p` on a 201,241-file folder, Mac mini M4 16 GB: peak RSS 285 MB on Claude Code 2.1.335 and 152 MB on 2.1.339; peak macOS footprint 201 MB vs 62 MB. Separately reports eight agent CLIs totalling 1.6 GB while seven stuck search processes they had started "used 41.8 GB" on a 16 GB machine (figure unexplained; treat with caution). [read] — [agentsroom.dev](https://agentsroom.dev/pt/blog/claude-code-memory-usage-measured)
- AgentCgroup measured about 185 MB baseline for the Claude Code framework process. [read] — [arXiv HTML](https://arxiv.org/html/2602.09345)
- Atlas Whoff (DEV, 8 May, year not shown): six long-running agent subprocesses each about 2 GB resident (1.8-2.4 GB idle warm) on a 16 GB M2 Mac mini; macOS started killing within four minutes, including WindowServer; happened twice. [read; self-reported] — [dev.to](https://dev.to/whoffagents/my-6-agent-orchestrator-oom-killed-my-mac-twice-before-i-cut-it-to-2-45dp)

**Leaks and orphans**
- thestack_ai (DEV, 23 Mar, probably 2026; MacBook Pro M2): one evening 37 orphaned processes (`mcp-server`, `chrome-headless-shell`, `agent-browser`) over 6 GB; end-of-day orphans averaged 12-20 before cleanup and 0-2 after; orphan RAM 2-8 GB before, under 100 MB after. Sample sizes: `chrome-headless-shell` 287 MB, Claude subagent node 156 MB, `mcp-server-filesystem` 42 MB, `mcp-server-fetch` 18 MB. Cleanup: a `SessionEnd` hook scoped to the session PID (about 80% of cases) plus an hourly LaunchAgent / systemd user timer for crashes. [read; self-reported] — [dev.to](https://dev.to/thestack_ai/i-built-a-zombie-process-killer-because-claude-code-ate-14gb-of-my-ram-1deg)
- cc-reaper (theQuert): "Three-layer automated cleanup for orphan Claude Code processes (subagents, MCP servers, plugins)"; 20 stars, pushed 2026-12-15. [read via GitHub API] — [cc-reaper](https://github.com/thequert/cc-reaper)
- Many Claude Code issue reports of MCP and subagent processes not reaped at session end: 107 orphaned node processes (PPID 1) at about 7.75 GB; 96 orphaned MCP Python processes at about 74% combined CPU after a day; a session that spawned 298 Agent subprocesses each launching an MCP server; a report opened 4 Aug 2026 on forked/resumed sessions still open. [snippet; from the claudeissues.com mirror, which was unreachable when I tried to open it; original GitHub issues not verified] — [mirror: issue 33947](https://claudeissues.com/issue/33947-bug-mcp-server-and-subagent-processes-not-cleaned-up-on-session-end-orphan-accum), [mirror: issue 83771](https://claudeissues.com/issue/83771-bug-forked-resumed-sessions-and-per-session-mcp-servers-leak-indefinitely-degrad)
- About 10 concurrent Claude Code sessions reaching about 30 GB (RAM + compressed + swap) and a macOS out-of-memory dialog; closed as resolved June 2026. [snippet] — [mirror: issue 63318](https://claudeissues.com/issue/63318-bug-excessive-ram-usage-with-multiple-parallel-chats-10-sessions-30-gb-memory-pr)
- Gemini: report that all MCP server processes are orphaned after a conversation ends and accumulate. [snippet] — [Google AI forum](https://discuss.ai.google.dev/t/bug-all-mcp-server-processes-are-orphaned-after-conversation-ends-accumulate-indefinitely-causing-system-memory-exhaustion/139866)
- taskyou PR #681 motivating incident: 24 GB M4 with 36 live sessions across 393 processes; 35 of the sessions belonged to tasks already `done` or `blocked` and held 4.4 GB resident; only 2 tasks were `processing`. [read] — [taskyou PR 681](https://github.com/bborn/taskyou/pull/681)

**Cursor**
- Cursor 3.15.6 on a 16 GB Mac: Activity Monitor showed about 98 GB (sum across child processes) after six background agents ran 30-60 min in the Agents Window. Staff (12 Aug 2026): memory "climbs without a firm ceiling", known and tracked; workaround cap concurrent background agents at 2-3, reload the window, quit between batches. [read] — [Cursor forum](https://forum.cursor.com/t/title-cursor-reaches-98gb-memory-with-6-parallel-background-agents-macos-memory-pressure-system-freeze-16gb-mac/168061)
- M5 Max 128 GB (about 50 GB free): about 10 worktrees fine, about 16 overnight often crashes. Reply (Kevin Neilson, 31 Aug 2026): the limit is per window (one renderer process shared by all worktree sessions in that window), not machine RAM; recommends one CLI process per worktree in tmux, cloud agents, or 8-10 sessions per window. [read] — [Cursor forum](https://forum.cursor.com/t/how-to-run-30-worktrees-in-stable-way-long-form-sessions/170130)

**Shared state and test-suite collisions (opinion and practice write-ups, no numbers)**
- Worktrees isolate files, not runtime: same dev-server port, same local database (one agent's reset erases another's test data), tool file locks, shared build caches. [snippet] — [flaviocopes.com](https://flaviocopes.com/parallel-agent-conflicts/), [dev.to (Chirico)](https://dev.to/augusto_chirico/claude-code-loves-worktrees-your-infrastructure-doesnt-kfi)

### Inferences
- Counting agents is a poor admission signal. The reports span 185 MB to 2.4 GB per idle agent, and the per-agent number is dwarfed by descendants (headless Chrome 287 MB each, simulators 260-323 processes each, a single test run up to 4 GB).
- Reaping is worth as much as scheduling on a workstation: in two independent reports, most held memory belonged to finished work (35 of 36 sessions; 12-20 orphans a day). A scheduler that owns the cgroup of each agent can kill the whole subtree at session end, which hook-based reapers only approximate. This is cheaper on Linux (cgroup.kill) than on macOS, where pattern-matching `pkill` is the norm.
- Crosley's probe is direct evidence against using macOS background QoS (`taskpolicy -b`, launchd `ProcessType Background`) as a throttle on a loaded machine: latency grows from 7x to 250x+ and work can starve for over an hour. Use it only for work that can wait hours; it is not a substitute for a queue.
- On large-memory Macs the first limits hit are not RAM: they are shared working copies, provider rate limits, simulators and git collisions. Named locks and per-worktree ports address the top of that list more directly than RAM ceilings do.
- Load average is a weak signal on macOS under many low-priority threads (642 to 0.6 to 790 on consecutive minutes).

### Gaps
- No controlled study of N agents running the same test suite on one host (thrash, wall time versus N) was found; evidence is anecdotal.
- No measurement of language-server memory under multi-worktree agent use was found.
- The Claude Code orphan issues were not verified at github.com; fix status in current releases unknown.
- Third-party reports of 6-120 sessions on 16-32 GB Macs exist but are unverified by anyone who measured.

## 3. Mechanisms others use

### Takeaway
Three families dominate: fixed-cap sandboxes (containers, microVMs, cloud agents) that move or bound the load; admission by a memory signal at spawn time; and command-level serialisation through an MCP tool or hook. Only the academic systems combine admission with measured per-command prediction. Claude Code's PreToolUse hook can rewrite a Bash command, which gives a supported path to wrap heavy commands without the model's cooperation.

### Cited Findings

**Fixed-cap sandboxes and their sizes**
- Docker sandboxes API compute sizes: micro 1 vCPU/2 GiB, small 2/4 (default), medium 4/8, large 8/16, xl 16/32; default 10 concurrent sandboxes per account, 50 stored; stopping a sandbox frees its concurrency slot. [read] — [Docker docs](https://docs.docker.com/ai/sandboxes-api/limits/)
- Qoder cloud agents: 2 vCPU, 4 GB, 10 GB disk, 30 min per turn (another page lists 8 GB / 25 GB). Novita sandbox paid tier: up to 8 vCPU / 8 GB per sandbox, 100 concurrent. AWS sample autonomous coding agent: 2 vCPU / 8 GB / 10 GB typical. [snippet] — [Qoder docs](https://docs.qoder.com/en/cli/cloud-agents/container-reference), [Novita](https://novita.ai/docs/guides/sandbox-quota-limit.md), [AWS sample](https://aws-samples.github.io/sample-autonomous-cloud-coding-agents/design/compute)
- TideSand's benchmark tasks are provisioned at 8 CPU/16 GB (AlgoTune), 2-16 CPU / 4-16 GB (Terminal-Bench 4.0) and 1-4 CPUs / 2-16 GB (Terminal-Bench Science). [read] — [arXiv 2611.31118](https://arxiv.org/abs/2611.31118)
- Commercial oversubscription as described by TideSand: E2B overcommits memory with userfaultfd-based lazy loading (physical memory allocated only when pages are touched); Modal separates guaranteed CPU reservation from a higher burst limit. [read; TideSand's description citing E2B and Modal docs] — [arXiv 2611.31118](https://arxiv.org/abs/2611.31118)
- Cursor cloud agents: concurrency is capped per plan by simultaneous agents (forum staff: Pro 8; higher tiers more). Cursor's worktree docs give a default cap of 25 worktrees per machine across workspaces. [snippet; forum and docs summary, not opened] — [Cursor forum](https://forum.cursor.com/t/limit-on-concurrent-cloud-agents/159540), [Cursor worktree docs](https://cursor.com/docs/configuration/worktrees)
- Vercel is reported to keep agents local while offloading builds and tests to remote sandboxes, after a developer's 50+ concurrent sessions made his Mac the bottleneck. [snippet; the article returned HTTP 403] — [The New Stack](https://thenewstack.io/ai-agents-remote-sandboxes/)
- An AWS sample orchestrator does admission before any compute: per-user and system-wide running-task counters, rate limits and idempotency, released at finalization. [snippet] — [AWS sample orchestrator](https://aws-samples.github.io/sample-autonomous-cloud-coding-agents/design/orchestrator)

**Command-level queues, locks and hooks**
- block/agent-task-queue (already known to the authors): 82 stars, pushed 2026-12-14; "Prevents multiple agents from running expensive operations concurrently and thrashing your machine." Maturity check only. [read via GitHub API] — [agent-task-queue](https://github.com/block/agent-task-queue)
- Claude Code PreToolUse hooks can rewrite the Bash command: the official cost guide shows a hook returning `{hookSpecificOutput: {hookEventName: "PreToolUse", updatedInput: (.tool_input + {command: $filtered})}}`, and says the debug log then shows a `modified tool input keys` line. [read] — [Claude Code costs doc](https://code.claude.com/docs/en/costs.md)
- Hook mechanics: `command` hooks default to a 600 s timeout; matching hooks for one event run in parallel; `SessionEnd` hooks share a 1.5 s budget; `async: true` runs a hook in the background. `updatedInput` has no effect for Monitor commands. [read, first 100k chars of the page] — [Claude Code hooks doc](https://code.claude.com/docs/en/hooks.md)
- Caveat: an issue reports a PreToolUse `allow` decision not reliably honoured when several Bash calls are dispatched concurrently (parallel subagents in one message). [snippet; mirror] — [mirror: issue 77191](https://claudeissues.com/issue/77191-pretooluse-hook-allow-decision-not-reliably-honored-under-concurrent-bash-tool-c)
- lean-ctx is a third-party example of a PreToolUse handler that rewrites every Bash command into a wrapped form. [snippet] — [lean-ctx source](https://docs.rs/lean-ctx/3.2.2/src/lean_ctx/hook_handlers.rs.html)
- TideSand's alternative interception point is the model API: a pass-through proxy set as the agent's base URL holds the response carrying a heavy tool call. No hook or wrapper inside the sandbox. [read] — [arXiv 2611.31118](https://arxiv.org/abs/2611.31118)

**systemd-run and cgroup wrappers**
- A bug report says wrapping `claude` in `systemd-run --user --scope -p MemoryMax=...` does not bound its memory because Claude Code escapes the transient scope at startup. [snippet; could not open the mirror; unverified but directly relevant to RAM ceilings for agent processes] — [mirror: issue 60488](https://claudeissues.com/issue/60488-bug-claude-code-escapes-systemd-transient-scope-at-startup-defeating-user-impose)
- Practitioner recipes recommend `systemd-run --user --scope -p MemoryMax=6G` per agent or build so that an OOM stays inside the unit, with `MemoryHigh` as a throttling zone, and systemd-oomd (PSI-based) as a userspace killer. [snippet] — [groundy.com](https://groundy.com/articles/why-cgroups-not-permission-prompts-bound-ai-agent-cpu-and-memory/), [dev.to RCA](https://dev.to/snskarora/rca-the-agent-that-ate-my-ram-68k)

**nice / taskpolicy**
- Measured evidence that macOS background priority starves under agent load (see section 2). [read] — [blakecrosley.com](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)

**Build-cache sharing**
- mbx / "Mr Boxington" (Jeff Dickey, jdx; post updated 3 Oct 2026 for mbx 1.21): Cargo wrapper with a machine-wide content-addressed cache, per-checkout managed target dirs, warm worktrees that reuse dependency units, automatic pruning (unused 30 days, disk budget), and a machine-wide compile-permit pool shared by builds, tests and clippy. It measures per-compilation memory, budgets 85% of physical memory by default and pauses new work under memory pressure. No persistent daemon. [read] — [jdx.dev](https://jdx.dev/posts/2026-09-05-introducing-mr-boxington)
- mbx benchmark (measured; 15-crate workspace, GitHub Actions runner, 32 permits, six jobs, median of three): sequential 132 s with 32 peak compilers; parallel without a scheduler 67 s with 172 peak compilers; parallel with the shared scheduler 55 s with 31 peak compilers. [read] — [jdx.dev](https://jdx.dev/posts/2026-09-05-introducing-mr-boxington)
- Shared Cargo target dir serialises on Cargo's directory lock; separate targets duplicate dependency builds; sccache across worktrees can silently miss (a forum user saw all three builds miss; `basedirs` setting implicated). [snippet] — [Rust users forum](https://users.rust-lang.org/t/share-build-cache-with-sccache-across-git-worktrees/143761)

### Inferences
- Vendors size a coding sandbox at 2-4 vCPU and 4-8 GB by default, with 16-32 GB as the top tier. Compared with AgentCgroup's measured 2-4 GB peaks and 13% of a core on average, a fixed cap of that size is mostly idle; that idle share is what a lease taken only around heavy commands recovers on a workstation.
- A PreToolUse hook using `updatedInput` can prefix matching commands (`cargo build`, `xcodebuild`, `pytest`, `npm test`) with the scheduler's `run` wrapper. This removes reliance on the model remembering instructions. Design constraints from the docs: the hook itself must return fast (it only rewrites), the queue wait then happens inside the wrapped command and so counts against the Bash tool's timeout, not the hook's 600 s. The concurrent-dispatch bug report means the wrapper should be safe if a command arrives unwrapped.
- mbx is the closest open-source analogue to a lease scheduler but scoped to one toolchain: a shared permit pool plus measured per-unit memory and an 85% memory budget. Its benchmark is the cleanest available number for "scheduled parallel beats unscheduled parallel": 18% faster with one-fifth the peak process count.
- If the scope-escape report is accurate, placing the agent CLI in a slice at launch through `systemd-run --scope` is not enough on its own; verifying membership (`/proc/PID/cgroup`) after startup and re-adopting, as the authors' `agent --status || agent --adopt` already does, is the right defence.

### Gaps
- VM sizes for Codex cloud, Claude Code on the web, GitHub Copilot coding agent and Jules were not found in vendor docs through these searches. Claude Code's cloud-environment docs describe network, env vars and setup scripts, not vCPU or RAM.
- No public write-up of a Codex-hook-based throttle was found.
- No evidence found for Bazel remote cache / turborepo used specifically to deduplicate work across agent worktrees, beyond general advice.
- Daytona, E2B and Modal sizing pages were not opened; E2B and Modal behaviour above is TideSand's description.

## 4. Vendor guidance and built-in limits

### Takeaway
Vendor guidance is about tokens and file conflicts, almost never about machine resources. Anthropic recommends 3-5 parallel sessions in worktrees and warns that parallelism multiplies token use (agent teams about 7x in plan mode); Cursor staff recommend 2-3 concurrent background agents per window or moving to cloud agents; OpenAI caps subagent threads per session. No vendor document found gives a memory or CPU budget per local agent.

### Cited Findings

**Anthropic / Claude Code**
- Support article "Advanced Claude Code usage tips": run 3-5 Claude sessions in parallel, each in its own git worktree, described as the biggest productivity unlock; nothing on CPU, memory or disk; `/batch` fans a migration out to worktree-isolated subagents. [read] — [Claude support](https://support.claude.com/en/articles/14554000-advanced-claude-code-usage-tips)
- "Run agents in parallel" doc: five approaches (subagents, agent view, agent teams, projects, dynamic workflows); `/batch` splits a change into 5 to 30 worktree-isolated subagents; "Running several sessions or subagents at once multiplies token usage"; project threads run in the cloud "or on your computer through Remote Control"; no concurrency cap or machine-resource note. Cross-session messaging lets sessions on this machine, another machine or the cloud message each other. [read] — [Claude Code agents doc](https://code.claude.com/docs/en/agents.md)
- Costs doc: agent teams use "approximately 7x more tokens than standard sessions when teammates run in plan mode"; average enterprise cost about $13 per developer per active day, under $30 for 90% of users; per-user rate-limit sizing table from 200k-300k TPM (1-5 users) down to 10k-15k TPM (500+ users), because limits are organization-level and concurrency falls with size. [read] — [Claude Code costs doc](https://code.claude.com/docs/en/costs.md)
- Built-in pacing features in the same doc: on v2.1.234+ Claude Code can wait at a usage limit and continue the interrupted task automatically after the reset (`autoContinueAtUsageLimit` managed setting; `/rate-limit-options`); `--max-budget-usd`; prompt suggestions are skipped when the account is near its limit; idle goal check-ins capped at three per goal since v2.1.246; `/usage` attributes plan usage to skills, subagents, plugins and individual MCP servers, and lists the heaviest `/loop` tasks. [read] — [Claude Code costs doc](https://code.claude.com/docs/en/costs.md)
- Things that draw tokens while a session is idle (each sends full context): scheduled tasks, background-command check-ins, inbound cross-session messages (`crossSessionInbound: hold` defers them), goal check-ins. [read] — [Claude Code costs doc](https://code.claude.com/docs/en/costs.md)
- Anthropic's install page asks for 4 GB RAM or more, per AgentsRoom. [read of the secondary source only] — [agentsroom.dev](https://agentsroom.dev/pt/blog/claude-code-memory-usage-measured)

**OpenAI / Codex**
- Current subagents doc: `agents.max_threads` is "a legacy alias"; the setting is now `agents.max_concurrent_threads_per_session` and "When you leave [it] unset, Codex chooses the default"; "subagent workflows consume more tokens than comparable single-agent runs"; no warning about local resource consumption on the page as fetched; on the web surface subagents run in ChatGPT's hosted environment. [read] — [OpenAI subagents doc](https://learn.chatgpt.com/docs/agent-configuration/subagents.md)
- Conflict: a search summary of an earlier or different version of the same doc said `agents.max_threads` defaults to 6 and that raising it "increases token usage, latency, and local resource consumption". The page as fetched on 2026-12-16 does not contain those statements. [snippet] — [OpenAI developers (redirects)](https://developers.openai.com/codex/subagents); contradicted by [current page](https://learn.chatgpt.com/docs/agent-configuration/subagents.md)

**Cursor**
- Staff guidance in forum replies (Aug 2026): 2-3 concurrent background agents per window as a workaround for unbounded memory growth; 8-10 sessions per window; otherwise CLI per worktree or cloud agents. [read] — [forum 168061](https://forum.cursor.com/t/title-cursor-reaches-98gb-memory-with-6-parallel-background-agents-macos-memory-pressure-system-freeze-16gb-mac/168061), [forum 170130](https://forum.cursor.com/t/how-to-run-30-worktrees-in-stable-way-long-form-sessions/170130)

**Anthropic engineering on the demand side (see section 6)**
- "Agentic coding is straining CI" (Sachin Malhotra, 14 Sep 2026). [read] — [claude.com](https://claude.com/resources/articles/agentic-coding-is-straining-ci-heres-how-we-scaled-test-impact-analysis-at-anthropic)

### Inferences
- Vendors treat the local machine as the user's problem and offer cloud execution as the answer. A per-user scheduler fills a gap no vendor CLI addresses: none exposes a setting for "at most N heavy commands across all my sessions".
- Vendor features now cover part of the quota side natively (auto-continue after reset, near-limit suppression, usage attribution). A third-party scheduler should read those signals rather than duplicate them, and focus on cross-session and cross-provider arbitration, which no single CLI can do.
- Cross-session messaging in Claude Code overlaps with a message inbox for Claude-only fleets, but inbound messages cost a full-context turn each when a session is idle; a scheduler inbox that the agent polls at natural points (start, long lease wait) avoids that cost and works across vendors.

### Gaps
- Gemini CLI and OpenHands guidance on parallel local use was not found.
- Whether Claude Code's sandbox mode offers CPU or memory limits was not confirmed; searches returned nothing, which suggests it does not, but the sandboxing page was not read.
- Default value of Codex `max_concurrent_threads_per_session` is not documented on the page read.
- Bash tool timeout defaults and background-task caps in Claude Code and Codex were not confirmed.

## 5. Orchestrators that added resource awareness in 2026

### Takeaway
Resource awareness appeared in small projects in 2026 as spawn-time gates on a free-memory signal, not as leases: taskyou (memory-pressure guard, warn by default), agent-bay (a "room for +N agents" probe with an MCP surface), and individual write-ups replacing a fixed agent cap with memory-budget admission. None found schedules individual commands, uses cgroups, or places work across hosts; all are low-star projects.

### Cited Findings
- taskyou (bborn; 61 stars; pushed 2026-12-08) PR #681, merged 25 Jul 2026: memory-pressure guard on both spawn paths. Deliberately not a concurrency cap. macOS signal `kern.memorystatus_level`; Linux: cgroup v2 limit if limited, else `/proc/meminfo` `MemAvailable`, subtracting `inactive_file` from `memory.current` so reclaimable page cache does not block spawns forever. `TY_MEMORY_GUARD=off|warn|block`, default `warn`; `TY_MEMORY_GUARD_MIN_FREE_PCT` default 20 (on macOS about the red zone of Activity Monitor). PSI considered and rejected because it measures stall time, not a free fraction, so one threshold could not mean the same thing on both platforms. [read] — [taskyou PR 681](https://github.com/bborn/taskyou/pull/681)
- agent-bay (LevDomasnih; formerly agent-ops; no release on PyPI per the listing): `slots = min(cpu, memory, disk, max_agents)`; `cpu = (cores * cpu_usable_fraction - max(load1, load5)) / cpu_per_agent`; `memory = (free RAM % - mem_reserve_pct) / mem_pct_per_agent`; `disk = (free GB - disk_reserve_gb) / disk_gb_per_agent`. Defaults: 1.5 cores per agent, 8% of RAM per agent, 2 GB disk per agent, 25 GB disk reserve, max 10 agents, swap limit 6144 MB. Slots forced to 0 when swap is high while free RAM is low, or on Linux when PSI memory "some avg10" exceeds a limit. `agent-bay capacity` exits 1 when full. MCP tools: `capacity`, `worktree_inventory`, `worktree_register`, `worktree_cleanup`, `base_status`, `base_sync`, `base_link`, `base_unlink`, plus a `before_launching_agents` prompt. [read of the Glama listing, not the repo] — [Glama listing](https://glama.ai/mcp/servers/hkby85pi3s), [repo](https://github.com/LevDomasnih/agent-bay)
- Atlas Whoff's orchestrator: fixed `MAX_CONCURRENT_AGENTS=2` stopped the crashes but cut throughput about 3x on memory-cheap work. Replacement: budget by resident memory (macOS free + inactive pages from `vm_stat`; reserve 2 GB for OS and dashboard; queue new tasks when the remainder is under about 2.2 GB; Linux `MemAvailable`), monitor RSS per child PID, dashboard in a separate process group with its own limit. Result: a typical day's task list about 11% slower in wall clock than the unsafe six-agent setup, with no crashes. [read; self-reported, single user] — [dev.to](https://dev.to/whoffagents/my-6-agent-orchestrator-oom-killed-my-mac-twice-before-i-cut-it-to-2-45dp)
- supermachine (Rust crate, microVM workers): a memory gate where each worker reserves guest RAM plus overhead; a blocked spawn waits up to a timeout and is then admitted anyway: "It is a back-pressure valve, not a hard limit." [snippet] — [docs.rs](https://docs.rs/crate/supermachine/0.7.78/source/src/memory_admission.rs)
- AgentsRoom "Process Guard" (commercial desktop app) targets stuck and runaway child processes of agents. [snippet plus vendor blog read] — [agentsroom.dev](https://agentsroom.dev/features/process-guard)
- amux guide rule of thumb (unbenchmarked, vendor-style): 1-5 agents with 4 GB free, 5-15 with 8 GB, 15-30 with 16 GB. [snippet] — [amux.io](https://amux.io/guides/running-10-plus-agents/)
- ccswarm and oxios-kernel crates contain resource-monitor modules; contents not examined. [snippet] — [ccswarm](https://docs.rs/crate/ccswarm/0.4.1/source/src/resource/mod.rs)
- TideSand's `tideletd` (21K lines of Go; containerd/runc under cgroup v2; gRPC, CLI and a virtual-kubelet provider) is the only system found that admits individual tool calls by measured headroom; it is a server-side sandbox daemon, not a workstation tool. [read] — [arXiv 2611.31118](https://arxiv.org/abs/2611.31118)
- mbx admits compile units against a machine-wide permit pool and an 85% memory budget (see section 3). [read] — [jdx.dev](https://jdx.dev/posts/2026-09-05-introducing-mr-boxington)

### Inferences
- The field has converged on the same portable memory signals: `kern.memorystatus_level` or `vm_stat` free+inactive on macOS; `MemAvailable` (minus reclaimable cache inside a cgroup) on Linux; PSI as a Linux-only overload trip, not as the primary threshold. A cgroup-lease scheduler already has a stronger primitive on Linux; these signals matter for macOS hosts where no cgroup exists.
- Every project that tried a fixed agent cap reports abandoning it or making it a ceiling with override; taskyou ships its guard in `warn` by default, and supermachine admits after a timeout. That is a pattern of fail-open back-pressure. A queue with hard caps is stricter than the field's norm; the comparable practice is to bound queue wait and surface a stall alert rather than block forever.
- agent-bay's "exit 1 when full" probe is the same idea as a `check` subcommand; its per-agent defaults (1.5 cores, 8% RAM) are guesses, where a history of measured peaks per job label is better grounded and matches TideSand's per-sandbox peak history.
- Whoff's numbers (static cap: about 3x throughput loss; memory-aware admission: about 11% loss) are the only before/after figures found for admission on a workstation, from one user.
- None of the found orchestrators handles multi-host placement, named locks for unshareable devices, or reaping by cgroup. Those remain differentiators.

### Gaps
- No resource-aware admission was found in Claude Squad, Vibe Kanban, cmux, Gas Town or Symphony through these searches; I did not inspect their repos or changelogs, so absence is not established.
- Star counts and activity for agent-bay were not retrieved (the GitHub search by name returned nothing; the repo URL comes from the Glama listing).
- No project found admits work by token quota and machine load together.

## 6. Demand-side: schedule the contention or remove the duplicate work?

### Takeaway
The evidence says do both, in that order of payoff for large shared suites: Anthropic's answer to a 25x rise in CI jobs was test selection, not more scheduling, and a study of agent trajectories finds redundant test re-execution in most tasks. On one machine, the best measured result combines the two: mbx's shared cache plus a shared permit pool beat both sequential and unscheduled parallel builds.

### Cited Findings
- Anthropic (Sachin Malhotra, 14 Sep 2026): CI job volume up 25x in six months; number of tests up 10x; engineers ship about 8x as much code per quarter as in 2021-2025 and Claude authors about 80% of it. Response: a deterministic test impact analysis service (a listener records every CI result; a selector picks tests per PR from past results and package relevance). Scaling patches lasted 70 days (bigger machine), 29 days (sharding) and under a day (daily restarts) before a redesign with stateless listeners and a journal. Failure mode: 20 minutes of listener lag means tens of thousands of missed test updates and stale selection. Agents prefer smaller, more granular PRs, raising jobs per day; agents push overnight and at weekends, raising the floor while load stays bursty. No percentage of tests skipped or cost saving is given; merge queues are not discussed. [read] — [claude.com](https://claude.com/resources/articles/agentic-coding-is-straining-ci-heres-how-we-scaled-test-impact-analysis-at-anthropic)
- "Analyzing and Mitigating Cost-Inefficient Behaviors in Coding Agents" (Yiran Hu, Nan Jiang, Shanchao Liang, Anik Dey, Yi Wu, Lin Tan; arXiv 2609.30725, 25 Sep 2026, v3 12 Oct 2026): 1,200 trajectories from Claude Code and Mini-SWE-Agent on SWE-bench Verified. Three behaviours (subsumed retrieval, similar script generation, test re-execution) affect 79-98% of tasks and account for up to 22.75% of task cost. Developer-designed skills cut cost by up to 41.73%; structure-aware retrieval raised cost by up to 28.14%. [read, abstract] — [arXiv 2609.30725](https://arxiv.org/abs/2609.30725)
- Same paper, per-behaviour: test re-execution affects 49.67-83.00% of tasks and contributes up to 5.39% of task cost; causes include repository-specific test knowledge gaps and re-running to recover truncated output. [snippet] — [arXiv 2609.30725](https://arxiv.org/pdf/2609.30725)
- AgentCgroup: test execution is 44.5-73.3% of Bash time and Bash is 80-99% of tool time; retries consume 7.4-20.5% of task time. [read] — [arXiv HTML](https://arxiv.org/html/2602.09345)
- mbx benchmark: six jobs sequential 132 s; unscheduled parallel 67 s with 172 peak compilers; scheduled parallel with shared cache and permits 55 s with 31 peak compilers. [read] — [jdx.dev](https://jdx.dev/posts/2026-09-05-introducing-mr-boxington)
- TideSand: with strict per-sandbox reservation the host averaged 23% CPU; careful multiplexing gave 3.8-10x throughput. Naive overcommit distorted results (task reward error +77%). [read] — [arXiv 2611.31118](https://arxiv.org/abs/2611.31118)
- A "local merge queue for parallel Claude Code agents" was posted as a Show HN; contents not read. [snippet] — [HN mirror](https://hn.svelte.dev/item/49104747)
- Practitioner opinion: review and merge, not compute, is the binding limit (four agents finished in 25 minutes; review and merge took three hours). [snippet; opinion] — [Towards AI](https://pub.towardsai.net/i-ran-4-claude-code-agents-in-parallel-the-bottleneck-was-me-f596bc7f393e)

### Inferences
- Tests are the dominant heavy command for coding agents (about half to three-quarters of shell time), and a large share of test runs are redundant re-executions. The highest-value demand-side features for a per-user scheduler are therefore test-specific: deduplicating identical in-flight runs (same tree hash, same command: attach the second caller to the first run's result) and keeping full output on disk so the agent does not re-run to see truncated output.
- The paper's finding that a short developer-written skill cuts cost up to 42% suggests shipping agent instructions with the scheduler ("run the narrowest test first; read the saved log instead of re-running") is a cheap complement to enforcement.
- Removing duplicate work and scheduling are not alternatives: the mbx numbers show unscheduled parallelism with a shared cache still spawns 5.5x the compilers for a worse time. A cache without admission thrashes; admission without a cache serialises duplicate work.
- Anthropic's experience shows the demand-side service becomes its own scaling problem (three failed patches), which argues for keeping workstation-level dedupe simple and content-addressed rather than history-driven.
- Overcommit that slows commands does more than waste time: it changes agent outcomes. That is an argument for exclusive or headroom-reserving leases around timing-sensitive commands (benchmarks, flaky-timeout tests), which matches an `--exclusive-lock` style feature.

### Gaps
- No measurement found of a shared per-repo test daemon or shared incremental build daemon across agent worktrees (Gradle daemon, Bazel server, tsserver) in terms of memory or wall time.
- No numbers on merge-queue batching for agent-generated PRs; Anthropic's companion piece "Redesigning source control at Anthropic" was not read.
- No evidence on remote execution (Bazel RBE, Buildbarn) adopted specifically for agent fleets of a few developer machines.
- Anthropic's article gives no share of tests skipped or cost saved.

## 7. Token and quota as a schedulable resource

### Takeaway
Published work is thin: one Stanford course project with real measurements shows a central queue with a session-progress priority beats per-session backoff and FIFO by 18-35% under tight limits (and that a "skip to whatever fits" optimisation can backfire); practitioner systems pace against 5-hour and weekly windows with fixed thresholds. Nothing found schedules machine resources and token quota jointly.

### Cited Findings
- "DAG-Aware Request Scheduling for LLM Agent Workloads Under External Rate Limits" (Berk Yalcinkaya, Filip Henriksson, Anushka De; Stanford CS244c course project, winter 2026; cites OpenAI docs accessed 2026-03-14). A proxy between agent sessions and one provider with a dual token bucket (RPM and TPM), reconciled against provider-reported usage. [read, full PDF] — [Stanford CS244c](https://www.scs.stanford.edu/26wi-cs244c/proj/dag_sched_agent.pdf)
  - Policy: priority(session) = 1 / (in-flight requests of that session), so the last straggler blocking a fan-in barrier goes first; needs no knowledge of the task graph.
  - Measured, 30 concurrent sessions of 11 calls each against live GPT-4.1-nano with artificial limits: mean session time versus FIFO -34.3% and -35.1% (request-limited, steady and bursty); -21.6% and -17.6% (token-limited). Versus independent exponential backoff -27.8% to -35.7%.
  - Independent backoff produced about 6x more throttle attempts than any queued scheme (1,798 vs about 300). Under bursty arrivals backoff still beat FIFO (600.9 s vs 648.0 s) because FIFO suffered head-of-line blocking.
  - Negative result: "skip" (dispatch the highest-priority call that fits the token budget) was 44% worse than the base policy under token limits and worse than both baselines, because a per-call-type moving average with a 20% safety margin overestimated tokens by about 1.31x and wrongly held back the large, critical-path orchestrator calls.
  - Call-level signals (input length, predicted output, predicted duration) were unreliable as the primary priority.
  - At production limits (5,000 RPM, 2M TPM; 200 sessions): no benefit when queues are shallow (FIFO 94.1 s vs 99.1 s), 9% better under denser arrivals, 15% better under bursty arrivals. Gains scale with contention.
  - Limits: fixed 11-call pipeline, one provider, one small model; course project, not peer reviewed.
- "Bob" (autonomous agent on gptme; blog post 26 Feb 2026): reads three rolling quotas on a Claude Max subscription (5-hour session, 7-day all-models, 7-day Sonnet) by scraping Claude Code's TUI in headless tmux (about 25 s, cached 10 min). Rules: session >= 90% or weekly >= 90%: skip the run; session >= 70%: shorten the timeout from 50 to 20 min; weekly >= 80%: downgrade to Sonnet. Runs from a systemd timer every 2 hours on weekdays. Reported "zero quota blowouts" over 36 sessions; thresholds chosen empirically; no before/after utilisation figures. [read; self-reported] — [timetobuildbob.com](http://timetobuildbob.com/blog/self-regulating-autonomous-agents)
- Crosley's notes corpus: rate/usage limits were the second most common cause recorded (60 of 519 passages), ahead of CPU load (29) and memory (0). [read] — [blakecrosley.com](https://blakecrosley.com/blog/parallel-coding-agents-one-mac-what-stalled)
- Claude Code built-ins: auto-continue after a usage-limit reset (v2.1.234+), `--max-budget-usd`, near-limit suppression of prompt suggestions, usage attribution by subagent / MCP server / loop; agent teams about 7x tokens in plan mode. [read] — [Claude Code costs doc](https://code.claude.com/docs/en/costs.md)
- Anthropic's team rate-limit table assumes concurrency falls with team size (200k-300k TPM per user for 1-5 users down to 10k-15k for 500+). [read] — [Claude Code costs doc](https://code.claude.com/docs/en/costs.md)
- specsmith: pre-dispatch pacer with per-(provider, model) profiles (RPM, TPM, a utilisation target defaulting to 70%, a concurrency cap) and rolling-window state persisted across CLI runs. [snippet] — [specsmith docs](https://specsmith.readthedocs.io/en/latest/rate-limits/)
- CodeAgentSwarm guide: a per-provider daily budget, for example at most 15 points of the weekly window per day. [snippet] — [codeagentswarm.com](https://www.codeagentswarm.com/en/guides/claude-code-weekly-limit-daily-budget)
- ai-dispatch (Rust crate) has a rate-limit module for dispatching across agent CLIs; contents not examined. [snippet] — [docs.rs](https://docs.rs/crate/ai-dispatch/8.89.0/source/src/rate_limit.rs)
- TideSand cost split: sandbox CPU and memory are 16-74% of per-attempt cost depending on model price, and rising as token prices fall. [read] — [arXiv 2611.31118](https://arxiv.org/abs/2611.31118)

### Inferences
- Machine and quota interact in one direction that matters operationally: an agent that hits a quota wall while holding a lease, a lock or a warm build wastes the machine; an agent admitted to the machine when its provider window is nearly spent will stall mid-task. A scheduler that already tracks quota history can refuse or deprioritise new heavy leases for agents whose window is above a threshold (Bob's 70/80/90% ladder is the only published rule set), and release locks held by quota-blocked agents.
- The Stanford result transfers as a queue-ordering idea rather than a token mechanism: prefer the job whose completion unblocks the most waiting work (an agent waiting on its last outstanding command) over strict FIFO; and keep backfill conservative, because fit-based skipping with overestimated sizes starved the important large jobs. The same hazard applies to memory-size estimates with safety margins in a lease queue; TideSand's backfill avoids it by using measured recent peaks rather than padded estimates.
- Centralised queueing beats per-agent backoff by a wide margin on throttle count (6x); the same logic favours one machine-wide queue over each agent retrying a busy build on its own.
- As token prices fall, machine cost becomes the larger share; for subscription users with weekly caps the opposite pressure holds (tokens are the scarce resource). A per-user scheduler should expose both and not assume which binds.

### Gaps
- No peer-reviewed 2025-2026 paper on scheduling coding agents under subscription-style weekly quotas was found.
- No public tool was found that reads provider quota through an official API for subscription plans; Bob scrapes the TUI. Whether CodexBar or ccusage expose a machine-readable feed that orchestrators consume was not investigated (both are already known to the authors).
- Priority schemes across agents sharing one subscription (which agent gets the remaining weekly budget) have no published evaluation.
- ThunderAgent (arXiv 2602.13692, "program-aware agentic inference system" that coordinates inference scheduling with tool-resource management) and Continuum (arXiv 2511.02230, KV-cache time-to-live across tool calls) are cited by TideSand as joint inference/tool scheduling work; both concern self-hosted inference and were not read.
