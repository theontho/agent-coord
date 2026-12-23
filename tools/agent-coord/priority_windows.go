package main

import (
	"unsafe"

	win "golang.org/x/sys/windows"
)

var (
	procSetProcessInformation = kernel32.NewProc("SetProcessInformation")
	procIsProcessInJob        = kernel32.NewProc("IsProcessInJob")
)

const (
	processPowerThrottling = 4 // PROCESS_INFORMATION_CLASS
	executionSpeed         = 1 // PROCESS_POWER_THROTTLING_EXECUTION_SPEED
	jobMsgNewProcess       = 6
)

type powerThrottlingState struct{ Version, ControlMask, StateMask uint32 }

func (j *winJob) warnThrottle(err error) {
	if err != nil {
		j.throttleWarning.Do(func() { errln("agent-coord: could not turn off Windows execution-speed throttling (%v)", err) })
	}
}

// The power override isn't inherited, so apply it to each new child too.
func allowChildFastCores(job win.Handle, pid uint32) error {
	h, err := win.OpenProcess(win.PROCESS_SET_INFORMATION|win.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err == win.ERROR_INVALID_PARAMETER { // child already gone
		return nil
	}
	if err != nil {
		return err
	}
	defer win.CloseHandle(h)
	// The PID from the completion port may have been reused. Only change
	// the process whose open handle is a member of this exact job.
	var member int32
	if ok, _, e := procIsProcessInJob.Call(uintptr(h), uintptr(job), uintptr(unsafe.Pointer(&member))); ok == 0 {
		return e
	}
	if member == 0 {
		return nil
	}
	return disableSpeedThrottling(h)
}

// Keep idle priority but let Windows use fast cores on hybrid machines.
func disableSpeedThrottling(h win.Handle) error {
	if err := procSetProcessInformation.Find(); err != nil {
		return err
	}
	state := powerThrottlingState{Version: 1, ControlMask: executionSpeed}
	if ok, _, e := procSetProcessInformation.Call(uintptr(h), processPowerThrottling, uintptr(unsafe.Pointer(&state)), unsafe.Sizeof(state)); ok == 0 {
		return e
	}
	return nil
}
