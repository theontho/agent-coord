package main

import (
	"strings"
	"testing"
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
// documents, ignoring the keys a command rewrites by design.
func stateDiff(t *testing.T, before, after *Map, rewritten ...string) []string {
	t.Helper()
	skip := map[string]bool{"updated": true, "machines": true}
	for _, k := range rewritten {
		skip[k] = true
	}
	var diff []string
	for _, k := range before.Keys() {
		if !skip[k] && !JSONEqual(before.Get(k), after.Get(k)) {
			diff = append(diff, k+": "+JSONCompact(before.Get(k))+" -> "+JSONCompact(after.Get(k)))
		}
	}
	for _, k := range after.Keys() {
		if !before.Has(k) && !skip[k] {
			diff = append(diff, "added "+k)
		}
	}
	return diff
}

func TestStateUpdatesKeepEveryKeyOtherWritersPutThere(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig("\n[hosts.worker]\nssh = \"worker-alias\"\nagent_coord = true\n[hosts.other]\nssh = \"other-alias\"\n")
	c.Handle("ssh", Reply("", 0))
	Patch(t, &collectHostsRun, func(cmd []string, timeout float64) string {
		return `{"leases": [{"id": "L2", "agent": "dev", "label": "test", "cores": 1, "mem": 1073741824, "granted": 0}], "queue": [], "busy_cores": 0.5, "locks": {}}`
	})
	original := Must(fullState).(*Map)
	for _, step := range []struct {
		args      []string
		rewritten []string
		check     func(after *Map) bool
	}{
		{[]string{"pr", "--note", "landing", "7", "queued"}, []string{"prs"}, func(after *Map) bool {
			pr := IdxMap(after, "prs", 0)
			return pr.Str("stage") == "queued" && pr.Str("note") == "landing" && pr.Str("reviewer") == "x" &&
				pr.Has("machine") && pr.Str("title") == "Fix"
		}},
		{[]string{"pr", "8", "todo"}, []string{"prs"}, func(after *Map) bool {
			return len(after.List("prs")) == 2 && JSONEqual(IdxMap(after, "prs", 0), original.List("prs")[0])
		}},
		{[]string{"agent", "--task", "fix", "impl-1", "waiting"}, []string{"agents"}, func(after *Map) bool {
			g := IdxMap(after, "agents", 0)
			return g.Str("status") == "waiting" && g.Str("task") == "fix" && g.Str("updated") == "old" && g.Str("machine") == "worker"
		}},
		{[]string{"log", "--", "-v", "text"}, []string{"log"}, func(after *Map) bool {
			log := after.List("log")
			return len(log) == 2 && JSONEqual(log[0], original.List("log")[0]) && Idx(log[1], 1) == "-v text"
		}},
		{[]string{"cert-state", "--target", "generic", "--sha", "bbbbbbbbb", "7", "running"}, []string{"certs"}, func(after *Map) bool {
			cert := IdxMap(after, "certs", 0)
			return cert.Str("sha") == "bbbbbbbbb" && cert.Str("log") == "cert.log" && JSONEqual(cert.Get("pid"), 42)
		}},
		{[]string{"run-state", "rt-1", "done"}, []string{"runs"}, func(after *Map) bool {
			r := IdxMap(after, "runs", 0)
			return r.Str("status") == "done" && JSONEqual(r.Get("exit"), 0) && r.Str("cmd") == "just test"
		}},
		{[]string{"headline", "Landing", "#8"}, []string{"headline"}, func(after *Map) bool { return after.Str("headline") == "Landing #8" }},
		{[]string{"hosts"}, []string{"hosts", "hosts_at", "hosts_observed_at", "controller_locks", "host_idle"}, func(after *Map) bool {
			worker := IdxMap(after, "hosts", "worker")
			return worker.Truthy("reachable") && IdxStr(worker, "leases", 0, "id") == "L2" && IdxMap(after, "hosts", "other").Truthy("reachable")
		}},
	} {
		c.WriteFile(c.DataPath("state.json"), fullState)
		c.Command(step.args...)
		after := c.ReadJSON(c.DataPath("state.json")).(*Map)
		if diff := stateDiff(t, original, after, step.rewritten...); len(diff) > 0 {
			t.Errorf("%s lost or changed:\n%s", strings.Join(step.args, " "), strings.Join(diff, "\n"))
		}
		if !step.check(after) {
			t.Errorf("%s: unexpected result %s", strings.Join(step.args, " "), JSONCompact(after))
		}
	}
}

func TestCorruptStateIsReportedNotReplaced(t *testing.T) {
	c := NewFixture(t)
	c.Command("status")
	c.WriteFile(c.DataPath("state.json"), `{"prs": [{"number": "seven"}]}`)
	r := c.Try("pr", "7", "queued")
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
	got := c.ReadJSON(c.DataPath("questions.json"))
	if !JSONEqual(Idx(got, 0), Must(`{"id": 4, "question": "old?", "answer": null, "pr": "", "via": "mail"}`)) {
		t.Fatal(JSONCompact(got))
	}
	if q := IdxMap(got, 1); !JSONEqual(q.Get("id"), 5) || q.Str("answer") != "yes" || q.Str("default") != "no" {
		t.Fatal(JSONCompact(q))
	}
	c.Command("ask", "--machine", "worker", "--pr", "#7", "Split it?")
	agent := c.ReadJSON(c.DataPath("agent_questions.json"))
	if q := IdxMap(agent, 0); len(q.Str("id")) != 32 || q.Str("agent") != "worker" || q.Str("pr") != "#7" {
		t.Fatal(JSONCompact(agent))
	}
	c.Command("answer", IdxStr(agent, 0, "id"), "no")
	if IdxStr(c.ReadJSON(c.DataPath("agent_questions.json")), 0, "answer") != "no" {
		t.Fatal("agent question not answered")
	}
	if r := c.Try("answer", "99", "x"); r.Code != 1 || !strings.Contains(r.Stderr, "unknown question 99") {
		t.Fatalf("%d %q", r.Code, r.Stderr)
	}
}
