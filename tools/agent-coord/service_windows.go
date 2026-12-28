//go:build windows

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	win "golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const registryRunKey = `Software\Microsoft\Windows\CurrentVersion\Run`

// spawnServiceFn starts the background service process; replaceable in tests.
var spawnServiceFn = spawnBackground

func windowsMutexName(prefix, endpoint string) string {
	canon := endpoint
	if abs, err := filepath.Abs(endpoint); err == nil {
		canon = abs
	}
	canon = strings.ToLower(filepath.Clean(canon))
	sum := sha256.Sum256([]byte(canon))
	return fmt.Sprintf(`Local\agent-coord-%s-%s`, prefix, hex.EncodeToString(sum[:16]))
}

// acquireNamedMutex tries to acquire a Windows named mutex without waiting.
// It holds the mutex on a dedicated OS-locked goroutine so Win32 thread
// affinity (ReleaseMutex from the owning thread) and same-process exclusion
// both hold under Go's goroutine scheduler.
func acquireNamedMutex(name string) (func(), bool) {
	namePtr, err := win.UTF16PtrFromString(name)
	if err != nil {
		return nil, false
	}
	acquired := make(chan bool, 1)
	releaseCh := make(chan struct{})
	released := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(released)
		h, err := win.CreateMutex(nil, false, namePtr)
		if err != nil {
			acquired <- false
			return
		}
		defer win.CloseHandle(h)
		r, err := win.WaitForSingleObject(h, 0)
		if err != nil || (r != win.WAIT_OBJECT_0 && r != win.WAIT_ABANDONED) {
			acquired <- false
			return
		}
		acquired <- true
		<-releaseCh
		_ = win.ReleaseMutex(h)
	}()
	if !<-acquired {
		<-released
		return nil, false
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			close(releaseCh)
			<-released
		})
	}, true
}

func instanceRunning(endpoint string) bool {
	release, ok := acquireNamedMutex(windowsMutexName("serve", endpoint))
	if !ok {
		return true
	}
	release()
	return false
}

func serviceCommand() []string {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	return []string{exe, "serve"}
}

// startService starts the service detached from this console and, where
// the job allows it, from the calling job (an agent's shell). A per-endpoint
// named mutex ensures concurrent clients only spawn one serve process.
func startService() {
	startServiceFor(SocketPath, RuntimeDir, ServiceLog)
}

func pingEndpoint(endpoint string) bool {
	reply, err := rawCall(map[string]any{"op": "ping"}, endpoint)
	if err != nil {
		return false
	}
	pid, ok := num(reply["pid"])
	return ok && int(pid) != 0
}

func startServiceFor(endpoint, runtimeDir, serviceLog string) {
	releaseStart, ok := acquireNamedMutex(windowsMutexName("start", endpoint))
	if !ok {
		return // another client is already starting this service
	}
	defer releaseStart()
	if instanceRunning(endpoint) || pingEndpoint(endpoint) {
		return
	}
	_ = os.MkdirAll(runtimeDir, 0o700)
	if info, err := os.Stat(serviceLog); err == nil && info.Size() > 1024*1024 {
		_ = os.Rename(serviceLog, serviceLog+".1")
	}
	log, err := os.OpenFile(serviceLog, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer log.Close()
	if err := spawnServiceFn(serviceCommand(), runtimeDir, log); err != nil {
		fmt.Fprintf(stderr, "agent-coord: could not start the service: %v\n", err)
		return
	}
	// Hold the start mutex briefly until the spawned process claims the
	// serve mutex (or answers ping) so trailing clients do not spawn a second.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if instanceRunning(endpoint) || pingEndpoint(endpoint) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func servicePID() int {
	reply, err := callFn(map[string]any{"op": "ping"}, "", 0, false)
	if err != nil {
		return 0
	}
	pid, _ := num(reply["pid"])
	return int(pid)
}

func waitUntil(predicate func() bool, seconds float64) bool {
	deadline := time.Now().Add(time.Duration(seconds * float64(time.Second)))
	for time.Now().Before(deadline) {
		if predicate() {
			return true
		}
		time.Sleep(300 * time.Millisecond)
	}
	return predicate()
}

// stopService stops the service; true if it was running.
func stopService() bool {
	pid := servicePID()
	if pid == 0 {
		return false
	}
	_, _ = callFn(map[string]any{"op": "shutdown"}, "", 0, false)
	if !waitUntil(func() bool { return !alive(pid) }, 15) {
		_ = safeSignal(pid, "", os.Kill) // TerminateProcess
		waitUntil(func() bool { return !alive(pid) }, 5)
	}
	return true
}

func logonCommand() string {
	key, err := registry.OpenKey(registry.CURRENT_USER, registryRunKey, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()
	value, _, err := key.GetStringValue("agent-coord")
	if err != nil {
		return ""
	}
	return value
}

func commandLine(args []string) string {
	line := ""
	for i, arg := range args {
		if i > 0 {
			line += " "
		}
		line += syscall.EscapeArg(arg)
	}
	return line
}

func cmdService(action string) (int, error) {
	if action == "install" {
		key, _, err := registry.CreateKey(registry.CURRENT_USER, registryRunKey, registry.SET_VALUE)
		if err != nil {
			return 0, fail("agent-coord: %v", err)
		}
		err = key.SetStringValue("agent-coord", commandLine(serviceCommand()))
		key.Close()
		if err != nil {
			return 0, fail("agent-coord: %v", err)
		}
		out("agent-coord: starts at logon (HKCU Run key)")
		action = "start"
	}
	if action == "uninstall" {
		stopService()
		if key, err := registry.OpenKey(registry.CURRENT_USER, registryRunKey, registry.SET_VALUE); err == nil {
			_ = key.DeleteValue("agent-coord")
			key.Close()
		}
		out("agent-coord: stopped; no longer starts at logon")
		return 0, nil
	}
	if action == "stop" || action == "restart" {
		if stopService() {
			out("agent-coord: stopped")
		} else {
			out("agent-coord: was not running")
		}
		if action == "stop" {
			return 0, nil
		}
	}
	if action == "start" || action == "restart" {
		pid := servicePID()
		if pid == 0 {
			startService()
			waitUntil(func() bool { return servicePID() != 0 }, 20)
			pid = servicePID()
		}
		if pid == 0 {
			return 0, fail("agent-coord: the service did not start; see %s", ServiceLog)
		}
		out("agent-coord: running (pid %d)", pid)
		return 0, nil
	}
	pid := servicePID()
	state := "not running"
	if pid != 0 {
		state = fmt.Sprintf("running (pid %d)", pid)
	}
	logon := logonCommand()
	if logon == "" {
		logon = "not installed (starts on demand)"
	}
	out("service:  %s", state)
	out("logon:    %s", logon)
	out("endpoint: %s\nstate:    %s\nlog:      %s", SocketPath, StateFile, ServiceLog)
	if pid == 0 {
		return 3, nil
	}
	return 0, nil
}

// claimState: the endpoint's lock (claimInstance) already keeps a second
// service out.
func claimState(string, time.Duration) (func(), bool) { return func() {}, true }

// claimInstance claims both a per-endpoint Windows named mutex and the
// endpoint's lock file; it fails immediately while another server holds either.
func claimInstance(endpoint string) (func(), bool) {
	releaseMutex, ok := acquireNamedMutex(windowsMutexName("serve", endpoint))
	if !ok {
		return nil, false
	}
	path := filepath.Join(filepath.Dir(endpoint), filepath.Base(endpoint)+".lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		releaseMutex()
		return nil, false
	}
	overlapped := new(win.Overlapped)
	err = win.LockFileEx(win.Handle(f.Fd()),
		win.LOCKFILE_EXCLUSIVE_LOCK|win.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, overlapped)
	if err != nil {
		f.Close()
		releaseMutex()
		return nil, false
	}
	return func() {
		_ = win.UnlockFileEx(win.Handle(f.Fd()), 0, 1, 0, overlapped)
		f.Close()
		releaseMutex()
	}, true
}
