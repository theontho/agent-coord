package meter

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const storeTestNow = 1_790_000_000

// storeTestTracker has its own home directory and state file.
func storeTestTracker(t *testing.T) (*UsageTracker, UsageOptions) {
	t.Helper()
	root := t.TempDir()
	opts := UsageOptions{StatePath: filepath.Join(root, "state", "usage.json"), HomeDir: root,
		ClaudeDir: filepath.Join(root, ".claude"), CodexDir: filepath.Join(root, ".codex"),
		OpenCodeDir: filepath.Join(root, "opencode"), ConfigDir: filepath.Join(root, "config")}
	return newUsageTracker(opts), opts
}

// logTurn appends one Claude turn of 100 input and 10 output tokens.
func logTurn(t *testing.T, opts UsageOptions, session string, id int) {
	t.Helper()
	path := filepath.Join(opts.ClaudeDir, "projects", "p1", session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintf(f, `{"type":"assistant","timestamp":%q,"sessionId":%q,"requestId":"r%d","message":{"id":"m%s%d","model":"claude-sonnet-4-5","usage":{"input_tokens":100,"output_tokens":10}}}`+"\n",
		time.Unix(storeTestNow-60, 0).UTC().Format(time.RFC3339), session, id, session, id)
}

func totalTurns(u *UsageTracker) int64 {
	return u.Query(7*86400, "agent", "", false, storeTestNow).Totals.Turns
}

func savedTurns(t *testing.T, opts UsageOptions) int64 {
	t.Helper()
	st, _, _, err := readUsageStateNormalized(opts.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, b := range st.Buckets {
		n += b.Usage.Turns
	}
	return n
}

func captureWarnings(t *testing.T) *strings.Builder {
	t.Helper()
	old, out := stderr, &strings.Builder{}
	stderr = out
	t.Cleanup(func() { stderr = old })
	return out
}

// An unusable usage.json is never replaced without keeping it.
func TestUsageStateKeepsFileItCannotUse(t *testing.T) {
	for _, tc := range []struct {
		name, content, aside string
		stays                bool
	}{
		{"damaged", `{"version":3,"buckets":{"a":`, "usage.json.bad-*", false},
		{"older", `{"version":2,"buckets":["old layout"]}`, "usage.json.v2", false},
		{"newer", `{"version":99,"buckets":["new layout"]}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warnings := captureWarnings(t)
			u, opts := storeTestTracker(t)
			if err := os.MkdirAll(filepath.Dir(opts.StatePath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(opts.StatePath, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			logTurn(t, opts, "s1", 1)
			u.Scan(storeTestNow)
			if n := totalTurns(u); n != 1 {
				t.Errorf("counted %d turns from the logs, want 1", n)
			}
			kept := opts.StatePath
			if !tc.stays {
				found, _ := filepath.Glob(filepath.Join(filepath.Dir(opts.StatePath), tc.aside))
				if len(found) != 1 {
					t.Fatalf("no copy named %s was kept", tc.aside)
				}
				kept = found[0]
				if n := savedTurns(t, opts); n != 1 {
					t.Errorf("new file has %d turns, want 1", n)
				}
			}
			if data, _ := os.ReadFile(kept); string(data) != tc.content {
				t.Errorf("%s = %q, want the old content", kept, data)
			}
			if !strings.Contains(warnings.String(), "usage.json") {
				t.Errorf("no warning: %q", warnings)
			}
		})
	}
}

func TestUsageStateSurvivesFailedRead(t *testing.T) {
	if windows || os.Getuid() == 0 {
		t.Skip("needs file permissions that apply to this user")
	}
	captureWarnings(t)
	u, opts := storeTestTracker(t)
	logTurn(t, opts, "s1", 1)
	u.Scan(storeTestNow)
	// The log is gone, so the count exists only in usage.json.
	if err := os.RemoveAll(filepath.Join(opts.ClaudeDir, "projects")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(opts.StatePath, 0); err != nil {
		t.Fatal(err)
	}
	logTurn(t, opts, "s2", 2)
	u2 := newUsageTracker(opts)
	u2.Scan(storeTestNow)
	if err := os.Chmod(opts.StatePath, 0o600); err != nil {
		t.Fatal(err)
	}
	if n := savedTurns(t, opts); n != 1 {
		t.Fatalf("usage.json has %d turns after a scan that could not read it, want the old 1", n)
	}
	u2.Scan(storeTestNow)
	if n := savedTurns(t, opts); n != 2 {
		t.Fatalf("usage.json has %d turns once readable again, want 2", n)
	}
}

// Two processes (the service and a TUI) keep one file: neither undoes what
// the other saved, and no turn is counted twice.
func TestUsageTrackersShareOneFile(t *testing.T) {
	t.Parallel()
	a, opts := storeTestTracker(t)
	b := newUsageTracker(opts)
	logTurn(t, opts, "s1", 1)
	a.Scan(storeTestNow)
	b.Scan(storeTestNow)
	logTurn(t, opts, "s2", 2)
	a.Scan(storeTestNow)
	// Only usage.json knows about s2 now.
	if err := os.Remove(filepath.Join(opts.ClaudeDir, "projects", "p1", "s2.jsonl")); err != nil {
		t.Fatal(err)
	}
	logTurn(t, opts, "s1", 3)
	b.Scan(storeTestNow)
	if got, saved := totalTurns(b), savedTurns(t, opts); got != 3 || saved != 3 {
		t.Fatalf("second tracker has %d turns and the file %d, want 3", got, saved)
	}
}

func TestUsageTrackersScanningAtOnceCountEachTurnOnce(t *testing.T) {
	t.Parallel()
	_, opts := storeTestTracker(t)
	const trackers, rounds = 2, 3
	var mu sync.Mutex
	id := 0
	var wg sync.WaitGroup
	for range trackers {
		u := newUsageTracker(opts)
		wg.Go(func() {
			for range rounds {
				mu.Lock()
				id++
				logTurn(t, opts, "s1", id)
				mu.Unlock()
				u.Scan(storeTestNow)
			}
		})
	}
	wg.Wait()
	if n := savedTurns(t, opts); n != trackers*rounds {
		t.Fatalf("usage.json has %d turns, want %d", n, trackers*rounds)
	}
}

// A scan that can't get the lock in time reports its counts but leaves the
// file alone.
func TestUsageScanWithoutLockDoesNotSave(t *testing.T) {
	old := usageLockWait
	usageLockWait = 0
	t.Cleanup(func() { usageLockWait = old })
	u, opts := storeTestTracker(t)
	unlock, ok := lockUsageFile(opts.StatePath)
	if !ok {
		t.Fatal("could not lock")
	}
	logTurn(t, opts, "s1", 1)
	u.Scan(storeTestNow)
	if _, err := os.Stat(opts.StatePath); !errors.Is(err, os.ErrNotExist) || totalTurns(u) != 1 {
		t.Fatalf("stat: %v, turns %d; want no file and 1 turn", err, totalTurns(u))
	}
	unlock()
	u.Scan(storeTestNow)
	if n := savedTurns(t, opts); n != 1 {
		t.Fatalf("saved %d turns after the lock was free, want 1", n)
	}
}

// Files written before this version load unchanged.
func TestUsageStateReadsExistingFile(t *testing.T) {
	t.Parallel()
	_, opts := storeTestTracker(t)
	st := emptyUsageState()
	st.Buckets["k"] = &UsageBucket{TS: storeTestNow - 900, Kind: "claude", Model: "claude-sonnet-4-5", Repo: "r", Usage: TokenUsage{Input: 5, Turns: 1}}
	data, _ := json.Marshal(st)
	if err := writeUsageStateAtomic(opts.StatePath, data); err != nil {
		t.Fatal(err)
	}
	if n := totalTurns(newUsageTracker(opts)); n != 1 {
		t.Fatalf("turns = %d, want 1", n)
	}
}

func TestUsageColdHotSplitAndReprice(t *testing.T) {
	t.Parallel()
	u, opts := storeTestTracker(t)
	coldTS := int64(storeTestNow - 72*3600)
	// Seed a cold (>48h) Claude session and a hot session.
	claudeDir := filepath.Join(opts.ClaudeDir, "projects", "p1")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	coldPath := filepath.Join(claudeDir, "cold-s1.jsonl")
	coldLine := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"sessionId":"cold-s1","requestId":"rc1","message":{"id":"mc1","model":"claude-sonnet-4-5","usage":{"input_tokens":1000,"output_tokens":100}}}`+"\n",
		time.Unix(coldTS, 0).UTC().Format(time.RFC3339))
	if err := os.WriteFile(coldPath, []byte(coldLine), 0o644); err != nil {
		t.Fatal(err)
	}
	logTurn(t, opts, "hot-s1", 1)

	u.Scan(storeTestNow)

	coldPathFile := usageColdPathForState(opts.StatePath)
	coldInfo1, err := os.Stat(coldPathFile)
	if err != nil {
		t.Fatalf("expected %s to exist: %v", coldPathFile, err)
	}
	// Verify hot usage.json only contains hot buckets while readUsageState returns both.
	hotOnly, _, err := readUsageHotState(opts.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(hotOnly.Buckets) != 1 {
		t.Fatalf("hot bucket count = %d, want 1", len(hotOnly.Buckets))
	}
	merged, _, _, err := readUsageStateNormalized(opts.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Buckets) != 2 {
		t.Fatalf("merged bucket count = %d, want 2", len(merged.Buckets))
	}

	// Backdate cold archive mtime and append only a hot turn; usage-cold.json.zst must NOT be rewritten.
	past := coldInfo1.ModTime().Add(-time.Second)
	if err := os.Chtimes(coldPathFile, past, past); err != nil {
		t.Fatal(err)
	}
	coldInfo1, err = os.Stat(coldPathFile)
	if err != nil {
		t.Fatal(err)
	}
	logTurn(t, opts, "hot-s1", 2)
	u.Scan(storeTestNow + 30)
	coldInfo2, err := os.Stat(coldPathFile)
	if err != nil {
		t.Fatal(err)
	}
	if !coldInfo1.ModTime().Equal(coldInfo2.ModTime()) || coldInfo1.Size() != coldInfo2.Size() {
		t.Fatalf("hot-only scan rewrote cold archive: before=(%d,%v) after=(%d,%v)",
			coldInfo1.Size(), coldInfo1.ModTime(), coldInfo2.Size(), coldInfo2.ModTime())
	}
	if got := savedTurns(t, opts); got != 3 {
		t.Fatalf("savedTurns = %d, want 3", got)
	}

	// Update prices.toml and verify cold bucket is repriced on disk.
	cfgDir := opts.ConfigDir
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "prices.toml"), []byte("[models]\n\"claude-sonnet-4-5\" = [10, 50, 1]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	u2 := newUsageTracker(opts)
	u2.Scan(storeTestNow + 60)
	rep := u2.Query(30*86400, "agent", "", false, storeTestNow+60)
	// cold: 1000*10/1e6 + 100*50/1e6 = 0.015; hot (2 turns): 2*(100*10/1e6 + 10*50/1e6) = 0.003 => total 0.018
	if rep.Totals.Cost == nil || *rep.Totals.Cost < 0.0179 || *rep.Totals.Cost > 0.0181 {
		t.Fatalf("repriced total cost = %v, want ~0.018", rep.Totals.Cost)
	}
}

func TestNormalizeUsageBucketsFastPathAndLegacyRecovery(t *testing.T) {
	t.Parallel()
	ts := int64(storeTestNow - 900)
	// 1. Canonical buckets (including empty-provider pi bucket) skip reallocation.
	kClaude := bucketKeyWithProvider(ts, "claude", "anthropic", "claude-sonnet-4-5", "repo")
	kPi := bucketKeyWithProvider(ts, "pi", "", "claude-sonnet-4-5", "repo")
	canon := map[string]*UsageBucket{
		kClaude: {TS: ts, Kind: "claude", Provider: "anthropic", Model: "claude-sonnet-4-5", Repo: "repo", Usage: TokenUsage{Input: 10, Turns: 1}},
		kPi:     {TS: ts, Kind: "pi", Provider: "", Model: "claude-sonnet-4-5", Repo: "repo", Usage: TokenUsage{Input: 20, Turns: 1}},
	}
	got, changed := normalizeUsageBuckets(canon)
	if changed {
		t.Fatalf("expected canonical buckets to return changed=false")
	}
	if len(got) != 2 || got[kClaude].Usage.Input != 10 || got[kPi].Usage.Input != 20 {
		t.Fatalf("unexpected canonical output: %+v", got)
	}

	// 2. Uncanonical 5-part key with stripped provider recovers provider and merges duplicates.
	strippedKey := fmt.Sprintf("%d|pi|openrouter|model-x|repo", ts)
	normInput := map[string]*UsageBucket{
		strippedKey: {TS: ts, Kind: "pi", Provider: "", Model: "model-x", Repo: "repo", Usage: TokenUsage{Input: 30, Turns: 1}},
		kPi:         {TS: ts, Kind: "pi", Provider: "", Model: "claude-sonnet-4-5", Repo: "repo", Usage: TokenUsage{Input: 20, Turns: 1}},
	}
	got2, changed2 := normalizeUsageBuckets(normInput)
	if !changed2 {
		t.Fatalf("expected stripped provider bucket to normalize")
	}
	if got2[strippedKey] == nil || got2[strippedKey].Provider != "openrouter" {
		t.Fatalf("expected recovered provider=openrouter, got %+v", got2[strippedKey])
	}
}
