//go:build darwin

package main

import (
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// darwinIdentity is a process start time (microseconds) as an identity.
func darwinIdentity(start int64) string { return strconv.FormatInt(start, 10) }

func procFacts(pid int) (procFact, bool) {
	if pid <= 0 {
		return procFact{}, false
	}
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(p.Proc.P_pid) != pid {
		return procFact{}, false
	}
	k := kinfoOf(p)
	if k.zombie {
		return procFact{}, false
	}
	return procFact{ppid: k.ppid, uid: strconv.FormatUint(uint64(p.Eproc.Pcred.P_ruid), 10),
		identity: darwinIdentity(k.start)}, true
}

func procParent(pid int) (int, bool) {
	if pid <= 0 {
		return 0, false
	}
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(p.Proc.P_pid) != pid {
		return 0, false
	}
	k := kinfoOf(p)
	if k.zombie {
		return 0, false
	}
	return k.ppid, true
}

func ownUID() string { return strconv.Itoa(os.Getuid()) }

func rawSignal(pid int, sig os.Signal) error {
	s, ok := sig.(syscall.Signal)
	if !ok {
		return syscall.EINVAL
	}
	return syscall.Kill(pid, s)
}
