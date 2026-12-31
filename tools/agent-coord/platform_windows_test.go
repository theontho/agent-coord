//go:build windows

package main

import (
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	win "golang.org/x/sys/windows"
)

func TestJobForWeightThenHardCap(t *testing.T) {
	defer func(w float64) { WindowsCPUWeight = w }(WindowsCPUWeight)
	WindowsCPUWeight = 2
	job, port, err := jobFor(1, 256*MiB, 128*MiB, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		win.CloseHandle(port)
		win.CloseHandle(job)
	}()
	if port == 0 {
		t.Fatal("no completion port")
	}
	rate, err := jobRate(job)
	if err != nil || rate != (jobCPURateControl{jobCPURateEnable | jobCPURateWeightBased, 2}) {
		t.Fatalf("weight: %+v %v", rate, err)
	}
	if runtime.NumCPU() < 2 {
		t.Skip("a hard cap of one core of one is no cap")
	}
	if err := setJobRate(job, 1, false, true); err != nil {
		t.Fatal(err)
	}
	rate, err = jobRate(job)
	want, _ := windowsCPURate(1, float64(runtime.NumCPU()), false, true)
	if err != nil || rate != want {
		t.Fatalf("hard cap: %+v, want %+v (%v)", rate, want, err)
	}
	if err := setJobRate(job, 1, true, false); err != nil {
		t.Fatal(err)
	}
	if rate, err = jobRate(job); err != nil || rate.Value != 1 || rate.ControlFlags&jobCPURateWeightBased == 0 {
		t.Fatalf("back to weight: %+v %v", rate, err)
	}
}

// jobNotices records what startCaps tells run.
type jobNotices struct {
	mu    sync.Mutex
	texts []string
}

func (n *jobNotices) add(kind, text string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.texts = append(n.texts, kind+": "+text)
}

func (n *jobNotices) count(part string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := 0
	for _, t := range n.texts {
		if strings.Contains(t, part) {
			c++
		}
	}
	return c
}

// runHog starts the test binary's 400 MiB "hog" in a lease job of mem and
// follows it with startCaps; it returns the notices and a cleanup.
func runHog(t *testing.T, mem int64) (*jobNotices, func()) {
	t.Helper()
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "AGENT_COORD_TEST_CHILD=hog")
	proc, cleanup, err := spawnLimited([]string{os.Args[0], "-test.run=^$"}, 1, mem, env,
		SpawnOptions{Stdout: devnull, Stderr: devnull})
	if err != nil {
		t.Fatal(err)
	}
	notices := &jobNotices{}
	caps := startCaps(proc.Pid, 1, mem, notices.add)
	if caps == nil {
		t.Fatal("no caps for a spawnLimited job")
	}
	return notices, func() {
		caps.Close()
		_ = proc.Kill()
		_, _ = proc.Wait()
		cleanup()
		devnull.Close()
	}
}

func waitNotice(t *testing.T, notices *jobNotices, want string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if notices.count(want) > 0 {
			return
		}
	}
	notices.mu.Lock()
	defer notices.mu.Unlock()
	t.Fatalf("no %q notice; got %v", want, notices.texts)
}

func TestJobNotificationLimitWarnsOnce(t *testing.T) {
	defer func(f float64) { WindowsMemWarn = f }(WindowsMemWarn)
	WindowsMemWarn = 0.25 // 256 MiB of 1 GiB: the hog's 400 MiB crosses it
	notices, cleanup := runHog(t, 1024*MiB)
	defer cleanup()
	waitNotice(t, notices, "warn: uses ")
	time.Sleep(time.Second)
	if n := notices.count("warn: "); n != 1 {
		t.Fatalf("%d warnings: %v", n, notices.texts)
	}
}

func TestJobMemoryLimitIsReported(t *testing.T) {
	notices, cleanup := runHog(t, 128*MiB) // the hog's allocation fails
	defer cleanup()
	waitNotice(t, notices, "reached its --mem")
}

func TestWindowsLiveMemoryAndTopology(t *testing.T) {
	avail, total := memAvailable(), memTotal()
	if total <= 0 || avail <= 0 || avail > total {
		t.Fatalf("live memAvailable=%d memTotal=%d", avail, total)
	}
	topo := platformCPUTopology(cpuTopology{}, nil)
	if topo.counts.total <= 0 || topo.counts.fast <= 0 || topo.counts.fast > topo.counts.total {
		t.Fatalf("live windows topology=%+v", topo.counts)
	}
	_ = measureVMs(0)
}

func TestWindowsQuerySystemProcesses(t *testing.T) {
	procs, err := querySystemProcesses()
	if err != nil {
		t.Fatalf("querySystemProcesses: %v", err)
	}
	if len(procs) == 0 {
		t.Fatal("querySystemProcesses returned empty list")
	}
	self := os.Getpid()
	var found bool
	for _, p := range procs {
		if p.pid == self {
			found = true
			if p.exe == "" || p.mem <= 0 {
				t.Fatalf("self process entry incomplete: %+v", p)
			}
			break
		}
	}
	if !found {
		t.Fatalf("self PID %d not found among %d processes", self, len(procs))
	}
	if vms := measureVMs(0.1); vms == nil {
		t.Fatal("measureVMs(0.1) returned nil")
	}
}

func TestWindowsTreeHasWSL(t *testing.T) {
	if treeHasWSL(nil) {
		t.Fatal("treeHasWSL(nil) = true, want false")
	}
	if treeHasWSL([]int{os.Getpid()}) {
		t.Fatal("treeHasWSL(self) = true, want false")
	}
}
