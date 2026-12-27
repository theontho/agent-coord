package main

import (
	"sync"
	"time"
)

// Reading a mount's free space blocks for as long as the mount hangs (a dead
// NFS or SMB server), and the service asks with its lock held. mountProbe
// reads on goroutines instead and answers from its last reading.

const (
	MountReuse = 2 * time.Second  // a reading this fresh is used as is
	MountStale = 30 * time.Second // older than this, a mount that does not answer counts as unreadable
)

// MountTimeout is how long the first reading of a mount is waited for (var so tests can shorten it).
var MountTimeout = time.Second

type mountProbe struct {
	read func(mount string) int64
	mu   sync.Mutex
	last map[string]*mountReading
}

type mountReading struct {
	free int64
	at   time.Time     // zero: none yet
	busy chan struct{} // closed when the reading under way ends; nil: none is
}

func newMountProbe(read func(string) int64) *mountProbe {
	return &mountProbe{read: read, last: map[string]*mountReading{}}
}

// free is the mount's free bytes, 0 when it cannot be read (as diskFree).
func (p *mountProbe) free(mount string) int64 {
	p.mu.Lock()
	r := p.last[mount]
	if r == nil {
		r = &mountReading{}
		p.last[mount] = r
	}
	if r.busy == nil && (r.at.IsZero() || time.Since(r.at) >= MountReuse) {
		done := make(chan struct{})
		r.busy = done
		go func() {
			v := p.read(mount)
			p.mu.Lock()
			r.free, r.at, r.busy = v, time.Now(), nil
			p.mu.Unlock()
			close(done)
		}()
	}
	first, busy := r.at.IsZero(), r.busy
	p.mu.Unlock()
	if first && busy != nil {
		select {
		case <-busy:
		case <-time.After(MountTimeout):
			// Answer "unreadable" from now on without waiting, until it responds.
			p.mu.Lock()
			if r.at.IsZero() {
				r.at = time.Now().Add(-MountStale)
			}
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.at.IsZero() || (r.busy != nil && time.Since(r.at) >= MountStale) {
		return 0
	}
	return r.free
}

// boundedMountOf is mountOf with a time limit: "" when the path hangs.
func boundedMountOf(mountOf func(string) string) func(string) string {
	return func(path string) string {
		out := make(chan string, 1)
		go func() { out <- mountOf(path) }()
		select {
		case mount := <-out:
			return mount
		case <-time.After(MountTimeout):
			return ""
		}
	}
}
