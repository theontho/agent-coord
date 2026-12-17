package prcoord

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// fullState carries every key any command writes into state.json, keys
// no command models (top level and nested) and empty values spelled as
// their writers spelled them.
const fullState = `{
 "updated": "2026-12-01 10:00",
 "headline": "Landing #7",
 "prs": [{"number": 7, "title": "Fix", "stage": "ready", "machine": "", "note": null, "reviewer": "x"}],
 "machines": [{"name": "worker", "os": "linux", "status": "busy", "task": "cert #7"}],
 "log": [["2026-12-01 09:00", "train: #7 queued"]],
 "certs": [{"pr": 7, "target": "generic", "status": "pass", "sha": "aaaaaaaaa", "host": null, "at": "2026-12-01 09:30", "pid": 42, "log": "cert.log"}],
 "agents": [{"name": "impl-1", "status": "working", "started": "2026-12-01 08:00", "at": "2026-12-01 09:00", "pr": "#9", "task": "review", "machine": "worker", "updated": "old"}],
 "runs": [{"id": "rt-1", "status": "running", "started": "2026-12-01 09:10", "at": "2026-12-01 09:10", "host": "worker", "cmd": "just test", "label": "#7", "exit": 0}],
 "hosts": {"worker": {"reachable": true, "leases": [{"id": "L1", "state": "held", "cores": 2, "mem": "4.0G", "minutes": 5, "label": "dev: build", "pid": 17}], "locks": ["gpu"], "summary": "cores busy now (measured): 1.5", "load": [0.5, 1]}},
 "hosts_at": "2026-12-01 09:59:00",
 "hosts_observed_at": 1795000000.5,
 "controller_locks": [],
 "host_idle": {"other": {"since": 1795000000.5, "id": "abc", "notified": false}},
 "graph": {"nodes": [{"n": 7, "title": "Fix", "draft": false, "queue": null, "merge": "CLEAN", "holder": false, "labels": []}], "conflicts": [], "waits": [], "at": "2026-12-01 09:00", "edges": []},
 "runners": {"running": {"linux": 1}, "waiting": {}, "by_kind": {}, "oldest_wait_min": {}, "at": "09:58:00"},
 "runner_history": [["09:58:00", 1, 0]],
 "cert_runs": {"7:generic": {"state": "pass"}}
}`

// stateDiff reports the keys whose values differ between two state.json
// documents, ignoring the keys a command rewrites by design. A missing key
// equals null.
func stateDiff(t *testing.T, before, after map[string]json.RawMessage, rewritten ...string) []string {
	t.Helper()
	skip := map[string]bool{"updated": true, "machines": true}
	for _, k := range rewritten {
		skip[k] = true
	}
	var diff []string
	for _, k := range slices.Sorted(maps.Keys(before)) {
		if !skip[k] && !sameJSON(t, before[k], after[k]) {
			diff = append(diff, k+": "+string(before[k])+" -> "+string(after[k]))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(after)) {
		if _, ok := before[k]; !ok && !skip[k] {
			diff = append(diff, "added "+k)
		}
	}
	return diff
}

// sameJSON compares two JSON texts by value, ignoring key order and
// formatting; an empty text is null.
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	decode := func(text []byte) any {
		if len(text) == 0 {
			return nil
		}
		var v any
		if err := json.Unmarshal(text, &v); err != nil {
			t.Fatalf("%v: %s", err, text)
		}
		return v
	}
	return reflect.DeepEqual(decode(a), decode(b))
}

func TestStateUpdatesKeepEveryKeyOtherWritersPutThere(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig("\n[hosts.worker]\nssh = \"worker-alias\"\nagent_coord = true\n[hosts.other]\nssh = \"other-alias\"\n")
	c.Handle("ssh", Reply("", 0))
	Patch(t, &collectHostsRun, func(cmd []string, timeout float64) string {
		return `{"leases": [{"id": "L2", "agent": "dev", "label": "test", "cores": 1, "mem": 1073741824, "granted": 0}], "queue": [], "busy_cores": 0.5, "locks": {}}`
	})
	original := decodeJSON[map[string]json.RawMessage](t, fullState)
	// extra is the JSON text of a key the typed record keeps without modelling.
	extra := func(e state.Extra, key string) string { return string(e[key]) }
	for _, step := range []struct {
		args      []string
		rewritten []string
		check     func(after *state.State) bool
	}{
		{[]string{"pr", "--note", "landing", "7", "queued"}, []string{"prs"}, func(after *state.State) bool {
			pr := after.PRs[0]
			_, hasMachine := pr.Extra["machine"]
			return pr.Stage == "queued" && pr.Note == "landing" && extra(pr.Extra, "reviewer") == `"x"` &&
				(hasMachine || pr.Machine != "") && pr.Title == "Fix"
		}},
		{[]string{"pr", "8", "todo"}, []string{"prs"}, func(after *state.State) bool {
			return len(after.PRs) == 2 && sameJSON(t, []byte(mustJSON(t, after.PRs[0])),
				[]byte(`{"number": 7, "title": "Fix", "stage": "ready", "machine": "", "note": null, "reviewer": "x"}`))
		}},
		{[]string{"agent", "--task", "fix", "impl-1", "waiting"}, []string{"agents"}, func(after *state.State) bool {
			g := after.Agents[0]
			return g.Status == "waiting" && g.Task == "fix" && extra(g.Extra, "updated") == `"old"` && g.Machine == "worker"
		}},
		{[]string{"log", "--", "-v", "text"}, []string{"log"}, func(after *state.State) bool {
			return len(after.Log) == 2 && after.Log[0] == state.LogEntry{At: "2026-12-01 09:00", Text: "train: #7 queued"} &&
				after.Log[1].Text == "-v text"
		}},
		{[]string{"cert-state", "--target", "generic", "--sha", "bbbbbbbbb", "7", "running"}, []string{"certs"}, func(after *state.State) bool {
			cert := after.Certs[0]
			pid, isNumber := cert.PID.Number()
			return cert.SHA == "bbbbbbbbb" && extra(cert.Extra, "log") == `"cert.log"` && isNumber && pid == 42
		}},
		{[]string{"run-state", "rt-1", "done"}, []string{"runs"}, func(after *state.State) bool {
			r := after.Runs[0]
			return r.Status == "done" && extra(r.Extra, "exit") == "0" && r.Cmd == "just test"
		}},
		{[]string{"headline", "Landing", "#8"}, []string{"headline"}, func(after *state.State) bool { return after.Headline == "Landing #8" }},
		{[]string{"hosts"}, []string{"hosts", "hosts_at", "hosts_observed_at", "controller_locks", "host_idle"}, func(after *state.State) bool {
			worker, other := after.Hosts["worker"], after.Hosts["other"]
			return worker != nil && worker.Reachable && len(worker.Leases) > 0 && worker.Leases[0].ID == "L2" &&
				other != nil && other.Reachable
		}},
	} {
		c.WriteFile(c.DataPath("state.json"), fullState)
		c.Command(step.args...)
		text := c.ReadFile(c.DataPath("state.json"))
		after := decodeJSON[map[string]json.RawMessage](t, text)
		if diff := stateDiff(t, original, after, step.rewritten...); len(diff) > 0 {
			t.Errorf("%s lost or changed:\n%s", strings.Join(step.args, " "), strings.Join(diff, "\n"))
		}
		if typed := decodeJSON[state.State](t, text); !step.check(&typed) {
			t.Errorf("%s: unexpected result %s", strings.Join(step.args, " "), text)
		}
	}
}

func TestCorruptStateIsReportedNotReplaced(t *testing.T) {
	c := NewFixture(t)
	c.Command("status")
	c.WriteFile(c.DataPath("state.json"), `{"prs": [{"number": "seven"}]}`)
	r := c.Invoke("pr", "7", "queued")
	if r.Code != 1 || !strings.Contains(r.Stderr, "state.json") {
		t.Fatalf("%d %q", r.Code, r.Stderr)
	}
	if c.ReadFile(c.DataPath("state.json")) != `{"prs": [{"number": "seven"}]}` {
		t.Fatal("state.json was replaced")
	}
}

func TestQuestionsKeepIDTypesAndUnknownKeys(t *testing.T) {
	c := NewFixture(t)
	c.Command("status")
	c.WriteFile(c.DataPath("questions.json"), `[{"id": 4, "question": "old?", "answer": null, "pr": "", "via": "mail"}]`)
	if out := c.Command("ask", "--owner", "--default", "no", "Ship it?").Stdout; out != "5\n" {
		t.Fatal(out)
	}
	c.Command("answer", "5", "yes")
	text := c.ReadFile(c.DataPath("questions.json"))
	// The untouched question keeps its exact keys and values.
	if raw := decodeJSON[[]json.RawMessage](t, text); len(raw) != 2 ||
		!sameJSON(t, raw[0], []byte(`{"id": 4, "question": "old?", "answer": null, "pr": "", "via": "mail"}`)) {
		t.Fatal(text)
	}
	if q := decodeJSON[[]state.Question](t, text)[1]; func() bool { n, ok := q.ID.Number(); return !ok || n != 5 }() ||
		q.Answer != "yes" || q.Default != "no" {
		t.Fatal(text)
	}
	c.Command("ask", "--machine", "worker", "--pr", "#7", "Split it?")
	agent := readJSONFile[[]state.Question](t, c.DataPath("agent_questions.json"))
	if q := agent[0]; func() bool { _, isNumber := q.ID.Number(); return isNumber }() || len(q.ID.String()) != 32 ||
		q.Agent != "worker" || q.PR != "#7" {
		t.Fatal(mustJSON(t, agent))
	}
	c.Command("answer", agent[0].ID.String(), "no")
	if readJSONFile[[]state.Question](t, c.DataPath("agent_questions.json"))[0].Answer != "no" {
		t.Fatal("agent question not answered")
	}
	if r := c.Invoke("answer", "99", "x"); r.Code != 1 || !strings.Contains(r.Stderr, "unknown question 99") {
		t.Fatalf("%d %q", r.Code, r.Stderr)
	}
}
