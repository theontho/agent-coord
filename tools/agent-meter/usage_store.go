package meter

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

	"github.com/klauspost/compress/zstd"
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
	needsNorm := false
	for k, b := range buckets {
		if b == nil || b.Model == "" || b.Repo == "" {
			needsNorm = true
			break
		}
		prov := b.Provider
		if prov == "" {
			prefix := strconv.FormatInt(b.TS, 10) + "|" + b.Kind + "|"
			suffix := "|" + b.Model + "|" + b.Repo
			if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, suffix) && len(k) > len(prefix)+len(suffix) {
				mid := k[len(prefix) : len(k)-len(suffix)]
				if !strings.Contains(mid, "|") {
					needsNorm = true
					break
				}
			}
		} else if normalizeProvider(prov) != prov {
			needsNorm = true
			break
		}
		if b.Kind != "pi" && b.Kind != "opencode" && b.Kind != "dsh" {
			if providerFor(b.Kind, prov, b.Model) != prov {
				needsNorm = true
				break
			}
		}
		if bucketKeyWithProvider(b.TS, b.Kind, prov, b.Model, b.Repo) != k {
			needsNorm = true
			break
		}
	}
	if !needsNorm {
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
		if cp.Kind != "pi" && cp.Kind != "opencode" && cp.Kind != "dsh" {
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

const (
	// usageColdAgeSec moves immutable 15-minute buckets older than 48h into a
	// separate zstd-compressed file so hot scans don't rewrite years of history.
	usageColdAgeSec = 48 * 3600
	// usageColdRollIntervalSec rolls the cold boundary forward at most every 6h.
	usageColdRollIntervalSec = 6 * 3600
)

type usageColdState struct {
	Version int                     `json:"version"`
	Buckets map[string]*UsageBucket `json:"buckets"`
}

func usageColdPathForState(statePath string) string {
	if statePath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(statePath), "usage-cold.json.zst")
}

func encodeUsageColdState(buckets map[string]*UsageBucket) ([]byte, error) {
	if buckets == nil {
		buckets = map[string]*UsageBucket{}
	}
	raw, err := json.Marshal(usageColdState{
		Version: usageStateVersion,
		Buckets: buckets,
	})
	if err != nil {
		return nil, err
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer enc.Close()
	return enc.EncodeAll(raw, nil), nil
}

func readUsageColdState(coldPath string) (*usageColdState, os.FileInfo, error) {
	if coldPath == "" {
		return nil, nil, nil
	}
	info, err := os.Stat(coldPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	compressed, err := os.ReadFile(coldPath)
	if err != nil {
		return nil, info, err
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, info, err
	}
	defer dec.Close()
	data, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		return nil, info, err
	}
	var head struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, info, err
	}
	if head.Version > usageStateVersion {
		return nil, info, errUsageNewer
	}
	if head.Version != usageStateVersion {
		return nil, info, usageVersionError(head.Version)
	}
	var cold usageColdState
	if err := json.Unmarshal(data, &cold); err != nil {
		return nil, info, err
	}
	if cold.Buckets == nil {
		cold.Buckets = map[string]*UsageBucket{}
	}
	return &cold, info, nil
}

// readUsageState reads path (merging cold compressed buckets if present). A
// missing file gives an empty state and nil info.
func readUsageState(path string) (*UsageState, os.FileInfo, error) {
	st, info, _, err := readUsageStateNormalized(path)
	return st, info, err
}

func readUsageHotState(path string) (*UsageState, os.FileInfo, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return emptyUsageState(), nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	// The version first: another version's fields may not decode at all.
	var head struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, info, err
	}
	if head.Version > usageStateVersion {
		return nil, info, errUsageNewer
	}
	if head.Version != usageStateVersion {
		return nil, info, usageVersionError(head.Version)
	}
	st := emptyUsageState()
	if err := json.Unmarshal(data, st); err != nil {
		return nil, info, err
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
	return st, info, nil
}

func mergeColdBuckets(st *UsageState, cold *usageColdState) int64 {
	if st == nil || cold == nil || len(cold.Buckets) == 0 {
		return 0
	}
	var maxTS int64
	for k, b := range cold.Buckets {
		if b == nil {
			continue
		}
		if b.TS > maxTS {
			maxTS = b.TS
		}
		// Hot usage.json wins on exact key collision if a crash happened between writes.
		if st.Buckets[k] == nil {
			st.Buckets[k] = b
		}
	}
	return maxTS
}

func readUsageStateNormalized(path string) (*UsageState, os.FileInfo, bool, error) {
	st, info, err := readUsageHotState(path)
	if err != nil {
		return nil, info, false, err
	}
	cold, _, coldErr := readUsageColdState(usageColdPathForState(path))
	if coldErr != nil {
		return nil, info, false, coldErr
	}
	mergeColdBuckets(st, cold)
	var normalized bool
	st.Buckets, normalized = normalizeUsageBuckets(st.Buckets)
	return st, info, normalized, nil
}

func moveAsideUsageFile(path string, err error) (aside string, keepReadOnly bool) {
	if errors.Is(err, errUsageNewer) {
		return "", true
	}
	aside = fmt.Sprintf("%s.bad-%d", path, time.Now().Unix())
	var old usageVersionError
	if errors.As(err, &old) {
		aside = fmt.Sprintf("%s.v%d", path, int(old))
	}
	if _, serr := os.Lstat(aside); serr == nil {
		aside = fmt.Sprintf("%s-%d", aside, time.Now().UnixNano())
	}
	if rerr := os.Rename(path, aside); rerr != nil {
		return "", false
	}
	return aside, false
}

// loadUsageFileFull reads usage.json and usage-cold.json.zst for a tracker
// that will save to path. A damaged or older file is moved aside; writable is
// false when the file has to be left alone.
func loadUsageFileFull(path string) (st *UsageState, info, coldInfo os.FileInfo, coldCutoff int64, writable, normalized bool) {
	st, info, err := readUsageHotState(path)
	coldPath := usageColdPathForState(path)
	if err != nil {
		if info == nil || errors.Is(err, errUsageNewer) {
			warnf("usage totals in %s are not being saved: %v", path, err)
			return nil, nil, nil, 0, false, false
		}
		aside, _ := moveAsideUsageFile(path, err)
		if aside == "" {
			warnf("usage totals in %s can't be read (%v) or moved aside; not saving", path, err)
			return nil, nil, nil, 0, false, false
		}
		if coldPath != "" {
			if _, serr := os.Stat(coldPath); serr == nil {
				_, _ = moveAsideUsageFile(coldPath, err)
			}
		}
		warnf("usage totals in %s can't be read (%v); kept as %s and counted again from the agents' logs", path, err, aside)
		return nil, nil, nil, 0, true, false
	}
	cold, coldInfo, coldErr := readUsageColdState(coldPath)
	if coldErr != nil {
		if coldInfo == nil || errors.Is(coldErr, errUsageNewer) {
			warnf("usage totals in %s are not being saved: %v", coldPath, coldErr)
			return nil, nil, nil, 0, false, false
		}
		aside, _ := moveAsideUsageFile(coldPath, coldErr)
		if aside == "" {
			warnf("cold usage totals in %s can't be read (%v) or moved aside; not saving", coldPath, coldErr)
			return nil, nil, nil, 0, false, false
		}
		warnf("cold usage totals in %s can't be read (%v); kept as %s", coldPath, coldErr, aside)
		cold = nil
		coldInfo = nil
	}
	coldMaxTS := mergeColdBuckets(st, cold)
	if coldInfo != nil && coldMaxTS > 0 {
		coldCutoff = coldMaxTS + usageBucketSec
	}
	st.Buckets, normalized = normalizeUsageBuckets(st.Buckets)
	return st, info, coldInfo, coldCutoff, true, normalized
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
	st, info, coldInfo, coldCutoff, writable, normalized := loadUsageFileFull(u.opts.StatePath)
	if st == nil {
		st = emptyUsageState()
	}
	u.state = st
	u.fileInfo = info
	u.coldFileInfo = coldInfo
	u.coldCutoff = coldCutoff
	u.readOnly = !writable
	if normalized {
		u.dirty = true
		u.coldDirty = true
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
	path, known, knownCold, readOnly := u.opts.StatePath, u.fileInfo, u.coldFileInfo, u.readOnly
	u.mu.Unlock()
	coldPath := usageColdPathForState(path)
	info, err := os.Stat(path)
	coldInfo, coldErr := os.Stat(coldPath)
	coldMissing := coldPath == "" || errors.Is(coldErr, fs.ErrNotExist)
	if coldErr != nil && !coldMissing {
		coldInfo = nil
	}
	if err != nil && errors.Is(err, fs.ErrNotExist) && coldMissing {
		// Never saved, or deleted under us: what is in memory is all there is.
		u.mu.Lock()
		u.fileInfo, u.coldFileInfo, u.coldCutoff, u.readOnly = nil, nil, 0, false
		u.dirty = u.dirty || known != nil || knownCold != nil
		u.coldDirty = u.coldDirty || knownCold != nil
		u.mu.Unlock()
		return
	}
	if err == nil && !readOnly && sameUsageFile(info, known) && (coldErr == nil || coldMissing) && sameUsageFile(coldInfo, knownCold) {
		return
	}
	st, info, coldInfo, coldCutoff, writable, normalized := loadUsageFileFull(path)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.fileInfo, u.coldFileInfo, u.coldCutoff, u.readOnly = info, coldInfo, coldCutoff, !writable
	if st != nil {
		u.state = st
		u.dirty = normalized
		u.coldDirty = normalized
	} else if writable {
		u.dirty = true // save the state in memory in place of the unreadable file
		if u.coldCutoff > 0 {
			u.coldDirty = true
		}
	}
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
