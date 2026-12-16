# Improvement audit, 2026-12-16

An audit of `agent-coord` and `pr-coord` at commit `7a08236`: the code, the CI and release
setup, and 39 days of job history from the three machines that run them.

Start with [HANDOFF.md](HANDOFF.md) if you are here to do the work. It lists every item with
where to change it and when it is done.

## Reports

| Report | Covers |
|---|---|
| [01 Lease sizing, and whether leases are the right frame](01-resource-contention-rethink.md) | Job-history analysis across the three machines; a proposed change of model for CPU; twelve steps |
| [02 Scheduler core](02-scheduler-core.md) | Service, admission, locks, recovery, multi-host: 12 findings |
| [03 TUI, usage, quota and fleet](03-tui-usage-fleet.md) | Structure, performance, correctness and security of the observability half: 19 findings |
| [04 pr-coord](04-pr-coord.md) | Landing safety, remote execution, performance, tests: 21 findings |
| [05 Tests, CI and release](05-tests-ci-release.md) | CI, test isolation, release gating, code organisation, documentation: 24 findings |
| [06 State of the art](06-research-state-of-the-art.md) | Literature and production practice on CPU and memory sharing, tested against the design in report 01; starting thresholds for Linux, macOS and Windows; seven experiments. Source notes in `research-notes/` |

Reports 02 to 05 mark each finding VERIFIED (the code path was traced) or SUSPECTED (needs a
test). None was reproduced against a running service or a live project.

## The ten things that matter most

1. **Leases cover 14–31% of the CPU used on the Linux machines.** The rest runs unleased at
   higher priority, and agent CLIs are not in `agents.slice`, so the RAM ceiling and penalty
   tiers do not reach them. Report 01, sections 1 and 2.
2. **The queue delays short jobs most.** Jobs under 2 minutes carry 44% of all waiting on the
   busiest machine. Running jobs should divide CPU by weight with no hard cap; starts
   should be gated on measured headroom, with short jobs passing and long ones held
   shortest first. Report 01, "A different frame"; report 06 for the evidence.
3. **Short runs are learned at their full requested size** (`sizing.go:231`), which is a
   third to two-thirds of all runs. On the Mac, sizing accounts for 72% of core waits.
   Report 01, section 4.
4. **pr-coord can merge a head nobody reviewed**: a push after a PR is marked ready lands
   once CI is green. Report 04, finding 1.
5. **Stopping `pr-coord run` leaves landing running**, and a network blip can park a PR for
   good. Report 04, findings 2, 3 and 6.
6. **An unreadable `state.json` becomes an empty state without a trace**, after which
   startup deletes running jobs' temp directories. Report 02, finding 1.
7. **Two security items**: `disk-pool setup` as root follows user-controlled paths (report
   02, finding 5), and the TUI writes untrusted strings to the terminal with escape
   sequences intact (report 03, finding C1).
8. **Releases are not gated on tests**: every push to main ships to every machine after a
   Linux-only pass, about 14 times a day, and each one restarts the scheduler even when only
   the TUI changed. Report 05, findings 2 and 17.
9. **Two-thirds of agent-coord is accounting and TUI code in the scheduler's package**, and
   1,900 lines of TUI code are copied between the two tools and drifting. Report 05, finding
   20; report 03, findings A1 to A3.
10. **Tests reached the developer's real machines.** Fixed on this branch
    (`tools/agent-coord/platform_test.go`). Report 05, finding 12.

## Analysis scripts

`analysis/` holds the scripts behind report 01. They expect a copy of each machine's
`history.jsonl*`, `jobs/*.jsonl` (as `jobs.jsonl`), `learned.json` and `messages.jsonl` in
`$AC_AUDIT_DATA/{mac,big,small}/`. The data itself is not in the repository. Step 10 of
report 01 (a replay tool) would replace them.
