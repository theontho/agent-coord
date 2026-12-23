package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseAndFormatCPUSet(t *testing.T) {
	got := parseCPUSet(" 8-9, 0-3, 6, 2-3 ")
	want := []int{0, 1, 2, 3, 6, 8, 9}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseCPUSet: got %v, want %v", got, want)
	}
	assertEq(t, formatCPUSet(got), "0-3,6,8-9")
	assertEq(t, formatCPUSet([]int{5}), "5")
	assertEq(t, formatCPUSet(nil), "")
	assertEq(t, len(parseCPUSet("bad, -1, 5-2")), 0)
}

func TestReadDelegation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := readDelegation(dir)
	assertEq(t, d.HasIO, false)
	assertEq(t, d.HasCPUSet, false)
	if !reflect.DeepEqual(d.Controllers, []string{"cpu", "memory", "pids"}) {
		t.Fatalf("controllers: %v", d.Controllers)
	}

	if err := os.WriteFile(filepath.Join(dir, "cgroup.controllers"), []byte("pids memory cpu io cpuset\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cpuset.cpus.effective"), []byte("0-7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d = readDelegation(dir)
	assertEq(t, d.HasIO, true)
	assertEq(t, d.HasCPUSet, true)
	assertEq(t, d.CPUsSpec, "0-7")
	assertEq(t, len(d.CPUs), 8)
}

func TestBlockInfoForMount(t *testing.T) {
	root := t.TempDir()
	sysBlock := filepath.Join(root, "sysblock")
	cgRoot := filepath.Join(root, "cgroup")
	mountInfo := filepath.Join(root, "mountinfo")

	// dm-0 (LUKS/LVM) -> slave nvme0n1p2 -> whole disk nvme0n1 (kyber)
	mustMkdir := func(p string) {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite := func(p, body string) {
		mustMkdir(filepath.Dir(p))
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustMkdir(filepath.Join(sysBlock, "dm-0", "slaves", "nvme0n1p2"))
	mustMkdir(filepath.Join(sysBlock, "nvme0n1", "nvme0n1p2"))
	mustWrite(filepath.Join(sysBlock, "nvme0n1", "queue", "scheduler"), "none mq-deadline [kyber] bfq \n")
	mustWrite(filepath.Join(sysBlock, "nvme0n1", "dev"), "259:0\n")

	// sda1 -> sda (bfq)
	mustMkdir(filepath.Join(sysBlock, "sda", "sda1"))
	mustWrite(filepath.Join(sysBlock, "sda", "queue", "scheduler"), "mq-deadline kyber [bfq] none\n")
	mustWrite(filepath.Join(sysBlock, "sda", "dev"), "8:0\n")

	// sdb1 -> sdb (none, with iocost enabled)
	mustMkdir(filepath.Join(sysBlock, "sdb", "sdb1"))
	mustWrite(filepath.Join(sysBlock, "sdb", "queue", "scheduler"), "[none] mq-deadline\n")
	mustWrite(filepath.Join(sysBlock, "sdb", "dev"), "8:16\n")
	mustWrite(filepath.Join(cgRoot, "io.cost.qos"), "8:16 enable=1 ctrl=auto rpct=95.00 rlat=2000\n")

	mustWrite(mountInfo, strings.Join([]string{
		"46 1 0:38 /@ / rw,noatime shared:1 - btrfs /dev/mapper/root rw,ssd",
		"60 46 8:1 / /data rw - ext4 /dev/sda1 rw",
		"61 46 8:17 / /fast rw - xfs /dev/sdb1 rw",
		"62 46 0:88 / /mnt/nas rw - zfs nas/data rw",
	}, "\n")+"\n")

	setConst(t, &sysBlockRoot, sysBlock)
	setConst(t, &CgroupRoot, cgRoot)
	setConst(t, &mountInfoPath, mountInfo)
	setConst(t, &evalSymlinksFn, func(p string) (string, error) {
		if p == "/dev/mapper/root" {
			return "/dev/dm-0", nil
		}
		return p, nil
	})

	biRoot := blockInfoForMount("/")
	if biRoot == nil || biRoot.Device != "/dev/nvme0n1" || biRoot.Scheduler != "kyber" || biRoot.IOWeightEffective {
		t.Fatalf("root block: %+v", biRoot)
	}
	if !strings.Contains(biRoot.Note, "does not honour IOWeight") {
		t.Errorf("expected IOWeight warning note, got %q", biRoot.Note)
	}

	biData := blockInfoForMount("/data")
	if biData == nil || biData.Device != "/dev/sda" || biData.Scheduler != "bfq" || !biData.IOWeightEffective {
		t.Fatalf("data block: %+v", biData)
	}

	biFast := blockInfoForMount("/fast")
	if biFast == nil || biFast.Device != "/dev/sdb" || biFast.Scheduler != "none" || !biFast.IOCost || !biFast.IOWeightEffective {
		t.Fatalf("fast block: %+v", biFast)
	}

	biNas := blockInfoForMount("/mnt/nas")
	if biNas == nil || biNas.Scheduler != "" || !strings.Contains(biNas.Note, "zfs") {
		t.Fatalf("nas block: %+v", biNas)
	}
}

func TestDelegationIOAndCPUSetInCoordinator(t *testing.T) {
	setConst(t, &readCPUTopology, func(_ cpuTopology, ids []int) cpuTopology { return cpuTopology{cpus: ids} })
	f := newEfix(t)
	var calls []propertyCall
	f.c.setProperty = func(unit, assignment string) bool {
		calls = append(calls, propertyCall{unit, assignment})
		return true
	}

	delegated := DelegationInfo{
		CgroupPath:  "/sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service",
		Controllers: []string{"cpu", "cpuset", "io", "memory", "pids"},
		HasIO:       true,
		HasCPUSet:   true,
		CPUs:        []int{0, 1, 2, 3, 4, 5, 6, 7},
		CPUsSpec:    "0-7",
	}
	f.c.delegation = func() DelegationInfo { return delegated }
	f.c.blockInfo = func(mount string) *BlockInfo {
		if mount == "/data" {
			return &BlockInfo{
				Device: "/dev/sda", Block: "sda", Scheduler: "bfq",
				Schedulers: []string{"mq-deadline", "bfq"}, IOWeightEffective: true,
			}
		}
		return &BlockInfo{
			Device: "/dev/nvme0n1", Block: "nvme0n1", Scheduler: "kyber",
			Schedulers: []string{"none", "mq-deadline", "kyber", "bfq"}, IOWeightEffective: false,
			Note: "scheduler kyber does not honour IOWeight (needs bfq or iocost); IODeviceLatencyTargetSec still applies",
		}
	}
	f.c.mountOf = func(path string) string {
		if strings.HasPrefix(path, "/data") {
			return "/data"
		}
		return "/"
	}
	f.c.diskFree = func(string) int64 { return 500 * GiB }
	f.c.refreshDelegation()

	// Start a normal scoped lease L1 (1 core) with a /data disk reservation.
	l1 := f.ask(1, 0, "p", m("scoped", true, "disk", m("/data", float64(10*GiB))))
	assertEq(t, f.lease(l1).AllowedCPUs, "")
	f.c.Tick()

	hasCall := func(unit, assignment string) bool {
		for _, c := range calls {
			if c.unit == unit && c.assignment == assignment {
				return true
			}
		}
		return false
	}
	if !hasCall(LeasesSlice, "IOWeight=20") {
		t.Errorf("expected leases.slice IOWeight=20, got %+v", calls)
	}
	if !hasCall(AgentsSlice, "IODeviceLatencyTargetSec=/dev/nvme0n1 50ms") {
		t.Errorf("expected agents.slice IODeviceLatencyTargetSec, got %+v", calls)
	}
	for _, c := range calls {
		if strings.Contains(c.assignment, "BandwidthMax") {
			t.Errorf("unexpected io.max bandwidth cap: %+v", c)
		}
	}

	// Start a timing lease L2 (--exclusive-lock gpu, 4 cores, scoped).
	// It immediately gets dedicated CPUs 0-3 in its grant ticket.
	calls = nil
	l2 := f.ask(4, 0, "bench", m("scoped", true, "exclusive_locks", []any{"gpu"}))
	assertEq(t, f.lease(l2).AllowedCPUs, "0-3")
	assertEq(t, f.ticket(l2)["allowed_cpus"], any("0-3"))
	assertEq(t, f.lease(l1).AllowedCPUs, "4-7")

	f.c.Tick()
	u1 := scopeFor(f.lease(l1))
	u2 := scopeFor(f.lease(l2))
	if !hasCall(u2, "AllowedCPUs=0-3") || !hasCall(u1, "AllowedCPUs=4-7") {
		t.Errorf("expected cpuset pinning calls for %s and %s, got %+v", u2, u1, calls)
	}

	// Start a second timing lease L3 (--headroom 1, 2 cores, scoped).
	// L2 stays pinned to 0-3 (never migrates!), L3 gets 4-5, L1 moves to 6-7.
	calls = nil
	l3 := f.ask(2, 0, "bench2", m("scoped", true, "headroom", 1.0))
	assertEq(t, f.lease(l2).AllowedCPUs, "0-3")
	assertEq(t, f.lease(l3).AllowedCPUs, "4-5")
	assertEq(t, f.lease(l1).AllowedCPUs, "6-7")
	f.c.Tick()
	u3 := scopeFor(f.lease(l3))
	if !hasCall(u3, "AllowedCPUs=4-5") || !hasCall(u1, "AllowedCPUs=6-7") {
		t.Errorf("expected updated cpuset pinning calls, got %+v", calls)
	}

	// Verify status --json reports delegated controllers, IO settings, cpuset
	// pins, and per-mount block scheduler under disks.
	status := f.c.Handle(m("op", "status"))
	cg, ok := status["cgroups"].(map[string]any)
	if !ok {
		t.Fatalf("status missing cgroups: %+v", status)
	}
	ioMap, _ := cg["io"].(map[string]any)
	assertEq(t, ioMap["delegated"], any(true))
	assertEq(t, ioMap["io_max"], any(false))
	assertEq(t, ioMap["lease_io_weight"], any(20))
	assertEq(t, ioMap["agents_io_latency_ms"], any(50))
	cpusetMap, _ := cg["cpuset"].(map[string]any)
	assertEq(t, cpusetMap["delegated"], any(true))
	assertEq(t, cpusetMap["cpus"], any("0-7"))
	disksMap, _ := status["disks"].(map[string]any)
	dataDisk, _ := disksMap["/data"].(map[string]any)
	assertEq(t, dataDisk["scheduler"], any("bfq"))
	assertEq(t, dataDisk["device"], any("/dev/sda"))
	assertEq(t, dataDisk["io_weight_effective"], any(true))

	// Release both timing leases: L1 is restored to AllowedCPUs= (unpinned).
	calls = nil
	f.c.Handle(m("op", "release", "id", l2["id"], "agent", f.lease(l2).Agent))
	f.c.Handle(m("op", "release", "id", l3["id"], "agent", f.lease(l3).Agent))
	f.c.Tick()
	assertEq(t, f.lease(l1).AllowedCPUs, "")
	if !hasCall(u1, "AllowedCPUs=") {
		t.Errorf("expected L1 cpuset restore (AllowedCPUs=), got %+v", calls)
	}

	// Config updates lease_io_weight and agents_io_latency_ms.
	calls = nil
	f.writeConfig("lease_io_weight = 10\nagents_io_latency_ms = 25\n")
	f.c.Tick()
	if !hasCall(LeasesSlice, "IOWeight=10") || !hasCall(AgentsSlice, "IODeviceLatencyTargetSec=/dev/nvme0n1 25ms") {
		t.Errorf("expected updated IO config calls, got %+v", calls)
	}
}

func TestSystemdLimitsAllowedCPUs(t *testing.T) {
	setConst(t, &systemdVersionFn, func() int { return 255 })
	got := systemdLimits(4, 4*GiB, limitOptions{scope: true, allowedCPUs: "0-3"})
	joined := strings.Join(got, " ")
	if !strings.Contains(joined, "-p AllowedCPUs=0-3") {
		t.Fatalf("expected AllowedCPUs=0-3 in %s", joined)
	}
	// Rejects malformed cpuset strings.
	bad := systemdLimits(4, 4*GiB, limitOptions{scope: true, allowedCPUs: "0-3;rm -rf /"})
	if strings.Contains(strings.Join(bad, " "), "AllowedCPUs=") {
		t.Fatalf("accepted invalid AllowedCPUs: %v", bad)
	}
}

func TestDelegateCLISetupUndoStatus(t *testing.T) {
	dir := t.TempDir()
	dropIn := filepath.Join(dir, "user@.service.d", "agent-coord-delegate.conf")
	cgDir := filepath.Join(dir, "cg")
	if err := os.MkdirAll(cgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgDir, "cgroup.controllers"), []byte("cpu io cpuset memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgDir, "cpuset.cpus.effective"), []byte("0-3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	useGOOS(t, "linux")
	setConst(t, &delegateDropInPath, dropIn)
	setConst(t, &delegateCgroup, func() string { return cgDir })
	setConst(t, &mountInfoPath, filepath.Join(dir, "missing-mountinfo"))

	var ran []string
	setConst(t, &delegateRun, func(name string, args ...string) (string, error) {
		ran = append(ran, name+" "+strings.Join(args, " "))
		return "", nil
	})

	// 1. Dry-run prints drop-in and writes nothing.
	setConst(t, &delegateEuid, func() int { return 1000 })
	outBuf, _ := captureOutput(t)
	code := run([]string{"delegate", "setup", "--dry-run"})
	assertEq(t, code, 0)
	if !strings.Contains(outBuf.String(), "Delegate=pids memory cpu io cpuset") {
		t.Fatalf("dry-run missing drop-in body: %s", outBuf.String())
	}
	if _, err := os.Stat(dropIn); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not create %s", dropIn)
	}

	// 2. Non-root without --dry-run prints drop-in and instructs sudo-session.
	outBuf, errBuf := captureOutput(t)
	code = run([]string{"delegate", "setup"})
	assertEq(t, code, 1)
	if !strings.Contains(outBuf.String(), "Delegate=pids memory cpu io cpuset") ||
		!strings.Contains(errBuf.String(), "sudo-session run -- agent-coord delegate setup") {
		t.Fatalf("non-root output: out=%q err=%q", outBuf.String(), errBuf.String())
	}

	// 3. Root setup writes drop-in and runs systemctl daemon-reload.
	setConst(t, &delegateEuid, func() int { return 0 })
	captureOutput(t)
	code = run([]string{"delegate", "setup"})
	assertEq(t, code, 0)
	data, err := os.ReadFile(dropIn)
	if err != nil || string(data) != DelegateDropInBody {
		t.Fatalf("drop-in content: err=%v data=%q", err, string(data))
	}
	assertEq(t, len(ran), 1)
	assertEq(t, ran[0], "systemctl daemon-reload")

	// 4. Repeat setup is idempotent (unchanged, no extra daemon-reload).
	outBuf, _ = captureOutput(t)
	code = run([]string{"delegate", "setup"})
	assertEq(t, code, 0)
	if !strings.Contains(outBuf.String(), "already installed (unchanged)") {
		t.Fatalf("expected unchanged notice, got %q", outBuf.String())
	}
	assertEq(t, len(ran), 1)

	// 5. delegate status --json reports installed=true and controllers.
	outBuf, _ = captureOutput(t)
	code = run([]string{"delegate", "status", "--json"})
	assertEq(t, code, 0)
	var st map[string]any
	if err := json.Unmarshal(outBuf.Bytes(), &st); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, outBuf.String())
	}
	assertEq(t, st["installed"], any(true))
	assertEq(t, st["io"], any(true))
	assertEq(t, st["cpuset"], any(true))
	assertEq(t, st["cpus"], any("0-3"))

	// 6. Undo removes drop-in and empty dir and runs daemon-reload; repeat is idempotent.
	captureOutput(t)
	code = run([]string{"delegate", "undo"})
	assertEq(t, code, 0)
	if _, err := os.Stat(dropIn); !os.IsNotExist(err) {
		t.Fatalf("undo did not remove %s", dropIn)
	}
	assertEq(t, len(ran), 2)
	assertEq(t, ran[1], "systemctl daemon-reload")

	outBuf, _ = captureOutput(t)
	code = run([]string{"delegate", "undo"})
	assertEq(t, code, 0)
	if !strings.Contains(outBuf.String(), "already removed") {
		t.Fatalf("expected already removed, got %q", outBuf.String())
	}
	assertEq(t, len(ran), 2)
}
