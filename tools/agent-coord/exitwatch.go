package main

// Instant holder-death detection. The service watches the PID of every
// lease, queued request and PID-bound lock with the kernel (Linux pidfd +
// epoll, macOS kqueue NOTE_EXIT, Windows process handles) and prunes the
// moment one exits, instead of at the next tick. The periodic check in
// prune stays as the fallback (a PID that cannot be watched, a watcher that
// failed to start).

// exitWatcher calls its wake function when a watched process exits.
type exitWatcher interface {
	watch(pid int) error // an error: rely on the periodic check
	unwatch(pid int)
	close()
}

// watchExits starts the exit watcher (where the OS has one) and prunes on
// each exit until done is closed.
func (c *Coordinator) watchExits(done <-chan struct{}) {
	wake := make(chan struct{}, 1)
	w := newExitWatcher(func(pid int) {
		c.notePIDExited(pid)
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	if w == nil {
		return
	}
	c.mu.Lock()
	c.exits, c.exitWatched = w, map[int]string{}
	c.syncExitWatches()
	c.mu.Unlock()
	go func() {
		for {
			select {
			case <-done:
				c.mu.Lock()
				c.exits, c.exitWatched = nil, nil
				c.mu.Unlock()
				w.close()
				return
			case <-wake:
				c.onExit()
			}
		}
	}()
}

// onExit prunes after a watched process exited, and admits what that freed.
func (c *Coordinator) onExit() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prune() {
		c.admit()
		c.recordAdmitState()
		c.save()
	}
	c.syncExitWatches()
}

// syncExitWatches watches exactly the holders' PIDs (caller holds c.mu).
func (c *Coordinator) syncExitWatches() {
	if c.exits == nil {
		return
	}
	want := map[int]string{}
	for _, x := range append(append([]*Lease{}, c.State.Leases...), c.State.Queue...) {
		if x.PID > 1 && x.MissingSince == nil {
			want[x.PID] = x.PIDStart
		}
	}
	for _, name := range c.plainLockNames() {
		for _, l := range c.plainLocks(name) {
			if l.PID != nil && *l.PID > 1 {
				want[*l.PID] = l.PIDStart
			}
		}
	}
	for _, w := range c.State.Watchers {
		if w.PID > 1 {
			want[w.PID] = w.Start
		}
		if w.OwnerPID > 1 {
			want[w.OwnerPID] = w.OwnerStart
		}
	}
	for pid, start := range c.exitWatched {
		if s, ok := want[pid]; !ok || s != start {
			c.exits.unwatch(pid)
			delete(c.exitWatched, pid)
			delete(c.aliveAt, pid)
		}
	}
	gone := false
	for pid, start := range want {
		if _, ok := c.exitWatched[pid]; ok {
			continue
		}
		if c.exits.watch(pid) != nil {
			continue
		}
		c.exitWatched[pid] = start
		delete(c.aliveAt, pid)
		// The watch pins whatever process has the PID now: if that is
		// not the holder, the holder is already gone.
		gone = gone || !c.holderAlive(pid, start)
	}
	if gone && c.prune() {
		c.admit()
		c.save()
		c.syncExitWatches()
	}
}
