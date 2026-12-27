package state

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestUnknownKeysAndEmptySpellingsSurviveARoundTrip(t *testing.T) {
	t.Parallel()
	in := `{"number":7,"machine":"","note":null,"title":"x","extra":{"a":[1,2]}}`
	var pr PR
	if err := json.Unmarshal([]byte(in), &pr); err != nil {
		t.Fatal(err)
	}
	out, err := Marshal(pr)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"number":7,"title":"x","extra":{"a":[1,2]},"machine":"","note":null}` {
		t.Fatal(string(out))
	}
	// A field set since keeps its new value; one emptied is dropped.
	pr.Note, pr.Title = "landing", ""
	if out, _ = Marshal(pr); string(out) != `{"number":7,"note":"landing","extra":{"a":[1,2]},"machine":""}` {
		t.Fatal(string(out))
	}
}

func TestIDKeepsItsJSONType(t *testing.T) {
	t.Parallel()
	var qs []Question
	if err := json.Unmarshal([]byte(`[{"id":3,"question":"a"},{"id":"train-1-2","question":"b"}]`), &qs); err != nil {
		t.Fatal(err)
	}
	if n, ok := qs[0].ID.Number(); !ok || n != 3 || qs[1].ID.String() != "train-1-2" {
		t.Fatal(qs)
	}
	if _, ok := qs[1].ID.Number(); ok {
		t.Fatal("a text ID is not a number")
	}
	out, _ := Marshal(qs)
	if string(out) != `[{"id":3,"question":"a"},{"id":"train-1-2","question":"b"}]` {
		t.Fatal(string(out))
	}
}

func TestLoadAndSave(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Load(path)
	if err != nil || s.PRs != nil {
		t.Fatal(s, err)
	}
	s.Log = append(s.Log, LogEntry{"2026-12-01 09:00", "hello <world>"})
	s.Hosts = map[string]*Host{"w": {Reachable: true, Leases: []Lease{{State: "running", Minutes: Minutes{Text: "01:02"}}}}}
	if err := Save(path, s); err != nil {
		t.Fatal(err)
	}
	back, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if back.Log[0].Text != "hello <world>" || back.Hosts["w"].Leases[0].Minutes.String() != "01:02" || back.PRs == nil {
		t.Fatalf("%+v", back)
	}
	if !back.Hosts["w"].Activity() {
		t.Fatal("activity is known unless recorded otherwise")
	}
}

func TestRunnerSampleAndLogEntryFastPaths(t *testing.T) {
	t.Parallel()
	var samples []RunnerSample
	in := `[["2026-12-01 09:00",4,1.5],["2026-12-01 \"09:05\"",0,2]]`
	if err := json.Unmarshal([]byte(in), &samples); err != nil {
		t.Fatal(err)
	}
	if len(samples) != 2 || samples[0] != (RunnerSample{At: "2026-12-01 09:00", Running: 4, Waiting: 1.5}) ||
		samples[1] != (RunnerSample{At: `2026-12-01 "09:05"`, Running: 0, Waiting: 2}) {
		t.Fatalf("%+v", samples)
	}
	out, err := Marshal(samples)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != in {
		t.Fatalf("got %s, want %s", out, in)
	}
	var bad RunnerSample
	if err := json.Unmarshal([]byte(`["only",1]`), &bad); err == nil {
		t.Fatal("accepted 2-item runner sample")
	}
	entry := LogEntry{At: "2026-12-01 09:00", Text: `a < b & "c"`}
	raw, err := Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `["2026-12-01 09:00","a < b & \"c\""]` {
		t.Fatalf("got %s", raw)
	}
	var decoded LogEntry
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded != entry {
		t.Fatalf("got %+v, err=%v", decoded, err)
	}
	var plain LogEntry
	if err := json.Unmarshal([]byte(`["2026-12-01 09:00","plain text"]`), &plain); err != nil ||
		plain != (LogEntry{At: "2026-12-01 09:00", Text: "plain text"}) {
		t.Fatalf("got %+v, err=%v", plain, err)
	}
}

func TestDecodeKeepEdgeCases(t *testing.T) {
	t.Parallel()
	// Duplicate key: empty first, non-empty second should not keep empty in Extra.
	var pr PR
	if err := json.Unmarshal([]byte(`{"number":5,"note":null,"note":"kept"}`), &pr); err != nil {
		t.Fatal(err)
	}
	if pr.Note != "kept" || pr.Extra != nil {
		t.Fatalf("got %+v extra=%v", pr, pr.Extra)
	}
	// Duplicate key: non-empty first, empty second should preserve empty spelling.
	var pr2 PR
	if err := json.Unmarshal([]byte(`{"number":5,"note":"first","note":""}`), &pr2); err != nil {
		t.Fatal(err)
	}
	if pr2.Note != "" || string(pr2.Extra["note"]) != `""` {
		t.Fatalf("got %+v extra=%v", pr2, pr2.Extra)
	}
	// Escaped key name and case-folded known key.
	var pr3 PR
	if err := json.Unmarshal([]byte(`{"NUMBER":9,"t\u0069tle":"ok","ext\"k":1}`), &pr3); err != nil {
		t.Fatal(err)
	}
	if pr3.Number != 9 || pr3.Title != "ok" || string(pr3.Extra[`ext"k`]) != "1" {
		t.Fatalf("got %+v extra=%v", pr3, pr3.Extra)
	}
	// Invalid JSON / wrong type still errors.
	var pr4 PR
	if err := json.Unmarshal([]byte(`[1,2]`), &pr4); err == nil {
		t.Fatal("expected error for array")
	}
	// Null resets Extra.
	pr3.Extra = Extra{"x": json.RawMessage("1")}
	if err := json.Unmarshal([]byte(`null`), &pr3); err != nil || pr3.Extra != nil {
		t.Fatalf("null decode: err=%v extra=%v", err, pr3.Extra)
	}
}

// The hand-written Agent encoder keeps the fields it does not know.
func TestAgentLaunchRoundTrips(t *testing.T) {
	t.Parallel()
	at := 12.5
	raw, err := json.Marshal(Agent{Name: "a", LaunchHost: "h", LaunchedAt: &at, SeenAt: &at})
	if err != nil {
		t.Fatal(err)
	}
	var got Agent
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.LaunchHost != "h" || got.LaunchedAt == nil || *got.LaunchedAt != at || got.SeenAt == nil || *got.SeenAt != at {
		t.Fatalf("%s", raw)
	}
}

func TestFastPathMarshalMatchesPlainEncoding(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		fast  any
		plain any
	}{
		{"pr", PR{Number: 12, Title: `a < b & "c"`, Stage: "ready", Machine: "m1", Note: "ok"},
			plainPR(PR{Number: 12, Title: `a < b & "c"`, Stage: "ready", Machine: "m1", Note: "ok"})},
		{"pr-minimal", PR{Number: 0}, plainPR(PR{Number: 0})},
		{"machine", Machine{Name: "mac", OS: "macOS", Status: "busy", Task: "cert #1"},
			plainMachine(Machine{Name: "mac", OS: "macOS", Status: "busy", Task: "cert #1"})},
		{"cert-num", Cert{PR: 7, Target: "linux", Status: "pass", SHA: "abc", Host: "h", At: "now", PID: NumberID(42)},
			plainCert(Cert{PR: 7, Target: "linux", Status: "pass", SHA: "abc", Host: "h", At: "now", PID: NumberID(42)})},
		{"cert-text", Cert{PR: 7, PID: TextID("p-1")}, plainCert(Cert{PR: 7, PID: TextID("p-1")})},
		{"agent", Agent{Name: "w1", Status: "working", Started: "s", At: "a", PR: "#1", Task: "t", Machine: "m"},
			plainAgent(Agent{Name: "w1", Status: "working", Started: "s", At: "a", PR: "#1", Task: "t", Machine: "m"})},
		{"run", Run{ID: "r1", Status: "ok", Started: "s", At: "a", Host: "h", Cmd: "go test", Label: "unit"},
			plainRun(Run{ID: "r1", Status: "ok", Started: "s", At: "a", Host: "h", Cmd: "go test", Label: "unit"})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Marshal(tc.fast)
			if err != nil {
				t.Fatal(err)
			}
			want, err := Marshal(tc.plain)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Fatalf("got  %s\nwant %s", got, want)
			}
		})
	}
}

func TestRenameWithRetry(t *testing.T) {
	origSleep := renameRetrySleep
	renameRetrySleep = func(time.Duration) {}
	t.Cleanup(func() { renameRetrySleep = origSleep })

	transientErr := errors.New("sharing violation")
	permanentErr := errors.New("no such file")
	isTransient := func(err error) bool { return errors.Is(err, transientErr) }

	// Transient errors recover cleanly.
	attempts := 0
	if err := renameWithRetry("tmp", "dst", func(_, _ string) error {
		attempts++
		if attempts < 3 {
			return transientErr
		}
		return nil
	}, isTransient); err != nil {
		t.Fatalf("renameWithRetry transient recovery failed: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}

	// Non-retryable error returns immediately without retrying.
	attempts = 0
	if err := renameWithRetry("tmp", "dst", func(_, _ string) error {
		attempts++
		return permanentErr
	}, isTransient); !errors.Is(err, permanentErr) {
		t.Fatalf("got %v, want %v", err, permanentErr)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}

	// Exhausting transient retries returns the last error.
	attempts = 0
	if err := renameWithRetry("tmp", "dst", func(_, _ string) error {
		attempts++
		return transientErr
	}, isTransient); !errors.Is(err, transientErr) {
		t.Fatalf("got %v, want %v", err, transientErr)
	}
	if attempts != 16 {
		t.Fatalf("attempts = %d, want 16", attempts)
	}
}
