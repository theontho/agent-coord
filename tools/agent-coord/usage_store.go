package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Reading and replacing usage.json. Logs get deleted, so the file can hold
// counts that no rescan brings back: it is never overwritten unless it was
// read, and one that can't be used is kept under another name.

// usageLockWait is how long a scan waits for another process's scan.
var usageLockWait = 30 * time.Second

var errUsageNewer = errors.New("written by a newer agent-coord")

type usageVersionError int

func (e usageVersionError) Error() string { return fmt.Sprintf("format version %d", int(e)) }

// normalizeUsageBuckets canonicalizes bucket provider fields and map keys,
// recovering stripped providers from 5-part keys and merging any duplicate
// legacy/providered keys for the same (TS, Kind, Provider, Model, Repo).
func normalizeUsageBuckets(buckets map[string]*UsageBucket) (map[string]*UsageBucket, bool) {
	if len(buckets) == 0 {
		return buckets, false
	}
	keys := make([]string, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]*UsageBucket, len(buckets))
	changed := false
	for _, k := range keys {
		b := buckets[k]
		if b == nil {
			changed = true
			continue
		}
		cp := *b
		if b.Usage.Cost != nil {
			c := *b.Usage.Cost
			cp.Usage.Cost = &c
		}
		if cp.Model == "" {
			cp.Model = "unknown"
			changed = true
		}
		if cp.Repo == "" {
			cp.Repo = "unknown"
			changed = true
		}
		if cp.Provider == "" {
			prefix := strconv.FormatInt(cp.TS, 10) + "|" + cp.Kind + "|"
			suffix := "|" + cp.Model + "|" + cp.Repo
			if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, suffix) && len(k) > len(prefix)+len(suffix) {
				mid := k[len(prefix) : len(k)-len(suffix)]
				if !strings.Contains(mid, "|") {
					cp.Provider = normalizeProvider(mid)
				}
			}
		} else {
			norm := normalizeProvider(cp.Provider)
			if norm != cp.Provider {
				cp.Provider = norm
				changed = true
			}
		}
		if cp.Kind != "pi" && cp.Kind != "opencode" {
			p := providerFor(cp.Kind, cp.Provider, cp.Model)
			if p != cp.Provider {
				cp.Provider = p
				changed = true
			}
		}
		canonKey := bucketKeyWithProvider(cp.TS, cp.Kind, cp.Provider, cp.Model, cp.Repo)
		if canonKey != k || cp.Provider != b.Provider {
			changed = true
		}
		if existing := out[canonKey]; existing != nil {
			existing.Usage.Add(cp.Usage)
			changed = true
		} else {
			out[canonKey] = &cp
		}
	}
	return out, changed
}

// readUsageState reads path. A missing file gives an empty state and nil info.
func readUsageState(path string) (*UsageState, os.FileInfo, error) {
	st, info, _, err := readUsageStateNormalized(path)
	return st, info, err
}

func readUsageStateNormalized(path string) (*UsageState, os.FileInfo, bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return emptyUsageState(), nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, false, err
	}
	// The version first: another version's fields may not decode at all.
	var head struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, info, false, err
	}
	if head.Version > usageStateVersion {
		return nil, info, false, errUsageNewer
	}
	if head.Version != usageStateVersion {
		return nil, info, false, usageVersionError(head.Version)
	}
	st := emptyUsageState()
	if err := json.Unmarshal(data, st); err != nil {
		return nil, info, false, err
	}
	empty := emptyUsageState()
	if st.Files == nil {
		st.Files = empty.Files
	}
	if st.Seen.Keys == nil {
		st.Seen = empty.Seen
	}
	if st.OpenCode == nil {
		st.OpenCode = empty.OpenCode
	}
	if st.Buckets == nil {
		st.Buckets = empty.Buckets
	}
	if st.Limits == nil {
		st.Limits = empty.Limits
	}
	var normalized bool
	st.Buckets, normalized = normalizeUsageBuckets(st.Buckets)
	return st, info, normalized, nil
}

// loadUsageFile is readUsageState for a tracker that will save to path. A
// damaged or older file is moved aside; then the state is nil and writable
// true. writable is false when the file has to be left alone.
func loadUsageFile(path string) (st *UsageState, info os.FileInfo, writable bool) {
	st, info, writable, _ = loadUsageFileNormalized(path)
	return st, info, writable
}

func loadUsageFileNormalized(path string) (st *UsageState, info os.FileInfo, writable, normalized bool) {
	st, info, normalized, err := readUsageStateNormalized(path)
	if err == nil {
		return st, info, true, normalized
	}
	if info == nil || errors.Is(err, errUsageNewer) {
		warnf("usage totals in %s are not being saved: %v", path, err)
		return nil, nil, false, false
	}
	aside := fmt.Sprintf("%s.bad-%d", path, time.Now().Unix())
	var old usageVersionError
	if errors.As(err, &old) {
		aside = fmt.Sprintf("%s.v%d", path, int(old))
	}
	if _, serr := os.Lstat(aside); serr == nil {
		aside = fmt.Sprintf("%s-%d", aside, time.Now().UnixNano())
	}
	if rerr := os.Rename(path, aside); rerr != nil {
		warnf("usage totals in %s can't be read (%v) or moved aside (%v); not saving", path, err, rerr)
		return nil, nil, false, false
	}
	warnf("usage totals in %s can't be read (%v); kept as %s and counted again from the agents' logs", path, err, aside)
	return nil, nil, true, false
}

func sameUsageFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func (u *UsageTracker) ensureLoaded() {
	if u.loaded {
		return
	}
	u.loaded = true
	st, info, writable, normalized := loadUsageFileNormalized(u.opts.StatePath)
	if st == nil {
		st = emptyUsageState()
	}
	u.state, u.fileInfo, u.readOnly = st, info, !writable
	if normalized {
		u.dirty = true
	}
	u.refreshPricesLocked()
}

// syncWithFile picks up what another process saved since this tracker last
// read or wrote the file, and tries again after a failed read. Counts not
// saved yet are dropped with their offsets, so the scan that follows reads
// them again. Caller holds scanMu and the file lock.
func (u *UsageTracker) syncWithFile() {
	u.mu.Lock()
	if !u.loaded {
		u.ensureLoaded()
		u.mu.Unlock()
		return
	}
	path, known, readOnly := u.opts.StatePath, u.fileInfo, u.readOnly
	u.mu.Unlock()
	info, err := os.Stat(path)
	if err != nil && errors.Is(err, fs.ErrNotExist) {
		// Never saved, or deleted under us: what is in memory is all there is.
		u.mu.Lock()
		u.fileInfo, u.readOnly = nil, false
		u.dirty = u.dirty || known != nil
		u.mu.Unlock()
		return
	}
	if err == nil && !readOnly && sameUsageFile(info, known) {
		return
	}
	st, info, writable, normalized := loadUsageFileNormalized(path)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.fileInfo, u.readOnly = info, !writable
	if st != nil {
		u.state = st
		u.dirty = normalized
	} else if writable {
		u.dirty = true // save the state in memory in place of the unreadable file
	}
}

// saveState writes the file and remembers it as this tracker's own.
func (u *UsageTracker) saveState(path string, data []byte) error {
	if err := writeUsageStateAtomic(path, data); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	u.mu.Lock()
	u.fileInfo = info
	u.mu.Unlock()
	return nil
}

// lockUsageFile keeps other processes from scanning into the same usage.json.
// It returns false if another one still holds the lock after usageLockWait.
// Where files can't be locked, scans go on without.
func lockUsageFile(path string) (unlock func(), ok bool) {
	if path == "" {
		return func() {}, true
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return func() {}, true
	}
	deadline := time.Now().Add(usageLockWait)
	for {
		held, err := tryLockFile(f)
		if err == nil {
			return func() { _ = f.Close() }, true
		}
		if !held {
			_ = f.Close()
			return func() {}, true
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return func() {}, false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
