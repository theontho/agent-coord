package meter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	quotaHistoryFileName           = "quota-history.jsonl"
	quotaHistoryRetentionSec       = int64(90 * 86400) // 90 days
	quotaHistoryMaxBytes           = int64(4 * 1024 * 1024)
	quotaHistoryHeartbeatSec       = int64(900) // 15 minutes
	quotaHistoryPeerDupWindowSec   = int64(60)  // skip peer-borrowed @ duplicate within 60s of direct sample
	quotaHistoryMinDeltaPct        = 0.1
	quotaHistoryResetAdvanceSec    = int64(120)
	quotaHistoryDaemonInterval     = 10 * time.Minute
	quotaHistoryFetchTimeout       = 6 * time.Second
	quotaHistoryTailSidecarVersion = 1
	quotaHistorySeekMinBytes       = int64(64 * 1024)
	quotaHistorySeekMarginSec      = int64(86400)
)

// QuotaHistoryPoint is one persisted time-series sample of an account quota
// window. It intentionally contains zero credentials, tokens, or raw API output.
type QuotaHistoryPoint struct {
	TS           int64   `json:"ts"`
	Host         string  `json:"host,omitempty"`
	Provider     string  `json:"provider"`
	Account      string  `json:"account,omitempty"`
	Name         string  `json:"name,omitempty"`
	Plan         string  `json:"plan,omitempty"`
	Window       string  `json:"window"`
	RemainingPct float64 `json:"remaining_percent"`
	UsedPct      float64 `json:"used_percent"`
	ResetsAt     int64   `json:"resets_at,omitempty"`
	Unlimited    bool    `json:"unlimited,omitempty"`
	Source       string  `json:"source,omitempty"`
	Status       string  `json:"status,omitempty"`
}

// QuotaHistoryEvent describes an automatically detected quota transition on a
// single (Provider, Account/Name, Window) time series.
type QuotaHistoryEvent struct {
	TS           int64   `json:"ts"`
	PrevTS       int64   `json:"prev_ts"`
	Kind         string  `json:"kind"` // "rebound", "reset", "spike", "exhausted"
	DeltaPct     float64 `json:"delta_percent"`
	FromPct      float64 `json:"from_percent"`
	ToPct        float64 `json:"to_percent"`
	ResetsAt     int64   `json:"resets_at,omitempty"`
	PrevResetsAt int64   `json:"prev_resets_at,omitempty"`
	Host         string  `json:"host,omitempty"`
	Provider     string  `json:"provider,omitempty"`
	Account      string  `json:"account,omitempty"`
	Name         string  `json:"name,omitempty"`
	Window       string  `json:"window,omitempty"`
	Summary      string  `json:"summary"`
}

// QuotaHistoryQuery filters LoadQuotaHistory results.
type QuotaHistoryQuery struct {
	Provider string // comma-separated or single provider (case-insensitive)
	Account  string // matches Account or Name (case-insensitive)
	Name     string // optional explicit Name match (case-insensitive)
	Window   string // exact or case-insensitive window name (e.g. "Gemini Models/weekly")
	SinceTS  int64  // inclusive lower bound on TS (0 = all)
	UntilTS  int64  // optional inclusive upper bound on TS (0 = all)
}

// QuotaHistorySeries groups chronologically sorted samples and detected events
// for one (Provider, Account/Name, Window) curve.
type QuotaHistorySeries struct {
	Provider string              `json:"provider"`
	Account  string              `json:"account,omitempty"`
	Name     string              `json:"name,omitempty"`
	Plan     string              `json:"plan,omitempty"`
	Window   string              `json:"window"`
	Points   []QuotaHistoryPoint `json:"points"`
	Events   []QuotaHistoryEvent `json:"events,omitempty"`
}

// QuotaHistoryReport is returned by "agent-coord quota --history --json".
type QuotaHistoryReport struct {
	GeneratedAt int64                `json:"generated_at"`
	SinceTS     int64                `json:"since_ts"`
	SinceLabel  string               `json:"since_label,omitempty"`
	PointCount  int                  `json:"point_count"`
	EventCount  int                  `json:"event_count"`
	Points      []QuotaHistoryPoint  `json:"points"`
	Events      []QuotaHistoryEvent  `json:"events,omitempty"`
	Series      []QuotaHistorySeries `json:"series,omitempty"`
}

type quotaHistoryTailState struct {
	path         string
	size         int64
	modTimeNano  int64
	firstTS      int64
	lastMaxTS    int64
	ordered      bool
	lastBySeries map[string]QuotaHistoryPoint
	lastDirectTS map[string]int64
}

var (
	quotaHistoryMu   sync.Mutex
	quotaHistoryTail = map[string]*quotaHistoryTailState{}

	// fleetQuotaHistoryFn pulls quota history JSON from remote peers in parallel.
	// Replaceable in tests.
	fleetQuotaHistoryFn = defaultPullFleetQuotaHistory
)

func quotaHistoryPath(stateDir string) string {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		dir = filepath.Dir(quotaCachePath())
	}
	return filepath.Join(dir, quotaHistoryFileName)
}

func quotaHistoryWindowName(w QuotaWindow) string {
	name := strings.TrimSpace(w.Name)
	group := strings.TrimSpace(w.Group)
	if group != "" && name != "" {
		return group + "/" + name
	}
	if group != "" {
		return group
	}
	return name
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func looksLikeSecretToken(s string) bool {
	trimmed := strings.TrimSpace(s)
	low := strings.ToLower(trimmed)
	if low == "" {
		return false
	}
	// Detect standard base64url JWTs ("eyJ<header>.<payload>.<sig>") without
	// false-matching ordinary handles/hosts like "heyjoe@example.com" or "greyjoy".
	if idx := strings.Index(trimmed, "eyJ"); idx >= 0 && strings.Count(trimmed[idx:], ".") >= 2 {
		return true
	}
	for _, prefix := range []string{
		"bearer ", "sk-", "sk_", "ghp_", "gho_", "ghu_", "ghs_", "github_pat_",
		"xoxb-", "xoxp-", "ya29.", "ak-", "token=", "authorization:",
	} {
		if strings.Contains(low, prefix) {
			return true
		}
	}
	return false
}

func sanitizeQuotaHistoryField(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if s == "" || looksLikeSecretToken(s) {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if maxLen > 0 && len(out) > maxLen {
		out = truncateRunes(out, maxLen)
	}
	return out
}

func sanitizeQuotaHistorySource(src string) string {
	src = sanitizeQuotaHistoryField(src, 80)
	if src == "" {
		return ""
	}
	// Sources are short labels like "live", "cached", "oauth-api", "local-log",
	// "statusline", or "oauth-api@host". Reject anything with whitespace.
	if idx := strings.IndexAny(src, " \t"); idx >= 0 {
		src = src[:idx]
	}
	return src
}

func quotaHistoryAccountIdent(account, name string) string {
	return firstNonEmpty(strings.TrimSpace(account), strings.TrimSpace(name))
}

func quotaHistorySeriesKey(provider, name, account, plan, window string) string {
	return strings.ToLower(strings.TrimSpace(provider)) + "\x00" +
		strings.ToLower(strings.TrimSpace(name)) + "\x00" +
		strings.ToLower(strings.TrimSpace(account)) + "\x00" +
		strings.ToLower(strings.TrimSpace(plan)) + "\x00" +
		strings.ToLower(strings.TrimSpace(window))
}

func quotaHistoryEventSeriesKey(p QuotaHistoryPoint) string {
	ident := quotaHistoryAccountIdent(p.Account, p.Name)
	return strings.ToLower(strings.TrimSpace(p.Provider)) + "\x00" +
		strings.ToLower(ident) + "\x00" +
		strings.ToLower(strings.TrimSpace(p.Window))
}

func quotaHistoryDirectKey(provider, account, name, plan, window string) string {
	ident := quotaHistoryAccountIdent(account, name)
	return strings.ToLower(strings.TrimSpace(provider)) + "\x00" +
		strings.ToLower(ident) + "\x00" +
		strings.ToLower(strings.TrimSpace(plan)) + "\x00" +
		strings.ToLower(strings.TrimSpace(window))
}

// acquireQuotaHistoryFileLock serializes cross-process read/append/prune
// transactions on quota-history.jsonl using an exclusive sidecar lock file
// (portable across darwin, linux, and windows with zero CGO).
func acquireQuotaHistoryFileLock(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lockPath := path + ".lock"
	deadline := time.Now().Add(2 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, err
		}
		held, lockErr := tryLockFile(f)
		if lockErr != nil {
			_ = f.Close()
			if !held {
				return nil, lockErr
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("timeout acquiring quota history lock %s", lockPath)
			}
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if !windows {
			fi1, err1 := f.Stat()
			fi2, err2 := os.Stat(lockPath)
			if err1 != nil || err2 != nil || !os.SameFile(fi1, fi2) {
				_ = f.Close()
				if time.Now().After(deadline) {
					return nil, fmt.Errorf("timeout acquiring quota history lock %s", lockPath)
				}
				continue
			}
		}
		return func() {
			if !windows {
				_ = os.Remove(lockPath)
				_ = f.Close()
				return
			}
			_ = f.Close()
			_ = os.Remove(lockPath)
		}, nil
	}
}

type quotaHistoryTailSidecar struct {
	Version      int                          `json:"version"`
	Size         int64                        `json:"size"`
	ModTimeNano  int64                        `json:"mod_time_nano"`
	HeadHash     uint64                       `json:"head_hash,omitempty"`
	TailHash     uint64                       `json:"tail_hash,omitempty"`
	FirstTS      int64                        `json:"first_ts"`
	LastMaxTS    int64                        `json:"last_max_ts,omitempty"`
	Ordered      bool                         `json:"ordered,omitempty"`
	LastBySeries map[string]QuotaHistoryPoint `json:"last_by_series"`
	LastDirectTS map[string]int64             `json:"last_direct_ts"`
}

func quotaHistoryTailSidecarPath(path string) string {
	if strings.HasSuffix(path, ".jsonl") {
		return strings.TrimSuffix(path, ".jsonl") + ".tail.json"
	}
	return path + ".tail.json"
}

func hashQuotaFileBoundary(f *os.File, upToSize int64) (headHash, tailHash uint64) {
	if f == nil || upToSize <= 0 {
		return 0, 0
	}
	var headBuf [256]byte
	hn := int(min(upToSize, int64(len(headBuf))))
	if n, err := f.ReadAt(headBuf[:hn], 0); n > 0 && (err == nil || err == io.EOF) {
		h := fnv.New64a()
		_, _ = h.Write(headBuf[:n])
		headHash = h.Sum64()
	}
	var tailBuf [64]byte
	tn := int(min(upToSize, int64(len(tailBuf))))
	if n, err := f.ReadAt(tailBuf[:tn], upToSize-int64(tn)); n > 0 && (err == nil || err == io.EOF) {
		h := fnv.New64a()
		_, _ = h.Write(tailBuf[:n])
		tailHash = h.Sum64()
	}
	return headHash, tailHash
}

func saveQuotaHistoryTailSidecar(path string, st *quotaHistoryTailState) {
	if path == "" || st == nil || st.size <= 0 {
		return
	}
	var headHash, tailHash uint64
	if f, err := os.Open(path); err == nil {
		headHash, tailHash = hashQuotaFileBoundary(f, st.size)
		_ = f.Close()
	}
	sc := quotaHistoryTailSidecar{
		Version:      quotaHistoryTailSidecarVersion,
		Size:         st.size,
		ModTimeNano:  st.modTimeNano,
		HeadHash:     headHash,
		TailHash:     tailHash,
		FirstTS:      st.firstTS,
		LastMaxTS:    st.lastMaxTS,
		Ordered:      st.ordered,
		LastBySeries: st.lastBySeries,
		LastDirectTS: st.lastDirectTS,
	}
	if raw, err := json.Marshal(sc); err == nil {
		_ = atomicWriteFile(quotaHistoryTailSidecarPath(path), raw, 0o600)
	}
}

func scanQuotaHistoryTailFromReader(r io.Reader, st *quotaHistoryTailState) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var pt QuotaHistoryPoint
		if json.Unmarshal(line, &pt) != nil || pt.TS <= 0 || pt.Provider == "" || pt.Window == "" {
			continue
		}
		if st.firstTS == 0 || pt.TS < st.firstTS {
			st.firstTS = pt.TS
		}
		if st.ordered && pt.TS < st.lastMaxTS {
			st.ordered = false
		}
		if pt.TS > st.lastMaxTS {
			st.lastMaxTS = pt.TS
		}
		sKey := quotaHistorySeriesKey(pt.Provider, pt.Name, pt.Account, pt.Plan, pt.Window)
		if prev, ok := st.lastBySeries[sKey]; !ok || pt.TS >= prev.TS {
			st.lastBySeries[sKey] = pt
		}
		if !strings.Contains(pt.Source, "@") {
			dKey := quotaHistoryDirectKey(pt.Provider, pt.Account, pt.Name, pt.Plan, pt.Window)
			if pt.TS > st.lastDirectTS[dKey] {
				st.lastDirectTS[dKey] = pt.TS
			}
		}
	}
}

func loadQuotaHistoryTailLocked(path string) *quotaHistoryTailState {
	info, err := os.Stat(path)
	if err != nil {
		st := &quotaHistoryTailState{
			path:         path,
			ordered:      true,
			lastBySeries: map[string]QuotaHistoryPoint{},
			lastDirectTS: map[string]int64{},
		}
		quotaHistoryTail[path] = st
		return st
	}
	if info.Size() == 0 {
		_ = os.Remove(quotaHistoryTailSidecarPath(path))
		st := &quotaHistoryTailState{
			path:         path,
			size:         0,
			modTimeNano:  info.ModTime().UnixNano(),
			ordered:      true,
			lastBySeries: map[string]QuotaHistoryPoint{},
			lastDirectTS: map[string]int64{},
		}
		quotaHistoryTail[path] = st
		return st
	}
	if cached, ok := quotaHistoryTail[path]; ok && cached.size == info.Size() && cached.modTimeNano == info.ModTime().UnixNano() {
		return cached
	}

	// Fast path: load persisted tail sidecar validated against file size, mtime,
	// and head/tail boundary hashes (or incremental seek from cached size when
	// boundary hashes confirm a pure append).
	if raw, serr := os.ReadFile(quotaHistoryTailSidecarPath(path)); serr == nil {
		var sc quotaHistoryTailSidecar
		if json.Unmarshal(raw, &sc) == nil && sc.Version == quotaHistoryTailSidecarVersion && sc.HeadHash != 0 {
			if sc.LastBySeries == nil {
				sc.LastBySeries = map[string]QuotaHistoryPoint{}
			}
			if sc.LastDirectTS == nil {
				sc.LastDirectTS = map[string]int64{}
			}
			if sc.Size == info.Size() && sc.ModTimeNano == info.ModTime().UnixNano() {
				if f, oerr := os.Open(path); oerr == nil {
					hh, th := hashQuotaFileBoundary(f, sc.Size)
					_ = f.Close()
					if hh == sc.HeadHash && th == sc.TailHash {
						st := &quotaHistoryTailState{
							path:         path,
							size:         info.Size(),
							modTimeNano:  info.ModTime().UnixNano(),
							firstTS:      sc.FirstTS,
							lastMaxTS:    sc.LastMaxTS,
							ordered:      sc.Ordered,
							lastBySeries: sc.LastBySeries,
							lastDirectTS: sc.LastDirectTS,
						}
						quotaHistoryTail[path] = st
						return st
					}
				}
			}
			if sc.Size > 0 && sc.Size < info.Size() {
				if f, oerr := os.Open(path); oerr == nil {
					hh, th := hashQuotaFileBoundary(f, sc.Size)
					if hh == sc.HeadHash && th == sc.TailHash {
						if _, seekErr := f.Seek(sc.Size, io.SeekStart); seekErr == nil {
							st := &quotaHistoryTailState{
								path:         path,
								size:         info.Size(),
								modTimeNano:  info.ModTime().UnixNano(),
								firstTS:      sc.FirstTS,
								lastMaxTS:    sc.LastMaxTS,
								ordered:      sc.Ordered,
								lastBySeries: sc.LastBySeries,
								lastDirectTS: sc.LastDirectTS,
							}
							scanQuotaHistoryTailFromReader(f, st)
							_ = f.Close()
							saveQuotaHistoryTailSidecar(path, st)
							quotaHistoryTail[path] = st
							return st
						}
					}
					_ = f.Close()
				}
			}
		}
	}

	st := &quotaHistoryTailState{
		path:         path,
		size:         info.Size(),
		modTimeNano:  info.ModTime().UnixNano(),
		ordered:      true,
		lastBySeries: map[string]QuotaHistoryPoint{},
		lastDirectTS: map[string]int64{},
	}
	f, err := os.Open(path)
	if err != nil {
		quotaHistoryTail[path] = st
		return st
	}
	defer f.Close()
	scanQuotaHistoryTailFromReader(f, st)
	saveQuotaHistoryTailSidecar(path, st)
	quotaHistoryTail[path] = st
	return st
}

// RecordQuotaHistory appends deduplicated non-error quota samples to
// <stateDir>/quota-history.jsonl, automatically rotating/pruning entries older
// than 90 days or when the file exceeds ~4 MiB.
func RecordQuotaHistory(stateDir string, accounts []AccountQuota, host string, now int64) (int, error) {
	if len(accounts) == 0 {
		return 0, nil
	}
	if now <= 0 {
		now = int64(nowFn())
	}
	path := quotaHistoryPath(stateDir)
	host = sanitizeQuotaHistoryField(host, 80)

	quotaHistoryMu.Lock()
	defer quotaHistoryMu.Unlock()

	unlock, lockErr := acquireQuotaHistoryFileLock(path)
	if lockErr != nil {
		return 0, lockErr
	}
	defer unlock()

	st := loadQuotaHistoryTailLocked(path)
	var batch []QuotaHistoryPoint

	for _, acc := range accounts {
		if len(acc.Windows) == 0 {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(acc.Status))
		if status == "unavailable" || (acc.Error != "" && status == "") {
			continue
		}
		prov := strings.ToLower(sanitizeQuotaHistoryField(acc.Provider, 40))
		if prov == "" {
			continue
		}
		ts := acc.FetchedAt
		if ts <= 0 {
			ts = now
		}
		src := sanitizeQuotaHistorySource(acc.Source)
		isPeer := strings.Contains(src, "@")
		sampleHost := sanitizeQuotaHistoryField(acc.Host, 80)
		if sampleHost == "" {
			sampleHost = sanitizeQuotaHistoryField(quotaSourceHost(src), 80)
		}
		if sampleHost == "" {
			sampleHost = host
		}
		acct := sanitizeQuotaHistoryField(acc.Account, 120)
		name := sanitizeQuotaHistoryField(acc.Name, 80)
		plan := sanitizeQuotaHistoryField(acc.Plan, 60)

		for _, w := range acc.Windows {
			winName := sanitizeQuotaHistoryField(quotaHistoryWindowName(w), 120)
			if winName == "" {
				continue
			}
			rem := w.Remaining
			used := w.Used
			if math.IsNaN(rem) || math.IsInf(rem, 0) {
				rem = 0
			}
			if math.IsNaN(used) || math.IsInf(used, 0) {
				used = 0
			}
			if !w.Unlimited {
				if rem < 0 {
					rem = 0
				} else if rem > 100 {
					rem = 100
				}
				if used == 0 && rem < 100 {
					used = math.Round((100.0-rem)*100) / 100
				}
				if used < 0 {
					used = 0
				} else if used > 100 {
					used = 100
				}
			}
			pt := QuotaHistoryPoint{
				TS:           ts,
				Host:         sampleHost,
				Provider:     prov,
				Account:      acct,
				Name:         name,
				Plan:         plan,
				Window:       winName,
				RemainingPct: rem,
				UsedPct:      used,
				ResetsAt:     w.ResetsAt,
				Unlimited:    w.Unlimited,
				Source:       src,
				Status:       sanitizeQuotaHistoryField(acc.Status, 32),
			}

			// Skip peer-borrowed boomerang duplicates if a direct sample for the
			// same account/subscription window was recorded within 60s.
			dKey := quotaHistoryDirectKey(pt.Provider, pt.Account, pt.Name, pt.Plan, pt.Window)
			if isPeer {
				if lastDirect := st.lastDirectTS[dKey]; lastDirect > 0 && abs64(pt.TS-lastDirect) <= quotaHistoryPeerDupWindowSec {
					continue
				}
			}

			sKey := quotaHistorySeriesKey(pt.Provider, pt.Name, pt.Account, pt.Plan, pt.Window)
			if prev, ok := st.lastBySeries[sKey]; ok {
				// Reject older timestamps so replaying stale cached peer snapshots
				// on subsequent daemon passes never duplicates historical rows.
				if pt.TS < prev.TS {
					continue
				}
				remChanged := math.Abs(pt.RemainingPct-prev.RemainingPct) >= quotaHistoryMinDeltaPct
				resetChanged := abs64(pt.ResetsAt-prev.ResetsAt) > quotaHistoryResetAdvanceSec
				statusChanged := pt.Status != prev.Status || pt.Unlimited != prev.Unlimited
				heartbeat := pt.TS-prev.TS >= quotaHistoryHeartbeatSec
				if !remChanged && !resetChanged && !statusChanged && !heartbeat {
					continue
				}
			}

			batch = append(batch, pt)
			if prev, ok := st.lastBySeries[sKey]; !ok || pt.TS >= prev.TS {
				st.lastBySeries[sKey] = pt
			}
			if !isPeer && pt.TS > st.lastDirectTS[dKey] {
				st.lastDirectTS[dKey] = pt.TS
			}
			if st.firstTS == 0 || pt.TS < st.firstTS {
				st.firstTS = pt.TS
			}
		}
	}

	if len(batch) == 0 {
		return 0, nil
	}

	sort.SliceStable(batch, func(i, j int) bool {
		return batch[i].TS < batch[j].TS
	})

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		delete(quotaHistoryTail, path)
		return 0, err
	}
	var buf bytes.Buffer
	for _, pt := range batch {
		enc, err := json.Marshal(pt)
		if err != nil {
			continue
		}
		buf.Write(enc)
		buf.WriteByte('\n')
		if st.ordered && pt.TS < st.lastMaxTS {
			st.ordered = false
		}
		if pt.TS > st.lastMaxTS {
			st.lastMaxTS = pt.TS
		}
	}
	if buf.Len() == 0 {
		return 0, nil
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		delete(quotaHistoryTail, path)
		return 0, err
	}
	_, writeErr := f.Write(buf.Bytes())
	closeErr := f.Close()
	if writeErr != nil {
		delete(quotaHistoryTail, path)
		return 0, writeErr
	}
	if closeErr != nil {
		delete(quotaHistoryTail, path)
		return 0, closeErr
	}

	if info, statErr := os.Stat(path); statErr == nil {
		st.size = info.Size()
		st.modTimeNano = info.ModTime().UnixNano()
		if st.size > quotaHistoryMaxBytes || (st.firstTS > 0 && now-st.firstTS > quotaHistoryRetentionSec) {
			_ = pruneQuotaHistoryLocked(path, now, quotaHistoryRetentionSec, quotaHistoryMaxBytes)
		} else {
			saveQuotaHistoryTailSidecar(path, st)
		}
	} else {
		delete(quotaHistoryTail, path)
	}
	return len(batch), nil
}

// PruneQuotaHistory rewrites <stateDir>/quota-history.jsonl atomically, dropping
// entries older than 90 days and capping total file size to ~4 MiB.
func PruneQuotaHistory(stateDir string, now int64) error {
	if now <= 0 {
		now = int64(nowFn())
	}
	path := quotaHistoryPath(stateDir)
	quotaHistoryMu.Lock()
	defer quotaHistoryMu.Unlock()
	unlock, err := acquireQuotaHistoryFileLock(path)
	if err != nil {
		return err
	}
	defer unlock()
	return pruneQuotaHistoryLocked(path, now, quotaHistoryRetentionSec, quotaHistoryMaxBytes)
}

func pruneQuotaHistoryLocked(path string, now, retentionSec, maxBytes int64) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	cutoff := now - retentionSec
	type encodedPt struct {
		pt   QuotaHistoryPoint
		line []byte
	}
	var kept []encodedPt
	var totalBytes int64
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var pt QuotaHistoryPoint
		if json.Unmarshal(raw, &pt) != nil || pt.TS <= 0 || pt.Provider == "" || pt.Window == "" {
			continue
		}
		if retentionSec > 0 && pt.TS < cutoff {
			continue
		}
		line := make([]byte, len(raw)+1)
		copy(line, raw)
		line[len(raw)] = '\n'
		kept = append(kept, encodedPt{pt: pt, line: line})
		totalBytes += int64(len(line))
	}
	_ = f.Close()

	// Sort chronologically before trimming oldest entries if over maxBytes.
	sort.SliceStable(kept, func(i, j int) bool {
		return kept[i].pt.TS < kept[j].pt.TS
	})
	start := 0
	for maxBytes > 0 && totalBytes > maxBytes && start < len(kept) {
		totalBytes -= int64(len(kept[start].line))
		start++
	}
	kept = kept[start:]

	var out bytes.Buffer
	out.Grow(int(totalBytes))
	st := &quotaHistoryTailState{
		path:         path,
		ordered:      true,
		lastBySeries: map[string]QuotaHistoryPoint{},
		lastDirectTS: map[string]int64{},
	}
	for _, item := range kept {
		out.Write(item.line)
		pt := item.pt
		if st.firstTS == 0 || pt.TS < st.firstTS {
			st.firstTS = pt.TS
		}
		if pt.TS > st.lastMaxTS {
			st.lastMaxTS = pt.TS
		}
		sKey := quotaHistorySeriesKey(pt.Provider, pt.Name, pt.Account, pt.Plan, pt.Window)
		if prev, ok := st.lastBySeries[sKey]; !ok || pt.TS >= prev.TS {
			st.lastBySeries[sKey] = pt
		}
		if !strings.Contains(pt.Source, "@") {
			dKey := quotaHistoryDirectKey(pt.Provider, pt.Account, pt.Name, pt.Plan, pt.Window)
			if pt.TS > st.lastDirectTS[dKey] {
				st.lastDirectTS[dKey] = pt.TS
			}
		}
	}

	if err := atomicWriteFile(path, out.Bytes(), 0o600); err != nil {
		delete(quotaHistoryTail, path)
		return err
	}
	if info, statErr := os.Stat(path); statErr == nil {
		st.size = info.Size()
		st.modTimeNano = info.ModTime().UnixNano()
		quotaHistoryTail[path] = st
		saveQuotaHistoryTailSidecar(path, st)
	} else {
		delete(quotaHistoryTail, path)
	}
	return nil
}

func matchesProviderFilter(provider, filter string) bool {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return true
	}
	prov := strings.ToLower(strings.TrimSpace(provider))
	for _, part := range strings.Split(filter, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p != "" && p == prov {
			return true
		}
	}
	return false
}

func matchesQuotaHistoryQuery(pt QuotaHistoryPoint, opts QuotaHistoryQuery) bool {
	if opts.SinceTS > 0 && pt.TS < opts.SinceTS {
		return false
	}
	if opts.UntilTS > 0 && pt.TS > opts.UntilTS {
		return false
	}
	if opts.Provider != "" && !matchesProviderFilter(pt.Provider, opts.Provider) {
		return false
	}
	if accFilter := strings.TrimSpace(opts.Account); accFilter != "" {
		if !strings.EqualFold(strings.TrimSpace(pt.Account), accFilter) &&
			!strings.EqualFold(strings.TrimSpace(pt.Name), accFilter) {
			return false
		}
	}
	if nameFilter := strings.TrimSpace(opts.Name); nameFilter != "" {
		if !strings.EqualFold(strings.TrimSpace(pt.Name), nameFilter) &&
			!strings.EqualFold(strings.TrimSpace(pt.Account), nameFilter) {
			return false
		}
	}
	if winFilter := strings.TrimSpace(opts.Window); winFilter != "" {
		if !strings.EqualFold(strings.TrimSpace(pt.Window), winFilter) {
			return false
		}
	}
	return true
}

// extractQuotaLineTS extracts the integer "ts" field from a raw JSONL line
// without allocating. Returns (0, false) if absent or non-standard so callers
// fall back to json.Unmarshal cleanly.
func extractQuotaLineTS(line []byte) (int64, bool) {
	b := bytes.TrimSpace(line)
	if len(b) < 8 || b[0] != '{' {
		return 0, false
	}
	var i int
	// O(1) fast path: json.Marshal(QuotaHistoryPoint) always writes {"ts": first.
	if bytes.HasPrefix(b, []byte(`{"ts":`)) {
		i = len(`{"ts":`)
	} else {
		idx := bytes.Index(b, []byte(`"ts":`))
		if idx <= 0 {
			return 0, false
		}
		prev := b[idx-1]
		if prev != '{' && prev != ',' && prev != ' ' && prev != '\t' {
			return 0, false
		}
		i = idx + len(`"ts":`)
	}
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	start := i
	var n int64
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		n = n*10 + int64(b[i]-'0')
		i++
		if i-start > 18 {
			return 0, false
		}
	}
	if i == start || i >= len(b) {
		return 0, false
	}
	c := b[i]
	if c != ',' && c != '}' && c != ' ' && c != '\t' {
		return 0, false
	}
	return n, n > 0
}

// extractQuotaLineASCIIField locates a plain unescaped JSON string field
// (e.g. `"provider":"`) in line without allocating. Returns ok=false if the
// value contains backslash escapes or formatting doesn't match, causing the
// caller to fall back safely to json.Unmarshal.
func extractQuotaLineASCIIField(line, needle []byte) ([]byte, bool) {
	idx := bytes.Index(line, needle)
	if idx <= 0 {
		return nil, false
	}
	prev := line[idx-1]
	if prev != '{' && prev != ',' && prev != ' ' && prev != '\t' {
		return nil, false
	}
	start := idx + len(needle)
	end := start
	for end < len(line) {
		c := line[end]
		if c == '"' {
			return line[start:end], true
		}
		if c == '\\' {
			return nil, false
		}
		end++
	}
	return nil, false
}

func asciiEqualFoldBytes(a []byte, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 0x80 || cb >= 0x80 {
			return strings.EqualFold(string(a), b)
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// findQuotaHistorySeekOffset binary-searches quota-history.jsonl by byte offset
// on "ts" with a 24h backward safety margin. Verifies timestamp monotonicity
// across checkpoints and pivots, falling back cleanly to 0 on out-of-order files.
func findQuotaHistorySeekOffset(f *os.File, fileSize, sinceTS int64) int64 {
	if sinceTS <= 0 || fileSize <= quotaHistorySeekMinBytes {
		return 0
	}
	targetTS := sinceTS - quotaHistorySeekMarginSec
	if targetTS <= 0 {
		return 0
	}

	var buf [8192]byte
	probeTSAt := func(off int64) (lineOff int64, ts int64, ok bool) {
		if off < 0 {
			off = 0
		}
		if off >= fileSize {
			return 0, 0, false
		}
		n, err := f.ReadAt(buf[:], off)
		if n <= 0 || (err != nil && err != io.EOF) {
			return 0, 0, false
		}
		chunk := buf[:n]
		pos := 0
		if off > 0 {
			nl := bytes.IndexByte(chunk, '\n')
			if nl < 0 || nl+1 >= len(chunk) {
				return 0, 0, false
			}
			pos = nl + 1
		}
		for tries := 0; tries < 16 && pos < len(chunk); tries++ {
			nl := bytes.IndexByte(chunk[pos:], '\n')
			var line []byte
			nextPos := len(chunk)
			if nl >= 0 {
				line = chunk[pos : pos+nl]
				nextPos = pos + nl + 1
			} else {
				line = chunk[pos:]
			}
			if t, valid := extractQuotaLineTS(line); valid {
				return off + int64(pos), t, true
			}
			pos = nextPos
		}
		return 0, 0, false
	}

	_, firstTS, okFirst := probeTSAt(0)
	if !okFirst || targetTS <= firstTS {
		return 0
	}
	// Verify monotonicity across 5 evenly-spaced checkpoints (0, 1/4, 1/2, 3/4, near-end).
	prevTS := firstTS
	var lastTS int64
	checkpoints := [4]int64{
		fileSize / 4,
		fileSize / 2,
		(fileSize * 3) / 4,
		max(int64(0), fileSize-int64(len(buf))),
	}
	for _, cp := range checkpoints {
		_, cpTS, ok := probeTSAt(cp)
		if !ok {
			return 0
		}
		if cpTS < prevTS {
			return 0
		}
		prevTS = cpTS
		lastTS = cpTS
	}

	lo := int64(0)
	hi := fileSize
	for hi-lo > 4096 {
		mid := lo + (hi-lo)/2
		lineOff, midTS, ok := probeTSAt(mid)
		if !ok {
			hi = mid
			continue
		}
		if midTS < firstTS || midTS > lastTS {
			// Out-of-order pivot detected: fall back to full scan from byte 0.
			return 0
		}
		if midTS < targetTS {
			if lineOff <= lo {
				break
			}
			lo = lineOff
		} else {
			hi = mid
		}
	}
	return lo
}

func quotaHistoryCompleteOrderingVerified(f *os.File, path string, info os.FileInfo) bool {
	if f == nil || info == nil || info.Size() <= 0 {
		return false
	}
	raw, err := os.ReadFile(quotaHistoryTailSidecarPath(path))
	if err != nil {
		return false
	}
	var sc quotaHistoryTailSidecar
	if json.Unmarshal(raw, &sc) != nil || sc.Version != quotaHistoryTailSidecarVersion ||
		!sc.Ordered || sc.HeadHash == 0 || sc.Size != info.Size() || sc.ModTimeNano != info.ModTime().UnixNano() {
		return false
	}
	hh, th := hashQuotaFileBoundary(f, info.Size())
	return hh == sc.HeadHash && th == sc.TailHash
}

// LoadQuotaHistory reads and filters quota history points from
// <stateDir>/quota-history.jsonl, returning them sorted chronologically by TS.
// Missing history files return (nil, nil).
func LoadQuotaHistory(stateDir string, opts QuotaHistoryQuery) ([]QuotaHistoryPoint, error) {
	path := quotaHistoryPath(stateDir)
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	if opts.SinceTS > 0 {
		if info, statErr := f.Stat(); statErr == nil && info.Size() > quotaHistorySeekMinBytes &&
			quotaHistoryCompleteOrderingVerified(f, path, info) {
			if seekOff := findQuotaHistorySeekOffset(f, info.Size(), opts.SinceTS); seekOff > 0 {
				_, _ = f.Seek(seekOff, io.SeekStart)
			}
		}
	}

	var provFilters []string
	if strings.TrimSpace(opts.Provider) != "" {
		for _, part := range strings.Split(opts.Provider, ",") {
			if p := strings.TrimSpace(part); p != "" {
				provFilters = append(provFilters, p)
			}
		}
	}
	winFilter := strings.TrimSpace(opts.Window)

	var pts []QuotaHistoryPoint
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		// Raw-byte TS / Provider / Window prefilter skips non-matching lines before json.Unmarshal.
		if opts.SinceTS > 0 || opts.UntilTS > 0 {
			if ts, ok := extractQuotaLineTS(raw); ok {
				if (opts.SinceTS > 0 && ts < opts.SinceTS) || (opts.UntilTS > 0 && ts > opts.UntilTS) {
					continue
				}
			}
		}
		if len(provFilters) > 0 {
			if pv, ok := extractQuotaLineASCIIField(raw, []byte(`"provider":"`)); ok {
				matched := false
				for _, pf := range provFilters {
					if asciiEqualFoldBytes(pv, pf) {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
		}
		if winFilter != "" {
			if wv, ok := extractQuotaLineASCIIField(raw, []byte(`"window":"`)); ok {
				if !asciiEqualFoldBytes(wv, winFilter) {
					continue
				}
			}
		}
		var pt QuotaHistoryPoint
		if json.Unmarshal(raw, &pt) != nil || pt.TS <= 0 || pt.Provider == "" || pt.Window == "" {
			continue
		}
		if !matchesQuotaHistoryQuery(pt, opts) {
			continue
		}
		pts = append(pts, pt)
	}
	if err := sc.Err(); err != nil {
		return pts, err
	}
	sort.SliceStable(pts, func(i, j int) bool {
		if pts[i].TS != pts[j].TS {
			return pts[i].TS < pts[j].TS
		}
		if pts[i].Provider != pts[j].Provider {
			return pts[i].Provider < pts[j].Provider
		}
		return pts[i].Window < pts[j].Window
	})
	return pts, nil
}

// filterQuotaHistoryForRow filters points belonging to a specific provider +
// window + account/name pair, tolerating missing Account or Name metadata on
// older or single-account samples.
func filterQuotaHistoryForRow(pts []QuotaHistoryPoint, provider, name, account, window string) []QuotaHistoryPoint {
	if len(pts) == 0 {
		return nil
	}
	prov := strings.ToLower(strings.TrimSpace(provider))
	win := strings.ToLower(strings.TrimSpace(window))
	wantName := strings.ToLower(strings.TrimSpace(name))
	wantAcct := strings.ToLower(strings.TrimSpace(account))

	var exact, fallback []QuotaHistoryPoint
	for _, pt := range pts {
		if prov != "" && strings.ToLower(strings.TrimSpace(pt.Provider)) != prov {
			continue
		}
		if win != "" && strings.ToLower(strings.TrimSpace(pt.Window)) != win {
			continue
		}
		ptName := strings.ToLower(strings.TrimSpace(pt.Name))
		ptAcct := strings.ToLower(strings.TrimSpace(pt.Account))
		// Reject conflicting non-empty account IDs before falling back to Name
		// so two accounts sharing the default Name (e.g. "claude") never mix.
		if wantAcct != "" && ptAcct != "" && ptAcct != wantAcct {
			continue
		}
		matched := false
		if wantName == "" && wantAcct == "" {
			matched = true
		} else if wantAcct != "" && ptAcct == wantAcct {
			matched = true
		} else if wantAcct != "" && ptAcct == "" && ptName == wantAcct {
			matched = true
		} else if wantName != "" && (ptName == wantName || ptAcct == wantName) {
			matched = true
		}
		if matched {
			exact = append(exact, pt)
		} else if ptName == "" && ptAcct == "" {
			fallback = append(fallback, pt)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return fallback
}

// loadQuotaHistoryForRow loads local history points matching a specific quota
// row (provider, name, account, window) since sinceTS.
func loadQuotaHistoryForRow(stateDir, provider, name, account, window string, sinceTS int64) ([]QuotaHistoryPoint, error) {
	pts, err := LoadQuotaHistory(stateDir, QuotaHistoryQuery{
		Provider: provider,
		Window:   window,
		SinceTS:  sinceTS,
	})
	if err != nil {
		return nil, err
	}
	return filterQuotaHistoryForRow(pts, provider, name, account, window), nil
}

// ---------------------------------------------------------------- event detection

// DetectQuotaEvents scans chronologically sorted quota history points (per
// (Provider, Account/Name, Window) series) and detects mid-cycle chunk-back
// rebounds, scheduled resets, sharp burn spikes, and exhaustion events.
func DetectQuotaEvents(points []QuotaHistoryPoint) []QuotaHistoryEvent {
	if len(points) < 2 {
		return nil
	}
	grouped := map[string][]QuotaHistoryPoint{}
	var order []string
	for _, pt := range points {
		k := quotaHistoryEventSeriesKey(pt)
		if _, exists := grouped[k]; !exists {
			order = append(order, k)
		}
		grouped[k] = append(grouped[k], pt)
	}

	var events []QuotaHistoryEvent
	for _, k := range order {
		series := grouped[k]
		if len(series) < 2 {
			continue
		}
		sort.SliceStable(series, func(i, j int) bool {
			return series[i].TS < series[j].TS
		})
		for i := 1; i < len(series); i++ {
			prev := series[i-1]
			cur := series[i]
			if prev.Unlimited && cur.Unlimited {
				continue
			}
			delta := cur.RemainingPct - prev.RemainingPct
			dt := cur.TS - prev.TS

			resetAdvanced := prev.ResetsAt > 0 && cur.ResetsAt > 0 && (cur.ResetsAt-prev.ResetsAt) > quotaHistoryResetAdvanceSec
			crossedReset := prev.ResetsAt > 0 && prev.TS <= prev.ResetsAt && cur.TS >= prev.ResetsAt

			isReset := (resetAdvanced && (delta >= 1.0 || (prev.RemainingPct < 99.5 && cur.RemainingPct >= 95.0 && (delta >= 0 || cur.ResetsAt-prev.ResetsAt >= 3600)))) ||
				(crossedReset && cur.RemainingPct >= 95.0 && delta >= 5.0)

			var kind, summary string
			switch {
			case isReset:
				kind = "reset"
				summary = fmt.Sprintf("↺ reset (%.1f%% → %.1f%%)", prev.RemainingPct, cur.RemainingPct)
			case delta >= 2.0:
				kind = "rebound"
				summary = fmt.Sprintf("▲ +%.1f%% chunk back (%.1f%% → %.1f%%)", delta, prev.RemainingPct, cur.RemainingPct)
			case prev.RemainingPct > 0.5 && cur.RemainingPct <= 0.5:
				kind = "exhausted"
				summary = fmt.Sprintf("✕ hit 0%% (%.1f%% → %.1f%%)", prev.RemainingPct, cur.RemainingPct)
			case -delta >= 10.0 && dt >= 0 && dt <= 1200:
				kind = "spike"
				summary = fmt.Sprintf("▼ -%.1f%% drop (%.1f%% → %.1f%%)", -delta, prev.RemainingPct, cur.RemainingPct)
			default:
				continue
			}

			events = append(events, QuotaHistoryEvent{
				TS:           cur.TS,
				PrevTS:       prev.TS,
				Kind:         kind,
				DeltaPct:     math.Round(delta*100) / 100,
				FromPct:      prev.RemainingPct,
				ToPct:        cur.RemainingPct,
				ResetsAt:     cur.ResetsAt,
				PrevResetsAt: prev.ResetsAt,
				Host:         cur.Host,
				Provider:     cur.Provider,
				Account:      cur.Account,
				Name:         cur.Name,
				Window:       cur.Window,
				Summary:      summary,
			})
		}
	}

	sort.SliceStable(events, func(i, j int) bool {
		if events[i].TS != events[j].TS {
			return events[i].TS < events[j].TS
		}
		if events[i].Provider != events[j].Provider {
			return events[i].Provider < events[j].Provider
		}
		return events[i].Window < events[j].Window
	})
	return events
}

// ---------------------------------------------------------------- fleet merge & passive daemon recorder

// MergeQuotaHistoryPoints merges quota history point slices from local and
// remote peers, deduplicating by (ts/60, provider, account/name, window) while
// preferring direct non-"@peer" observations over borrowed snapshots.
func MergeQuotaHistoryPoints(sets ...[]QuotaHistoryPoint) []QuotaHistoryPoint {
	type bucketKey struct {
		minBucket int64
		provider  string
		ident     string
		window    string
	}
	best := map[bucketKey]QuotaHistoryPoint{}
	for _, s := range sets {
		for _, pt := range s {
			if pt.TS <= 0 || pt.Provider == "" || pt.Window == "" {
				continue
			}
			ident := strings.ToLower(quotaHistoryAccountIdent(pt.Account, pt.Name))
			k := bucketKey{
				minBucket: pt.TS / 60,
				provider:  strings.ToLower(strings.TrimSpace(pt.Provider)),
				ident:     ident,
				window:    strings.ToLower(strings.TrimSpace(pt.Window)),
			}
			cur, exists := best[k]
			if !exists {
				best[k] = pt
				continue
			}
			ptDirect := !strings.Contains(pt.Source, "@")
			curDirect := !strings.Contains(cur.Source, "@")
			replace := false
			switch {
			case ptDirect && !curDirect:
				replace = true
			case !ptDirect && curDirect:
				replace = false
			case pt.TS > cur.TS:
				replace = true
			case pt.TS == cur.TS && pt.Host < cur.Host:
				replace = true
			}
			if replace {
				best[k] = pt
			}
		}
	}
	out := make([]QuotaHistoryPoint, 0, len(best))
	for _, pt := range best {
		out = append(out, pt)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].TS != out[j].TS {
			return out[i].TS < out[j].TS
		}
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].Window < out[j].Window
	})
	return out
}

func shellQuoteSafeToken(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == ',' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func parsePeerQuotaHistoryOutput(raw []byte) []QuotaHistoryPoint {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	tryParse := func(b []byte) ([]QuotaHistoryPoint, bool) {
		var rep QuotaHistoryReport
		if json.Unmarshal(b, &rep) == nil && (rep.Points != nil || rep.PointCount > 0 || rep.GeneratedAt > 0) {
			return rep.Points, true
		}
		var pts []QuotaHistoryPoint
		if json.Unmarshal(b, &pts) == nil && len(pts) > 0 && pts[0].TS > 0 && pts[0].Provider != "" {
			return pts, true
		}
		return nil, false
	}
	if pts, ok := tryParse(trimmed); ok {
		return pts
	}
	if start, end := bytes.IndexByte(trimmed, '{'), bytes.LastIndexByte(trimmed, '}'); start >= 0 && end > start {
		if pts, ok := tryParse(trimmed[start : end+1]); ok {
			return pts
		}
	}
	return nil
}

func defaultPullFleetQuotaHistory(ctx context.Context, peers []string, opts QuotaHistoryQuery, sinceLabel string, timeout time.Duration) [][]QuotaHistoryPoint {
	if len(peers) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = quotaHistoryFetchTimeout
	}
	sinceTok := shellQuoteSafeToken(sinceLabel)
	if sinceTok == "" {
		sinceTok = "7d"
	}
	cmd := `PATH="$HOME/.local/bin:$PATH"; command -v agent-coord >/dev/null 2>&1 || exit 127; agent-coord quota --history --since ` + sinceTok + ` --json`
	if provTok := shellQuoteSafeToken(opts.Provider); provTok != "" {
		cmd += ` --provider ` + provTok
	}

	results := make([][]QuotaHistoryPoint, len(peers))
	var wg sync.WaitGroup
	for i, peer := range peers {
		wg.Add(1)
		go func(idx int, host string) {
			defer restoreTerminalOnPanic()
			defer wg.Done()
			hCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			raw, err := fleetSSHRunFn(hCtx, host, cmd)
			if err != nil && len(bytes.TrimSpace(raw)) == 0 {
				// Graceful fallback for older peers without --history support.
				return
			}
			pts := parsePeerQuotaHistoryOutput(raw)
			var filtered []QuotaHistoryPoint
			for _, pt := range pts {
				if pt.Host == "" {
					pt.Host = host
				}
				if matchesQuotaHistoryQuery(pt, opts) {
					filtered = append(filtered, pt)
				}
			}
			results[idx] = filtered
		}(i, peer)
	}
	wg.Wait()
	return results
}

// FetchFleetQuotaHistory loads local quota history and optionally fetches &
// merges remote fleet peer history on demand with graceful fallback for older
// peers that do not yet support "quota --history".
func FetchFleetQuotaHistory(ctx context.Context, cfg *ElasticConfig, explicitHosts string, stateDir string, opts QuotaHistoryQuery, sinceLabel string, includeLocal bool) ([]QuotaHistoryPoint, error) {
	var sets [][]QuotaHistoryPoint
	var localErr error
	if includeLocal {
		pts, err := LoadQuotaHistory(stateDir, opts)
		if err != nil {
			localErr = err
		} else if len(pts) > 0 {
			sets = append(sets, pts)
		}
	}

	hosts := DiscoverFleetHosts(cfg, explicitHosts)
	var remotePeers []string
	seen := map[string]bool{}
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" || isLocalFleetTarget(h) {
			continue
		}
		low := strings.ToLower(h)
		if seen[low] {
			continue
		}
		seen[low] = true
		remotePeers = append(remotePeers, h)
	}
	if len(remotePeers) > 0 {
		peerSets := fleetQuotaHistoryFn(ctx, remotePeers, opts, sinceLabel, quotaHistoryFetchTimeout)
		for _, ps := range peerSets {
			if len(ps) > 0 {
				sets = append(sets, ps)
			}
		}
	}
	if len(sets) == 0 && localErr != nil {
		return nil, localErr
	}
	return MergeQuotaHistoryPoints(sets...), nil
}

// daemonRecordQuotaHistoryPass passively records fresh local quota-cache.json
// entries (and cached peer-shared quotas when share_quotas is enabled) into
// <stateDir>/quota-history.jsonl without issuing any upstream provider API calls.
func daemonRecordQuotaHistoryPass(stateDir string, cfg *ElasticConfig, now int64) int {
	if strings.TrimSpace(stateDir) == "" {
		return 0
	}
	if now <= 0 {
		now = int64(nowFn())
	}
	localHost := LocalHostLabel()
	recorded := 0
	cachePath := filepath.Join(stateDir, "quota-cache.json")
	if cache := loadQuotaCache(cachePath); cache != nil && len(cache.Accounts) > 0 {
		accts := make([]AccountQuota, 0, len(cache.Accounts))
		for _, q := range cache.Accounts {
			if q != nil && q.FetchedAt > 0 && len(q.Windows) > 0 {
				accts = append(accts, *q)
			}
		}
		if n, err := RecordQuotaHistory(stateDir, accts, localHost, now); err == nil {
			recorded += n
		}
	}
	if cfg != nil && fleetShareQuotasEnabled(cfg) {
		peers := collectFleetPeerQuotas(cfg)
		for _, ph := range peers {
			if ph.local || len(ph.quotas) == 0 {
				continue
			}
			var peerAccts []AccountQuota
			for _, pq := range ph.quotas {
				if isPeerBorrowedQuota(pq) || pq.FetchedAt <= 0 || len(pq.Windows) == 0 {
					continue
				}
				cp := cloneAccountQuota(pq)
				cp.Host = ph.host
				cp.Source = tagQuotaSourceHost(cp.Source, ph.host)
				peerAccts = append(peerAccts, cp)
			}
			if len(peerAccts) > 0 {
				if n, err := RecordQuotaHistory(stateDir, peerAccts, ph.host, now); err == nil {
					recorded += n
				}
			}
		}
	}
	return recorded
}

// ---------------------------------------------------------------- CLI reporting

// BuildQuotaHistoryReport builds a structured QuotaHistoryReport with per-series
// grouping and automatic event detection.
func BuildQuotaHistoryReport(points []QuotaHistoryPoint, sinceTS int64, sinceLabel string, now int64) QuotaHistoryReport {
	if now <= 0 {
		now = int64(nowFn())
	}
	if points == nil {
		points = []QuotaHistoryPoint{}
	}
	grouped := map[string][]QuotaHistoryPoint{}
	var order []string
	for _, pt := range points {
		k := quotaHistoryEventSeriesKey(pt)
		if _, ok := grouped[k]; !ok {
			order = append(order, k)
		}
		grouped[k] = append(grouped[k], pt)
	}
	sort.Strings(order)

	var series []QuotaHistorySeries
	var allEvents []QuotaHistoryEvent
	for _, k := range order {
		pts := grouped[k]
		sort.SliceStable(pts, func(i, j int) bool { return pts[i].TS < pts[j].TS })
		evs := DetectQuotaEvents(pts)
		last := pts[len(pts)-1]
		series = append(series, QuotaHistorySeries{
			Provider: last.Provider,
			Account:  last.Account,
			Name:     last.Name,
			Plan:     last.Plan,
			Window:   last.Window,
			Points:   pts,
			Events:   evs,
		})
		allEvents = append(allEvents, evs...)
	}
	sort.SliceStable(allEvents, func(i, j int) bool {
		if allEvents[i].TS != allEvents[j].TS {
			return allEvents[i].TS < allEvents[j].TS
		}
		return allEvents[i].Provider < allEvents[j].Provider
	})
	return QuotaHistoryReport{
		GeneratedAt: now,
		SinceTS:     sinceTS,
		SinceLabel:  sinceLabel,
		PointCount:  len(points),
		EventCount:  len(allEvents),
		Points:      points,
		Events:      allEvents,
		Series:      series,
	}
}

func formatQuotaSinceLabel(secs float64) string {
	s := int64(math.Round(secs))
	if s <= 0 {
		return "7d"
	}
	if s%86400 == 0 {
		return fmt.Sprintf("%dd", s/86400)
	}
	if s%3600 == 0 {
		return fmt.Sprintf("%dh", s/3600)
	}
	if s%60 == 0 {
		return fmt.Sprintf("%dm", s/60)
	}
	return fmt.Sprintf("%ds", s)
}

func cmdQuotaHistory(a *Args) error {
	now := int64(nowFn())
	sinceSec := float64(7 * 86400)
	if a.Since != nil && *a.Since > 0 {
		sinceSec = *a.Since
	}
	sinceTS := now - int64(sinceSec)
	sinceLbl := formatQuotaSinceLabel(sinceSec)
	stateDir := filepath.Dir(quotaCachePath())
	pts, err := LoadQuotaHistory(stateDir, QuotaHistoryQuery{
		Provider: a.Provider,
		Account:  a.Name,
		SinceTS:  sinceTS,
	})
	if err != nil {
		return err
	}
	rep := BuildQuotaHistoryReport(pts, sinceTS, sinceLbl, now)
	if a.JSON {
		out("%s", marshalIndent(rep))
		return nil
	}
	if a.Events {
		if len(rep.Events) == 0 {
			out("No quota events detected in the last %s (%d samples tracked).", sinceLbl, rep.PointCount)
			return nil
		}
		out("%-16s %-10s %-14s %-24s %-10s %8s  %s", "TIME", "PROVIDER", "ACCOUNT", "WINDOW", "EVENT", "DELTA", "DETAIL")
		for i := len(rep.Events) - 1; i >= 0; i-- {
			ev := rep.Events[i]
			acct := firstNonEmpty(firstNonEmpty(ev.Name, ev.Account), "-")
			tStr := time.Unix(ev.TS, 0).Local().Format("2006-01-02 15:04")
			out("%-16s %-10s %-14s %-24s %-10s %+7.1f%%  %s",
				tStr, ev.Provider, truncateRunes(acct, 14), truncateRunes(ev.Window, 24),
				ev.Kind, ev.DeltaPct, ev.Summary)
		}
		return nil
	}
	if len(rep.Series) == 0 {
		out("No quota history recorded in the last %s yet.", sinceLbl)
		return nil
	}
	out("%-10s %-14s %-26s %7s %7s %7s %7s  %s", "PROVIDER", "ACCOUNT", "WINDOW", "SAMPLES", "MIN%", "MAX%", "LATEST%", "EVENTS")
	for _, s := range rep.Series {
		minP, maxP := 100.0, 0.0
		for _, p := range s.Points {
			if p.RemainingPct < minP {
				minP = p.RemainingPct
			}
			if p.RemainingPct > maxP {
				maxP = p.RemainingPct
			}
		}
		latest := s.Points[len(s.Points)-1].RemainingPct
		rebounds, resets, spikes, exhausted := 0, 0, 0, 0
		for _, ev := range s.Events {
			switch ev.Kind {
			case "rebound":
				rebounds++
			case "reset":
				resets++
			case "spike":
				spikes++
			case "exhausted":
				exhausted++
			}
		}
		evSummary := "-"
		var parts []string
		if rebounds > 0 {
			parts = append(parts, fmt.Sprintf("▲%d rebound", rebounds))
		}
		if resets > 0 {
			parts = append(parts, fmt.Sprintf("↺%d reset", resets))
		}
		if spikes > 0 {
			parts = append(parts, fmt.Sprintf("▼%d spike", spikes))
		}
		if exhausted > 0 {
			parts = append(parts, fmt.Sprintf("✕%d 0%%", exhausted))
		}
		if len(parts) > 0 {
			evSummary = strings.Join(parts, ", ")
		}
		acct := firstNonEmpty(firstNonEmpty(s.Name, s.Account), "-")
		out("%-10s %-14s %-26s %7d %6.1f%% %6.1f%% %6.1f%%  %s",
			s.Provider, truncateRunes(acct, 14), truncateRunes(s.Window, 26),
			len(s.Points), minP, maxP, latest, evSummary)
	}
	if len(rep.Events) > 0 {
		out("\nRecent quota events (%d total; use --events for full list):", len(rep.Events))
		shown := 0
		for i := len(rep.Events) - 1; i >= 0 && shown < 8; i-- {
			ev := rep.Events[i]
			tStr := time.Unix(ev.TS, 0).Local().Format("01-02 15:04")
			out("  %s  %-8s %-22s %s", tStr, ev.Provider, truncateRunes(ev.Window, 22), ev.Summary)
			shown++
		}
	}
	return nil
}

// ---------------------------------------------------------------- TUI Braille Quota History Graph

type quotaHistoryColSample struct {
	ts       int64
	remPct   float64
	deltaPct float64
	hasDelta bool
	host     string
	source   string
	event    *QuotaHistoryEvent
}

type quotaHistoryChartCacheKey struct {
	width      int
	plotH      int
	compact    bool
	palColor   bool
	n          int
	evN        int
	seriesHash uint64
}

// tuiQuotaHistoryChartCache caches the pre-rasterized Braille grid, per-column
// samples, and event markers for the active Quota Details series so 1-column
// mouse hovering/dragging redraws in O(plotH) with zero resampling lag.
type tuiQuotaHistoryChartCache struct {
	ok        bool
	key       quotaHistoryChartCacheKey
	prefixW   int
	plotW     int
	yPrefixes []string
	grid      *tuiBrailleGrid
	cols      []quotaHistoryColSample
	firstTS   int64
	lastTS    int64
}

func quotaHistoryEventPriority(kind string) int {
	switch kind {
	case "rebound":
		return 4
	case "exhausted":
		return 3
	case "reset":
		return 2
	case "spike":
		return 1
	default:
		return 0
	}
}

func quotaHistoryEventGlyph(kind string) rune {
	switch kind {
	case "rebound":
		return '▲'
	case "reset":
		return '↺'
	case "spike":
		return '▼'
	case "exhausted":
		return '✕'
	default:
		return '·'
	}
}

func quotaHistoryEventColor(kind string, pal tuiPalette) string {
	if !pal.color {
		return ""
	}
	switch kind {
	case "rebound":
		return "\x1b[1;38;2;56;232;196m" // bright cyan-green
	case "reset":
		return "\x1b[38;2;96;165;250m" // calm blue
	case "spike":
		return tuiSGRAmber // amber
	case "exhausted":
		return pal.bold + pal.red
	default:
		return pal.dim
	}
}

func hashQuotaHistorySeries(pts []QuotaHistoryPoint, evs []QuotaHistoryEvent) uint64 {
	const (
		fnvOffset64 uint64 = 14695981039346656037
		fnvPrime64  uint64 = 1099511628211
	)
	h := fnvOffset64
	mixU64 := func(v uint64) {
		for shift := uint(0); shift < 64; shift += 8 {
			h ^= (v >> shift) & 0xff
			h *= fnvPrime64
		}
	}
	for _, p := range pts {
		mixU64(uint64(p.TS))
		mixU64(math.Float64bits(p.RemainingPct))
		mixU64(uint64(p.ResetsAt))
	}
	for _, e := range evs {
		mixU64(uint64(e.TS))
		mixU64(uint64(quotaHistoryEventPriority(e.Kind)))
		mixU64(math.Float64bits(e.DeltaPct))
	}
	return h
}

func quotaHistorySampleAt(pts []QuotaHistoryPoint, ts int64, jumpAt map[int64]bool) (float64, int) {
	if len(pts) == 0 {
		return 0, -1
	}
	if ts <= pts[0].TS {
		return pts[0].RemainingPct, 0
	}
	last := len(pts) - 1
	if ts >= pts[last].TS {
		return pts[last].RemainingPct, last
	}
	idx := sort.Search(len(pts), func(i int) bool { return pts[i].TS >= ts })
	if idx == 0 {
		return pts[0].RemainingPct, 0
	}
	if pts[idx].TS == ts {
		return pts[idx].RemainingPct, idx
	}
	prev := pts[idx-1]
	cur := pts[idx]
	// Preserve crisp vertical step-ups for rebound/reset events instead of
	// drawing a misleading diagonal ramp before the jump actually occurred.
	if jumpAt[cur.TS] || cur.TS <= prev.TS {
		return prev.RemainingPct, idx - 1
	}
	frac := float64(ts-prev.TS) / float64(cur.TS-prev.TS)
	val := prev.RemainingPct + (cur.RemainingPct-prev.RemainingPct)*frac
	near := idx - 1
	if frac >= 0.5 {
		near = idx
	}
	return val, near
}

func tsToQuotaPlotCol(ts, firstTS, lastTS int64, plotW int) int {
	if plotW <= 1 || lastTS <= firstTS {
		return 0
	}
	if ts <= firstTS {
		return 0
	}
	if ts >= lastTS {
		return plotW - 1
	}
	frac := float64(ts-firstTS) / float64(lastTS-firstTS)
	c := int(math.Round(frac * float64(plotW-1)))
	if c < 0 {
		return 0
	}
	if c >= plotW {
		return plotW - 1
	}
	return c
}

func buildQuotaHistoryChartCache(pts []QuotaHistoryPoint, evs []QuotaHistoryEvent, width, plotH int, compact bool, pal tuiPalette) *tuiQuotaHistoryChartCache {
	var yLabels []string
	var prefixW int
	if compact || width < 52 {
		prefixW = 4 // "100│"
		yLabels = make([]string, plotH)
		for row := 0; row < plotH; row++ {
			lbl := "   "
			if row == 0 {
				lbl = "100"
			} else if row == plotH-1 {
				lbl = "  0"
			} else if row == plotH/2 && plotH >= 3 {
				lbl = " 50"
			}
			yLabels[row] = lbl
		}
	} else {
		prefixW = 7 // " 100% │"
		yLabels = make([]string, plotH)
		for row := 0; row < plotH; row++ {
			lbl := "    "
			if row == 0 {
				lbl = "100%"
			} else if row == plotH-1 {
				lbl = "  0%"
			} else if row == plotH/2 && plotH >= 3 {
				lbl = " 50%"
			}
			yLabels[row] = " " + lbl + " "
		}
	}
	plotW := width - prefixW - 1
	if compact || width < 52 {
		plotW = width - prefixW
	}
	if plotW < 8 {
		plotW = max(4, width-prefixW)
	}
	if plotW <= 0 || len(pts) < 2 {
		return nil
	}

	bdr := pal.border
	if bdr == "" {
		bdr = pal.dim
	}
	yPrefixes := make([]string, plotH)
	for row := 0; row < plotH; row++ {
		if pal.color {
			yPrefixes[row] = pal.dim + yLabels[row] + pal.reset + bdr + "│" + pal.reset
		} else {
			yPrefixes[row] = yLabels[row] + "│"
		}
	}

	firstTS := pts[0].TS
	lastTS := pts[len(pts)-1].TS
	if lastTS <= firstTS {
		lastTS = firstTS + 1
	}

	jumpAt := make(map[int64]bool, len(evs))
	for _, ev := range evs {
		if ev.Kind == "rebound" || ev.Kind == "reset" {
			jumpAt[ev.TS] = true
		}
	}

	// Build 2*plotW sub-samples for crisp 2x4 Braille rendering.
	subN := plotW * 2
	subVals := make([]float64, subN)
	span := float64(lastTS - firstTS)
	for sx := 0; sx < subN; sx++ {
		tFrac := 0.0
		if subN > 1 {
			tFrac = float64(sx) / float64(subN-1)
		}
		tSub := firstTS + int64(math.Round(tFrac*span))
		v, _ := quotaHistorySampleAt(pts, tSub, jumpAt)
		subVals[sx] = v
	}
	// Ensure exact raw points inside each sub-bucket aren't smoothed away
	// (important for sharp rebounds, resets, and drops).
	if len(pts) > subN {
		for _, pt := range pts {
			sx := int(math.Round(float64(pt.TS-firstTS) / span * float64(subN-1)))
			if sx < 0 {
				sx = 0
			} else if sx >= subN {
				sx = subN - 1
			}
			subVals[sx] = pt.RemainingPct
		}
	}

	grid := buildBrailleGrid(subVals, 100.0, plotW, plotH, tuiGradQuotaRem, pal.color)

	// Per-column inspection metadata.
	cols := make([]quotaHistoryColSample, plotW)
	for col := 0; col < plotW; col++ {
		tFrac := 0.0
		if plotW > 1 {
			tFrac = float64(col) / float64(plotW-1)
		}
		tCol := firstTS + int64(math.Round(tFrac*span))
		val, nearIdx := quotaHistorySampleAt(pts, tCol, jumpAt)
		cs := quotaHistoryColSample{
			ts:     tCol,
			remPct: val,
		}
		if nearIdx >= 0 && nearIdx < len(pts) {
			cs.host = pts[nearIdx].Host
			cs.source = pts[nearIdx].Source
			if nearIdx > 0 {
				cs.deltaPct = pts[nearIdx].RemainingPct - pts[nearIdx-1].RemainingPct
				cs.hasDelta = true
			}
		}
		cols[col] = cs
	}
	// Stamp events onto their exact columns (preferring rebound > exhausted > reset > spike).
	for i := range evs {
		ev := evs[i]
		col := tsToQuotaPlotCol(ev.TS, firstTS, lastTS, plotW)
		if col < 0 || col >= plotW {
			continue
		}
		cur := cols[col].event
		if cur == nil || quotaHistoryEventPriority(ev.Kind) >= quotaHistoryEventPriority(cur.Kind) {
			evCopy := ev
			cols[col].event = &evCopy
			cols[col].ts = ev.TS
			cols[col].remPct = ev.ToPct
			cols[col].deltaPct = ev.DeltaPct
			cols[col].hasDelta = true
			if ev.Host != "" {
				cols[col].host = ev.Host
			}
		}
	}

	return &tuiQuotaHistoryChartCache{
		ok: true,
		key: quotaHistoryChartCacheKey{
			width:      width,
			plotH:      plotH,
			compact:    compact,
			palColor:   pal.color,
			n:          len(pts),
			evN:        len(evs),
			seriesHash: hashQuotaHistorySeries(pts, evs),
		},
		prefixW:   prefixW,
		plotW:     plotW,
		yPrefixes: yPrefixes,
		grid:      grid,
		cols:      cols,
		firstTS:   firstTS,
		lastTS:    lastTS,
	}
}

func formatQuotaAxisTime(ts int64, spanSec int64) string {
	t := time.Unix(ts, 0).Local()
	if spanSec <= 36*3600 {
		return t.Format("15:04")
	}
	return t.Format("01-02 15:04")
}

func scrubQuotaHost(host string, r *tuiPrivacyRedactor) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	if r != nil && r.level > 0 {
		return r.host(host)
	}
	return host
}

// RenderQuotaHistorySection renders the Quota History Braille graph, event
// marker strip, interactive 1-line scrub readout, and recent events list inside
// Quota Details. Every line is strictly fitted to width (boxInner) so box
// borders never misalign on wide or narrow terminals.
func RenderQuotaHistorySection(
	points []QuotaHistoryPoint,
	events []QuotaHistoryEvent,
	winLabel string,
	width, plotH int,
	scrubCol int,
	pinned, compact, loading bool,
	errStr string,
	pal tuiPalette,
	redactor *tuiPrivacyRedactor,
	cache **tuiQuotaHistoryChartCache,
) (lines []string, prefixW, plotW, graphTopOff, graphBotOff int) {
	graphTopOff = -1
	graphBotOff = -1
	if width < 16 {
		return nil, 0, 0, -1, -1
	}
	if winLabel == "" {
		winLabel = "7d"
	}

	// Honest loading / error / <2 samples states (never render a fake flat 0% chart).
	if loading {
		return []string{tuiFit(" "+pal.yellow+"Loading quota history..."+pal.reset, width)}, 0, 0, -1, -1
	}
	if errStr != "" {
		cleanErr := errStr
		if redactor != nil && redactor.level > 0 {
			cleanErr = redactor.scrubText(cleanErr)
		}
		return []string{tuiFit(" "+pal.red+"Error loading quota history: "+cleanErr+pal.reset, width)}, 0, 0, -1, -1
	}
	if len(points) < 2 {
		sampleWord := "samples"
		if len(points) == 1 {
			sampleWord = "sample"
		}
		msg := fmt.Sprintf("Tracking active (%d %s recorded — chart appears after ≥2 samples over time)", len(points), sampleWord)
		if compact {
			msg = fmt.Sprintf("Tracking active (%d %s — need ≥2)", len(points), sampleWord)
		}
		return []string{tuiFit(" "+pal.dim+msg+pal.reset, width)}, 0, 0, -1, -1
	}

	if plotH < 2 {
		plotH = 2
	}
	wantKey := quotaHistoryChartCacheKey{
		width:      width,
		plotH:      plotH,
		compact:    compact,
		palColor:   pal.color,
		n:          len(points),
		evN:        len(events),
		seriesHash: hashQuotaHistorySeries(points, events),
	}
	var c *tuiQuotaHistoryChartCache
	if cache != nil && *cache != nil && (*cache).ok && (*cache).key == wantKey {
		c = *cache
	} else {
		c = buildQuotaHistoryChartCache(points, events, width, plotH, compact, pal)
		if cache != nil {
			*cache = c
		}
	}
	if c == nil || c.grid == nil || c.plotW <= 0 {
		return nil, 0, 0, -1, -1
	}
	prefixW = c.prefixW
	plotW = c.plotW

	if scrubCol >= plotW {
		scrubCol = plotW - 1
	}

	// 1. Section header
	rebounds := 0
	for _, ev := range events {
		if ev.Kind == "rebound" {
			rebounds++
		}
	}
	var hdr string
	if compact {
		if rebounds > 0 {
			hdr = fmt.Sprintf(" %sHistory (%s)%s %s%d pts%s %s▲%d%s",
				pal.bold, winLabel, pal.reset, pal.dim, len(points), pal.reset,
				quotaHistoryEventColor("rebound", pal), rebounds, pal.reset)
		} else {
			hdr = fmt.Sprintf(" %sHistory (%s)%s %s%d pts · %d evts%s",
				pal.bold, winLabel, pal.reset, pal.dim, len(points), len(events), pal.reset)
		}
	} else {
		reboundPart := ""
		if rebounds > 0 {
			reboundPart = fmt.Sprintf(" · %s▲ %d chunk-back%s", quotaHistoryEventColor("rebound", pal), rebounds, pal.reset)
		}
		hdr = fmt.Sprintf(" %sQuota History (%s):%s %s%d samples · %d events%s%s",
			pal.bold, winLabel, pal.reset, pal.dim, len(points), len(events), pal.reset, reboundPart)
	}
	lines = append(lines, tuiFit(hdr, width))

	// 2. Braille plot rows (0%..100%)
	graphTopOff = len(lines)
	brailleRows := c.grid.RenderWithCursor(scrubCol)
	for row := 0; row < len(brailleRows) && row < len(c.yPrefixes); row++ {
		lines = append(lines, tuiFit(c.yPrefixes[row]+brailleRows[row], width))
	}

	// 3. Event marker strip directly beneath the Braille plot
	bdr := pal.border
	if bdr == "" {
		bdr = pal.dim
	}
	var stripPrefix string
	if compact || width < 52 {
		if pal.color {
			stripPrefix = pal.dim + "evt" + pal.reset + bdr + "└" + pal.reset
		} else {
			stripPrefix = "evt└"
		}
	} else {
		if pal.color {
			stripPrefix = pal.dim + " evts " + pal.reset + bdr + "└" + pal.reset
		} else {
			stripPrefix = " evts └"
		}
	}
	var strip strings.Builder
	strip.WriteString(stripPrefix)
	for col := 0; col < plotW; col++ {
		ev := c.cols[col].event
		isCur := col == scrubCol
		if ev != nil {
			glyph := quotaHistoryEventGlyph(ev.Kind)
			if pal.color {
				if isCur {
					strip.WriteString(tuiSGRAmberBold)
				} else {
					strip.WriteString(quotaHistoryEventColor(ev.Kind, pal))
				}
				strip.WriteRune(glyph)
				strip.WriteString(pal.reset)
			} else {
				strip.WriteRune(glyph)
			}
		} else if isCur {
			if pal.color {
				strip.WriteString(tuiSGRAmberBold + "┴" + pal.reset)
			} else {
				strip.WriteRune('^')
			}
		} else {
			if pal.color {
				strip.WriteString(bdr + "─" + pal.reset)
			} else {
				strip.WriteRune('─')
			}
		}
	}
	lines = append(lines, tuiFit(strip.String(), width))

	// 4. Live 1-line scrub readout (when hovering/scrubbing) OR X-axis time labels
	if scrubCol >= 0 && scrubCol < len(c.cols) {
		cs := c.cols[scrubCol]
		marker := "▸"
		if pinned {
			marker = "◆"
		}
		clr := pal.yellow
		if pal.color {
			clr = tuiSGRAmberBold
		}
		tStr := time.Unix(cs.ts, 0).Local().Format("01-02 15:04")
		deltaPart := ""
		if cs.hasDelta && math.Abs(cs.deltaPct) >= 0.05 {
			deltaPart = fmt.Sprintf(" (%+.1f%%)", cs.deltaPct)
		}
		hostPart := ""
		if h := scrubQuotaHost(cs.host, redactor); h != "" {
			hostPart = " · @" + h
		}
		evPart := ""
		if cs.event != nil {
			evClr := quotaHistoryEventColor(cs.event.Kind, pal)
			evPart = fmt.Sprintf(" · %s%s%s", evClr, cs.event.Summary, pal.reset)
		}
		var readout string
		if compact {
			if cs.event != nil {
				readout = fmt.Sprintf(" %s%s %s%s %.0f%%%s %s%c%s",
					clr, marker, tStr, pal.reset, cs.remPct, deltaPart,
					quotaHistoryEventColor(cs.event.Kind, pal), quotaHistoryEventGlyph(cs.event.Kind), pal.reset)
			} else {
				readout = fmt.Sprintf(" %s%s %s%s %.1f%%%s%s",
					clr, marker, tStr, pal.reset, cs.remPct, deltaPart, hostPart)
			}
		} else {
			hint := ""
			if pinned {
				hint = pal.dim + "  [/] step · Esc clear" + pal.reset
			}
			readout = fmt.Sprintf(" %s%s %s:%s %.1f%% rem%s%s%s%s",
				clr, marker, tStr, pal.reset, cs.remPct, deltaPart, hostPart, evPart, hint)
		}
		lines = append(lines, tuiFit(readout, width))
	} else {
		spanSec := c.lastTS - c.firstTS
		leftLbl := formatQuotaAxisTime(c.firstTS, spanSec)
		rightLbl := formatQuotaAxisTime(c.lastTS, spanSec)
		midHint := ""
		if !compact && plotW >= 54 {
			midHint = "hover/drag or [/] scrub · w: window"
		}
		lw := utf8.RuneCountInString(leftLbl)
		rw := utf8.RuneCountInString(rightLbl)
		mw := utf8.RuneCountInString(midHint)
		var axis strings.Builder
		axis.WriteString(strings.Repeat(" ", prefixW))
		if lw+rw+mw+4 <= plotW && mw > 0 {
			leftPad := (plotW - lw - rw - mw) / 2
			rightPad := plotW - lw - rw - mw - leftPad
			axis.WriteString(pal.dim + leftLbl + strings.Repeat(" ", leftPad) + midHint + strings.Repeat(" ", rightPad) + rightLbl + pal.reset)
		} else if lw+rw+1 <= plotW {
			gap := plotW - lw - rw
			axis.WriteString(pal.dim + leftLbl + strings.Repeat(" ", gap) + rightLbl + pal.reset)
		} else {
			axis.WriteString(pal.dim + truncateRunes(leftLbl+".."+rightLbl, plotW) + pal.reset)
		}
		lines = append(lines, tuiFit(axis.String(), width))
	}
	// Allow hovering on the axis/readout row right below the marker strip too.
	graphBotOff = len(lines) - 1

	// 5. Compact Recent Quota Events list (top 4-6 newest-first)
	if len(events) > 0 {
		maxEv := 5
		if compact {
			maxEv = 3
		}
		shown := min(maxEv, len(events))
		for i := 0; i < shown; i++ {
			ev := events[len(events)-1-i]
			tStr := time.Unix(ev.TS, 0).Local().Format("01-02 15:04")
			evClr := quotaHistoryEventColor(ev.Kind, pal)
			hostTag := ""
			if h := scrubQuotaHost(ev.Host, redactor); h != "" && !compact {
				hostTag = " " + pal.dim + "@" + h + pal.reset
			}
			var evLine string
			if compact {
				evLine = fmt.Sprintf(" %s%s%s %s%c %+.1f%%%s %s(%.0f→%.0f%%)%s",
					pal.dim, tStr, pal.reset,
					evClr, quotaHistoryEventGlyph(ev.Kind), ev.DeltaPct, pal.reset,
					pal.dim, ev.FromPct, ev.ToPct, pal.reset)
			} else {
				evLine = fmt.Sprintf(" %s%s%s  %s%s%s%s",
					pal.dim, tStr, pal.reset, evClr, ev.Summary, pal.reset, hostTag)
			}
			lines = append(lines, tuiFit(evLine, width))
		}
	} else {
		noEv := fmt.Sprintf("No rebound/reset/spike events in %s window.", winLabel)
		if compact {
			noEv = fmt.Sprintf("No events in %s.", winLabel)
		}
		lines = append(lines, tuiFit(" "+pal.dim+noEv+pal.reset, width))
	}

	return lines, prefixW, plotW, graphTopOff, graphBotOff
}
