package main

import (
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseDiskSlotSpec(t *testing.T) {
	sizes, err := parseDiskSlotSpec("2x50G, 1x200G")
	if err != nil {
		t.Fatalf("parseDiskSlotSpec: %v", err)
	}
	want := []int64{50 * GiB, 50 * GiB, 200 * GiB}
	if !reflect.DeepEqual(sizes, want) {
		t.Fatalf("got %v, want %v", sizes, want)
	}
	for _, bad := range []string{"", "50G", "0x50G", "300x1G", "2x0", "2xbad"} {
		if _, err := parseDiskSlotSpec(bad); err == nil {
			t.Errorf("parseDiskSlotSpec(%q) succeeded, want error", bad)
		}
	}
}

func TestDiskPoolSetupRefusesExt4(t *testing.T) {
	dir := resolvePath(t.TempDir())
	poolDir := filepath.Join(dir, "agent-disk")
	mountInfo := filepath.Join(dir, "mountinfo")
	if err := os.WriteFile(mountInfo, []byte(
		"46 1 8:1 / "+dir+" rw - ext4 /dev/sda1 rw\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	useGOOS(t, "linux")
	setConst(t, &mountInfoPath, mountInfo)

	// 1. Explicit --fs ext4 refused.
	_, errBuf := captureOutput(t)
	code := run([]string{"disk-pool", "setup", "--fs", "ext4", "--path", poolDir, "--slots", "2x10G", "--dry-run"})
	if code == 0 || !strings.Contains(errBuf.String(), "chattr -p") {
		t.Fatalf("expected ext4 refusal explaining chattr -p, code=%d err=%q", code, errBuf.String())
	}

	// 2. Detected ext4 at --path refused even if --fs xfs is passed.
	_, errBuf = captureOutput(t)
	code = run([]string{"disk-pool", "setup", "--fs", "xfs", "--path", poolDir, "--slots", "2x10G", "--dry-run"})
	if code == 0 || !strings.Contains(errBuf.String(), "ext4") || !strings.Contains(errBuf.String(), "chattr -p") {
		t.Fatalf("expected detected ext4 refusal, code=%d err=%q", code, errBuf.String())
	}

	// 3. Mismatched fs refused (--fs xfs on btrfs).
	if err := os.WriteFile(mountInfo, []byte(
		"46 1 0:38 / "+dir+" rw - btrfs /dev/nvme0n1p2 rw\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errBuf = captureOutput(t)
	code = run([]string{"disk-pool", "setup", "--fs", "xfs", "--path", poolDir, "--slots", "2x10G", "--dry-run"})
	if code == 0 || !strings.Contains(errBuf.String(), "is on btrfs") {
		t.Fatalf("expected fs mismatch refusal, code=%d err=%q", code, errBuf.String())
	}
}

func TestDiskPoolSetupXFSBtrfsZFSIdempotent(t *testing.T) {
	dir := resolvePath(t.TempDir())
	mountInfo := filepath.Join(dir, "mountinfo")
	stateDir := filepath.Join(dir, "state")
	t.Setenv("AGENT_COORD_STATE_DIR", stateDir)
	useGOOS(t, "linux")
	setConst(t, &mountInfoPath, mountInfo)
	setConst(t, &diskPoolStatePointer, func() string { return filepath.Join(stateDir, "disk-pool.json") })
	setConst(t, &diskPoolChown, func(*os.File, int, int) error { return nil })
	setConst(t, &diskPoolLookupUser, func(name string) (*user.User, error) {
		return &user.User{Username: name, Uid: "1000", Gid: "1000", HomeDir: dir}, nil
	})

	// -- XFS (dry-run, non-root, root apply, repeat idempotent) --
	xfsDir := filepath.Join(dir, "xfs-pool")
	etcProjects := filepath.Join(dir, "projects")
	etcProjID := filepath.Join(dir, "projid")
	setConst(t, &diskPoolEtcProjects, etcProjects)
	setConst(t, &diskPoolEtcProjID, etcProjID)
	if err := os.WriteFile(mountInfo, []byte("46 1 8:1 / "+dir+" rw - xfs /dev/sda1 rw,prjquota\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var cmds []string
	setConst(t, &diskPoolRun, func(name string, args ...string) (string, error) {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		return "", nil
	})
	setConst(t, &diskPoolEuid, func() int { return 1000 })

	outBuf, _ := captureOutput(t)
	code := run([]string{"disk-pool", "setup", "--fs", "xfs", "--path", xfsDir, "--slots", "2x50G,1x200G", "--owner", "mac", "--dry-run"})
	assertEq(t, code, 0)
	if !strings.Contains(outBuf.String(), "xfs_quota -x -c 'project -s agent-coord-slot1'") ||
		!strings.Contains(outBuf.String(), "limit -p bhard=") {
		t.Fatalf("xfs dry-run output missing quota commands: %s", outBuf.String())
	}
	assertEq(t, len(cmds), 0)

	// Non-root without --dry-run prints plan and asks for sudo-session.
	_, errBuf := captureOutput(t)
	code = run([]string{"disk-pool", "setup", "--fs", "xfs", "--path", xfsDir, "--slots", "2x50G,1x200G", "--owner", "mac"})
	assertEq(t, code, 1)
	if !strings.Contains(errBuf.String(), "sudo-session run --") {
		t.Fatalf("expected sudo-session hint: %s", errBuf.String())
	}

	// Root apply.
	setConst(t, &diskPoolEuid, func() int { return 0 })
	_, errBuf = captureOutput(t)
	code = run([]string{"disk-pool", "setup", "--fs", "xfs", "--path", xfsDir, "--slots", "2x50G,1x200G", "--owner", "mac"})
	if code != 0 {
		t.Fatalf("xfs setup failed: code=%d err=%s", code, errBuf.String())
	}
	assertEq(t, len(cmds), 6) // 3 slots x (project -s + limit -p)
	projData, _ := os.ReadFile(etcProjects)
	if !strings.Contains(string(projData), "10000:"+filepath.Join(xfsDir, "slot1")) ||
		!strings.Contains(string(projData), "10002:"+filepath.Join(xfsDir, "slot3")) {
		t.Fatalf("etc/projects: %s", string(projData))
	}
	// Repeat apply is idempotent (no duplicate /etc/projects lines).
	code = run([]string{"disk-pool", "setup", "--fs", "xfs", "--path", xfsDir, "--slots", "2x50G,1x200G", "--owner", "mac"})
	assertEq(t, code, 0)
	projData2, _ := os.ReadFile(etcProjects)
	assertEq(t, string(projData2), string(projData))

	// -- btrfs (apply + idempotent repeat skips existing subvolumes) --
	btrfsDir := filepath.Join(dir, "btrfs-pool")
	if err := os.WriteFile(mountInfo, []byte("46 1 0:38 / "+dir+" rw - btrfs /dev/nvme0n1p2 rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmds = nil
	setConst(t, &diskPoolRun, func(name string, args ...string) (string, error) {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		if name == "btrfs" && len(args) >= 3 && args[0] == "subvolume" && args[1] == "create" {
			_ = os.MkdirAll(args[2], 0o700)
		}
		return "", nil
	})
	code = run([]string{"disk-pool", "setup", "--fs", "btrfs", "--path", btrfsDir, "--slots", "2x20G", "--owner", "mac"})
	assertEq(t, code, 0)
	joined := strings.Join(cmds, "\n")
	if !strings.Contains(joined, "btrfs quota enable --simple") ||
		!strings.Contains(joined, "btrfs subvolume create "+filepath.Join(btrfsDir, "slot1")) ||
		!strings.Contains(joined, "btrfs qgroup limit") {
		t.Fatalf("btrfs cmds:\n%s", joined)
	}
	cmds = nil
	code = run([]string{"disk-pool", "setup", "--fs", "btrfs", "--path", btrfsDir, "--slots", "2x20G", "--owner", "mac"})
	assertEq(t, code, 0)
	if strings.Contains(strings.Join(cmds, "\n"), "subvolume create") {
		t.Fatalf("btrfs repeat should not recreate existing subvolumes: %v", cmds)
	}

	// -- ZFS (auto-detect dataset from mountinfo + idempotent repeat) --
	zfsDir := filepath.Join(dir, "zfs-pool")
	if err := os.WriteFile(mountInfo, []byte("46 1 0:88 / "+dir+" rw - zfs tank/work rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	createdDS := map[string]bool{}
	cmds = nil
	setConst(t, &diskPoolRun, func(name string, args ...string) (string, error) {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		if name == "zfs" && len(args) >= 5 && args[0] == "list" {
			if !createdDS[args[4]] {
				return "", os.ErrNotExist
			}
			return args[4], nil
		}
		if name == "zfs" && len(args) >= 3 && args[0] == "create" {
			mp := strings.TrimPrefix(args[2], "mountpoint=")
			_ = os.MkdirAll(mp, 0o700)
			createdDS[args[3]] = true
		}
		return "", nil
	})
	code = run([]string{"disk-pool", "setup", "--fs", "zfs", "--path", zfsDir, "--slots", "1x100G", "--owner", "mac"})
	assertEq(t, code, 0)
	if !strings.Contains(strings.Join(cmds, "\n"), "zfs create -o mountpoint="+filepath.Join(zfsDir, "slot1")+" tank/work/slot1") ||
		!strings.Contains(strings.Join(cmds, "\n"), "zfs set refquota=") {
		t.Fatalf("zfs cmds: %v", cmds)
	}
	cmds = nil
	code = run([]string{"disk-pool", "setup", "--fs", "zfs", "--path", zfsDir, "--slots", "1x100G", "--owner", "mac"})
	assertEq(t, code, 0)
	if strings.Contains(strings.Join(cmds, "\n"), "zfs create") {
		t.Fatalf("zfs repeat should not recreate existing dataset: %v", cmds)
	}
}

func TestDiskPoolLeaseWaitCleanKeepRestartAndStatus(t *testing.T) {
	f := newEfix(t)
	poolDir := filepath.Join(f.dir, "pool")
	slot1 := filepath.Join(poolDir, "slot1")
	slot2 := filepath.Join(poolDir, "slot2")
	for _, d := range []string{slot1, slot2} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	manifest := DiskPoolState{
		FS: "btrfs", Path: poolDir, Mount: poolDir, Owner: "mac",
		Slots: []*DiskSlot{
			{Name: "slot1", Path: slot1, Size: 50 * GiB, State: "free"},
			{Name: "slot2", Path: slot2, Size: 200 * GiB, State: "free"},
		},
	}
	raw, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(poolDir, "pool.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	ptrRaw, _ := json.Marshal(diskPoolPointer{Path: poolDir})
	if err := os.WriteFile(filepath.Join(f.dir, "disk-pool.json"), ptrRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	// Put a stale file in slot1: claiming a free slot must empty it.
	if err := os.WriteFile(filepath.Join(slot1, "stale.tmp"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Asking for more than the largest slot is refused immediately.
	tooBig := f.ask(1, 0, "p", m("disk_slot_size", float64(500*GiB)))
	if tooBig["error"] == nil || !strings.Contains(str(tooBig["error"]), "exceeds the largest pool slot") {
		t.Fatalf("expected too-big error, got %v", tooBig)
	}

	// Lease 1 asks for 40G -> gets smallest fitting free slot (slot1, 50G) and empties stale.tmp.
	l1 := f.ask(1, 0, "a1", m("disk_slot_size", float64(40*GiB)))
	assertEq(t, l1["state"], any("granted"))
	assertEq(t, l1["disk_slot"], any("slot1"))
	assertEq(t, l1["disk_slot_path"], any(slot1))
	if _, err := os.Stat(filepath.Join(slot1, "stale.tmp")); !os.IsNotExist(err) {
		t.Fatal("slot1 was not emptied before granting")
	}

	// Lease 2 asks for 40G with --keep -> gets slot2 (200G).
	l2 := f.ask(1, 0, "a2", m("disk_slot_size", float64(40*GiB), "disk_slot_keep", true))
	assertEq(t, l2["state"], any("granted"))
	assertEq(t, l2["disk_slot"], any("slot2"))

	// Lease 3 asks for 40G -> waits on disk-slot.
	l3 := f.ask(1, 0, "a3", m("disk_slot_size", float64(40*GiB)))
	assertEq(t, l3["state"], any("waiting"))
	assertEq(t, f.lease(l3).ReasonKind, "disk-slot")

	// check --explain reports disk-slot rule with holders.
	chk := f.c.Handle(m("op", "check", "cores", 1.0, "mem", float64(GiB), "disk_slot_size", float64(40*GiB), "explain", true))
	assertEq(t, chk["ok"], any(false))
	if !strings.Contains(str(chk["reason"]), "no free disk slot") {
		t.Fatalf("check reason: %v", chk)
	}

	// A slot is emptied without the service's lock.
	empty := f.c.emptySlot
	f.c.emptySlot = func(path string) error {
		if !f.c.mu.TryLock() {
			t.Error("emptied a slot with the lock held")
		} else {
			f.c.mu.Unlock()
		}
		return empty(path)
	}

	// Lease 1 writes a file and ends (without --keep): slot1 is emptied and immediately handed to L3.
	if err := os.WriteFile(filepath.Join(slot1, "build.o"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.c.Handle(m("op", "release", "id", l1["id"], "agent", "a1"))
	if _, err := os.Stat(filepath.Join(slot1, "build.o")); !os.IsNotExist(err) {
		t.Fatal("slot1 was not emptied on release")
	}
	assertEq(t, f.ticket(l3)["state"], any("granted"))
	assertEq(t, f.ticket(l3)["disk_slot"], any("slot1"))

	// Lease 2 writes an artifact and ends WITH --keep: slot2 stays kept and preserves artifact.
	if err := os.WriteFile(filepath.Join(slot2, "artifact.bin"), []byte("keepme"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.c.Handle(m("op", "release", "id", l2["id"], "agent", "a2"))
	if _, err := os.Stat(filepath.Join(slot2, "artifact.bin")); err != nil {
		t.Fatalf("kept slot2 lost its artifact: %v", err)
	}

	// Verify status includes disk_pool with slot1 held and slot2 kept.
	status := f.c.Handle(m("op", "status"))
	dp, ok := status["disk_pool"].(*DiskPoolState)
	if !ok || len(dp.Slots) != 2 {
		t.Fatalf("status missing disk_pool: %#v", status["disk_pool"])
	}
	assertEq(t, dp.Slots[0].State, "held")
	assertEq(t, dp.Slots[0].Lease, str(l3["id"]))
	assertEq(t, dp.Slots[1].State, "kept")
	assertEq(t, dp.Slots[1].Agent, "a2")

	// Restart persistence: reload Coordinator from the saved state.json.
	restarted := newCoordinator(filepath.Join(f.dir, "state.json"), Options{
		HistoryFile:  filepath.Join(f.dir, "history.jsonl"),
		Capacity:     func() (float64, int64) { return 8, 64 * GiB },
		Alive:        f.c.alive,
		ProcessStart: f.c.processStart,
		JobTelemetry: ptr(false),
		Now:          func() float64 { return f.now },
		Mono:         func() float64 { return f.mono },
	})
	t.Cleanup(func() {
		restarted.signalWG.Wait()
		restarted.Flush()
	})
	if restarted.State.DiskPool == nil || len(restarted.State.DiskPool.Slots) != 2 {
		t.Fatalf("restarted coordinator lost DiskPool: %#v", restarted.State.DiskPool)
	}
	assertEq(t, restarted.State.DiskPool.Slots[0].State, "held")
	assertEq(t, restarted.State.DiskPool.Slots[1].State, "kept")

	// Follow-up Lease 4 claims kept slot2 by name without emptying artifact.bin.
	l4 := restarted.Handle(m("op", "acquire", "agent", "a2", "pid", float64(f.pid()), "cores", 1.0,
		"mem", float64(GiB), "label", "followup", "disk_slot_req", "slot2"))
	assertEq(t, l4["state"], any("granted"))
	assertEq(t, l4["disk_slot"], any("slot2"))
	if data, err := os.ReadFile(filepath.Join(slot2, "artifact.bin")); err != nil || string(data) != "keepme" {
		t.Fatalf("follow-up lease lost kept artifact: err=%v data=%q", err, string(data))
	}

	// When L4 releases without --keep, slot2 is emptied and freed.
	restarted.Handle(m("op", "release", "id", l4["id"], "agent", "a2"))
	assertEq(t, restarted.State.DiskPool.Slots[1].State, "free")
	if _, err := os.Stat(filepath.Join(slot2, "artifact.bin")); !os.IsNotExist(err) {
		t.Fatal("slot2 was not emptied after follow-up release")
	}

	// Keep slot2 again and test opDiskPool release (non-owner rejected without --force, succeeds with --force).
	l5 := restarted.Handle(m("op", "acquire", "agent", "a2", "pid", float64(f.pid()), "cores", 1.0,
		"mem", float64(GiB), "label", "keep2", "disk_slot_req", "slot2", "disk_slot_keep", true))
	restarted.Handle(m("op", "release", "id", l5["id"], "agent", "a2"))
	assertEq(t, restarted.State.DiskPool.Slots[1].State, "kept")

	refused := restarted.Handle(m("op", "disk_pool", "action", "release", "agent", "other", "slot", "slot2"))
	if refused["error"] == nil {
		t.Fatalf("expected non-owner release refusal, got %v", refused)
	}
	okRel := restarted.Handle(m("op", "disk_pool", "action", "release", "agent", "other", "slot", "slot2", "force", true))
	if okRel["error"] != nil {
		t.Fatalf("force release failed: %v", okRel)
	}
	assertEq(t, restarted.State.DiskPool.Slots[1].State, "free")
}

func TestRunDiskSlotExportsEnvAndRecordsDiskQuota(t *testing.T) {
	slotDir := filepath.Join(t.TempDir(), "slot1")
	if err := os.MkdirAll(slotDir, 0o700); err != nil {
		t.Fatal(err)
	}
	setConst(t, &RuntimeDir, t.TempDir())
	setConst(t, &hasScopesFn, func() bool { return false })
	setConst(t, &noCoreDumpsFn, func() {})
	setConst(t, &diskSlotQuotaHitFn, func(path string, size int64) bool {
		return path == slotDir && size == 50*GiB
	})

	calls := fakeCall(t, func(req map[string]any) map[string]any {
		if req["op"] == "acquire" {
			return map[string]any{
				"id": "L1", "state": "granted",
				"disk_slot": "slot1", "disk_slot_path": slotDir, "disk_slot_size": float64(50 * GiB),
			}
		}
		return map[string]any{}
	})
	var gotEnv []string
	setConst(t, &spawnFn, func(cmd []string, c float64, mem int64, env []string, o SpawnOptions) (child, func(), error) {
		gotEnv = env
		return fakeChild{1}, nil, nil // non-zero exit after hitting quota
	})

	_, errBuf := captureOutput(t)
	code := run([]string{"--as", "a", "run", "--cores=1", "--mem=2G", "--disk-slot=50G", "--label=x", "--", "true"})
	assertEq(t, code, 1)
	assertEq(t, getEnv(gotEnv, "AGENT_COORD_DISK"), slotDir)
	assertEq(t, getEnv(gotEnv, "AGENT_COORD_DISK_SLOT"), "slot1")

	var release map[string]any
	for _, c := range *calls {
		if c["op"] == "release" {
			release = c
		}
	}
	if release == nil || release["why"] != "disk-quota" {
		t.Fatalf("expected release why=disk-quota, got %v", release)
	}
	if !strings.Contains(errBuf.String(), "hit disk slot quota") {
		t.Fatalf("expected quota diagnostic on stderr, got %q", errBuf.String())
	}

	// Test diskSlotQuotaHit threshold detection directly.
	if err := os.WriteFile(filepath.Join(slotDir, "big"), make([]byte, 100*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	assertEq(t, diskSlotQuotaHit(slotDir, 100*1024), true)
	assertEq(t, diskSlotQuotaHit(slotDir, 10*MiB), false)
}

func TestCleanDiskSlotsDoesNotDropConcurrentClean(t *testing.T) {
	f := newFixture(t)
	f.c.prevAt.Store(time.Now().UnixNano())
	f.c.resizeAsync = true
	f.c.State.DiskPool = &DiskPoolState{
		Path: filepath.Join(f.dir, "pool"),
		FS:   "xfs",
		Slots: []*DiskSlot{
			{Name: "slot1", Path: filepath.Join(f.dir, "pool", "slot1"), Size: 10 * GiB, State: "cleaning"},
			{Name: "slot2", Path: filepath.Join(f.dir, "pool", "slot2"), Size: 10 * GiB, State: "free"},
		},
	}
	for _, s := range f.c.State.DiskPool.Slots {
		if err := os.MkdirAll(s.Path, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	firstDone := make(chan struct{})
	var calls atomic.Int32
	f.c.emptySlot = func(path string) error {
		if calls.Add(1) == 1 {
			// Simulate a concurrent Handle marking slot2 for cleaning right as slot1 finishes.
			f.c.mu.Lock()
			f.c.State.DiskPool.Slots[1].State = "cleaning"
			f.c.slotsToClean.Store(true)
			f.c.mu.Unlock()
			f.c.cleanDiskSlots()
			close(firstDone)
		}
		return nil
	}

	f.c.slotsToClean.Store(true)
	f.c.cleanDiskSlots()
	<-firstDone

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.c.mu.Lock()
		s1 := f.c.State.DiskPool.Slots[0].State
		s2 := f.c.State.DiskPool.Slots[1].State
		f.c.mu.Unlock()
		if s1 == "free" && s2 == "free" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("slots stayed stuck in cleaning: %+v %+v", f.c.State.DiskPool.Slots[0], f.c.State.DiskPool.Slots[1])
}
