package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Reading state.json, and what happens when it cannot be read. A bad file is
// moved aside (state.json.corrupt-TIME) rather than overwritten, and the last
// good copy (state.json.prev) is used instead. That copy is written, synced
// to disk, at most every StatePrevEvery; state.json itself is not synced,
// since a grant would then wait for the disk and a crash of the machine ends
// its jobs anyway.
//
// A recovered (or empty) state does not know every running job, so that start
// deletes nothing: the temp directories it finds are kept for a week, even
// those of leases that seem to have ended, and disk slots it would count as
// free are kept until released by hand.

const (
	// stateVersion is raised when an older service would misread the file.
	stateVersion = 1
	// StatePrevEvery is how old state.json.prev may be.
	StatePrevEvery = 60 * time.Second
	// StateRecoveredShow is how long the recovery alert stays up.
	StateRecoveredShow = 86400.0
	// recoveredIDGap clears lease IDs given out after the last history event.
	recoveredIDGap = 100
	// RecoveredTmpKeep is how long the temp directories found at a recovery
	// are kept; the first start after that deletes them.
	RecoveredTmpKeep = 7 * 86400.0
)

const (
	alertStateLost    = "state-recovered"
	alertStateUnsaved = "state-unsaved"
)

func decodeState(data []byte) (*State, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("empty file")
	}
	s := newState()
	if err := json.Unmarshal(data, s); err != nil {
		return nil, err
	}
	return s, nil
}

// loadState reads the state file into c.State, or recovers.
func (c *Coordinator) loadState() {
	c.State = newState()
	if c.memoryOnly {
		return
	}
	data, err := os.ReadFile(c.stateFile)
	if os.IsNotExist(err) {
		return
	}
	var loaded *State
	if err == nil {
		loaded, err = decodeState(data)
	}
	if err == nil {
		if loaded.Version > stateVersion {
			// Written by a newer service: what this one does not know is lost
			// at its next save, so leave a copy.
			c.stderr("agent-coord: %s has version %d, newer than this service's %d; kept a copy at %s",
				c.stateFile, loaded.Version, stateVersion, c.setAside(data))
		}
		c.useState(loaded)
		c.writePrev(data)
		return
	}
	detail := fmt.Sprintf("%s could not be read (%v)", c.stateFile, err)
	if aside := c.setAside(nil); aside != "" {
		detail += "; kept as " + filepath.Base(aside)
	}
	if prev, prevErr := os.ReadFile(c.prevPath()); prevErr == nil {
		if loaded, prevErr = decodeState(prev); prevErr == nil {
			c.useState(loaded)
			detail += "; recovered from " + filepath.Base(c.prevPath())
		}
	}
	if loaded == nil {
		detail += "; started empty, so jobs already running are not counted"
	}
	c.stderr("agent-coord: %s", detail)
	c.recovered = &recoveredState{at: c.now(), detail: detail}
	// Never hand out an ID or lock generation again.
	c.State.Next = max(c.State.Next, lastLeaseNumber(c.historyFile)) + recoveredIDGap
	c.State.GenFloor = time.Now().Unix()
}

type recoveredState struct {
	at     float64
	detail string
}

func (c *Coordinator) useState(s *State) {
	c.State = s
	c.normalize()
	c.restorePeaks()
}

func (c *Coordinator) prevPath() string { return c.stateFile + ".prev" }

// setAside keeps the current state file under another name: data's copy, or
// (nil) the file itself, moved. It returns the new path, "" if that failed.
func (c *Coordinator) setAside(data []byte) string {
	path := c.stateFile + ".corrupt-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	var err error
	if data != nil {
		path = c.stateFile + ".newer"
		err = atomicWriteFile(path, data, 0o600)
	} else {
		err = os.Rename(c.stateFile, path)
	}
	if err != nil {
		c.stderr("agent-coord: state: %v", err)
		return ""
	}
	return path
}

// writePrev saves data as the last good state, synced.
func (c *Coordinator) writePrev(data []byte) {
	if err := atomicWriteFile(c.prevPath(), data, 0o600); err != nil {
		c.stderr("agent-coord: state: %v", err)
	}
}

// refreshPrev saves a state just written as the last good one when the one
// on disk is StatePrevEvery old; in the service without waiting for the disk.
func (c *Coordinator) refreshPrev(data []byte) {
	now := time.Now().UnixNano()
	last := c.prevAt.Load()
	if now-last < int64(StatePrevEvery) || !c.prevAt.CompareAndSwap(last, now) {
		return
	}
	if c.resizeAsync {
		go c.writePrev(data)
	} else {
		c.writePrev(data)
	}
}

// keepTmpAfterRecovery protects every lease temp directory there is.
func (c *Coordinator) keepTmpAfterRecovery() {
	if !ownedDir(c.tmpRoot) {
		return
	}
	entries, err := os.ReadDir(c.tmpRoot)
	if err != nil {
		return
	}
	for _, e := range entries {
		if leaseIDPattern.MatchString(e.Name()) {
			if c.State.KeepTmp == nil {
				c.State.KeepTmp = map[string]float64{}
			}
			c.State.KeepTmp[e.Name()] = c.now() + RecoveredTmpKeep
		}
	}
}

// keepSlotsAfterRecovery keeps the data of every disk slot no known lease
// holds: a job the lost state knew about may still be writing there.
func (c *Coordinator) keepSlotsAfterRecovery() {
	if c.State.DiskPool == nil {
		return
	}
	live := map[string]bool{}
	for _, x := range c.State.Leases {
		live[x.ID] = true
	}
	for _, s := range c.State.DiskPool.Slots {
		if s.State != "kept" && !(s.State == "held" && live[s.Lease]) {
			s.State, s.Lease, s.Agent, s.Since, s.KeptAt = "kept", "", "state-recovery", 0, c.now()
		}
	}
}

// stateAlerts raises an alert after a recovery, and while the state cannot
// be written (grants since the last good write would be lost in a restart).
func (c *Coordinator) stateAlerts(raise func(*Alert, string), still func(kind, subject string) bool) {
	now := c.now()
	if r := c.recovered; r != nil && now-r.at < StateRecoveredShow && !still(alertStateLost, "host") {
		raise(&Alert{Kind: alertStateLost, Subject: "host", Since: r.at, Detail: r.detail}, "")
	}
	if why := c.stateErr.Load(); why != nil && *why != "" && !still(alertStateUnsaved, "host") {
		raise(&Alert{Kind: alertStateUnsaved, Subject: "host", Since: now,
			Detail: "the service cannot save its state (" + *why + "); a restart would lose what changed since"}, "")
	}
}

// lastLeaseTailBytes is the tail chunk scanned first by lastLeaseNumber on
// uncompressed history logs before falling back to a full scan.
const lastLeaseTailBytes = 64 << 10

var idFieldToken = []byte(`"id"`)

func leaseNumberFromLine(line []byte) int {
	if len(line) == 0 || !bytes.Contains(line, idFieldToken) {
		return 0
	}
	var e struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(line, &e) == nil && leaseIDPattern.MatchString(e.ID) {
		if n, err := strconv.Atoi(e.ID[1:]); err == nil {
			return n
		}
	}
	return 0
}

func maxLeaseNumberInLines(buf []byte) int {
	top := 0
	end := len(buf)
	for end > 0 {
		start := bytes.LastIndexByte(buf[:end], '\n') + 1
		if n := leaseNumberFromLine(buf[start:end]); n > top {
			top = n
		}
		if start == 0 {
			break
		}
		end = start - 1
	}
	return top
}

// lastLeaseNumber is the largest lease number in the newest history file.
func lastLeaseNumber(path string) int {
	top := 0
	files := historyFiles(path)
	for _, name := range lastN(files, 1) {
		if !strings.HasSuffix(name, ".zst") && !strings.HasSuffix(name, ".zstd") && !strings.HasSuffix(name, ".gz") {
			if n, done := lastLeaseNumberTail(name); done {
				top = max(top, n)
				continue
			}
		}
		rc, err := openHistoryFile(name)
		if err != nil {
			continue
		}
		br := bufio.NewReaderSize(rc, 64<<10)
		for {
			line, err := br.ReadBytes('\n')
			if n := leaseNumberFromLine(line); n > top {
				top = n
			}
			if err != nil {
				break
			}
		}
		rc.Close()
	}
	return top
}

// lastLeaseNumberTail reads at most the last 64 KiB of an uncompressed file
// and scans backwards for the largest lease number. Returns (n, true) if a
// lease number was found or the entire file fit inside the tail chunk.
func lastLeaseNumberTail(name string) (int, bool) {
	f, err := os.Open(name)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return 0, false
	}
	size := st.Size()
	if size == 0 {
		return 0, true
	}
	full := size <= lastLeaseTailBytes
	readLen := size
	if !full {
		readLen = lastLeaseTailBytes
		if _, err := f.Seek(size-readLen, io.SeekStart); err != nil {
			return 0, false
		}
	}
	buf := make([]byte, readLen)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return 0, false
	}
	buf = buf[:n]
	if !full {
		// Drop the leading partial line when starting mid-file.
		if nl := bytes.IndexByte(buf, '\n'); nl >= 0 {
			buf = buf[nl+1:]
		} else {
			return 0, false
		}
	}
	top := maxLeaseNumberInLines(buf)
	if top > 0 || full {
		return top, true
	}
	return 0, false
}
