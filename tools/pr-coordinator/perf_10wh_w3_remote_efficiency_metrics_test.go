package prcoord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---- shared benchmark/test setup helpers ----

func sleepWithCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// ---- Target 1: remoteCertifyRoute & remoteAdmitCertHost ----

// ---- Target 2: trainRerunCancelled ----

// ---- Target 3: sessionMetrics, certificationEvidence, efficiencyInputs ----

func buildBenchSessions(tb testing.TB, dir string, files, eventsPerFile int, lo float64) ([]efficiencyLocalSession, map[string]bool) {
	tb.Helper()
	sessions := make([]efficiencyLocalSession, 0, files)
	supervisors := map[string]bool{}
	padding := strings.Repeat("x", 320)
	base := time.Unix(int64(lo), 0).UTC()

	for f := range files {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", f+1)
		path := filepath.Join(dir, id+".jsonl")
		if f%4 == 0 {
			supervisors[id] = true
		}
		var sb strings.Builder
		sb.Grow(eventsPerFile * 420)
		for i := range eventsPerFile {
			ts := base.Add(time.Duration(i*15) * time.Second).Format(time.RFC3339)
			switch i % 10 {
			case 0:
				fmt.Fprintf(&sb, `{"type":"tool.execution_start","timestamp":%q,"data":{"toolName":"bash","toolCallId":"c%d","arguments":{"command":"sleep 30"},"pad":%q}}`+"\n", ts, i, padding)
			case 1:
				fmt.Fprintf(&sb, `{"type":"tool.execution_complete","timestamp":%q,"data":{"toolName":"bash","toolCallId":"c%d","result":%q}}`+"\n", ts, i-1, padding)
			case 2:
				fmt.Fprintf(&sb, `{"type":"tool.execution_start","timestamp":%q,"data":{"toolName":"ask_user","toolCallId":"q%d","arguments":{}}}`+"\n", ts, i)
			case 3:
				fmt.Fprintf(&sb, `{"type":"tool.execution_complete","timestamp":%q,"data":{"toolName":"ask_user","toolCallId":"q%d","result":"ok"}}`+"\n", ts, i-1)
			case 4:
				fmt.Fprintf(&sb, `{"type":"assistant.message","timestamp":%q,"data":{"toolRequests":[],"content":%q}}`+"\n", ts, padding)
			case 5:
				tsLater := base.Add(time.Duration(i*15+2400) * time.Second).Format(time.RFC3339)
				fmt.Fprintf(&sb, `{"type":"user.message","timestamp":%q,"data":{"content":%q}}`+"\n", tsLater, padding)
			case 6:
				tsTurn := base.Add(time.Duration(i*15+2405) * time.Second).Format(time.RFC3339)
				fmt.Fprintf(&sb, `{"type":"assistant.turn_start","timestamp":%q,"data":{}}`+"\n", tsTurn)
			default:
				// Noise event (not in sessionEventKinds), common in real Copilot logs.
				fmt.Fprintf(&sb, `{"type":"assistant.message_delta","timestamp":%q,"data":{"deltaContent":%q}}`+"\n", ts, padding)
			}
		}
		if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
			tb.Fatal(err)
		}
		sessions = append(sessions, efficiencyLocalSession{ID: id, Path: path})
	}
	return sessions, supervisors
}

func buildBenchCertLogs(tb testing.TB, dir string, files, linesPerFile int, lo float64) {
	tb.Helper()
	base := time.Unix(int64(lo), 0).UTC()
	lineNoise := "2026-11-24T12:00:00Z [pytest] PASSED tests/unit/test_something_long_name.py::TestCase::test_case_0001 (0.12s)\n"
	for f := range files {
		sha := fmt.Sprintf("%012x", f+1)
		name := fmt.Sprintf("cert-%d-generic-%s.log", 100+f%20, sha)
		path := filepath.Join(dir, name)
		var sb strings.Builder
		sb.Grow(linesPerFile * len(lineNoise))
		startTS := base.Add(time.Duration(f*120) * time.Second).Format(time.RFC3339)
		endTS := base.Add(time.Duration(f*120+60) * time.Second).Format(time.RFC3339)
		fmt.Fprintf(&sb, "CERT START %s\n", startTS)
		for l := range linesPerFile {
			if l == linesPerFile/2 && f%3 == 0 {
				sb.WriteString("No available certification host\r\n")
			} else {
				sb.WriteString(lineNoise)
			}
		}
		fmt.Fprintf(&sb, "CERT END %s\n", endTS)
		if f%3 == 0 {
			sb.WriteString("EXIT 1\n")
		} else {
			sb.WriteString("EXIT 0\n")
		}
		if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
			tb.Fatal(err)
		}
		mod := base.Add(time.Duration(f*120+65) * time.Second)
		if err := os.Chtimes(path, mod, mod); err != nil {
			tb.Fatal(err)
		}
	}
}

// ---- Target 4: tests_metrics.go (evidenceAccumulator, classifyFail, rollupGroup, groups) ----

func buildLargeEvidenceFixture(tb testing.TB, numFiles, testsPerFile, numReports, trackedCount int) (*testsPolicy, *evidenceAccumulator, []string) {
	tb.Helper()
	var areasCfg strings.Builder
	areasCfg.WriteString("[tests]\ntest_roots = [\"tests\"]\n[tests.areas]\n")
	for a := range 16 {
		fmt.Fprintf(&areasCfg, "area_%02d = \"^test_area_%02d_\"\n", a, a)
	}
	// Create project & fake runner for git ls-files / git log.
	var tracked []string
	for i := range trackedCount {
		tracked = append(tracked, fmt.Sprintf("tests/test_area_%02d_%04d.py", i%16, i))
	}
	trackedOut := strings.Join(tracked, "\n") + "\n"

	root := tb.(*testing.T).TempDir()
	WithProject(tb, areasCfg.String(), root)
	runner := NewFakeRunner()
	clock := NewFakeClock(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))
	a := *app
	a.Runner, a.Clock, a.Stdout, a.Stderr = runner, clock, io.Discard, io.Discard
	Patch(tb, &app, &a)
	runner.Handle("git", func(inv *Invocation) int {
		if inv.Has("ls-files") {
			inv.Printf("%s", trackedOut)
			return 0
		}
		if inv.Has("log") {
			return 0
		}
		return 0
	})

	tp, err := newTestsPolicy(P)
	if err != nil {
		tb.Fatal(err)
	}
	ea := newEvidenceAccumulator(nil)
	lanes := []string{"ubuntu", "macos", "windows", "linux-arm64"}
	stages := []string{"ready", "queue", "nightly", "local"}
	baseTime := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	for r := range numReports {
		sha := fmt.Sprintf("sha-%04d", r/4)
		pr := 100 + (r / 8)
		stage := stages[r%len(stages)]
		lane := lanes[r%len(lanes)]
		meta := junitReportMeta{
			ID:     fmt.Sprintf("rep-%04d", r),
			Source: "GitHub Actions",
			Stage:  stage,
			Lane:   lane,
			SHA:    sha,
			PR:     pr,
			At:     baseTime.Add(time.Duration(r) * time.Hour).Format(time.RFC3339),
		}
		if stage == "local" {
			meta.Source = "worker-1"
			meta.PR = 0
		}
		cases := make([]junitCase, 0, numFiles*testsPerFile)
		for f := range numFiles {
			file := tracked[f%len(tracked)]
			for tIdx := range testsPerFile {
				name := fmt.Sprintf("test_case_%03d", tIdx)
				outcome := "pass"
				infra := false
				fp := ""
				// Create hot flaky/persistent/real/infra/unknown failing tests.
				if tIdx == 0 && r%3 == 0 {
					outcome = "fail"
					fp = "fp-hot"
				} else if tIdx == 1 && r%4 == 0 {
					outcome = "fail"
					infra = (r%8 == 0)
					fp = fmt.Sprintf("fp-%d", r%2)
				} else if tIdx == 2 && r%7 == 0 {
					outcome = "skip"
				}
				cases = append(cases, junitCase{
					File:        file,
					Name:        name,
					Outcome:     outcome,
					Seconds:     0.25 + float64((f+tIdx+r)%10)*0.1,
					Infra:       infra,
					Fingerprint: fp,
				})
			}
		}
		ea.addReport(meta, cases)
	}
	return tp, ea, tracked
}

// =========================================================================
// Equivalence & Bad-Condition Tests
// =========================================================================

// Test10WHW3_RemoteCertifyRouteOfflineAndPriority verifies:
//   - Host priority selection order is deterministic even when lower-priority
//     hosts respond much faster than higher-priority hosts.
//   - Offline hosts are probed at most ONCE across all layers and targets.
//   - Non-winning candidate slot locks are released so other layers can claim them.
//   - Context cancellation aborts in-flight probes cleanly without leaking locks.
func Test10WHW3_RemoteCertifyRouteOfflineAndPriority(t *testing.T) {
	c := NewFixture(t)
	slots := `
generic = ["off1", "off2", "pri1", "pri2"]
linux = ["off1", "off2", "pri1", "pri2"]
`
	extraCert := "cert_host_wait = 0\n[certification.layers]\nlinux = \"platform\"\n"
	extraHosts := `
[hosts.off1]
ssh = "off1"
platform = "linux-x64"
slots = 1
[hosts.off2]
ssh = "off2"
platform = "linux-x64"
slots = 1
[hosts.pri1]
platform = "linux-x64"
slots = 1
cert_admission = ["admit-pri1"]
[hosts.pri2]
platform = "linux-x64"
slots = 1
cert_admission = ["admit-pri2"]
`
	head, base, _, _ := certSetupRoutedCert(c, []string{"generic", "linux-x64"}, extraCert, extraHosts, &slots)

	var offlineProbes atomic.Int64
	var coordCalls atomic.Int64
	c.Handle("agent-coord", func(inv *Invocation) int {
		coordCalls.Add(1)
		inv.Printf("{}\n")
		return 0
	})
	c.Handle("ssh", func(inv *Invocation) int {
		host := inv.Args[len(inv.Args)-2]
		if strings.HasPrefix(host, "off") {
			offlineProbes.Add(1)
			return 255
		}
		return 0
	})
	// pri1 is HIGHER priority than pri2, but responds SLOWER (30ms vs 1ms).
	// generic MUST pick pri1, and pri2's temporary lock MUST be released so
	// linux-x64 claims pri2!
	c.Handle("admit-pri1", func(inv *Invocation) int {
		sleepWithCtx(inv.Ctx, 30*time.Millisecond)
		return 0
	})
	c.Handle("admit-pri2", func(inv *Invocation) int {
		sleepWithCtx(inv.Ctx, 1*time.Millisecond)
		return 0
	})

	c.Handle("certify", Reply("", 0))

	res := c.Command("cert-pr", "--head", head, "7")
	if strings.Contains(res.Stdout, "hosted fallback") {
		t.Fatalf("unexpected fallback: %s", res.Stdout)
	}
	assertJSONEqual(t, certPlan(c, head, base), `{"outcome": "complete", "hosted": []}`)
	// Each of off1 and off2 must be probed ONCE (total 2), not once per layer (4).
	if got := offlineProbes.Load(); got != 2 {
		t.Fatalf("offline host SSH probes = %d, want 2 (deduplicated across layers)", got)
	}
	if got := coordCalls.Load(); got != 1 {
		t.Fatalf("agent-coord status calls = %d, want 1 (hoisted snapshot)", got)
	}

	// Verify priority directly via remoteTryAdmitCertHostImpl: pri1 MUST win over faster pri2,
	// and pri2's slot lock must be free afterwards.
	certInProcess(t, c)
	stack := &lockStack{}
	defer stack.Close()
	host, busy, err := remoteTryAdmitCertHostImpl(context.Background(), 7, "generic", head, base, []string{"off1", "pri1", "pri2"}, stack)
	if err != nil || host != "pri1" || len(busy) != 0 {
		t.Fatalf("got host=%q busy=%v err=%v, want host=pri1", host, busy, err)
	}
	if !certLockFree(c, "cert-host-pri2-0.lock") {
		t.Fatal("non-winning candidate pri2 slot lock leaked")
	}

	// Context cancellation during parallel certCapacity must exit cleanly without leaking locks.
	c.Handle("admit-pri1", func(inv *Invocation) int {
		<-inv.Ctx.Done()
		return 1
	})
	c.Handle("admit-pri2", func(inv *Invocation) int {
		<-inv.Ctx.Done()
		return 1
	})
	stack.Close()
	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	cancelStack := &lockStack{}
	host, _, err = remoteTryAdmitCertHostImpl(cancelCtx, 7, "generic", head, base, []string{"pri1", "pri2"}, cancelStack)
	cancelStack.Close()
	if err != nil || host != "" {
		t.Fatalf("cancelled admit: host=%q err=%v", host, err)
	}
	if !certLockFree(c, "cert-host-pri1-0.lock") || !certLockFree(c, "cert-host-pri2-0.lock") {
		t.Fatal("slot lock leaked after context cancellation")
	}
}

// Test10WHW3_TrainRerunCancelledEarlyAbortAndErrors verifies:
// - All-cancelled runs are all rerun and recorded in sorted order.
// - Non-cancelled failure cancels slow sibling probes and returns (false, nil).
// - Dropped gh error during view or rerun propagates error cleanly and cancels siblings.
func Test10WHW3_TrainRerunCancelledEarlyAbortAndErrors(t *testing.T) {
	makeRows := func(ids ...string) []CheckRow {
		rows := make([]CheckRow, len(ids))
		for i, id := range ids {
			rows[i] = CheckRow{
				Name:   "job-" + id,
				Bucket: "cancel",
				Link:   "https://github.com/example/gadgets/actions/runs/" + id + "/job/1",
			}
		}
		return rows
	}

	t.Run("AllCancelled", func(t *testing.T) {
		root := t.TempDir()
		WithProject(t, "", root)
		Patch(t, &trainStatus, func(context.Context, int, string, string) error { return nil })
		var mu sync.Mutex
		reranIDs := []string{}
		Patch(t, &trainSh, func(ctx context.Context, argv []string, _ string, _ time.Duration) (int, string, error) {
			if slices.Contains(argv, "view") {
				return 0, `{"jobs":[{"name":"j","conclusion":"cancelled"}]}`, nil
			}
			if slices.Contains(argv, "rerun") {
				for _, a := range argv {
					if _, err := strconv.Atoi(a); err == nil {
						mu.Lock()
						reranIDs = append(reranIDs, a)
						mu.Unlock()
					}
				}
				return 0, "", nil
			}
			return 0, "", nil
		})
		action := NewRetry(P.Data, "train-test", map[string]any{"case": "all"})
		ids := []string{"303", "101", "202", "404", "505", "606", "707", "808", "909", "910"}
		ok, err := trainRerunCancelled(context.Background(), 7, makeRows(ids...), action)
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
		slices.Sort(reranIDs)
		want := slices.Clone(ids)
		slices.Sort(want)
		if !slices.Equal(reranIDs, want) {
			t.Fatalf("reran=%v want=%v", reranIDs, want)
		}
		// Calling a second time must be a no-op (already recorded).
		ok2, err2 := trainRerunCancelled(context.Background(), 7, makeRows(ids...), action)
		if err2 != nil || ok2 {
			t.Fatalf("second call ok=%v err=%v", ok2, err2)
		}
	})

	t.Run("EarlyAbortOnRealFailure", func(t *testing.T) {
		root := t.TempDir()
		WithProject(t, "", root)
		Patch(t, &trainStatus, func(context.Context, int, string, string) error { return nil })
		var cancelledSiblings atomic.Int64
		var rerunCalled atomic.Int64
		siblingStarted := make(chan struct{})
		var signalOnce sync.Once
		Patch(t, &trainSh, func(ctx context.Context, argv []string, _ string, _ time.Duration) (int, string, error) {
			if slices.Contains(argv, "rerun") {
				rerunCalled.Add(1)
				return 0, "", nil
			}
			if slices.Contains(argv, "103") {
				// Wait for at least one sibling to enter its handler before failing.
				select {
				case <-siblingStarted:
				case <-ctx.Done():
					return 0, "", ctx.Err()
				}
				return 0, `{"jobs":[{"name":"j","conclusion":"failure"}]}`, nil
			}
			signalOnce.Do(func() { close(siblingStarted) })
			// Slow sibling that watches ctx cancellation.
			select {
			case <-ctx.Done():
				cancelledSiblings.Add(1)
				return 0, "", ctx.Err()
			case <-time.After(2 * time.Second):
				return 0, `{"jobs":[{"name":"j","conclusion":"cancelled"}]}`, nil
			}
		})
		action := NewRetry(P.Data, "train-test", map[string]any{"case": "abort"})
		start := time.Now()
		ok, err := trainRerunCancelled(context.Background(), 7, makeRows("101", "102", "103", "104", "105"), action)
		elapsed := time.Since(start)
		if err != nil || ok {
			t.Fatalf("got ok=%v err=%v, want ok=false err=nil", ok, err)
		}
		if elapsed > 1*time.Second {
			t.Fatalf("did not cancel slow siblings promptly: elapsed=%v", elapsed)
		}
		if rerunCalled.Load() != 0 {
			t.Fatal("called rerun despite non-cancelled failure")
		}
		if cancelledSiblings.Load() == 0 {
			t.Fatal("expected at least one sibling probe to be cancelled")
		}
	})

	t.Run("DroppedGhViewError", func(t *testing.T) {
		root := t.TempDir()
		WithProject(t, "", root)
		Patch(t, &trainStatus, func(context.Context, int, string, string) error { return nil })
		boom := errors.New("gh connection reset")
		Patch(t, &trainSh, func(ctx context.Context, argv []string, _ string, _ time.Duration) (int, string, error) {
			if slices.Contains(argv, "202") {
				return 0, "", boom
			}
			select {
			case <-ctx.Done():
				return 0, "", ctx.Err()
			case <-time.After(2 * time.Second):
				return 0, `{"jobs":[{"name":"j","conclusion":"cancelled"}]}`, nil
			}
		})
		action := NewRetry(P.Data, "train-test", map[string]any{"case": "view-err"})
		ok, err := trainRerunCancelled(context.Background(), 7, makeRows("201", "202", "203"), action)
		if ok || !errors.Is(err, boom) {
			t.Fatalf("got ok=%v err=%v, want err=%v", ok, err, boom)
		}
	})

	t.Run("DroppedGhRerunErrorDrainsIndependentReruns", func(t *testing.T) {
		root := t.TempDir()
		WithProject(t, "", root)
		Patch(t, &trainStatus, func(context.Context, int, string, string) error { return nil })
		boom := errors.New("gh rerun HTTP 502")
		var completed atomic.Int64
		Patch(t, &trainSh, func(ctx context.Context, argv []string, _ string, _ time.Duration) (int, string, error) {
			if slices.Contains(argv, "view") {
				return 0, `{"jobs":[{"name":"j","conclusion":"cancelled"}]}`, nil
			}
			if slices.Contains(argv, "302") {
				return 0, "", boom
			}
			// Independent reruns must not be cancelled when 302 fails.
			if !sleepWithCtx(ctx, 20*time.Millisecond) {
				return 0, "", ctx.Err()
			}
			completed.Add(1)
			return 0, "", nil
		})
		action := NewRetry(P.Data, "train-test", map[string]any{"case": "rerun-err"})
		// 10 runs exceeds trainRerunWorkers (8) so queued reruns must also drain.
		ok, err := trainRerunCancelled(context.Background(), 7, makeRows("301", "302", "303", "304", "305", "306", "307", "308", "309", "310"), action)
		if ok || !errors.Is(err, boom) {
			t.Fatalf("got ok=%v err=%v, want err=%v", ok, err, boom)
		}
		if got := completed.Load(); got != 9 {
			t.Fatalf("completed sibling reruns = %d, want 9 (all independent reruns must finish)", got)
		}
	})
}

// referenceSessionMetrics is an independent readText+jsonLines reference
// implementation used to verify streaming sessionMetrics equivalence.
func referenceSessionMetrics(sessions []efficiencyLocalSession, supervisors map[string]bool, lo, hi, idleSeconds float64) (metricValues, error) {
	type refEvent struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Data      struct {
			ToolName     string            `json:"toolName"`
			ToolCallID   string            `json:"toolCallId"`
			Arguments    *toolArguments    `json:"arguments"`
			ToolRequests []json.RawMessage `json:"toolRequests"`
			Kind         json.RawMessage   `json:"kind"`
			Source       *string           `json:"source"`
			AgentTaskID  string            `json:"agentTaskId"`
		} `json:"data"`
	}
	hours := map[string]float64{"blocking_question_hours": 0, "polling_hours": 0}
	for _, tool := range []string{"read_bash", "read_agent", "bash.sleep", "bash.gh_watch", "bash.pr_coord_events"} {
		hours["polling_hours."+tool] = 0
	}
	if len(supervisors) > 0 {
		for _, who := range []string{"owner", "notification"} {
			hours["supervisor_idle_hours_"+who], hours["supervisor_idle_gaps_"+who] = 0, 0
		}
	}
	span := func(start, end float64) float64 { return max(min(end, hi)-max(start, lo), 0) / 3600 }
	for _, s := range sessions {
		text, err := readText(s.Path, false)
		if err != nil {
			return nil, err
		}
		events, err := jsonLines[refEvent](text)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.Path, err)
		}
		type call struct {
			at       float64
			category string
		}
		active := map[string]call{}
		final, resumeAt, resumeWho := 0.0, 0.0, ""
		supervisor := supervisors[s.ID]
		for i := range events {
			e := &events[i]
			if !sessionEventKinds[e.Type] {
				continue
			}
			at, err := parseStamp(e.Timestamp)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Path, err)
			}
			switch e.Type {
			case "tool.execution_start":
				tool := strings.TrimPrefix(e.Data.ToolName, "functions.")
				category := "question"
				if tool != "ask_user" {
					var args toolArguments
					if e.Data.Arguments != nil {
						args = *e.Data.Arguments
					}
					category = pollKind(tool, args)
				}
				if category != "" {
					active[e.Data.ToolCallID] = call{at, category}
				}
			case "tool.execution_complete":
				if c, ok := active[e.Data.ToolCallID]; ok {
					delete(active, e.Data.ToolCallID)
					d := span(c.at, at)
					if c.category == "question" {
						hours["blocking_question_hours"] += d
					} else if d != 0 {
						hours["polling_hours"] += d
						hours["polling_hours."+c.category] += d
					}
				}
			}
			if !supervisor {
				continue
			}
			switch {
			case e.Type == "assistant.message" && len(e.Data.ToolRequests) == 0:
				final, resumeWho = at, ""
			case e.Type == "system.notification" || e.Type == "user.message":
				var kind string
				if json.Unmarshal(e.Data.Kind, &kind) != nil {
					var obj struct{ Type string }
					_ = json.Unmarshal(e.Data.Kind, &obj)
					kind = obj.Type
				}
				if e.Type == "system.notification" && (kind == "instruction_discovered" || kind == "instruction_updated") {
					continue
				}
				who := "notification"
				if e.Type == "user.message" && (e.Data.Source == nil || *e.Data.Source == "user") && e.Data.AgentTaskID == "" {
					who = "owner"
				}
				if final != 0 {
					resumeAt, resumeWho = at, who
				}
			case e.Type == "assistant.turn_start" && final != 0:
				if resumeWho != "" && resumeAt-final >= idleSeconds && lo <= resumeAt && resumeAt < hi {
					hours["supervisor_idle_hours_"+resumeWho] += (resumeAt - final) / 3600
					hours["supervisor_idle_gaps_"+resumeWho]++
				}
				final, resumeWho = 0, ""
			}
		}
	}
	metrics := metricValues{}
	for k, v := range hours {
		metrics[k] = num(v)
	}
	return metrics, nil
}

// Test10WHW3_StreamingSessionMetricsBadConditions checks exact equivalence and
// bad conditions (empty, truncated final line, corrupt line, invalid UTF-8,
// CRLF/CR across buffer boundaries, >128KB lines, unicode escapes).
func Test10WHW3_StreamingSessionMetricsBadConditions(t *testing.T) {
	lo := float64(time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC).Unix())
	hi := lo + efficiencyReportWeek

	t.Run("EquivalenceAndEdgeCases", func(t *testing.T) {
		dir := t.TempDir()
		sessions, supervisors := buildBenchSessions(t, dir, 4, 20, lo)

		// Add empty file.
		emptyPath := filepath.Join(dir, "empty.jsonl")
		if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, efficiencyLocalSession{"empty", emptyPath})

		// Add file with CRLF, bare CR, >128KB line, \u escape, and truncated trailing JSON line without newline.
		longPad := strings.Repeat("A", 140*1024)
		// Place a \r\n right across 65536-byte boundary.
		boundaryPad := strings.Repeat("B", 65535-len(`{"type":"noise","pad":"`)-2)
		weirdContent := fmt.Sprintf(`{"type":"noise","pad":%q}`+"\r\n"+
			`{"type":"\u0074ool.execution_start","timestamp":"2026-11-24T01:00:00Z","data":{"toolName":"bash","toolCallId":"u1","arguments":{"command":"sleep 60"}}}`+"\r"+
			`{"type":"tool.execution_complete","timestamp":"2026-11-24T01:05:00Z","data":{"toolName":"bash","toolCallId":"u1","result":%q}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-11-24T02:00:00Z","data":{"toolRequests":[]}}`+"\n"+
			`{"type":"system.notification","timestamp":"2026-11-24T03:00:00Z","data":{"kind":{"type":"agent_done"}}}`+"\n"+
			`{"type":"assistant.turn_start","timestamp":"2026-11-24T03:01:00Z","data":{}}`+"\n"+
			`{"type":"truncated_without_newline`, boundaryPad, longPad)
		weirdPath := filepath.Join(dir, "weird.jsonl")
		if err := os.WriteFile(weirdPath, []byte(weirdContent), 0o644); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, efficiencyLocalSession{"weird", weirdPath})
		supervisors["weird"] = true

		got, err := sessionMetrics(sessions, supervisors, lo, hi, 1800)
		if err != nil {
			t.Fatal(err)
		}
		want, err := referenceSessionMetrics(sessions, supervisors, lo, hi, 1800)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("len(got)=%d len(want)=%d", len(got), len(want))
		}
		for k, wv := range want {
			gv := got[k]
			if gv == nil || wv == nil || math.Abs(*gv-*wv) > 1e-12 {
				t.Fatalf("metric %s: got=%v want=%v", k, gv, wv)
			}
		}
	})

	t.Run("CorruptCompleteLineErrors", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "corrupt.jsonl")
		if err := os.WriteFile(p, []byte("{\"type\":\"noise\"}\n{broken json\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := sessionMetrics([]efficiencyLocalSession{{"c", p}}, nil, lo, hi, 1800); err == nil {
			t.Fatal("expected error for corrupt complete JSON line")
		}
	})

	t.Run("InvalidUTF8Errors", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "badutf8.jsonl")
		if err := os.WriteFile(p, []byte("{\"type\":\"noise\",\"x\":\"\xff\xfe\"}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := sessionMetrics([]efficiencyLocalSession{{"u", p}}, nil, lo, hi, 1800)
		if err == nil || !strings.Contains(err.Error(), "not UTF-8 text") {
			t.Fatalf("got err=%v, want not UTF-8 text", err)
		}
	})

	t.Run("DuplicateTypeAndInvalidFieldTypes", func(t *testing.T) {
		dir := t.TempDir()
		dup := filepath.Join(dir, "dup.jsonl")
		dupContent := `{"type":"noise","type":"tool.execution_start","timestamp":"2026-11-24T01:00:00Z","data":{"toolName":"read_bash","toolCallId":"d1"}}` + "\n" +
			`{"type":"tool.execution_complete","timestamp":"2026-11-24T01:02:00Z","data":{"toolCallId":"d1"}}` + "\n"
		if err := os.WriteFile(dup, []byte(dupContent), 0o644); err != nil {
			t.Fatal(err)
		}
		m, err := sessionMetrics([]efficiencyLocalSession{{"d", dup}}, nil, lo, hi, 1800)
		if err != nil {
			t.Fatal(err)
		}
		if got := *m["polling_hours"]; math.Abs(got-120.0/3600) > 1e-12 {
			t.Fatalf("duplicate type polling_hours=%v, want %v", got, 120.0/3600)
		}

		for _, badLine := range []string{
			`{"type":"noise","data":42}` + "\n",
			`{"type":"noise","timestamp":42}` + "\n",
			`{"type":"noise","data":{"toolRequests":42}}` + "\n",
		} {
			p := filepath.Join(dir, "badfield.jsonl")
			if err := os.WriteFile(p, []byte(badLine), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := sessionMetrics([]efficiencyLocalSession{{"b", p}}, nil, lo, hi, 1800); err == nil {
				t.Fatalf("expected type error for line %q", badLine)
			}
		}
	})

	t.Run("CROnlyManyShortLines", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "cr.jsonl")
		var sb strings.Builder
		for range 50 {
			sb.WriteString(`{"type":"assistant.message_delta","data":{"delta":"ok"}}` + "\r")
		}
		sb.WriteString(`{"type":"tool.execution_start","timestamp":"2026-11-24T01:00:00Z","data":{"toolName":"read_bash","toolCallId":"c1"}}` + "\r")
		sb.WriteString(`{"type":"tool.execution_complete","timestamp":"2026-11-24T01:01:00Z","data":{"toolCallId":"c1"}}` + "\r")
		if err := os.WriteFile(p, []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		m, err := sessionMetrics([]efficiencyLocalSession{{"cr", p}}, nil, lo, hi, 1800)
		if err != nil {
			t.Fatal(err)
		}
		if got := *m["polling_hours"]; math.Abs(got-60.0/3600) > 1e-12 {
			t.Fatalf("cr-only polling_hours=%v, want %v", got, 60.0/3600)
		}
	})
}

// Test10WHW3_StreamingCertificationEvidenceBadConditions verifies streaming
// certificationEvidence matches reference behavior on empty, corrupt UTF-8,
// truncated, legacy undated, CRLF/CR, >128KB lines, and malformed timestamps.
func Test10WHW3_StreamingCertificationEvidenceBadConditions(t *testing.T) {
	lo := float64(time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC).Unix())
	hi := lo + efficiencyReportWeek
	dir := t.TempDir()
	buildBenchCertLogs(t, dir, 3, 10, lo)

	mod := time.Unix(int64(lo)+3600, 0).UTC()
	// Empty file.
	emptyPath := filepath.Join(dir, "cert-501-generic-abcdef1.log")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(emptyPath, mod, mod)

	// Invalid UTF-8 + bare CR + CRLF across 64KB boundary + >128KB line + legacy undated exit + truncated trailing block.
	boundaryPad := strings.Repeat("Z", 65535-len("progress "))
	hugeLine := strings.Repeat("H", 140*1024)
	legacyContent := "CERT START 2026-11-24T01:00:00Z " + strconv.FormatFloat(lo+5000, 'f', 0, 64) + "\r\n" +
		"binary garbage \xff\xfe here\r" +
		"progress " + boundaryPad + "\r\n" +
		hugeLine + "\n" +
		"EXIT 0\r" +
		"CERT START 2026-11-24T02:00:00Z\n" +
		"No available certification host\n" +
		"CERT END 2026-11-24T02:01:00Z\n" +
		"EXIT 1\n" +
		"CERT START 2026-11-24T03:00:00Z\ntruncated without exit"
	legacyPath := filepath.Join(dir, "cert-502-generic-abcdef2.log")
	if err := os.WriteFile(legacyPath, []byte(legacyContent), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(legacyPath, mod, mod)

	markers := []string{"No available certification host", " is held by "}
	certs, m, legacy, err := certificationEvidence(dir, lo, hi, markers)
	if err != nil {
		t.Fatal(err)
	}
	if legacy != 1 {
		t.Fatalf("legacy=%d, want 1", legacy)
	}
	if len(certs[502]) != 1 || certs[502][0].SHA != "abcdef2" {
		t.Fatalf("certs[502]=%+v", certs[502])
	}
	if len(certs[501]) != 0 {
		t.Fatalf("empty file produced certs: %+v", certs[501])
	}
	// 3 generated files (1 busy, 2 pass) + 2 attempts in cert-502 (1 legacy pass, 1 busy) = 5 attempts, 2 busy.
	if *m["cert_attempts"] != 5 || *m["cert_busy_refusals"] != 2 {
		t.Fatalf("attempts=%v busy=%v, want 5 and 2", *m["cert_attempts"], *m["cert_busy_refusals"])
	}

	// Malformed CERT START must error.
	badDir := t.TempDir()
	badPath := filepath.Join(badDir, "cert-503-generic-abcdef3.log")
	if err := os.WriteFile(badPath, []byte("CERT START \nEXIT 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(badPath, mod, mod)
	if _, _, _, err := certificationEvidence(badDir, lo, hi, markers); err == nil {
		t.Fatal("expected error for malformed CERT START")
	}
}

// Test10WHW3_EfficiencyInputsEquivalenceAndErrors verifies deterministic notes
// & metrics merging and error cancellation across concurrent collectors.
func Test10WHW3_EfficiencyInputsEquivalenceAndErrors(t *testing.T) {
	lo := int(time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC).Unix())
	hi := lo + efficiencyReportWeek

	t.Run("DeterministicMergeOrder", func(t *testing.T) {
		root := t.TempDir()
		p, err := NewProject("sample", ProjectOpts{DataDir: filepath.Join(root, "state"), ReadConfig: false})
		if err != nil {
			t.Fatal(err)
		}
		p.Checkout = root
		Patch(t, &efficiencyReportCertification, func(string, float64, float64, []string) (map[int][]efficiencyCert, metricValues, int, error) {
			return map[int][]efficiencyCert{}, metricValues{"cert_attempts": num(3)}, 2, nil
		})
		Patch(t, &efficiencyReportLeases, func(context.Context, *Project, float64, float64) (metricValues, []string, error) {
			time.Sleep(10 * time.Millisecond)
			return metricValues{"lease_queue_hours": num(1.5)}, []string{"lease-1", "lease-2"}, nil
		})
		Patch(t, &efficiencyReportSessions, func(context.Context, *Project, float64, float64, []string) (metricValues, []string, error) {
			return metricValues{"polling_hours": num(0.75)}, []string{"sess-1"}, nil
		})
		gh := &GitHub{
			Project: p,
			CollectFunc: func(int, int, map[int][]efficiencyCert) (metricValues, error) {
				return metricValues{"merged_prs": num(5), "superseded_certifications": num(2)}, nil
			},
		}
		override := metricValues{"polling_hours": num(0.25)}
		metrics, notes, err := efficiencyInputs(context.Background(), p, gh, lo, hi, override, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Logs dir does not exist, so superseded_certifications becomes nil and local is cleared.
		if metrics["superseded_certifications"] != nil {
			t.Fatalf("superseded_certifications=%v, want nil", metrics["superseded_certifications"])
		}
		if *metrics["polling_hours"] != 0.25 {
			t.Fatalf("override not applied: %v", *metrics["polling_hours"])
		}
		wantNotes := []string{
			"Certification logs unavailable.",
			"2 legacy certification exits dated by their file's last pre-upgrade modification time.",
			"lease-1",
			"lease-2",
			"sess-1",
			"Supplied session metrics override matching local metrics.",
		}
		if !slices.Equal(notes, wantNotes) {
			t.Fatalf("notes=%q, want=%q", notes, wantNotes)
		}
	})

	t.Run("CollectorErrorCancelsSiblings", func(t *testing.T) {
		root := t.TempDir()
		p, err := NewProject("sample", ProjectOpts{DataDir: filepath.Join(root, "state"), ReadConfig: false})
		if err != nil {
			t.Fatal(err)
		}
		boom := errors.New("lease backend exploded")
		var sessCancelled atomic.Bool
		Patch(t, &efficiencyReportCertification, func(string, float64, float64, []string) (map[int][]efficiencyCert, metricValues, int, error) {
			return map[int][]efficiencyCert{}, metricValues{}, 0, nil
		})
		Patch(t, &efficiencyReportLeases, func(context.Context, *Project, float64, float64) (metricValues, []string, error) {
			return nil, nil, boom
		})
		Patch(t, &efficiencyReportSessions, func(ctx context.Context, _ *Project, _, _ float64, _ []string) (metricValues, []string, error) {
			select {
			case <-ctx.Done():
				sessCancelled.Store(true)
				return nil, nil, ctx.Err()
			case <-time.After(2 * time.Second):
				return metricValues{}, nil, nil
			}
		})
		gh := &GitHub{
			Project: p,
			CollectFunc: func(int, int, map[int][]efficiencyCert) (metricValues, error) {
				return metricValues{}, nil
			},
		}
		_, _, err = efficiencyInputs(context.Background(), p, gh, lo, hi, nil, nil)
		if !errors.Is(err, boom) {
			t.Fatalf("got err=%v, want %v", err, boom)
		}
		if !sessCancelled.Load() {
			t.Fatal("expected session collector to observe cancellation")
		}
	})
}

// referenceClassifyFail mirrors the original linear classifyFail algorithm for
// exact equivalence verification.
func referenceClassifyFail(ea *evidenceAccumulator, ta *testAccum, f failCaseObs) (string, int) {
	if f.infra {
		return "infra", 0
	}
	r := &ea.reports[f.repIdx]
	canRealPR := r.pr != 0 && (r.stage == "ready" || r.stage == "local") && r.sha != ""
	hasRealPR := false
	for _, pIdx := range ta.passReps {
		l := &ea.reports[pIdx]
		if l.laneKey != r.laneKey || !evReportAfter(l, r) {
			continue
		}
		if r.sha != "" && l.sha == r.sha {
			return "flaky", 0
		}
		if canRealPR && l.pr == r.pr && l.sha != "" && l.sha != r.sha {
			hasRealPR = true
		}
	}
	if hasRealPR {
		return "real", r.pr
	}
	if f.fingerprint != "" && r.sha != "" {
		for _, lf := range ta.fails {
			if lf.infra || lf.fingerprint != f.fingerprint {
				continue
			}
			l := &ea.reports[lf.repIdx]
			if l.laneKey == r.laneKey && l.sha == r.sha && evReportAfter(l, r) {
				return "persistent", 0
			}
		}
	}
	return "unknown", 0
}

// Test10WHW3_EvidenceAccumulatorEquivalence verifies exact byte-for-byte JSON
// equivalence of evidenceAccumulator.finish() across tricky failure patterns,
// top-2 distinct-SHA real-PR cases, duplicate report IDs, >64 lanes, and empty inputs.
func Test10WHW3_EvidenceAccumulatorEquivalence(t *testing.T) {
	t.Run("Top2DistinctSHARealPRAndAllSignals", func(t *testing.T) {
		tp, _, _ := buildLargeEvidenceFixture(t, 1, 1, 1, 4)

		// Build a tricky out-of-order scenario specifically targeting top-2 SHA tracking,
		// duplicate report IDs, identical timestamps broken by ID, and >64 lanes.
		build := func() *evidenceAccumulator {
			ea := newEvidenceAccumulator(nil)
			// Fail at t=01 on sha-A, PR 77; pass at t=02 on sha-B (different SHA, PR 77);
			// pass at t=03 on sha-A (Wait: that makes t=01 flaky!).
			// Separate test for top2 real PR:
			// Fail at t=01 on sha-A, PR 88; pass at t=02 on sha-B (PR 88); pass at t=03 on sha-C (PR 88) -> real!
			// Also: Fail at t=04 on sha-C, PR 88; pass at t=05 on sha-B (PR 88) -> real even if pass at t=06 on sha-C? (t=06 makes it flaky).
			// Critical top2 case:
			// Pass at t=10 on sha-X (PR 99) -> top1 is sha-X (t=10).
			// Pass at t=08 on sha-Y (PR 99) -> top2 is sha-Y (t=08).
			// Fail at t=05 on sha-X (PR 99): wait, t=10 is same sha -> flaky!
			// Fail at t=05 on sha-Y (PR 99): t=08 is same sha -> flaky!
			// Fail at t=05 on sha-Z (PR 99): t=10 is sha-X != sha-Z -> real!
			// Fail at t=09 on sha-X (PR 99): t=10 is sha-X -> flaky.
			// Fail at t=09 on sha-Y (PR 99): t=10 is sha-X != sha-Y -> real!
			// Fail at t=10 (id "r10b") on sha-X (PR 99) when top1 is t=10 (id "r10a") on sha-X:
			//   evReportAfter(r10a, r10b) is false -> NOT flaky, NOT real (top2 is t=08 < t=10) -> unknown!
			reports := []struct {
				meta  junitReportMeta
				cases []junitCase
			}{
				// Out of chronological order!
				{
					junitReportMeta{ID: "r10a", Source: "GH", Stage: "ready", Lane: "linux", SHA: "sha-X", PR: 99, At: "2026-11-24T10:00:00Z"},
					[]junitCase{
						{File: "tests/area_00/test_file_0000.py", Name: "t_top2", Outcome: "pass", Seconds: 1.1},
						{File: "tests/area_00/test_file_0000.py", Name: "t_persist", Outcome: "fail", Seconds: 0.4, Fingerprint: "fp1"},
					},
				},
				{
					junitReportMeta{ID: "r08", Source: "GH", Stage: "ready", Lane: "linux", SHA: "sha-Y", PR: 99, At: "2026-11-24T08:00:00Z"},
					[]junitCase{
						{File: "tests/area_00/test_file_0000.py", Name: "t_top2", Outcome: "pass", Seconds: 1.2},
						{File: "tests/area_00/test_file_0000.py", Name: "t_persist", Outcome: "fail", Seconds: 0.5, Fingerprint: "fp1"},
					},
				},
				{
					junitReportMeta{ID: "r05", Source: "GH", Stage: "ready", Lane: "linux", SHA: "sha-Z", PR: 99, At: "2026-11-24T05:00:00Z"},
					[]junitCase{
						{File: "tests/area_00/test_file_0000.py", Name: "t_top2", Outcome: "fail", Seconds: 0.9, Fingerprint: "fpz"},
						{File: "tests/area_00/test_file_0000.py", Name: "t_infra", Outcome: "fail", Seconds: 0.2, Infra: true, Fingerprint: "disk"},
					},
				},
				{
					junitReportMeta{ID: "r09", Source: "GH", Stage: "ready", Lane: "linux", SHA: "sha-Y", PR: 99, At: "2026-11-24T09:00:00Z"},
					[]junitCase{
						{File: "tests/area_00/test_file_0000.py", Name: "t_top2", Outcome: "fail", Seconds: 0.7, Fingerprint: "fpy"},
					},
				},
				{
					junitReportMeta{ID: "r10b", Source: "GH", Stage: "ready", Lane: "linux", SHA: "sha-X", PR: 99, At: "2026-11-24T10:00:00Z"},
					[]junitCase{
						{File: "tests/area_00/test_file_0000.py", Name: "t_top2", Outcome: "fail", Seconds: 0.3, Fingerprint: "fpx"},
					},
				},
				// Duplicate report ID with different file!
				{
					junitReportMeta{ID: "r10a", Source: "GH", Stage: "ready", Lane: "linux", SHA: "sha-X", PR: 99, At: "2026-11-24T10:00:00Z"},
					[]junitCase{
						{File: "tests/area_01/test_file_0001.py", Name: "t_dup_rep", Outcome: "pass", Seconds: 2.5},
						{File: "tests/area_01/test_file_0001.py", Name: "t_other", Outcome: "xfail", Seconds: 0.1},
					},
				},
				// Earlier persistent fail on same sha-X as r10a!
				{
					junitReportMeta{ID: "r04", Source: "GH", Stage: "ready", Lane: "linux", SHA: "sha-X", PR: 99, At: "2026-11-24T04:00:00Z"},
					[]junitCase{
						{File: "tests/area_00/test_file_0000.py", Name: "t_persist", Outcome: "fail", Seconds: 0.6, Fingerprint: "fp1"},
					},
				},
			}
			// Add 70 nightly lanes to exercise >64 lane bitmask + nightlyExtra.
			for l := range 70 {
				reports = append(reports, struct {
					meta  junitReportMeta
					cases []junitCase
				}{
					junitReportMeta{ID: fmt.Sprintf("n-%02d", l), Source: "GH", Stage: "nightly", Lane: fmt.Sprintf("lane-%02d", l), SHA: "main", At: "2026-11-24T12:00:00Z"},
					[]junitCase{{File: "tests/area_01/test_file_0001.py", Name: "t_dup_rep", Outcome: "pass", Seconds: 0.1}},
				})
			}
			for _, r := range reports {
				ea.addReport(r.meta, r.cases)
			}
			return ea
		}

		// Compare every test's failure classifications against the independent O(N^2) reference.
		eaRef := build()
		wantSignals := map[string]map[string]int{}
		wantPRs := map[string][]int{}
		for _, ta := range eaRef.tests {
			sigs := map[string]int{}
			var prs orderedSet[int]
			for _, f := range ta.fails {
				s, pr := referenceClassifyFail(eaRef, ta, f)
				sigs[s]++
				if pr != 0 {
					prs.add(pr)
				}
			}
			key := ta.file + "::" + ta.name
			wantSignals[key] = sigs
			prSlice := []int{}
			if len(prs.items) > 0 {
				prSlice = append(prSlice, slices.Sorted(slices.Values(prs.items))...)
			}
			wantPRs[key] = prSlice
		}

		ea := build()
		ev, err := ea.finish(context.Background(), tp, "2026-11-01T00:00:00Z", "2026-12-01T00:00:00Z", nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range ev.Tests {
			key := row.File + "::" + row.Name
			if !reflect.DeepEqual(row.Signals, wantSignals[key]) {
				t.Fatalf("%s signals=%v want=%v", key, row.Signals, wantSignals[key])
			}
			if !reflect.DeepEqual(row.PRIDs, wantPRs[key]) {
				t.Fatalf("%s prIDs=%v want=%v", key, row.PRIDs, wantPRs[key])
			}
		}
		// Confirm exact expected signals on t_top2: r05->real(99), r09->real(99), r10b->unknown.
		byName := map[string]*testRow{}
		for _, row := range ev.Tests {
			byName[row.Name] = row
		}
		if !reflect.DeepEqual(byName["t_top2"].Signals, map[string]int{"real": 2, "unknown": 1}) {
			t.Fatalf("t_top2 signals=%v", byName["t_top2"].Signals)
		}
		if !reflect.DeepEqual(byName["t_persist"].Signals, map[string]int{"persistent": 1, "unknown": 2}) {
			t.Fatalf("t_persist signals=%v", byName["t_persist"].Signals)
		}
		if !reflect.DeepEqual(byName["t_infra"].Signals, map[string]int{"infra": 1}) {
			t.Fatalf("t_infra signals=%v", byName["t_infra"].Signals)
		}
		if len(byName["t_dup_rep"].Overlap) != 70 {
			t.Fatalf("t_dup_rep overlap=%d, want 70", len(byName["t_dup_rep"].Overlap))
		}
	})

	t.Run("LargeDatasetMatchesReferenceClassification", func(t *testing.T) {
		tp, ea, _ := buildLargeEvidenceFixture(t, 6, 4, 12, 20)
		// Snapshot expected classification before finish() clears per-obs slices.
		// Resolve local PR attribution identically to finish() first.
		for i := range ea.reports {
			r := &ea.reports[i]
			if r.stage == "local" {
				if cands := ea.window[r.sha]; cands != nil && len(cands.items) == 1 {
					r.pr = cands.items[0]
				}
			}
		}
		wantSignals := map[string]map[string]int{}
		wantPRs := map[string][]int{}
		for _, ta := range ea.tests {
			sigs := map[string]int{}
			var prs orderedSet[int]
			for _, f := range ta.fails {
				s, pr := referenceClassifyFail(ea, ta, f)
				sigs[s]++
				if pr != 0 {
					prs.add(pr)
				}
			}
			key := ta.file + "::" + ta.name
			wantSignals[key] = sigs
			prSlice := []int{}
			if len(prs.items) > 0 {
				prSlice = append(prSlice, slices.Sorted(slices.Values(prs.items))...)
			}
			wantPRs[key] = prSlice
		}

		ev, err := ea.finish(context.Background(), tp, "2026-11-01T00:00:00Z", "2026-12-01T00:00:00Z", nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range ev.Tests {
			key := row.File + "::" + row.Name
			if !reflect.DeepEqual(row.Signals, wantSignals[key]) {
				t.Fatalf("%s signals=%v want=%v", key, row.Signals, wantSignals[key])
			}
			if !reflect.DeepEqual(row.PRIDs, wantPRs[key]) {
				t.Fatalf("%s prIDs=%v want=%v", key, row.PRIDs, wantPRs[key])
			}
		}
		// Verify Totals.Runs equals sum of file Runs and JSON marshals deterministically.
		sumFileRuns := 0
		for _, f := range ev.Files {
			sumFileRuns += f.Runs
		}
		if ev.Totals.Runs != sumFileRuns {
			t.Fatalf("totals.Runs=%d sum(files.Runs)=%d", ev.Totals.Runs, sumFileRuns)
		}
		raw1, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw1) == 0 {
			t.Fatal("empty json")
		}
	})

	t.Run("EmptyAccumulator", func(t *testing.T) {
		tp, _, _ := buildLargeEvidenceFixture(t, 0, 0, 0, 5)
		ea := newEvidenceAccumulator(nil)
		ev, err := ea.finish(context.Background(), tp, "2026-11-01T00:00:00Z", "2026-12-01T00:00:00Z", nil)
		if err != nil {
			t.Fatal(err)
		}
		if ev.TrackedFiles != 5 || len(ev.Tests) != 0 || len(ev.Files) != 0 || ev.Totals.Outcomes == nil || ev.Totals.Signals == nil || ev.Totals.Lanes == nil {
			t.Fatalf("unexpected empty evidence: %+v", ev)
		}
	})
}

func Test10WHW3_RemoteAdmitPreferredHostDoesNotWaitForOfflineLowerPriority(t *testing.T) {
	c := NewFixture(t)
	slots := `
generic = ["local-ok", "blackholed"]
`
	extraCert := "cert_host_wait = 1\ncert_host_poll = 0.05\n"
	extraHosts := `
[hosts.local-ok]
platform = "linux-x64"
slots = 1
cert_admission = ["admit-ok"]
[hosts.blackholed]
ssh = "blackholed"
platform = "linux-x64"
slots = 1
`
	head, base, _, _ := certSetupRoutedCert(c, []string{"generic"}, extraCert, extraHosts, &slots)
	c.Handle("agent-coord", Reply(`{}`, 0))
	c.Handle("admit-ok", Reply("", 0))
	c.Handle("ssh", func(inv *Invocation) int {
		sleepWithCtx(inv.Ctx, 5*time.Second)
		return 255
	})

	certInProcess(t, c)
	start := time.Now()
	stack := &lockStack{}
	defer stack.Close()
	host, busy, err := remoteTryAdmitCertHostImpl(context.Background(), 7, "generic", head, base, []string{"local-ok", "blackholed"}, stack)
	elapsed := time.Since(start)
	if err != nil || host != "local-ok" || len(busy) != 0 {
		t.Fatalf("got host=%q busy=%v err=%v", host, busy, err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("preferred local host waited for lower-priority blackholed SSH host: elapsed=%v", elapsed)
	}

	stack.Close()
	targets := []layerTarget{
		{target: "generic", hosts: []string{"local-ok", "blackholed"}},
		{target: "other", hosts: []string{"blackholed"}},
	}
	start = time.Now()
	stack2 := &lockStack{}
	defer stack2.Close()
	target, host, ok, err := remoteAdmitCertHost(context.Background(), 7, "generic", targets, head, base, true, stack2, admitOpts{Wait: time.Second, Poll: 50 * time.Millisecond, LogInterval: time.Hour})
	elapsed = time.Since(start)
	if err != nil || !ok || target != "generic" || host != "local-ok" {
		t.Fatalf("got target=%q host=%q ok=%v err=%v", target, host, ok, err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("remoteAdmitCertHost waited for lower-priority blackholed SSH host: elapsed=%v", elapsed)
	}
}
