package main

import (
	"sync"
	"time"
)

// Reading a mount's free space blocks for as long as the mount hangs (a dead
// NFS or SMB server), and the service asks with its lock held. mountProbe
// reads on goroutines instead and answers from its last reading.

const (
	MountReuse   = 2 * time.Second  // a reading this fresh is used as is
	MountOfReuse = 30 * time.Second // mount-point lookups rarely change
	MountStale   = 30 * time.Second // older than this, a mount that does not answer counts as unreadable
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
		timer := time.NewTimer(MountTimeout)
		select {
		case <-busy:
			timer.Stop()
		case <-timer.C:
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

type mountOfReading struct {
	mount string
	at    time.Time     // zero: none yet
	busy  chan struct{} // closed when the lookup under way ends; nil: none is
}

const maxMountOfInFlight = 32

type mountOfProbe struct {
	read     func(path string) string
	mu       sync.Mutex
	last     map[string]*mountOfReading
	inFlight int
}

func (p *mountOfProbe) lookup(path string) string {
	p.mu.Lock()
	r := p.last[path]
	if r == nil {
		if len(p.last) >= 512 {
			now := time.Now()
			for k, v := range p.last {
				if v.busy == nil && !v.at.IsZero() && now.Sub(v.at) >= MountOfReuse {
					delete(p.last, k)
				}
			}
			if len(p.last) >= 512 {
				for k, v := range p.last {
					if v.busy == nil {
						delete(p.last, k)
						if len(p.last) < 512 {
							break
						}
					}
				}
			}
		}
		if p.inFlight >= maxMountOfInFlight || len(p.last) >= 512 {
			p.mu.Unlock()
			return ""
		}
		r = &mountOfReading{}
		p.last[path] = r
	}
	if r.busy == nil && (r.at.IsZero() || time.Since(r.at) >= MountOfReuse) {
		if p.inFlight >= maxMountOfInFlight {
			var mount string
			if !r.at.IsZero() && time.Since(r.at) < MountStale {
				mount = r.mount
			}
			p.mu.Unlock()
			return mount
		}
		done := make(chan struct{})
		r.busy = done
		p.inFlight++
		go func() {
			m := p.read(path)
			p.mu.Lock()
			r.mount, r.at, r.busy = m, time.Now(), nil
			p.inFlight--
			p.mu.Unlock()
			close(done)
		}()
	}
	first, busy := r.at.IsZero(), r.busy
	p.mu.Unlock()
	if first && busy != nil {
		timer := time.NewTimer(MountTimeout)
		select {
		case <-busy:
			timer.Stop()
		case <-timer.C:
			// Answer "" from now on without waiting or spawning more goroutines,
			// until the in-flight probe returns.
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
		return ""
	}
	return r.mount
}

// boundedMountOf is mountOf with single-flight probing, TTL caching, and a
// time limit: "" when the path hangs (without leaking goroutines).
func boundedMountOf(mountOf func(string) string) func(string) string {
	p := &mountOfProbe{read: mountOf, last: map[string]*mountOfReading{}}
	return p.lookup
}
