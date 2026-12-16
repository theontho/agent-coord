# agent-coord daemon and scheduler core: audit findings

Scope: `tools/agent-coord` daemon/scheduler core (coordinator, ops/sampling as the request and tick paths, admission, schedule, elastic, pressure, locks, server/client, exitwatch, safesignal, history/learned, hosts, diskpool, ports, cli_run). Read-only audit. Paths below are relative to `tools/agent-coord/`.

VERIFIED = I traced the code path and am confident it exists. SUSPECTED = plausible from the code, needs a test. Nothing here was reproduced against a live service; the only things executed were `BenchmarkAdmitPass`, `BenchmarkPlanLine` and `TestServiceLoad` on a private temp socket.

Findings are ordered by how much I would prioritise them.

---

## 1. An unreadable state.json silently becomes an empty state, and startup then deletes running jobs' files

- Category: correctness (crash recovery). Severity: **high**. Rare, but when it happens every running job loses its private TMPDIR, kept disk-slot data is treated as free, and lease IDs and lock generations restart.
- Status: VERIFIED (code read; not reproduced).
- Where: `coordinator.go:429-437` (load), `coordinator.go:846-865` (`sweepTmp`), `coordinator.go:593-611` (`writeState`), `coordinator.go:570-590` (`stateWriter.flush`), `diskpool.go:677-716` (`reloadDiskPool`), `types.go:189-218` (no version field).

Mechanism:
- `newCoordinator` does `if data, err := os.ReadFile(stateFile); err == nil { if json.Unmarshal(data, loaded) == nil { ... } }`. Any read error (EIO, EACCES) or any unmarshal error (truncated file, or a field whose JSON type changed between versions) leaves `c.State = newState()` with no log line, no backup of the bad file, and the next save overwrites it.
- With the empty state, `sweepTmp` removes every `L<n>` directory under the temp root because no lease is "live". Jobs that are still running lose their TMPDIR.
- `reloadDiskPool` rebuilds slot state from the manifest with no previous state, so every slot is `free`, including ones a running job holds and ones a user explicitly kept; the next `claimDiskSlot` empties it.
- `State.Next` restarts (partly rescued by `sidefiles.go:86-90` if messages exist) and `State.LockGen` restarts at 0, so fencing generations the README calls "never reused" are reused.
- Running jobs are no longer leased, so the service admits new work on top of them.

What makes the trigger more likely than it looks:
- `writeState` uses `os.WriteFile` + `os.Rename` with no fsync, although `atomic_file.go` already has a helper that does fsync. After a power loss or kernel panic the renamed file can be empty or short on filesystems that do not flush on rename (APFS, XFS, NTFS).
- `State` has no schema version. A newer binary that changes a field's type, or a rollback to an older binary, either fails to parse (wipe) or silently drops fields it does not know (`lock_slots`, `disk_pool`, `penalties`) and saves without them.
- `stateWriter.flush` returns normally when the write failed (`write(data)` false); the request still replies "granted". With a full disk, every grant since the last good write is forgotten at the next restart, with only a stderr line.
- Two daemons sharing the fixed `state.tmp` name (finding 7) can interleave writes.

Proposed fix (about 1 day):
1. On a read or parse failure, rename the file to `state.json.corrupt-<time>`, log loudly, raise an alert, and try `state.json.prev` (keep the previous good file by hard-linking before each rename, or every N writes).
2. When starting from an empty or recovered state, skip the destructive sweeps (`sweepTmp`, disk-slot cleaning) for that start, or only sweep directories whose owning client PID in the lease-file directory is dead.
3. fsync the temp file before rename (use `atomicWriteFile`); fsync the directory on Linux.
4. Add `"version": N` to `State`; refuse to load a higher version instead of overwriting it.
5. Track consecutive state-write failures and surface them in `status` and as an alert.

---

## 2. Disk slots are emptied (recursive delete) while holding the coordinator lock

- Category: correctness / performance. Severity: **high** for anyone using `--disk-slot`; no impact otherwise. A slot holding a large build tree freezes every request for as long as the delete takes.
- Status: VERIFIED.
- Where: `diskpool.go:755-768` (`cleanDiskSlot` -> `emptyDirContents` -> `removeTree`), called from `diskpool.go:851-864` (`claimDiskSlot`, at grant: `schedule.go:149-151`), `diskpool.go:871-888` (`releaseDiskSlot`, from `logEnd` at `coordinator.go:820`), `diskpool.go:736-753` (`sweepDiskSlots`, from `Tick` at `sampling.go:753`).

Mechanism: all three callers run with `c.mu` held (`handle`, `prune`, `Tick`, `onExit`). The code already knows this is a problem for private temp directories: `FinishJobs` exists specifically to delete them "outside the lock: a big temp tree takes a while" (`coordinator.go:867-887`). Disk slots are sized in tens to hundreds of GB and did not get the same treatment. While the delete runs, no request is answered; clients have a 30 s socket deadline (`client.go:122`) and `acquire` is sent with no retry (`client.go:81-83`), so concurrent `run` calls fail with "the service isn't reachable".

Proposed fix (half a day): mark the slot `cleaning` under the lock, queue it on the same path as `pending` temp directories (`FinishJobs`), and set it `free` when the delete finishes. `pickDiskSlot` skips `cleaning` slots. A faster variant: rename the slot's contents into a sibling `.trash-<n>` directory inside the same quota root under the lock (O(entries)), delete later.

---

## 3. Filesystem calls on reserved mounts run under the coordinator lock; a hung mount hangs the service

- Category: reliability. Severity: **medium**. One stale NFS/SMB/FUSE mount named in a `--disk` request stops all scheduling on the host. The README itself gives "the NAS link" as an example resource.
- Status: VERIFIED for the code path; the hang itself is standard `statfs` behaviour on a dead hard mount, not reproduced.
- Where: `admission.go:663-669` (`why` calls `c.diskFree(mount)` for each queued request with `--disk`, on every admission pass, which runs on every request: `ops.go:88-89`), `sizing.go:369-392` (`sampleDisk` in `Tick`, under the lock), `ops.go:184-186` (`mountOf` does `os.Stat` on the request's path under the lock), `diskpool.go:677-686` (`os.Stat` of the pool manifest per pass).

Proposed fix (half a day): read free space for the set of reserved mounts in `Tick` before taking the lock (the tick already samples CPU and memory that way) with a per-mount timeout in a goroutine, cache the result with a timestamp, and have `why` and `sampleDisk` use the cache. A mount that times out is reported as "disk: mount not responding" for requests that reserve it, without blocking others. Resolve `mountOf` in the client (it already resolves paths for detached runs) or outside the lock.

---

## 4. A killed `run` client orphans its job: the lease, its locks, its temp directory and its disk slot are released under a job that is still running (Linux, macOS)

- Category: correctness (lease lifetime). Severity: **medium to high**. Happens on `kill -9` of the client, a client crash, or SIGQUIT. Named locks such as `gpu` or a VM are handed to the next holder while the old job still uses them.
- Status: VERIFIED.
- Where: `cli_run.go:203-208` (the lease's PID is the client's own PID), `platform_unix.go:116-130` (`spawnLimited`: plain `exec.Command`, no `Pdeathsig`, no process group), `coordinator.go:1208-1221` (`prune` ends the lease when the holder PID is gone; nothing stops the job), `coordinator.go:816-821` (`logEnd` releases ports and disk slot and moves the temp directory aside).

Mechanism: the service watches the client PID. When that PID exits without running its deferred release, `prune` logs "process exited", cools and frees the lease's locks, renames the private TMPDIR to `.gone-L<n>` and deletes it, and empties the disk slot. The job itself is a child in its own systemd scope (Linux) or a plain child (macOS) and keeps running. On Linux it stays capped by the scope but is no longer reserved for; on macOS the sampled caps lived in the dead client, so it is also uncapped. Windows is fine (`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`, `platform_windows.go:463`).

Proposed fix (1 to 2 days):
- Linux: the service knows the scope name (`agent-coord-L<id>-<pid>.scope`). In `prune`, for a run-client lease whose holder died, check whether the scope's cgroup is still populated. Either keep the lease (mark it `orphaned`, tell the agent, keep locks) until the scope empties, or `systemctl --user kill` the scope and end the lease when it is gone. Keeping the lease is the safer default.
- Both: set `SysProcAttr.Pdeathsig = SIGTERM` on Linux for the direct child, and on macOS start the job in its own process group and have the service signal the recorded tree (it already walks trees and has `checkSignal`) before freeing locks.

---

## 5. `disk-pool setup` (run as root) writes and chowns through paths the unprivileged user controls

- Category: security. Severity: **medium**. A process running as the user can turn an administrator's `sudo-session run -- agent-coord disk-pool setup ...` (the command the tool itself tells them to run) into an arbitrary root file overwrite and chown.
- Status: VERIFIED by reading; not exploited.
- Where: `diskpool.go:417-420` (pool root created, then chowned to the owner), `diskpool.go:461` and `:535` (slot directories created with `MkdirAll` under the now user-owned root, then `os.Chown`), `diskpool.go:554-557` (`os.WriteFile(pool.json)` + chown inside the user-owned pool root), `diskpool.go:559-567` (pointer file written and chowned inside the user's `~/.local/state/agent-coord`), `diskpool.go:55` (`diskPoolChown = os.Chown`, which follows symlinks).

Mechanism: once the pool root belongs to the user (after the first step of the first run, or on any re-run), `pool.json`, `slotN` and the state-directory pointer are user-replaceable. A planted symlink makes root write JSON to the target and then chown the target to the user. `safeSlotPath` protects the unprivileged service's deletes, not the root-side setup.

Proposed fix (half a day): do the user-directory writes as the user (fork with `Credential{Uid,Gid}` or `setfsuid`), or open with `O_NOFOLLOW|O_EXCL` into a temp name, `fchown` the descriptor and `renameat`; use `os.Lchown` and `Lstat`-verify each slot directory is a real directory owned by root or the owner before changing it; keep the manifest root-owned and read-only to the service.

---

## 6. A failed thaw is never retried, and nothing thaws paused leases when the service stops

- Category: correctness (error path swallowed). Severity: **medium** on Linux hosts with pressure pausing enabled.
- Status: VERIFIED for the code path; frequency of `systemctl thaw` failures unknown.
- Where: `pressure.go:436-453` (`thaw` clears `Frozen`, `FrozenHow`, `FrozenPIDs` first, then runs `systemctl --user thaw` asynchronously; on failure only `c.stderr("could not thaw ...")`), compare `pressure.go:414-426` where a failed freeze does revert state. Shutdown: `server.go:255-261` flushes state but does not thaw.

Mechanism: after a failed thaw the lease looks normal to the service while its cgroup stays frozen. Nothing retries; the only eventual signal is the generic `stalled-lease` alert after 30 minutes. Separately, if the service is stopped (upgrade, `systemctl --user stop`, uninstall) while leases are paused, they stay frozen or SIGSTOPped until a service comes back, pressure is calm and `ThawAfter` has passed. Freeze and thaw calls for one unit also run on independent goroutines (`unitOp`, `pressure.go:466-477`), so a freeze followed quickly by a lease end can be applied in the wrong order (SUSPECTED, narrow window).

Proposed fix (half a day): keep `Frozen` set until the thaw call succeeds, retry with backoff like resizes do, alert after N failures; serialize per-unit operations through the existing resize worker; thaw every paused lease on clean shutdown (fail open).

---

## 7. No single-instance guard on Linux and macOS

- Category: reliability. Severity: **medium-low**. Only bites when a second `agent-coord serve` is started by hand or by a wrapper while the managed one runs, but the result is split-brain on one state file.
- Status: VERIFIED.
- Where: `server.go:72-82` (`claimInstance` only on Windows; otherwise `os.Remove(socketPath)` then listen), `service_other.go:10` (`claimInstance` is a no-op), `coordinator.go:598` (fixed temp name `state.tmp`).

Mechanism: the second process unlinks the first one's socket and binds a new one. New clients reach the second daemon; clients mid-poll and the first daemon's tick keep working on the old in-memory state. Both write `state.json` through the same `state.tmp`, so writes can interleave (feeding finding 1), and each keeps granting capacity the other has already granted.

Proposed fix (1 to 2 hours): take an exclusive `flock` on `<state dir>/service.lock` before reading state on Unix, exit with "already serving" otherwise, and use a unique temp name for state writes.

---

## 8. After any unclean stop, learned sizes are rebuilt from retained history only, discarding older learning

- Category: correctness (crash recovery). Severity: **medium-low**. Labels that have not run within the retained 40 MB of history lose their run-time, memory and CPU estimates after a crash; they are then re-admitted at default sizes and re-warned.
- Status: VERIFIED.
- Where: `learned.go:81-98` (`loadSamples`: if `loadLearned` is false, `resetLearned` and replay the history from zero), `learned.go:102-113` (`loadLearned` returns false when the history's newest event is newer than `Through`), `learned.go:31-35` (saved every 15 minutes and at shutdown).

Mechanism: the README says the summary exists "so learning outlives rotated history files". That holds only across clean shutdowns. After a SIGKILL, OOM kill or power loss, `learned.json` is almost always behind (any event in the last 15 minutes), so it is thrown away entirely and rebuilt from at most five 8 MB files. The 90-day `LearnedForget` window is longer than that history on a busy host.

Proposed fix (2 to 3 hours): when the file is readable but behind, load it and replay only events with `time > Through` (the per-key sample lists are append-and-trim, so incremental catch-up gives the same result). Full rebuild only when the file is missing or unparseable.

---

## 9. Multi-host support is an advisory check, not placement

- Category: design limit, plus one low security item. Severity: **medium** against the stated goal of several hosts; low today.
- Status: VERIFIED.
- Where: `hosts.go:98-131` (`checkHost`), `hosts.go:133-192` (`checkHosts`); there is no `run --hosts`.

What exists: `check --hosts` runs `agent-coord check --json` over SSH on each host in parallel (5 s connect, 20 s total) and ranks the answers. Limits:
- Check-then-run race. Nothing is reserved, so several agents asking at the same moment all rank the same host first and all go there.
- No shared view. Each host has its own queue, fair-share history and learned sizes; a label's history on host A does not inform host B (the `--peak` flag is the manual bridge).
- A slow host costs every check up to 20 s; there is no cache or last-known answer.
- Low security item: `host` is passed to ssh as a bare argument (`hosts.go:115`), so a value starting with `-` (for example `-oProxyCommand=...`) is read as an ssh option. The remote command itself is quoted correctly (`sshQuote`).

Better design, concretely (about 1 to 2 weeks):
1. Add a short-lived reservation: `acquire --reserve-for 60s` returns a lease ID that holds the capacity and lapses unless a `run --from-reservation` claims it. `--from-reservation` already exists for local use (`reservation.go`).
2. `run --hosts a,b,local` then does: parallel check, reserve on the best, `ssh host agent-coord run --from-reservation ID ...`, fall back to the next host if the reservation fails.
3. Cache each host's last answer for a few seconds in the local service so repeated checks do not open new SSH sessions (or use ControlMaster).
4. Put `--` before the host and reject host names starting with `-` (15 minutes).

---

## 10. Two unbounded ways around the line

- Category: design (fairness). Severity: **low to medium**. Both are consistent with the README's stated rules, so this is a design risk, not a bug.
- Status: VERIFIED code paths; starvation not reproduced.
- Where: `schedule.go:1097-1103` (tiny pass), `ops.go:819-848` (`opLock`).

1. Tiny pass has no age limit. In `mayPassCached` a request of at most 1 core and 1 GiB returns `true` before the `BackfillPassWindow` check, for as long as the head waits. CPU is admitted on measured use, so a steady stream of 1-core jobs (test shards are a common agent pattern) keeps busy cores above what a large head needs. The 10-minute window that protects the head applies only to larger jobs. Suggested bound: stop the tiny pass once the head has waited some multiple of the window (say 3x), or cap the total cores of tiny jobs running past a given head.
2. Plain `lock NAME` never looks at the queue. `opPhase` refuses a phase lock that "is requested by a queued lease" (`ops.go:587-594`); `opLock` has no such check, so a plain lock can take a free name that a queued `run --lock NAME` is waiting to use once its cores free, and hold it with no TTL. Suggested: apply the same queued-request check to `opLock` (with `--force` to override), or require a TTL when a queued request wants the name.

Effort: a few hours each, plus tests.

---

## 11. Performance: the core is fast enough; the limits are structural

- Category: performance / design. Severity: **low**.
- Status: VERIFIED by measurement on this machine (M1 Pro).

Measured:
- `BenchmarkAdmitPass`, 20 holders: 22 us at 10 queued, 80 us at 50, 0.40 ms at 200 (about linear; 136 KB and 1,645 allocations per pass at 200). `BenchmarkPlanLine` at 200 queued: 53 us.
- `TestServiceLoad` stress (100 clients, no pauses): about 1,980 requests/s, p99 about 61 ms, 396 state writes/s, no errors. Realistic profile (50 waiters polling every 3 s): poll p50 about 1 ms.

So per-pass cost is not a problem at hundreds of queued requests. What will not stretch:
- Every request, including read-only `poll`, `status` and `ping`, runs `prune` (twice for poll/status/lock ops), a full `admit` pass, `save` and `syncExitWatches` under the one lock (`ops.go:80-91`). `opAcquire` also calls `admit` itself, so an acquire runs two passes (`ops.go:367` then `:89`). Throughput is therefore one core, about 2,000 requests/s, shared by all agents.
- Waiters learn of a grant only at their next poll (`Poll = 3.0`, `cli_run.go:136-139`), so each grant idles its capacity for 1.5 s on average, and N waiters cost N/3 admission passes per second for nothing. A long-poll (`poll` with `wait: 30`, parked on a per-lease channel closed in `grant`) removes both; about 1 to 2 days including the client fallback for older services.
- macOS: `treePIDs` reads the whole process table and rebuilds the child map once per lease per tick (`platform_darwin.go:175-177`, cached per PID only). One snapshot per tick shared by all leases makes it O(processes) instead of O(leases x processes); 2 to 3 hours.
- Smaller: the `handlers` map of 20 bound methods is rebuilt per request (`ops.go:62-68`); `appendHistory` does mkdir + stat + open + write + close per event under the lock (`coordinator.go:699-733`). Keeping the file open and checking size every N events is an hour's work.

---

## 12. Scope CPU quota and lease size can disagree after a restart mid-resize

- Category: correctness (crash recovery). Severity: **low**.
- Status: SUSPECTED (read, not tested).
- Where: `elastic.go:786-809` (`resizeLease`: a growth is applied to the lease at once and the `systemctl set-property` call is queued; pending resizes live only in memory in `c.resizes` / `c.resizeJobs`), `coordinator.go:291-450` (startup does not reconcile).

Mechanism: if the service stops between counting a growth and applying it, the saved lease has N cores while the scope's `CPUQuota` is still the smaller value; for a shrink the reverse. Both directions are safe for admission (never more granted than exists), but the client's lease file tells the job to use more threads than its quota until the next resize of that lease happens to set the absolute value. Fix: at startup, queue one resize job per elastic lease to assert its recorded size (1 to 2 hours).

---

## Looked at and found sound (no need to re-audit)

- **State write coalescing** (`stage`, `stateWriter.offer/flush`, `mustFlush`): group commit is correct; a grant's reply waits for its write; a retry of a failed write is picked up by the next flush. The gap is only that failure is not surfaced (finding 1).
- **Holder liveness and PID reuse**: `holderAlive` compares recorded start times; `exitwatch_linux.go` (pidfd + epoll, one-shot) and `exitwatch_darwin.go` (kqueue NOTE_EXIT) re-check identity after attaching a watch; `exitGen` invalidates cached liveness on any exit. `safesignal.go` refuses PID <= 1, self, ancestors, other users and reused PIDs before every signal, and Linux signals through a pidfd.
- **Lost acquire replies and dead waiters**: a request whose client never saw the reply is pruned when the client PID exits; private temp directories and port blocks set aside for it are swept.
- **Request parsing**: one line per connection, 4 MiB cap with an explicit error, 5-minute read deadline, shutdown interrupts readers, handler panics are recovered with the lock released, tick panics are recovered. Slow clients do not hold the lock (replies are written outside it).
- **Socket and temp-directory permissions**: runtime directory created 0700, socket chmod 0600; `/tmp/agent-coord` is used only if `ownedDir` (real directory, this uid, no group/other bits), on both service and client side; `removeTree` does not follow symlinks; Windows endpoint token uses constant-time compare.
- **SSH command construction**: every remote argument is single-quote escaped correctly (`sshQuote`); only the host argument is unguarded (finding 9).
- **Sessions and release ownership**: any same-user process can act as any agent (a release without an agent name counts as the owner's). This is the documented trust model (cooperating sessions of one user), not a defect.
- **Lock generations, cooling and counted slots** (`locks.go`): generation checks on unlock/extend, slot accounting and cooling expiry are consistent.
- **Admission pass cache** (`admitCache` / `leaseSnapshot`): invalidated after every grant, preempt and top-up; there is a test comparing cached and uncached results.
- **Elastic resize worker**: systemctl calls run outside the lock, one at a time; shrinks count only when applied, growths are undone on failure, three failures fix the lease.
- **Resize, slice and freeze unit names**: validated against patterns (`anyScope`, `anySlice`, `unitNamePattern`) before reaching systemctl; the service resizes only scope names it generated itself.
- **Port blocks**: non-overlapping by construction, bind-tested, swept when the lease is gone.
- **History rotation** (8 MB x 5) and job-record compaction: bounded; rotation renames are ordered correctly.

Not audited in depth: Windows-specific paths (`platform_windows.go`, `safesignal_windows.go`, `exitwatch_windows.go`, `service_windows.go`), `penalty.go` tier logic, `tmpfs.go` (bwrap wrapper), `jobserver_unix.go` token accounting, and `caps.go` (macOS sampled caps).
