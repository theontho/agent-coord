package state

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestUnknownKeysAndEmptySpellingsSurviveARoundTrip(t *testing.T) {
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
}
