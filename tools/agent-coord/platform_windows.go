//go:build windows

package main

// The same measurements from the Win32 API instead of /proc.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	win "golang.org/x/sys/windows"
)

const oNonblock = 0

// notifySignal: Windows has no SIGUSR1 (and no resizable scopes).
var notifySignal os.Signal

var (
	kernel32                 = win.NewLazySystemDLL("kernel32.dll")
	ntdll                    = win.NewLazySystemDLL("ntdll.dll")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetProcessMemoryInfo = kernel32.NewProc("K32GetProcessMemoryInfo")
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
	procNtResumeProcess      = ntdll.NewProc("NtResumeProcess")
)

const (
	synchronize    = 0x00100000
	queryLimited   = 0x1000
	waitTimeout    = 0x102
	ticksPerSecond = 10_000_000 // FILETIME units (100 ns) per second
)

func openProcess(pid int, access uint32) (win.Handle, error) {
	if pid <= 0 {
		return 0, errors.New("no pid")
	}
	return win.OpenProcess(access, false, uint32(pid))
}

func alive(pid int) bool {
	h, err := openProcess(pid, synchronize|queryLimited)
	if err != nil {
		return pid > 0 && errors.Is(err, win.ERROR_ACCESS_DENIED)
	}
	defer win.CloseHandle(h)
	ev, _ := win.WaitForSingleObject(h, 0)
	return ev == waitTimeout
}

// processStart is the process's creation time (100 ns units as
// nanoseconds; its identity against PID reuse), "" once it has exited or
// cannot be opened.
func processStart(pid int) string {
	if pid <= 0 {
		return ""
	}
	h, err := openProcess(pid, synchronize|queryLimited)
	if err != nil {
		return ""
	}
	defer win.CloseHandle(h)
	if ev, _ := win.WaitForSingleObject(h, 0); ev != waitTimeout {
		return ""
	}
	var created, exited, kernel, user win.Filetime
	if win.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return ""
	}
	return strconv.FormatInt(created.Nanoseconds(), 10)
}

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func memoryStatus() memoryStatusEx {
	status := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if r, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&status))); r == 0 {
		panic(fmt.Sprintf("GlobalMemoryStatusEx: %v", err))
	}
	return status
}

var (
	memTotalOnce sync.Once
	memTotalVal  int64
)

func memTotal() int64 {
	memTotalOnce.Do(func() {
		memTotalVal = int64(memoryStatus().TotalPhys)
	})
	return memTotalVal
}

// AvailPhys already includes the standby lists. Adding cache would count
// those pages twice. AvailPageFile is a separate ceiling on new commits.
func availableMemory() (int64, int64) {
	s := memoryStatus()
	return int64(s.AvailPhys), int64(s.AvailPageFile)
}

func memAvailable() int64 {
	available, _ := availableMemory()
	return available
}

func filetime(ft win.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

// processTimes is (creation time, CPU seconds) of a running pid.
func processTimes(pid int) (uint64, float64, bool) {
	h, err := openProcess(pid, synchronize|queryLimited)
	if err != nil {
		return 0, 0, false
	}
	defer win.CloseHandle(h)
	if ev, _ := win.WaitForSingleObject(h, 0); ev != waitTimeout {
		return 0, 0, false
	}
	var created, exited, kernel, user win.Filetime
	if win.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return 0, 0, false
	}
	return filetime(created), float64(filetime(kernel)+filetime(user)) / ticksPerSecond, true
}

func cpuSeconds(pid int, includeChildren bool) (float64, bool) {
	if includeChildren {
		tree := windowsTree(pid)
		if len(tree) == 0 {
			return 0, false
		}
		total := 0.0
		for _, n := range tree {
			total += n.cpu
		}
		return total, true
	}
	_, cpu, ok := processTimes(pid)
	return cpu, ok
}

type processMemoryCountersEx struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
	PrivateUsage               uintptr
}

// footprint is the working set or private commit, whichever is larger: what
// the process needs in RAM (the counterpart of VmRSS + VmSwap).
func footprint(pid int) int64 {
	h, err := openProcess(pid, synchronize|queryLimited)
	if err != nil {
		return 0
	}
	defer win.CloseHandle(h)
	if ev, _ := win.WaitForSingleObject(h, 0); ev != waitTimeout {
		return 0
	}
	c := processMemoryCountersEx{CB: uint32(unsafe.Sizeof(processMemoryCountersEx{}))}
	if r, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&c)), uintptr(c.CB)); r == 0 {
		return 0
	}
	return int64(max(c.WorkingSetSize, c.PrivateUsage))
}

type winProcess struct {
	pid, parent int
	exe         string
}

func processes() []winProcess {
	snap, err := win.CreateToolhelp32Snapshot(win.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer win.CloseHandle(snap)
	var out []winProcess
	entry := win.ProcessEntry32{Size: uint32(unsafe.Sizeof(win.ProcessEntry32{}))}
	for err = win.Process32First(snap, &entry); err == nil; err = win.Process32Next(snap, &entry) {
		out = append(out, winProcess{int(entry.ProcessID), int(entry.ParentProcessID),
			win.UTF16ToString(entry.ExeFile[:])})
	}
	return out
}

type treeNode struct {
	pid int
	cpu float64
}

// windowsTree lists live (pid, CPU seconds) pairs rooted at pid.
func windowsTree(pid int) []treeNode {
	created, cpu, ok := processTimes(pid)
	if !ok {
		return nil
	}
	children := map[int][]int{}
	for _, p := range processes() {
		if p.pid != p.parent {
			children[p.parent] = append(children[p.parent], p.pid)
		}
	}
	type item struct {
		pid     int
		created uint64
		cpu     float64
	}
	seen := map[int]bool{}
	stack := []item{{pid, created, cpu}}
	var out []treeNode
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[cur.pid] {
			continue
		}
		seen[cur.pid] = true
		out = append(out, treeNode{cur.pid, cur.cpu})
		for _, child := range children[cur.pid] {
			// A recycled parent PID must not adopt an older process.
			if c, cpu, ok := processTimes(child); ok && c >= cur.created {
				stack = append(stack, item{child, c, cpu})
			}
		}
	}
	return out
}

func treePIDs(pid int) []int {
	out := []int{}
	for _, n := range windowsTree(pid) {
		out = append(out, n.pid)
	}
	if len(out) == 0 {
		out = append(out, pid)
	}
	return out
}

func treeFootprint(pid int) int64 { return footprintPIDs(treePIDs(pid)) }

// footprintPIDs is the memory footprint of pids (a walked tree).
func footprintPIDs(pids []int) int64 {
	var total int64
	for _, p := range pids {
		total += footprint(p)
	}
	return total
}

// treeCPUSeconds is the CPU time of the live process tree; reaped children
// are unavailable.
func treeCPUSeconds(pid int) (float64, bool) { return cpuSeconds(pid, true) }

// cpuSecondsPIDs is treeCPUSeconds of a walked tree (root first).
func cpuSecondsPIDs(pids []int) (float64, bool) { return cpuSeconds(pids[0], true) }

func hostBusy() (float64, float64) {
	var idle, kernel, user win.Filetime
	r, _, _ := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)),
		uintptr(unsafe.Pointer(&user)))
	if r == 0 {
		return 0, 0
	}
	total := float64(filetime(kernel) + filetime(user)) // kernel time includes idle time
	return (total - float64(filetime(idle))) / ticksPerSecond, total / ticksPerSecond
}

type winSysProc struct {
	pid     int
	parent  int
	exe     string
	cpuSecs float64
	mem     int64
}

// querySystemProcesses reads the kernel process table via NtQuerySystemInformation
// so CPU and memory of protected processes (such as vmmemWSL) are visible
// without elevation.
func querySystemProcesses() ([]winSysProc, error) {
	size := 256 * 1024
	for attempt := 0; attempt < 10; attempt++ {
		buf := make([]byte, size)
		var retLen uint32
		err := win.NtQuerySystemInformation(win.SystemProcessInformation, unsafe.Pointer(&buf[0]), uint32(len(buf)), &retLen)
		if err == nil {
			var out []winSysProc
			offset := 0
			minSize := int(unsafe.Sizeof(win.SYSTEM_PROCESS_INFORMATION{}))
			for offset+minSize <= len(buf) {
				e := (*win.SYSTEM_PROCESS_INFORMATION)(unsafe.Add(unsafe.Pointer(&buf[0]), offset))
				var exe string
				if e.ImageName.Buffer != nil && e.ImageName.Length > 0 {
					exe = e.ImageName.String()
				}
				out = append(out, winSysProc{
					pid:     int(e.UniqueProcessID),
					parent:  int(e.InheritedFromUniqueProcessID),
					exe:     exe,
					cpuSecs: float64(e.KernelTime+e.UserTime) / ticksPerSecond,
					mem:     int64(max(e.WorkingSetSize, e.PrivatePageCount)),
				})
				if e.NextEntryOffset == 0 {
					break
				}
				next := offset + int(e.NextEntryOffset)
				if next <= offset || next >= len(buf) {
					break
				}
				offset = next
			}
			return out, nil
		}
		if !errors.Is(err, win.STATUS_INFO_LENGTH_MISMATCH) {
			return nil, err
		}
		nextSize := max(size*2, int(retLen)+64*1024)
		if nextSize > 64*1024*1024 {
			return nil, err
		}
		size = nextSize
	}
	return nil, errors.New("NtQuerySystemInformation: buffer size exceeded")
}

func vmKindForExe(exe string) (name string, ok bool) {
	lower := strings.ToLower(exe)
	switch {
	case strings.HasPrefix(lower, "qemu-system"):
		return strings.TrimSuffix(exe, filepath.Ext(exe)), true
	case lower == "vmmem" || lower == "vmmem.exe":
		return "hyper-v", true
	case lower == "vmmemwsl" || lower == "vmmemwsl.exe":
		return "wsl", true
	default:
		return "", false
	}
}

func treeHasWSL(pids []int) bool {
	if len(pids) == 0 {
		return false
	}
	want := make(map[int]bool, len(pids))
	for _, pid := range pids {
		want[pid] = true
	}
	for _, p := range processes() {
		if want[p.pid] && strings.EqualFold(p.exe, "wsl.exe") {
			return true
		}
	}
	return false
}

// measureVMs finds running QEMU guests and WSL2/Hyper-V worker processes
// (vmmem).
func measureVMs(sample float64) []VM {
	return measureVMsCtx(context.Background(), sample)
}

func measureVMsCtx(ctx context.Context, sample float64) []VM {
	if ctx.Err() != nil {
		return nil
	}
	if beforeProcs, err := querySystemProcesses(); err == nil {
		beforeByPID := make(map[int]winSysProc)
		var guests []VM
		for _, p := range beforeProcs {
			if name, ok := vmKindForExe(p.exe); ok {
				guests = append(guests, VM{PID: p.pid, Name: name})
				beforeByPID[p.pid] = p
			}
		}
		if len(guests) == 0 {
			return []VM{}
		}
		afterProcs := beforeProcs
		if sample > 0 {
			if !sleepCtx(ctx, time.Duration(sample*float64(time.Second))) {
				return nil
			}
			if snap, err := querySystemProcesses(); err == nil {
				afterProcs = snap
			}
		}
		afterByPID := make(map[int]winSysProc, len(afterProcs))
		for _, p := range afterProcs {
			afterByPID[p.pid] = p
		}
		out := []VM{}
		for _, g := range guests {
			after, ok := afterByPID[g.PID]
			if !ok {
				continue
			}
			if sample > 0 {
				if before, ok := beforeByPID[g.PID]; ok {
					delta := max(0.0, after.cpuSecs-before.cpuSecs)
					g.Cores = round(delta/sample, 1)
				}
			}
			g.CPUSeconds = after.cpuSecs
			g.Mem = after.mem
			if g.Mem != 0 || g.Cores != 0 || g.CPUSeconds != 0 {
				out = append(out, g)
			}
		}
		return out
	}

	var guests []VM
	for _, p := range processes() {
		if name, ok := vmKindForExe(p.exe); ok {
			guests = append(guests, VM{PID: p.pid, Name: name})
		}
	}
	if len(guests) == 0 {
		return []VM{}
	}
	before := make([]*float64, len(guests))
	for i, g := range guests {
		if v, ok := cpuSeconds(g.PID, false); ok {
			before[i] = &v
		}
	}
	if !sleepCtx(ctx, time.Duration(sample*float64(time.Second))) {
		return nil
	}
	out := []VM{}
	for i := range guests {
		if after, ok := cpuSeconds(guests[i].PID, false); ok {
			guests[i].CPUSeconds = after
			if before[i] != nil && sample > 0 {
				guests[i].Cores = round((after-*before[i])/sample, 1)
			}
		}
		guests[i].Mem = footprint(guests[i].PID)
		// Worker processes this user may not open measure as nothing: leave
		// them to the available-memory check instead of listing zeros.
		if guests[i].Mem != 0 || guests[i].Cores != 0 || guests[i].CPUSeconds != 0 {
			out = append(out, guests[i])
		}
	}
	return out
}

func signalProcess(pid int, start string, sig os.Signal, scope string) {}
func unitPID(name string) int                                          { return 0 }
func scopeMemoryPIDs(pids []int) (int64, *int64, bool)                 { return 0, nil, false }
func cpuPressure() *float64                                            { return nil }
func leaseCgroupsPIDs(pids []int, managed bool) map[string]bool        { return map[string]bool{} }
func cgroupStats(group string) map[string]int64                        { return nil }
func loadAverage() []float64                                           { return nil }
func noCoreDumps()                                                     {}
func newCommandGuard() CommandGuard                                    { return nil }

func ownedDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func allocated(info os.FileInfo) int64 { return info.Size() }

func mountOf(path string) string {
	full := realpath(expandUser(path))
	for {
		if _, err := os.Stat(full); err == nil || filepath.Dir(full) == full {
			break
		}
		full = filepath.Dir(full)
	}
	name, err := win.UTF16PtrFromString(full)
	if err == nil {
		buf := make([]uint16, 1024)
		if win.GetVolumePathName(name, &buf[0], uint32(len(buf))) == nil {
			return normalizeWindowsMount(win.UTF16ToString(buf))
		}
	}
	if vol := filepath.VolumeName(full); vol != "" {
		return normalizeWindowsMount(vol + `\`)
	}
	return full
}

// diskFree is the space free to this user, like f_bavail.
func diskFree(mount string) int64 {
	name, err := win.UTF16PtrFromString(mount)
	if err != nil {
		return 0
	}
	var free, total, totalFree uint64
	if win.GetDiskFreeSpaceEx(name, &free, &total, &totalFree) != nil {
		return 0
	}
	return int64(free)
}

// archiveMounts: Windows has no /proc/mounts; AGENT_COORD_ARCHIVE lists them.
func archiveMounts() []string {
	mounts := []string{}
	for _, p := range strings.Split(os.Getenv("AGENT_COORD_ARCHIVE"), string(os.PathListSeparator)) {
		if p != "" {
			mounts = append(mounts, realpath(expandUser(p)))
		}
	}
	return mounts
}

// winJob is a lease's job object, known to startCaps by the root PID.
type winJob struct {
	job, port       win.Handle // port: the job's completion port, 0 if none
	cores           float64
	mem             int64
	warnAt          int64 // notification limit (bytes), 0 if none
	idle            bool
	lease           string
	hardCap         bool
	requireCap      bool
	root            uint32
	hybrid          bool
	throttleWarning sync.Once
}

var (
	winJobsMu sync.Mutex
	winJobs   = map[int]*winJob{}
)

// setJobRate applies windowsCPURate to job (none: rate control off).
func setJobRate(job win.Handle, cores float64, idle, hardCap bool) error {
	rate, ok := windowsCPURate(cores, float64(runtime.NumCPU()), idle, hardCap)
	if !ok {
		rate = jobCPURateControl{} // off: a hard cap of every core
	}
	_, err := win.SetInformationJobObject(job, win.JobObjectCpuRateControlInformation,
		uintptr(unsafe.Pointer(&rate)), uint32(unsafe.Sizeof(rate)))
	if err != nil && ok {
		// Switching kinds on a live job: turn rate control off, then on.
		off := jobCPURateControl{}
		if _, oerr := win.SetInformationJobObject(job, win.JobObjectCpuRateControlInformation,
			uintptr(unsafe.Pointer(&off)), uint32(unsafe.Sizeof(off))); oerr == nil {
			_, err = win.SetInformationJobObject(job, win.JobObjectCpuRateControlInformation,
				uintptr(unsafe.Pointer(&rate)), uint32(unsafe.Sizeof(rate)))
		}
	}
	return err
}

// jobRate reads back a job's CPU rate control.
func jobRate(job win.Handle) (jobCPURateControl, error) {
	var rate jobCPURateControl
	err := win.QueryInformationJobObject(job, win.JobObjectCpuRateControlInformation,
		uintptr(unsafe.Pointer(&rate)), uint32(unsafe.Sizeof(rate)), nil)
	return rate, err
}

// watchJobMemory gives job a notification limit at warnAt bytes of commit
// and a completion port that receives it (and the hard limit's message),
// before any process runs in the job, so no crossing is missed.
func watchJobMemory(job win.Handle, warnAt int64) (win.Handle, error) {
	port, err := win.CreateIoCompletionPort(win.InvalidHandle, 0, 0, 1)
	if err != nil {
		return 0, err
	}
	assoc := jobAssociateCompletionPort{CompletionKey: uintptr(job), CompletionPort: uintptr(port)}
	if _, err := win.SetInformationJobObject(job, win.JobObjectAssociateCompletionPortInformation,
		uintptr(unsafe.Pointer(&assoc)), uint32(unsafe.Sizeof(assoc))); err != nil {
		win.CloseHandle(port)
		return 0, err
	}
	if warnAt > 0 {
		limit := jobNotificationLimit{JobMemoryLimit: uint64(warnAt), LimitFlags: jobLimitJobMemory}
		if _, err := win.SetInformationJobObject(job, win.JobObjectNotificationLimitInformation,
			uintptr(unsafe.Pointer(&limit)), uint32(unsafe.Sizeof(limit))); err != nil {
			fmt.Fprintf(os.Stderr, "agent-coord: no memory warning (%v)\n", err)
		}
	}
	return port, nil
}

// jobFor makes a job object limiting its processes to mem (job commit
// limit) at idle priority, with CPU rate control (a weight, or a hard cap of
// cores; see windowsCPURate), killed when the last handle (this client's)
// closes: the counterpart of the systemd scope. Its completion port (0 if
// none) carries the memory notification limit at warnAt.
func jobFor(cores float64, mem, warnAt int64, idle, hardCap bool) (win.Handle, win.Handle, error) {
	job, err := win.CreateJobObject(nil, nil)
	if err != nil {
		return 0, 0, err
	}
	var limits win.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = win.JOB_OBJECT_LIMIT_PRIORITY_CLASS |
		win.JOB_OBJECT_LIMIT_JOB_MEMORY | win.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	limits.BasicLimitInformation.PriorityClass = win.IDLE_PRIORITY_CLASS // ~ nice 19
	limits.JobMemoryLimit = uintptr(max(mem, 16*MiB))
	if _, err := win.SetInformationJobObject(job, win.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		win.CloseHandle(job)
		return 0, 0, err
	}
	if _, ok := windowsCPURate(cores, float64(runtime.NumCPU()), idle, hardCap); ok {
		if err := setJobRate(job, cores, idle, hardCap); err != nil {
			fmt.Fprintf(os.Stderr, "agent-coord: no CPU rate control (%v)\n", err)
		}
	}
	port, err := watchJobMemory(job, warnAt)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-coord: no job notifications (%v)\n", err)
	}
	return job, port, nil
}

// leaseHardCap asks the service whether lease's neighbours include a timing
// run (see windowsHardCap); false when it cannot tell. Never starts the
// service.
func leaseHardCap(lease string) bool {
	if lease == "" {
		return windowsHardCap(WindowsCPUMode, nil, "")
	}
	status, err := callFn(map[string]any{"op": "status"}, "", 0, false)
	if err != nil {
		return windowsHardCap(WindowsCPUMode, nil, lease)
	}
	return windowsHardCap(WindowsCPUMode, status, lease)
}

// lookPath resolves cmd[0] through PATH and PATHEXT (.cmd, .bat ...) of
// env, as a shell would: CreateProcess finds only .exe itself.
func lookPath(name string, env []string) string {
	path := ""
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "PATH") {
			path = v
		}
	}
	if strings.ContainsAny(name, `\/:`) {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
		return name
	}
	saved, had := os.LookupEnv("PATH")
	if path != "" {
		os.Setenv("PATH", path)
		defer func() {
			if had {
				os.Setenv("PATH", saved)
			} else {
				os.Unsetenv("PATH")
			}
		}()
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return name
}

// spawnLimited starts cmd in a job object capped at cores and mem; the
// returned cleanup closes the job handle (killing what is left in the job),
// so the caller keeps it until the child exits.
func spawnLimited(cmd []string, cores float64, mem int64, env []string, opts SpawnOptions) (*os.Process, func(), error) {
	argv := append([]string{lookPath(cmd[0], env)}, cmd[1:]...)
	start := func(flags uint32) (*os.Process, error) {
		c := exec.Command(argv[0], argv[1:]...)
		c.Env = env
		c.Stdin = os.Stdin
		c.Stdout = stdio(opts.Stdout, os.Stdout)
		c.Stderr = stdio(opts.Stderr, os.Stderr)
		c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
		if err := c.Start(); err != nil {
			return nil, err
		}
		return c.Process, nil
	}
	hardCap := leaseHardCap(opts.Lease)
	warnAt := windowsMemWarnAt(mem, WindowsMemWarn)
	job, port, err := jobFor(cores, mem, warnAt, opts.Idle, hardCap)
	if err != nil {
		if opts.RequireCap {
			return nil, func() {}, fmt.Errorf("--exclusive-memory needs a job object: %w", err)
		}
		fmt.Fprintf(os.Stderr, "agent-coord: no job object (%v); running uncapped at low priority\n", err)
		proc, err := start(win.IDLE_PRIORITY_CLASS)
		return proc, func() {}, err
	}
	var registered int
	cleanup := func() {
		if registered != 0 {
			winJobsMu.Lock()
			delete(winJobs, registered)
			winJobsMu.Unlock()
		}
		if port != 0 {
			win.CloseHandle(port)
		}
		win.CloseHandle(job)
	}
	counts := readCPUTopology(cpuTopology{}, nil).counts
	j := &winJob{job: job, port: port, cores: cores, mem: mem, warnAt: warnAt,
		idle: opts.Idle, lease: opts.Lease, hardCap: hardCap, requireCap: opts.RequireCap, hybrid: counts.fast < counts.total}
	// Start suspended so children cannot escape the job. A client crash
	// between CreateProcess and assignment can still strand the suspended
	// process. Do all probing first and assign through the creation handle.
	proc, err := start(win.CREATE_SUSPENDED | win.IDLE_PRIORITY_CLASS)
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	j.root = uint32(proc.Pid)
	var startErr error
	err = proc.WithHandle(func(h uintptr) { startErr = startInJob(j, win.Handle(h)) })
	if err != nil || startErr != nil {
		// Only this never-resumed child: use the handle we created, not a
		// PID lookup (which Windows may deny even for our own child).
		killErr := proc.Kill()
		cleanup()
		if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			return nil, func() {}, fmt.Errorf("could not stop suspended process: %w", killErr)
		}
		_, _ = proc.Wait()
		return nil, func() {}, errors.Join(err, startErr)
	}
	registered = proc.Pid
	winJobsMu.Lock()
	winJobs[proc.Pid] = j
	winJobsMu.Unlock()
	return proc, cleanup, nil
}

var assignProcessToJob = win.AssignProcessToJobObject

var startInJob = func(j *winJob, h win.Handle) error {
	if err := assignProcessToJob(j.job, h); err != nil {
		if j.requireCap {
			return fmt.Errorf("--exclusive-memory: AssignProcessToJobObject: %w", err)
		}
		fmt.Fprintf(os.Stderr, "agent-coord: not capped (%v)\n", err)
	} else if j.hybrid {
		j.warnThrottle(disableSpeedThrottling(h))
	}
	if status, _, _ := procNtResumeProcess.Call(uintptr(h)); int32(status) < 0 {
		return fmt.Errorf("NtResumeProcess: %#x", uint32(status))
	}
	return nil
}

// spawnBackground starts cmd detached from this console and, where the job
// allows it, from the calling job (an agent's shell).
func spawnBackground(cmd []string, cwd string, log *os.File) error {
	// DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW
	flags := uint32(0x00000008 | 0x00000200 | 0x08000000)
	var err error
	for _, breakaway := range []uint32{0x01000000, 0} { // CREATE_BREAKAWAY_FROM_JOB, if allowed
		c := exec.Command(cmd[0], cmd[1:]...)
		c.Dir = cwd
		c.Stdout, c.Stderr = log, log
		c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags | breakaway}
		if err = c.Start(); err == nil {
			return c.Process.Release()
		}
	}
	return err
}

// ---------------------------------------------------------------- job caps

// winCaps follows a lease's job object for run: it warns once at the
// memory notification limit and once at the hard limit (stderr and inbox,
// through notify), and switches the job between weight-based CPU control
// and the hard cap as timing runs start and end. The kernel enforces the
// limits; nothing is stopped or killed here.
type winCaps struct {
	j      *winJob
	notify func(kind, text string)
	done   chan struct{}
	wg     sync.WaitGroup
	once   sync.Once
	mu     sync.Mutex
	peak   int64
	closed bool // the job handle may be closed soon: report the last peak
}

// startCaps follows the job spawnLimited made for root (nil if none: a
// command not started by spawnLimited, or no job object).
func startCaps(root int, cores float64, mem int64, notify func(kind, text string)) Caps {
	winJobsMu.Lock()
	j := winJobs[root]
	winJobsMu.Unlock()
	if j == nil {
		return nil
	}
	if notify == nil {
		notify = func(string, string) {}
	}
	c := &winCaps{j: j, notify: notify, done: make(chan struct{})}
	if j.port != 0 {
		c.wg.Add(1)
		go c.watchJob()
	}
	if j.lease != "" {
		c.wg.Add(1)
		go c.followTimingRuns()
	}
	return c
}

func (c *winCaps) say(kind, text string) {
	defer func() { _ = recover() }() // a lost notice must not stop the caps
	c.notify(kind, text)
}

// watchJob reads the job's completion port until Close.
func (c *winCaps) watchJob() {
	defer c.wg.Done()
	told := map[uint32]bool{}
	for {
		var qty uint32
		var key uintptr
		// Job messages use the overlapped slot for an integer PID. Never
		// put it in a Go pointer slot: small PIDs are invalid pointers.
		var pid uintptr
		err := win.GetQueuedCompletionStatus(c.j.port, &qty, &key, (**win.Overlapped)(unsafe.Pointer(&pid)), 500)
		select {
		case <-c.done:
			return
		default:
		}
		if err != nil {
			continue // timeout (WAIT_TIMEOUT): look at done again
		}
		if qty == jobMsgNewProcess && c.j.hybrid && uint32(pid) != c.j.root {
			c.j.warnThrottle(allowChildFastCores(c.j.job, uint32(pid)))
			continue
		}
		if told[qty] {
			continue
		}
		used := int64(0)
		if qty == jobMsgNotificationLimit {
			var v jobLimitViolation
			if win.QueryInformationJobObject(c.j.job, win.JobObjectLimitViolationInformation,
				uintptr(unsafe.Pointer(&v)), uint32(unsafe.Sizeof(v)), nil) == nil {
				if v.ViolationLimitFlags&jobLimitJobMemory == 0 {
					continue // another limit (none is set today)
				}
				used = int64(v.JobMemory)
			}
		}
		if kind, text, ok := windowsJobNotice(qty, used, c.j.warnAt, c.j.mem); ok {
			told[qty] = true
			c.say(kind, text)
		}
	}
}

// followTimingRuns re-checks every WindowsRatePoll seconds whether a timing
// run needs this job hard capped, and switches its rate control.
func (c *winCaps) followTimingRuns() {
	defer c.wg.Done()
	ticker := time.NewTicker(time.Duration(WindowsRatePoll * float64(time.Second)))
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
		}
		want := leaseHardCap(c.j.lease)
		if want == c.j.hardCap {
			continue
		}
		if err := setJobRate(c.j.job, c.j.cores, c.j.idle, want); err != nil {
			errln("agent-coord: %s: could not change CPU rate control (%v)", c.j.lease, err)
			continue
		}
		c.j.hardCap = want
		if want {
			errln("agent-coord: %s: hard CPU cap of %s cores while a timing run holds its cores", c.j.lease, g(c.j.cores))
		} else {
			errln("agent-coord: %s: weight-based CPU sharing again", c.j.lease)
		}
	}
}

// jobPeak is the job's peak commit so far.
func jobPeak(job win.Handle) int64 {
	var limits win.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if win.QueryInformationJobObject(job, win.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil) != nil {
		return 0
	}
	return int64(limits.PeakJobMemoryUsed)
}

func (c *winCaps) Resume()     {}
func (c *winCaps) Why() string { return "" } // the kernel fails allocations; nothing is stopped
func (c *winCaps) Peak() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return c.peak
	}
	if p := jobPeak(c.j.job); p > c.peak {
		c.peak = p
	}
	return c.peak
}

// configureCommandTimeout bounds stdout/stderr pipe wait after context
// cancellation so lingering descendants cannot hang Output indefinitely.
func configureCommandTimeout(cmd *exec.Cmd) {
	cmd.WaitDelay = 250 * time.Millisecond
}

func (c *winCaps) Close() {
	c.once.Do(func() {
		close(c.done)
		c.wg.Wait()
		c.Peak()
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
	})
}
