//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// claimState locks the state directory for this service process, so a second
// one cannot serve from (and write) the same state. It waits a while for a
// service that is stopping; false when another keeps it. Where the file
// system has no locks, it lets the service run as before.
func claimState(stateFile string, wait time.Duration) (func(), bool) {
	dir := filepath.Dir(stateFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return func() {}, true // writing the state will report it
	}
	f, err := os.OpenFile(filepath.Join(dir, "service.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return func() {}, true
	}
	for deadline := time.Now().Add(wait); ; time.Sleep(100 * time.Millisecond) {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, true
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			f.Close()
			return func() {}, true
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, false
		}
	}
}
