//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// jobserver serves one lease's tokens through a FIFO.
type jobserver struct {
	dir, fifo string
	fd        int // O_RDWR: the FIFO never reports EOF to readers while it is open

	mu      sync.Mutex
	account jobserverAccount
	closed  bool
	stop    chan struct{}
	done    sync.WaitGroup
}

// startJobserver makes the FIFO (mode 0600) in a private directory and
// writes the tokens for a lease of cores.
func startJobserver(privateTmp string, cores float64) (*jobserver, error) {
	dir, err := jobserverDir(privateTmp)
	if err != nil {
		return nil, err
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	fd, err := syscall.Open(fifo, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	j := &jobserver{dir: dir, fifo: fifo, fd: fd, stop: make(chan struct{})}
	j.Resize(cores)
	j.done.Add(1)
	go j.reclaim()
	return j, nil
}

// Path is the FIFO, for --jobserver-auth=fifo:PATH.
func (j *jobserver) Path() string { return j.fifo }

// Resize sets the tokens for a new grant: growth writes more at once;
// shrink withholds tokens as clients return them (a token a client holds
// cannot be taken back, so the count converges as jobs finish).
func (j *jobserver) Resize(cores float64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return
	}
	if n := j.account.resize(jobserverTokens(cores)); n > 0 {
		j.write(n)
	}
}

// write puts n tokens in the FIFO (it holds far more than a lease has).
func (j *jobserver) write(n int) {
	buf := make([]byte, n)
	for i := range buf {
		buf[i] = '+'
	}
	for len(buf) > 0 {
		w, err := syscall.Write(j.fd, buf)
		if w > 0 {
			buf = buf[w:]
		}
		if err != nil && !errors.Is(err, syscall.EINTR) {
			// A full FIFO: count what did not fit as never issued.
			j.account.circulating -= len(buf)
			return
		}
	}
}

// reclaim reads back tokens owed after a shrink.
func (j *jobserver) reclaim() {
	defer j.done.Done()
	ticker := time.NewTicker(jobserverPoll)
	defer ticker.Stop()
	buf := make([]byte, 64)
	for {
		select {
		case <-j.stop:
			return
		case <-ticker.C:
		}
		j.mu.Lock()
		if owed := j.account.owed; owed > 0 {
			n, _ := syscall.Read(j.fd, buf[:min(owed, len(buf))])
			if n > 0 {
				j.account.withheld(n)
			}
		}
		j.mu.Unlock()
	}
}

// Follow resizes from the lease file (rewritten on each elastic grant
// change) until Close.
func (j *jobserver) Follow(leaseFile string) {
	j.done.Add(1)
	go func() {
		defer j.done.Done()
		last := 0.0
		for {
			select {
			case <-j.stop:
				return
			case <-time.After(jobserverPoll):
			}
			if cores, ok := leaseFileCores(leaseFile); ok && cores != last {
				last = cores
				j.Resize(cores)
			}
		}
	}()
}

// Close removes the FIFO and its directory. Tokens clients still hold or
// leaked (a client killed with them) end with it.
func (j *jobserver) Close() {
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return
	}
	j.closed = true
	close(j.stop)
	j.mu.Unlock()
	j.done.Wait()
	_ = syscall.Close(j.fd)
	_ = os.RemoveAll(j.dir)
}

// state is the account, for tests.
func (j *jobserver) state() jobserverAccount {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.account
}

const jobserverSupported = true

// leaseFileCores is line 1 of a lease file: the cores to use now.
func leaseFileCores(path string) (float64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	line, _, _ := strings.Cut(string(data), "\n")
	cores, err := strconv.ParseFloat(strings.TrimSpace(line), 64)
	return cores, err == nil && cores > 0
}

// jobserverDir is where the FIFO goes: inside the private TMPDIR when there
// is one (the service removes it with the lease, even if this client is
// killed), else a new directory in the usual temp directory.
func jobserverDir(privateTmp string) (string, error) {
	if privateTmp != "" {
		dir := privateTmp + string(os.PathSeparator) + JobserverDirName
		if err := os.Mkdir(dir, 0o700); err == nil {
			return dir, nil
		}
	}
	return os.MkdirTemp("", "agent-coord-jobserver-")
}
