#!/usr/bin/env bash
# End-to-end test of elastic leases with real systemd user scopes (Linux).
#
# Builds agent-coord, starts a private service (its own socket, state,
# history and config in a temporary directory; never the shared service),
# checks that `agent-coord agent` starts a command in agents.slice (one scope
# when nested, exit status kept) and that `agent --adopt` moves a running
# process tree there (by ancestry and by --pid, idempotently, registering the
# agent with the service), then runs an idle `run --cores 1:2` job and
# checks that:
#   - the job's scope has the CPUQuota of its grant (2 cores),
#   - the service shrinks the idle lease to its MIN: the scope's CPUQuota and
#     the job's COMPUTE_LEASE_FILE both change to 1 core,
#   - history records a `resized` event,
#   - the scope sits in leases.slice/leases-PROJECT.slice with memory.oom.group
#     1, memory.max at --mem, and memory.high unset by default,
#   - sustained memory pressure (fake PSI files) freezes the scope
#     (FreezerState frozen, cgroup.events frozen 1, a `frozen` event), and
#     calm thaws it again.
#
# Needs a systemd user session (systemctl --user works, XDG_RUNTIME_DIR/bus
# exists), go, jq and at least 3 CPUs (so the lease starts above its MIN).
# Usage: tools/agent-coord/e2e_elastic.sh   (about 17 s: 2 s warmup + idle)
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
timeout_s=${E2E_TIMEOUT:-180}

die() { echo "e2e: FAIL: $*" >&2; exit 1; }
log() { echo "e2e: $*" >&2; }

[[ $(uname -s) == Linux ]] || die "needs Linux (systemd user scopes)"
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}
[[ -S $XDG_RUNTIME_DIR/bus ]] || die "no user bus at $XDG_RUNTIME_DIR/bus"
systemctl --user is-system-running >/dev/null 2>&1 ||
  systemctl --user show -p Version >/dev/null || die "systemctl --user does not work"
command -v jq >/dev/null || die "needs jq"

work=$(mktemp -d "${TMPDIR:-/tmp}/agent-coord-e2e.XXXXXX")
export AGENT_COORD_STATE_DIR=$work/state
export AGENT_COORD_RUNTIME_DIR=$work/run
export AGENT_COORD_CONFIG=$work/config.toml
export AGENT_COORD_AS=e2e
export AGENT_COORD_PRESSURE_DIR=$work/pressure
mkdir -p "$AGENT_COORD_STATE_DIR" "$AGENT_COORD_RUNTIME_DIR" "$AGENT_COORD_PRESSURE_DIR"
# Short idle shrink: an idle lease is offered down after 5 s idle (once its
# 2 s warmup is over), at most every 5 s. Pressure pauses after 2 s.
cat >"$AGENT_COORD_CONFIG" <<'EOF'
idle_after = 5
resize_interval = 5
resize_warmup = 2
pressure_freeze_after = 2
pressure_thaw_after = 2
EOF
# psi PERCENT: fake host pressure files, memory some and full at PERCENT.
psi() {
  local r v
  for r in memory io; do
    v=0.00
    [[ $r == memory ]] && v=$1
    printf 'some avg10=%s avg60=0.00 avg300=0.00 total=0\nfull avg10=%s avg60=0.00 avg300=0.00 total=0\n' \
      "$v" "$v" >"$AGENT_COORD_PRESSURE_DIR/$r.tmp"
    mv "$AGENT_COORD_PRESSURE_DIR/$r.tmp" "$AGENT_COORD_PRESSURE_DIR/$r"
  done
}
psi 0.00

server_pid='' job_pid='' scope='' sleeper=''
cleanup() {
  status=$?
  [[ -z $sleeper ]] || kill "$sleeper" 2>/dev/null || true
  [[ -z $job_pid ]] || kill "$job_pid" 2>/dev/null || true
  [[ -z $scope ]] || systemctl --user stop "$scope" 2>/dev/null || true
  [[ -z $server_pid ]] || { kill "$server_pid" 2>/dev/null; wait "$server_pid" 2>/dev/null; } || true
  if ((status != 0)); then
    echo "--- service log" >&2; cat "$work/serve.log" >&2 || true
    echo "--- job log" >&2; cat "$work/job.log" >&2 || true
    echo "--- history" >&2; cat "$AGENT_COORD_STATE_DIR/history.jsonl" >&2 || true
  fi
  rm -rf "${work:?}"
}
trap cleanup EXIT

bin=$work/agent-coord
log "building"
(cd "$here" && go build -o "$bin" .)

log "agent-coord agent: places CMD in agents.slice, once, and keeps its exit status"
# shellcheck disable=SC2016 # expanded by the inner shell
group=$("$bin" agent --name check -- sh -c '"$0" agent -- cat /proc/self/cgroup' "$bin" | sed -n 's/^0:://p')
[[ $group == */agents.slice/agent-check-[0-9]*.scope ]] || die "agent ran in $group, not agents.slice/agent-check-PID.scope"
set +e
"$bin" agent -- sh -c 'exit 7'
code=$?
set -e
((code == 7)) || die "agent exited $code, want 7"
log "agent scope: $group"

log "starting a private service in $work"
"$bin" serve >"$work/serve.log" 2>&1 &
server_pid=$!
for _ in $(seq 100); do
  [[ -S $AGENT_COORD_RUNTIME_DIR/sock ]] && break
  sleep 0.1
done
[[ -S $AGENT_COORD_RUNTIME_DIR/sock ]] || die "service did not start"

log "agent-coord agent --adopt: moves a running agent and its tree into agents.slice"
# xargs stands in for an agent CLI started outside the slice. Its shell (as a
# session-start hook would) starts a child, then adopts its nearest
# non-wrapper ancestor, xargs, twice (the second call is a no-op).
# shellcheck disable=SC2016 # expanded by the inner shell
adopted=$(echo x | AGENT_COORD_AS=e2e-adopt xargs -I{} sh -c '
  sleep 300 >/dev/null 2>&1 & child=$!
  "$0" agent --status >&2; before=$?
  "$0" agent --adopt --name adopted >&2 || exit 9
  "$0" agent --adopt --name adopted >&2 || exit 9
  "$0" agent --status >&2; after=$?
  echo "$before $after $PPID $child"
  sed -n "s/^0:://p" "/proc/$PPID/cgroup" "/proc/$child/cgroup" "/proc/$$/cgroup"
  kill "$child"' "$bin")
log "adopt: $(tr '\n' ' ' <<<"$adopted")"
read -r before after xpid _ <<<"$(head -n1 <<<"$adopted")"
((before == 1 && after == 0)) || die "agent --status said $before before and $after after --adopt, want 1 then 0"
for group in $(tail -n +2 <<<"$adopted"); do
  [[ $group == */agents.slice/agent-adopted-$xpid.scope ]] || die "adopted tree has a process in $group, not agents.slice/agent-adopted-$xpid.scope"
done
agents_out=$("$bin" agents)
grep -q "e2e-adopt .*(adopted, pid $xpid)" <<<"$agents_out" || die "agents does not list e2e-adopt with pid $xpid: $agents_out"
sleep 300 &
sleeper=$!
"$bin" agent --adopt --pid "$sleeper" --name sleeper >&2
group=$(sed -n 's/^0:://p' "/proc/$sleeper/cgroup")
[[ $group == */agents.slice/agent-sleeper-$sleeper.scope ]] || die "--pid $sleeper left it in $group"
kill "$sleeper"
sleeper=''

log "running an idle elastic job (--cores 1:2)"
# shellcheck disable=SC2016 # expanded by the job's shell
"$bin" run --cores 1:2 --mem 512M --label e2e -- \
  sh -c 'echo "$COMPUTE_LEASE_FILE" >"$0"; exec sleep 600' "$work/leasefile.path" \
  >"$work/job.log" 2>&1 &
job_pid=$!

# wait_for SECONDS DESCRIPTION COMMAND...: poll until COMMAND succeeds.
wait_for() {
  local limit=$1 what=$2
  shift 2
  local end=$((SECONDS + limit))
  until "$@"; do
    ((SECONDS < end)) || die "timed out after ${limit}s waiting for $what"
    kill -0 "$job_pid" 2>/dev/null || die "job exited while waiting for $what"
    sleep 1
  done
}

lease_json() { "$bin" status --json | jq -c '.leases[] | select(.label == "e2e")'; }
quota() { systemctl --user show -p CPUQuotaPerSecUSec --value "$scope" 2>/dev/null; }
lease_cores() { head -n1 "$lease_file"; }
scope_active() { [[ $(systemctl --user show -p ActiveState --value "$scope" 2>/dev/null) == active ]]; }
have_lease_file() { [[ -s $work/leasefile.path ]] && lease_file=$(cat "$work/leasefile.path") && [[ -s $lease_file ]]; }

lease_present() { [[ -n $(lease_json) ]]; }
wait_for 30 "the lease" lease_present
lease=$(lease_json)
log "lease: $lease"
id=$(jq -r .id <<<"$lease")
scope=$(jq -r '.scope // empty' <<<"$lease")
granted=$(jq -r .cores <<<"$lease")
[[ $(jq -r '.elastic // false' <<<"$lease") == true ]] || die "lease $id is not elastic (no scopes?)"
[[ -n $scope ]] || die "lease $id has no scope"
[[ $granted == 2 ]] || die "lease $id started at $granted cores, not 2 (too few free CPUs to test a shrink?)"

lease_file=''
wait_for 30 "the lease file" have_lease_file
wait_for 30 "scope $scope" scope_active
[[ $(quota) == 2s ]] || die "scope $scope CPUQuota is $(quota), want 2s (2 cores)"
[[ $(lease_cores) == 2 ]] || die "lease file says $(lease_cores) cores, want 2"
log "scope $scope has CPUQuota 2 cores; lease file $lease_file says 2"

cgroup=$(systemctl --user show -p ControlGroup --value "$scope")
[[ $cgroup == */leases.slice/leases-*.slice/"$scope" ]] || die "scope is in $cgroup, not leases.slice/leases-PROJECT.slice"
dir=/sys/fs/cgroup$cgroup
[[ $(cat "$dir/memory.oom.group") == 1 ]] || die "memory.oom.group is $(cat "$dir/memory.oom.group"), want 1"
high=$(systemctl --user show -p MemoryHigh --value "$scope")
[[ $high == infinity ]] || die "MemoryHigh is $high, want infinity (default memory_high = 0)"
max_mem=$(systemctl --user show -p MemoryMax --value "$scope")
[[ $max_mem == 536870912 ]] || die "MemoryMax is $max_mem, want 536870912 (512M)"
log "scope cgroup $cgroup: memory.oom.group 1, MemoryMax 512M, MemoryHigh infinity"

log "waiting for the idle shrink to 1 core (warmup 2 s + idle 5 s)"
shrunk() { [[ $(quota) == 1s && $(lease_cores) == 1 ]]; }
wait_for "$timeout_s" "the idle shrink" shrunk
log "scope CPUQuota is now 1 core; lease file says 1"

[[ $(lease_json | jq -r .cores) == 1 ]] || die "status still shows $(lease_json | jq -r .cores) cores"
"$bin" history --json >"$work/history.out"
grep -q '"resized"' "$work/history.out" || die "history shows no resized event"
grep '"resized"' "$work/history.out" | head -n3 >&2

log "sustained memory pressure (fake full avg10 50%): the lease is paused"
psi 50.00
freezer() { systemctl --user show -p FreezerState --value "$scope" 2>/dev/null; }
frozen() { [[ $(freezer) == frozen && $(lease_json | jq -r '.frozen_for // empty') == mem ]]; }
wait_for 30 "the pressure freeze" frozen
grep -qx 'frozen 1' "$dir/cgroup.events" || die "cgroup.events does not say frozen 1"
log "scope $scope frozen ($(lease_json | jq -r .frozen_how))"
psi 0.00
thawed() { [[ $(freezer) == running && -z $(lease_json | jq -r '.frozen // empty') ]]; }
wait_for 30 "the thaw" thawed
grep -qx 'frozen 0' "$dir/cgroup.events" || die "cgroup.events does not say frozen 0"
"$bin" history --json >"$work/history.out"
grep -q '"frozen"' "$work/history.out" || die "history shows no frozen event"
grep -q '"thawed"' "$work/history.out" || die "history shows no thawed event"
log "pressure fell: scope thawed"

# Optional size-capped tmpfs TMPDIR (#13): test when bwrap 0.10+ works here.
if command -v bwrap >/dev/null 2>&1; then
  probe_dir=$(mktemp -d)
  if bwrap --unshare-user --uid "$(id -u)" --gid "$(id -g)" --dev-bind / / --size 1048576 --tmpfs "$probe_dir" -- true >/dev/null 2>&1; then
    rmdir "$probe_dir"
    if "$bin" run --cores 1 --mem 64M --tmpfs 2M --label e2e-tmpfs-cap -- \
      sh -c 'dd if=/dev/zero of="$TMPDIR/fill" bs=1M count=3 2>&1' >"$work/tmpfs_cap.out" 2>&1; then
      die "expected ENOSPC writing 3 MiB into 2 MiB --tmpfs"
    fi
    grep -qi "no space left on device" "$work/tmpfs_cap.out" || die "tmpfs cap output did not report ENOSPC: $(cat "$work/tmpfs_cap.out")"
    log "tmpfs cap enforced ENOSPC"
    "$bin" run --cores 1 --mem 64M --tmpfs 24M --label e2e-tmpfs-mem -- \
      sh -c 'dd if=/dev/zero of="$TMPDIR/fill" bs=1M count=16 2>/dev/null; sleep 6'
    peak=$("$bin" history --json | jq -s -r '[.[] | select(.label == "e2e-tmpfs-mem" and .event == "ended") | .mem_peak // 0] | last // 0')
    [[ ${peak%.*} -ge 12582912 ]] || die "expected mem_peak >= 12 MiB for 16 MiB tmpfs write, got $peak"
    log "tmpfs pages charged to memcg (mem_peak=$peak)"
  else
    rmdir "$probe_dir" 2>/dev/null || true
    log "skipping --tmpfs e2e check (bwrap probe restricted on this host)"
  fi
fi

log "PASS"
