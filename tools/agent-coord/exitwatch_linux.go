//go:build linux

package main

import (
	"sync"

	"golang.org/x/sys/unix"
)

// pidfdWatcher waits for pidfds in one epoll goroutine; a pidfd becomes
// readable when its process exits.
type pidfdWatcher struct {
	mu   sync.Mutex
	ep   int
	stop int         // eventfd: close
	fds  map[int]int // pid -> pidfd
	byFD map[int]int // pidfd -> pid
	wake func(pid int)
}

func newExitWatcher(wake func(pid int)) exitWatcher {
	ep, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return nil
	}
	stop, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		unix.Close(ep)
		return nil
	}
	ev := unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(stop)}
	if unix.EpollCtl(ep, unix.EPOLL_CTL_ADD, stop, &ev) != nil {
		unix.Close(ep)
		unix.Close(stop)
		return nil
	}
	w := &pidfdWatcher{ep: ep, stop: stop, fds: map[int]int{}, byFD: map[int]int{}, wake: wake}
	go w.loop()
	return w
}

func (w *pidfdWatcher) loop() {
	events := make([]unix.EpollEvent, 16)
	for {
		n, err := unix.EpollWait(w.ep, events, -1)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return
		}
		for _, e := range events[:n] {
			fd := int(e.Fd)
			if fd == w.stop {
				unix.Close(w.ep)
				unix.Close(w.stop)
				return
			}
			w.mu.Lock()
			pid := w.byFD[fd]
			w.mu.Unlock()
			w.wake(pid)
		}
	}
}

func (w *pidfdWatcher) watch(pid int) error {
	fd, err := pidfdOpen(pid)
	if err != nil {
		return err
	}
	// One-shot: an exited process's pidfd stays readable until unwatched.
	ev := unix.EpollEvent{Events: unix.EPOLLIN | unix.EPOLLONESHOT, Fd: int32(fd)}
	if err := unix.EpollCtl(w.ep, unix.EPOLL_CTL_ADD, fd, &ev); err != nil {
		unix.Close(fd)
		return err
	}
	w.mu.Lock()
	if old, ok := w.fds[pid]; ok {
		delete(w.byFD, old)
		unix.Close(old)
	}
	w.fds[pid] = fd
	w.byFD[fd] = pid
	w.mu.Unlock()
	return nil
}

func (w *pidfdWatcher) unwatch(pid int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if fd, ok := w.fds[pid]; ok {
		delete(w.byFD, fd)
		unix.Close(fd) // closing removes it from the epoll set
		delete(w.fds, pid)
	}
}

func (w *pidfdWatcher) close() {
	w.mu.Lock()
	for pid, fd := range w.fds {
		delete(w.byFD, fd)
		unix.Close(fd)
		delete(w.fds, pid)
	}
	w.mu.Unlock()
	one := []byte{1, 0, 0, 0, 0, 0, 0, 0}
	_, _ = unix.Write(w.stop, one)
}
