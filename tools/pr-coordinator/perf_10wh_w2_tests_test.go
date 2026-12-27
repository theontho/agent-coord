package prcoord

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// ---- Shared test/benchmark helpers ----

func setup10WHW2Project(tb testing.TB, extraTOML string) (*Project, *testsPolicy) {
	tb.Helper()
	root := tb.TempDir()
	checkout := filepath.Join(root, "checkout")
	data := filepath.Join(root, "state")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.MkdirAll(data, 0o755); err != nil {
		tb.Fatal(err)
	}
	cfgText := fmt.Sprintf("[github]\nrepo = \"example/gadgets\"\nowner = \"owner\"\nbase_branch = \"main\"\n[paths]\ncheckout = %s\n", jsonQuote(checkout)) + extraTOML
	cfgPath := filepath.Join(root, "project.toml")
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o644); err != nil {
		tb.Fatal(err)
	}
	p, err := NewProject("gadgets", ProjectOpts{ConfigFile: cfgPath, DataDir: data, ReadConfig: true})
	if err != nil {
		tb.Fatal(err)
	}
	oldP := P
	P = p
	tb.Cleanup(func() { P = oldP })
	tp, err := newTestsPolicy(p)
	if err != nil {
		tb.Fatal(err)
	}
	return p, tp
}

type stubJobsSource struct {
	jobs []actionsJob
}

func (s *stubJobsSource) Jobs(_ context.Context, _ int64, _ int) ([]actionsJob, error) {
	return s.jobs, nil
}

func makeZippedJUnit(tb testing.TB, xmlBody []byte) []byte {
	tb.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	fw, err := zw.Create("junit.xml")
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := fw.Write(xmlBody); err != nil {
		tb.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		tb.Fatal(err)
	}
	return buf.Bytes()
}

func makeJUnitXML(numCases int) []byte {
	var b bytes.Buffer
	b.Grow(numCases * 110)
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><testsuites><testsuite name="pytest" tests="`)
	b.WriteString(strconv.Itoa(numCases))
	b.WriteString(`">`)
	for i := range numCases {
		mod := i % 100
		cls := i % 20
		fmt.Fprintf(&b, `<testcase classname="tests.pkg_%02d.test_mod_%02d.TestSuite%02d" name="test_case_%d[param&amp;x&lt;y]" time="%d.%03d"`,
			mod/10, mod, cls, i, (i % 3), (i*7)%1000)
		switch i % 25 {
		case 0:
			b.WriteString(`><failure message="AssertionError: expected 12345 != 0xdeadbeef">Traceback line 1\nAssertionError: expected 12345 != 0xdeadbeef</failure></testcase>`)
		case 1:
			b.WriteString(`><skipped message="platform skip"/></testcase>`)
		default:
			b.WriteString(`/>`)
		}
	}
	b.WriteString(`</testsuite></testsuites>`)
	return b.Bytes()
}

func makePythonFile2000Lines() []byte {
	return makePythonFile(220)
}

func makePythonFile(numClasses int) []byte {
	var b bytes.Buffer
	b.Grow(numClasses * 420)
	b.WriteString("# -*- coding: utf-8 -*-\n")
	b.WriteString("\"\"\"Module docstring with fake import statements.\nimport not_a_real_import\nfrom fake.mod import bad\n\"\"\"\n\n")
	b.WriteString("import os, sys\nimport pathlib as pl\nfrom collections import defaultdict, Counter\n")
	b.WriteString("from pkg.core.engine import (\n    Engine,\n    Runner as CoreRunner,\n)\n")
	b.WriteString("lazy import json\nlazy from pkg.util import helper\n\n")
	for i := range numClasses {
		fmt.Fprintf(&b, "class TestCase%03d:\n", i)
		fmt.Fprintf(&b, "    \"\"\"Docstring for TestCase%03d: import nope\"\"\"\n", i)
		fmt.Fprintf(&b, "    VALUE = 0x%x + %d.5e-2\n", i+16, i)
		fmt.Fprintf(&b, "    def test_method_%03d(self, ctx, item):\n", i)
		fmt.Fprintf(&b, "        # comment with import ignored\n")
		fmt.Fprintf(&b, "        label = f\"case={item['k']!r:>10} count={%d:#x}\"\n", i)
		fmt.Fprintf(&b, "        raw = rb'\\\\' + r\"\\\"quote\\\"\"\n")
		fmt.Fprintf(&b, "        if (x := len(label)) > 0 and item is not None:\n")
		fmt.Fprintf(&b, "            data = [a + b for a, b in zip(range(10), range(10))]\n")
		if i%40 == 0 {
			fmt.Fprintf(&b, "            from pkg.sub_%02d import mod_%03d as m; import pkg.extra_%02d\n", i%5, i, i%7)
		}
		fmt.Fprintf(&b, "            return (raw, data, x)\n\n")
	}
	return b.Bytes()
}

func makeLargeTestsSnapshot(numTests, numFiles int) testsSnapshot {
	tests := make([]*testRow, numTests)
	files := make([]fileRow, numFiles)
	for f := range numFiles {
		files[f] = fileRow{
			Name:     fmt.Sprintf("tests/area_%02d/test_file_%04d.py", f%20, f),
			Area:     fmt.Sprintf("Area %02d", f%20),
			Tier:     "core",
			Changed:  "2026-12-10",
			Portable: true,
			rollup: rollup{
				Tests:    numTests / numFiles,
				Runs:     (numTests / numFiles) * 4,
				Reports:  12,
				Outcomes: map[string]int{"pass": (numTests / numFiles) * 4},
				Signals:  map[string]int{},
				Lanes:    map[string]int{"ubuntu": (numTests / numFiles) * 4},
				Seconds:  float64(numFiles-f) * 3.5,
				Median:   1.25,
			},
		}
	}
	var move []*testRow
	for i := range numTests {
		fIdx := i % numFiles
		name := fmt.Sprintf("test_case_%05d[a&b<c>d]", i)
		outcomes := map[string]int{"pass": 20}
		signals := map[string]int{}
		prIDs := []int{}
		prs := 0
		premerge := 0.0
		overlap := []string{}
		if i%100 == 0 {
			outcomes["fail"] = 2
			signals["real"] = 1
			prs = 1
			prIDs = []int{1000 + i%50}
		} else if i%77 == 0 {
			outcomes["fail"] = 1
			signals["flaky"] = 1
		} else if i < 20 {
			premerge = float64(500 - i*10)
			overlap = []string{"ubuntu", "macos"}
		}
		row := &testRow{
			File:     files[fIdx].Name,
			Name:     name,
			Area:     files[fIdx].Area,
			Changed:  "2026-12-10",
			Outcomes: outcomes,
			Signals:  signals,
			Runs:     20 + outcomes["fail"],
			Seconds:  float64(numTests-i) * 0.01,
			Median:   0.25,
			PRs:      prs,
			PRIDs:    prIDs,
			Lanes:    map[string]int{"ubuntu": 20},
			Premerge: premerge,
			Overlap:  overlap,
		}
		tests[i] = row
		if i < 20 {
			move = append(move, row)
		}
	}
	return testsSnapshot{
		Policy:     map[string]workflowPolicy{"ci.yml": {Name: "CI", Jobs: []string{"unit"}}},
		Head:       "abc1234",
		ActivityAt: "2026-12-20T12:00:00Z",
		Stats:      jobStats{Records: 120, Pending: 2, Missing: 1},
		Jobs: []checkFamily{
			{
				Stage: "ready", Workflow: "ci.yml", Name: "unit", Why: "Unit tests",
				Outcomes: map[string]int{"success": 100, "failure": 3},
				Signals:  map[string]int{"real": 2, "flaky": 1},
				Attempts: 103, Allocated: 103, Hours: 42.5, PerDay: 14.7,
			},
		},
		Evidence: testEvidence{
			Sources:      []reportSource{{Source: hostedSource, Reports: 80}},
			From:         "2026-12-10T00:00:00Z",
			To:           "2026-12-20T00:00:00Z",
			Tests:        tests,
			Files:        files,
			TrackedFiles: numFiles,
			Totals: rollup{
				Tests: numTests, Runs: numTests * 20, Reports: 80,
				Outcomes: map[string]int{"pass": numTests * 20},
				Signals:  map[string]int{},
				Lanes:    map[string]int{"ubuntu": numTests * 20},
				Seconds:  36000,
			},
			Areas: []groupRow{{Name: "Area 00", Files: 250, rollup: rollup{Tests: 2500, Runs: 50000, Reports: 80, Outcomes: map[string]int{"pass": 50000}, Signals: map[string]int{}, Lanes: map[string]int{"ubuntu": 50000}, Seconds: 1800}}},
			Tiers: []groupRow{{Name: "core", Files: numFiles, rollup: rollup{Tests: numTests, Runs: numTests * 20, Reports: 80, Outcomes: map[string]int{"pass": numTests * 20}, Signals: map[string]int{}, Lanes: map[string]int{"ubuntu": numTests * 20}, Seconds: 36000}}},
		},
		Suggestions: suggestions{
			Expensive: []checkFamily{},
			Flaky:     []checkFamily{},
			Move:      move,
			MoveHours: 1.5,
		},
	}
}

func makeJUnitCasesJSON(n, escapePct int) []byte {
	cases := make([]junitCase, n)
	for i := range n {
		name := fmt.Sprintf("test_case_%05d", i)
		fp := ""
		outcome := "pass"
		infra := false
		if escapePct > 0 && (i*100/max(1, n) < escapePct || (escapePct == 50 && i%2 == 0) || escapePct == 100) {
			name = fmt.Sprintf("test_case_%05d[\"a\\b\nc\t<x>\"\u00e9]", i)
		}
		if i%20 == 0 {
			outcome = "fail"
			fp = "abcdef0123456789"
			infra = i%40 == 0
		}
		cases[i] = junitCase{
			File:        fmt.Sprintf("tests/mod_%02d/test_file_%02d.py", i%10, i%50),
			Name:        name,
			Outcome:     outcome,
			Seconds:     0.125 + float64(i%10)*0.01,
			Infra:       infra,
			Fingerprint: fp,
		}
	}
	raw, _ := json.Marshal(cases)
	return raw
}

// setupHostedReportsServers starts an HTTP/2 TLS API server and a separate
// cross-host TLS Blob server (different port & cert) that serves zipped JUnit XML.
func setupHostedReportsServers(tb testing.TB, shards int, shardDelay time.Duration, stalledShard int, stallDelay time.Duration) (apiSrv, blobSrv *httptest.Server, blobAuthSeen *atomic.Int64, apiHits *atomic.Int64) {
	tb.Helper()
	zipPayload := makeZippedJUnit(tb, makeJUnitXML(50))
	blobAuthSeen = &atomic.Int64{}
	apiHits = &atomic.Int64{}

	blobSrv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			blobAuthSeen.Add(1)
		}
		idStr := r.URL.Query().Get("id")
		id, _ := strconv.Atoi(idStr)
		if stalledShard > 0 && id == stalledShard {
			select {
			case <-time.After(stallDelay):
			case <-r.Context().Done():
				return
			}
		} else if shardDelay > 0 {
			select {
			case <-time.After(shardDelay):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(zipPayload)
	}))
	blobSrv.EnableHTTP2 = true
	blobSrv.StartTLS()
	tb.Cleanup(blobSrv.Close)

	apiSrv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		if strings.HasSuffix(r.URL.Path, "/artifacts") {
			// Extract run ID from /repos/.../actions/runs/{runID}/artifacts
			parts := strings.Split(r.URL.Path, "/")
			runID, _ := strconv.ParseInt(parts[len(parts)-2], 10, 64)
			base := runID * 1000
			recs := make([]artifactRecord, shards)
			for i := range shards {
				recs[i] = artifactRecord{
					ID:          base + int64(i+1),
					Name:        fmt.Sprintf("junit-ubuntu-shard-%02d", i+1),
					SizeInBytes: int64(len(zipPayload)),
					CreatedAt:   "2026-12-20T12:00:00Z",
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count": len(recs),
				"artifacts":   recs,
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/zip") {
			parts := strings.Split(r.URL.Path, "/")
			artID := parts[len(parts)-2]
			// Cross-host redirect (127.0.0.1 vs localhost / distinct host:port)
			target := strings.Replace(blobSrv.URL, "127.0.0.1", "localhost", 1) + "/blob?id=" + artID
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	apiSrv.EnableHTTP2 = true
	apiSrv.StartTLS()
	tb.Cleanup(apiSrv.Close)

	// Patch http.DefaultTransport to trust both test TLS certs (so persistent HTTP/2 clients trust them).
	pool := x509.NewCertPool()
	pool.AddCert(apiSrv.Certificate())
	pool.AddCert(blobSrv.Certificate())
	origTransport := http.DefaultTransport
	cloned := origTransport.(*http.Transport).Clone()
	cloned.TLSClientConfig = &tls.Config{RootCAs: pool, InsecureSkipVerify: true}
	cloned.ForceAttemptHTTP2 = true
	http.DefaultTransport = cloned
	tb.Cleanup(func() { http.DefaultTransport = origTransport })

	// Also patch jobsAPIHost and app.Runner (supporting gh auth token + gh api fallback).
	oldHost := jobsAPIHost
	jobsAPIHost = apiSrv.URL
	tb.Cleanup(func() { jobsAPIHost = oldHost })

	runner := NewFakeRunner()
	runner.Handle("gh", func(inv *Invocation) int {
		if inv.Prefix("auth", "token") {
			inv.Printf("bench-secret-token\n")
			return 0
		}
		if inv.Prefix("api") {
			// Emulate gh api subprocess: fresh non-keepalive TLS client per call.
			var endpoint string
			slurp := false
			for _, a := range inv.Args[2:] {
				if a == "--slurp" {
					slurp = true
				}
				if strings.HasPrefix(a, "repos/") {
					endpoint = "/" + a
				}
			}
			tr := cloned.Clone()
			tr.DisableKeepAlives = true
			cl := &http.Client{Transport: tr, Timeout: 30 * time.Second}
			req, err := http.NewRequestWithContext(inv.Ctx, "GET", apiSrv.URL+endpoint, nil)
			if err != nil {
				inv.Errorf("%v\n", err)
				return 1
			}
			req.Header.Set("Authorization", "Bearer bench-secret-token")
			resp, err := cl.Do(req)
			if err != nil {
				inv.Errorf("%v\n", err)
				return 1
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				inv.Errorf("%v\n", err)
				return 1
			}
			if slurp {
				_, _ = inv.Stdout.Write([]byte("["))
				_, _ = inv.Stdout.Write(body)
				_, _ = inv.Stdout.Write([]byte("]"))
			} else {
				_, _ = inv.Stdout.Write(body)
			}
			return 0
		}
		return 1
	})
	oldApp := app
	a := *app
	a.Runner = runner
	a.Clock = SystemClock{}
	app = &a
	tb.Cleanup(func() { app = oldApp })

	return apiSrv, blobSrv, blobAuthSeen, apiHits
}

// ---- Benchmarks ----

func Benchmark10WHW2_CacheWrites(b *testing.B) {
	for _, workers := range []int{1, 14} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			setup10WHW2Project(b, "")
			src := &stubJobsSource{
				jobs: []actionsJob{
					{ID: 101, Name: "ubuntu / unit", Conclusion: "success", RunnerName: "gh-1",
						StartedAt: "2026-12-20T00:00:00Z", CompletedAt: "2026-12-20T00:02:00Z"},
					{ID: 102, Name: "ubuntu / lint", Conclusion: "success", RunnerName: "gh-2",
						StartedAt: "2026-12-20T00:00:00Z", CompletedAt: "2026-12-20T00:01:00Z"},
				},
			}
			const numFiles = 500
			runs := make([]actionsRun, numFiles)
			for i := range numFiles {
				runs[i] = actionsRun{ID: int64(10000 + i), RunAttempt: 1, Status: "completed", Conclusion: "success"}
			}
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				dir := testsInventoryRunCache()
				_ = os.RemoveAll(dir)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if err := parallel(numFiles, workers, func(i int) error {
					_, _, err := runAttempts(ctx, &runs[i], src)
					return err
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func Benchmark10WHW2_HostedReports(b *testing.B) {
	b.Run("mode=uncached_2x40", func(b *testing.B) {
		_, tp := setup10WHW2Project(b, `
[tests]
artifact_pattern = 'junit-([^-]+)-shard-\d+'
artifact_xml_names = ["junit.xml"]
[tests.hosted_workflows."ci.yml"]
pull_request = "ready"
`)
		setupHostedReportsServers(b, 40, 2*time.Millisecond, 0, 0)
		runs := []actionsRun{
			{ID: 1, Path: ".github/workflows/ci.yml", Event: "pull_request", RunAttempt: 1, HeadSHA: "aaa"},
			{ID: 2, Path: ".github/workflows/ci.yml", Event: "pull_request", RunAttempt: 1, HeadSHA: "bbb"},
		}
		ctx := context.Background()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			b.StopTimer()
			_ = os.RemoveAll(testsReportsCacheDir())
			b.StartTimer()
			for i := range runs {
				reps, err := tp.hostedReports(ctx, &runs[i])
				if err != nil {
					b.Fatal(err)
				}
				if len(reps) != 40 {
					b.Fatalf("got %d reports, want 40", len(reps))
				}
			}
		}
	})

	b.Run("mode=cached_40x500", func(b *testing.B) {
		_, tp := setup10WHW2Project(b, `
[tests]
artifact_pattern = 'junit-([^-]+)-shard-\d+'
artifact_xml_names = ["junit.xml"]
[tests.hosted_workflows."ci.yml"]
pull_request = "ready"
`)
		run := actionsRun{ID: 77, Path: ".github/workflows/ci.yml", Event: "pull_request", RunAttempt: 1, HeadSHA: "ccc"}
		cacheDir := testsReportsCacheDir()
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			b.Fatal(err)
		}
		idx := make([]artifactRecord, 40)
		rawCases := makeJUnitCasesJSON(500, 30)
		for i := range 40 {
			id := int64(77000 + i + 1)
			idx[i] = artifactRecord{ID: id, Name: fmt.Sprintf("junit-ubuntu-shard-%02d", i+1), CreatedAt: "2026-12-20T12:00:00Z"}
			if err := os.WriteFile(filepath.Join(cacheDir, strconv.FormatInt(id, 10)+".json"), rawCases, 0o644); err != nil {
				b.Fatal(err)
			}
		}
		if err := saveCompactJSON(filepath.Join(cacheDir, "index-77-1.json"), idx); err != nil {
			b.Fatal(err)
		}
		ctx := context.Background()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			reps, err := tp.hostedReports(ctx, &run)
			if err != nil || len(reps) != 40 {
				b.Fatalf("reps=%d err=%v", len(reps), err)
			}
		}
	})
}

func Benchmark10WHW2_PythonImports(b *testing.B) {
	src := makePythonFile2000Lines()
	b.ReportAllocs()
	b.SetBytes(int64(len(src)))
	b.ResetTimer()
	for b.Loop() {
		names, ok := pythonImports(src)
		if !ok || len(names) == 0 {
			b.Fatalf("ok=%v len=%d", ok, len(names))
		}
	}
}

func Benchmark10WHW2_SourceChanges(b *testing.B) {
	p, _ := setup10WHW2Project(b, `
[tests]
source_roots = ["src"]
python_import_roots = ["src"]
`)
	// Create product modules and 200 test files (~500 lines each).
	if err := os.MkdirAll(filepath.Join(p.Checkout, "src", "pkg"), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(p.Checkout, "tests"), 0o755); err != nil {
		b.Fatal(err)
	}
	changes := map[string]string{}
	for m := range 20 {
		rel := fmt.Sprintf("src/pkg/mod_%02d.py", m)
		if err := os.WriteFile(filepath.Join(p.Checkout, rel), []byte("X = 1\n"), 0o644); err != nil {
			b.Fatal(err)
		}
		changes[rel] = "2026-12-15"
	}
	if err := saveCompactJSON(filepath.Join(p.Data, "tests_inventory_git.json"), gitChangesCache{Head: "deadbeef", Changes: changes}); err != nil {
		b.Fatal(err)
	}
	body500 := makePythonFile(55)
	files := make([]string, 200)
	for i := range 200 {
		rel := fmt.Sprintf("tests/test_%03d.py", i)
		files[i] = rel
		content := fmt.Sprintf("import pkg.mod_%02d\n", i%20) + string(body500)
		if err := os.WriteFile(filepath.Join(p.Checkout, rel), []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	runner := NewFakeRunner()
	runner.Handle("git", func(inv *Invocation) int {
		if inv.Prefix("rev-parse", "HEAD") {
			inv.Printf("deadbeef\n")
			return 0
		}
		return 1
	})
	oldApp := app
	a := *app
	a.Runner = runner
	app = &a
	b.Cleanup(func() { app = oldApp })

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		res, err := sourceChanges(ctx, files)
		if err != nil || len(res) != 200 {
			b.Fatalf("len=%d err=%v", len(res), err)
		}
	}
}

func Benchmark10WHW2_ListWorkflowRuns(b *testing.B) {
	setup10WHW2Project(b, `
[tests.workflow_events]
"ci.yml" = ["pull_request", "merge_group", "push", "schedule"]
`)
	runner := NewFakeRunner()
	runner.Handle("gh", func(inv *Invocation) int {
		// Simulate 5ms network RTT per gh API call.
		time.Sleep(5 * time.Millisecond)
		var created, event string
		for i, arg := range inv.Args {
			if arg == "-f" && i+1 < len(inv.Args) {
				if v, ok := strings.CutPrefix(inv.Args[i+1], "created="); ok {
					created = v
				} else if v, ok := strings.CutPrefix(inv.Args[i+1], "event="); ok {
					event = v
				}
			}
		}
		leftStr, rightStr, _ := strings.Cut(created, "..")
		l, _ := time.Parse(time.RFC3339, leftStr)
		r, _ := time.Parse(time.RFC3339, rightStr)
		span := r.Sub(l)
		// Trigger 2 levels of binary halving on pull_request and merge_group (> 2 days => >1000 runs).
		if (event == "pull_request" || event == "merge_group") && span > 48*time.Hour {
			inv.Printf(`[{"total_count":1500,"workflow_runs":[{"id":1,"event":%q}]}]`, event)
			return 0
		}
		id := l.Unix() + int64(len(event))
		inv.Printf(`[{"total_count":1,"workflow_runs":[{"id":%d,"event":%q,"created_at":%q}]}]`, id, event, leftStr)
		return 0
	})
	oldApp := app
	a := *app
	a.Runner = runner
	app = &a
	b.Cleanup(func() { app = oldApp })

	end := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	start := end.Add(-14 * 24 * time.Hour)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		runs, err := listWorkflowsRuns(ctx, []string{"ci.yml"}, start, end)
		if err != nil || len(runs) == 0 {
			b.Fatalf("runs=%d err=%v", len(runs), err)
		}
	}
}

func Benchmark10WHW2_RenderTestsPage(b *testing.B) {
	setup10WHW2Project(b, "")
	snap := makeLargeTestsSnapshot(50_000, 5_000)
	if err := saveCompactJSON(testsInventoryCache(), snap); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		html, err := renderTestsPage()
		if err != nil || len(html) == 0 {
			b.Fatalf("len=%d err=%v", len(html), err)
		}
	}
}

func Benchmark10WHW2_ParseJUnit(b *testing.B) {
	_, tp := setup10WHW2Project(b, "")
	xmlData := makeJUnitXML(50_000)
	b.ReportAllocs()
	b.SetBytes(int64(len(xmlData)))
	b.ResetTimer()
	for b.Loop() {
		cases, err := tp.parseJUnit(xmlData)
		if err != nil || len(cases) != 50_000 {
			b.Fatalf("len=%d err=%v", len(cases), err)
		}
	}
}

func Benchmark10WHW2_ParseJUnitCasesArray(b *testing.B) {
	for _, pct := range []int{0, 50, 100} {
		b.Run(fmt.Sprintf("escaped=%dpct", pct), func(b *testing.B) {
			raw := makeJUnitCasesJSON(20_000, pct)
			dst := make([]junitCase, 0, 20_000)
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			b.ResetTimer()
			for b.Loop() {
				internMap := map[string]string{}
				intern := func(s []byte) string {
					if v, ok := internMap[string(s)]; ok {
						return v
					}
					v := string(s)
					internMap[v] = v
					return v
				}
				dst = dst[:0]
				if err := parseJUnitCasesArray(raw, &dst, intern); err != nil || len(dst) != 20_000 {
					b.Fatalf("len=%d err=%v", len(dst), err)
				}
			}
		})
	}
}

func Benchmark10WHW2_StreamReportsFile(b *testing.B) {
	setup10WHW2Project(b, "")
	const numReports = 20
	const casesPerReport = 5_000 // 100,000 total cases
	var rawCases []junitCase
	if err := json.Unmarshal(makeJUnitCasesJSON(casesPerReport, 30), &rawCases); err != nil {
		b.Fatal(err)
	}
	rep := reportsSnapshot{
		From:    "2026-12-10T00:00:00Z",
		To:      "2026-12-20T00:00:00Z",
		Sources: []reportSource{{Source: hostedSource, Reports: numReports}},
		Reports: make([]junitReport, numReports),
	}
	for i := range numReports {
		rep.Reports[i] = junitReport{
			ID: fmt.Sprintf("artifact:%d", i+1), Run: "100", Source: hostedSource,
			Stage: "ready", Lane: "ubuntu", SHA: "abc123", ObservedSHA: "abc123",
			PR: 42, At: "2026-12-20T00:00:00Z", Tests: rawCases,
		}
	}
	path := testsReportsPath()
	if err := saveCompactJSON(path, rep); err != nil {
		b.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(fi.Size())
	b.ResetTimer()
	for b.Loop() {
		totalCases := 0
		_, _, _, err := streamReportsFile(path, func(_ junitReportMeta, cases []junitCase) error {
			totalCases += len(cases)
			return nil
		})
		if err != nil || totalCases != numReports*casesPerReport {
			b.Fatalf("total=%d err=%v", totalCases, err)
		}
	}
}

// ---- Bad-condition & Parity Tests ----

func Test10WHW2_PythonImportsParityAndEdgeCases(t *testing.T) {
	t.Parallel()
	// Reference cases including all tricky syntax-error and PEP 701/810 edge cases.
	cases := []struct {
		name string
		src  []byte
		want []string // nil means syntax error expected
	}{
		{"bom_valid", append([]byte{0xEF, 0xBB, 0xBF}, []byte("import a.b\n")...), []string{"a.b"}},
		{"latin1_cookie_line1", []byte("# -*- coding: latin-1 -*-\nx = '\xe9'\nimport ok\n"), []string{"ok"}},
		{"latin1_cookie_line2", []byte("#!/usr/bin/env python3\n# coding=iso-8859-1\nx = '\xff'\nimport ok2\n"), []string{"ok2"}},
		{"invalid_utf8_no_cookie", []byte("x = '\xff'\nimport nope\n"), nil},
		{"invalid_utf8_utf8_cookie", []byte("# coding: utf-8\nx = '\xff'\nimport nope\n"), nil},
		{"nul_in_code", []byte("import a\x00\n"), nil},
		{"nul_in_comment", []byte("# \x00\nimport a\n"), nil},
		{"unterminated_single", []byte("s = 'abc\nimport a\n"), nil},
		{"unterminated_triple", []byte("s = '''abc\nimport a\n"), nil},
		{"unterminated_fstring_field", []byte("s = f'{x'\nimport a\n"), nil},
		{"pep701_nested_quotes_and_comment", []byte("s = f\"{d['k'] # comment }\n + f'{x:>{w}}'}\"\nimport real_mod\n"), []string{"real_mod"}},
		{"fstring_unicode_escape", []byte("s = f\"\\N{LATIN SMALL LETTER A} {x}\"\nimport umod\n"), []string{"umod"}},
		{"raw_fstring_braces", []byte("s = rf\"\\{x}\" + fr'\\{y}'\nimport rfmod\n"), []string{"rfmod"}},
		{"escaped_multibyte_utf8", []byte("s = \"\\é\"\nimport mbmod\n"), []string{"mbmod"}},
		{"non_ascii_ident", []byte("café = 1\nimport café_mod\n"), []string{"café_mod"}},
		{"unbalanced_open", []byte("x = (1 + [2]\nimport a\n"), nil},
		{"unbalanced_close", []byte("x = 1)\nimport a\n"), nil},
		{"mismatched_brackets", []byte("x = (1]\nimport a\n"), nil},
		{"deep_brackets_spill_70", []byte(strings.Repeat("(", 70) + "1" + strings.Repeat(")", 70) + "\nimport deep\n"), []string{"deep"}},
		{"trailing_backslash_eof", []byte("import a\\"), nil},
		{"trailing_backslash_nl_eof", []byte("import a\\\n"), nil},
		{"bad_backslash_space", []byte("import a\\ \n"), nil},
		{"forbidden_dollar", []byte("import a\n$x = 1\n"), nil},
		{"forbidden_question", []byte("x = a?\nimport b\n"), nil},
		{"forbidden_backtick", []byte("x = `a`\nimport b\n"), nil},
		{"forbidden_in_string_ok", []byte("x = '$?`'\n# $?`\nimport clean\n"), []string{"clean"}},
		{"walrus_not_stmt_sep", []byte("if (n := 1): import after_colon\n"), []string{"after_colon"}},
		{"numbers_hex_and_exp", []byte("x = 0x1e-1 + 1.5e+2 + .5\nimport nummod\n"), []string{"nummod"}},
		{"lazy_var_not_import", []byte("lazy = 1; import a\n"), []string{"a"}},
		{"lazy_import_and_from", []byte("lazy import a.b as c, d\nlazy from x.y import (p as q, r,)\n"), []string{"a.b", "d", "x.y", "x.y.p", "x.y.r"}},
		{"relative_imports_skipped", []byte("from . import a\nfrom .. import b\nfrom ...pkg import c\nfrom top import *\n"), []string{"top", "top.*"}},
		{"large_2000_lines", makePythonFile2000Lines(), nil}, // checked separately below
	}
	for _, tc := range cases {
		if tc.name == "large_2000_lines" {
			got, ok := pythonImports(tc.src)
			if !ok || len(got) < 10 {
				t.Fatalf("large_2000_lines: ok=%v len=%d", ok, len(got))
			}
			continue
		}
		got, ok := pythonImports(tc.src)
		if tc.want == nil {
			if ok {
				t.Errorf("%s: got ok=true (%v), want syntax error", tc.name, got)
			}
			continue
		}
		if !ok {
			t.Errorf("%s: got ok=false, want %v", tc.name, tc.want)
			continue
		}
		slices.Sort(got)
		want := slices.Clone(tc.want)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, want)
		}
	}
}

func Test10WHW2_ListWorkflowRunsOrderAndErrors(t *testing.T) {
	setup10WHW2Project(t, `
[tests.workflow_events]
"ci.yml" = ["pull_request", "push"]
`)
	// Duplicate ID 999 appears in both halves of a split with updated conclusion;
	// must keep first position and latest record!
	runner := NewFakeRunner()
	runner.Handle("gh", func(inv *Invocation) int {
		var created, event string
		for i, arg := range inv.Args {
			if arg == "-f" && i+1 < len(inv.Args) {
				if v, ok := strings.CutPrefix(inv.Args[i+1], "created="); ok {
					created = v
				} else if v, ok := strings.CutPrefix(inv.Args[i+1], "event="); ok {
					event = v
				}
			}
		}
		leftStr, rightStr, _ := strings.Cut(created, "..")
		l, _ := time.Parse(time.RFC3339, leftStr)
		r, _ := time.Parse(time.RFC3339, rightStr)
		if event == "pull_request" && r.Sub(l) > 4*24*time.Hour {
			inv.Printf(`[{"total_count":1200,"workflow_runs":[{"id":1}]}]`)
			return 0
		}
		if event == "pull_request" {
			if l.Day() < 9 {
				inv.Printf(`[{"total_count":2,"workflow_runs":[{"id":999,"conclusion":"in_progress"},{"id":101,"conclusion":"success"}]}]`)
			} else {
				inv.Printf(`[{"total_count":2,"workflow_runs":[{"id":202,"conclusion":"success"},{"id":999,"conclusion":"success"}]}]`)
			}
			return 0
		}
		inv.Printf(`[{"total_count":1,"workflow_runs":[{"id":500,"conclusion":"success"}]}]`)
		return 0
	})
	a := *app
	a.Runner = runner
	Patch(t, &app, &a)

	start := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	runs, err := listWorkflowsRuns(context.Background(), []string{"ci.yml"}, start, end)
	if err != nil {
		t.Fatal(err)
	}
	wantIDs := []int64{999, 101, 202, 500}
	gotIDs := make([]int64, len(runs))
	for i, r := range runs {
		gotIDs[i] = r.ID
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("order = %v, want %v", gotIDs, wantIDs)
	}
	if runs[0].Conclusion != "success" {
		t.Fatalf("duplicate run 999 conclusion = %q, want latest %q", runs[0].Conclusion, "success")
	}

	// Floor check: < 2m window still incomplete must return *incompleteError (no infinite split).
	runner.Handle("gh", func(inv *Invocation) int {
		inv.Printf(`[{"total_count":1200,"workflow_runs":[{"id":1}]}]`)
		return 0
	})
	_, err = listWorkflowRuns(context.Background(), start, start.Add(90*time.Second), "ci.yml")
	var inc *incompleteError
	if !errors.As(err, &inc) {
		t.Fatalf("expected *incompleteError at floor, got %v", err)
	}
}

func Test10WHW2_JUnitAndReportsEdgeCases(t *testing.T) {
	_, tp := setup10WHW2Project(t, "")
	// 1. Non-UTF-8 Latin-1 XML
	latin1XML := []byte("<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><testsuite><testcase classname=\"tests.test_l1\" name=\"test_caf\xe9\" time=\"0.5\"/></testsuite>")
	cases, err := tp.parseJUnit(latin1XML)
	if err != nil || len(cases) != 1 || cases[0].Name != "test_café" || cases[0].Seconds != 0.5 {
		t.Fatalf("latin1: %+v err=%v", cases, err)
	}
	// 2. CDATA + XML entities + comments + edge times
	complexXML := []byte(`<?xml version="1.0" encoding="utf-8"?>
<!-- comment with <testcase classname="ignored"/> -->
<testsuites><testsuite>
  <testcase classname="tests.test_ent.Cls" name="test_e[&amp;&lt;&gt;&quot;&apos;&#39;&#x27;]" time=" 0.01235 "/>
  <testcase classname="tests.test_ent.Cls" name="test_cdata" time="1e-3"><failure message="boom &amp; bang"><![CDATA[line1 <tag> & line2]]></failure></testcase>
  <testcase classname="tests.test_ent" name="test_neg" time="-5.0"/>
  <testcase classname="tests.test_ent" name="test_inf" time="Inf"/>
</testsuite></testsuites>`)
	cases, err = tp.parseJUnit(complexXML)
	if err != nil || len(cases) != 4 {
		t.Fatalf("complex: %+v err=%v", cases, err)
	}
	if cases[0].Name != `Cls::test_e[&<>"''']` || cases[0].Seconds != caseSeconds("0.01235") {
		t.Fatalf("entity/time: %+v", cases[0])
	}
	if cases[1].Outcome != "fail" || cases[1].Seconds != 0.001 || cases[2].Seconds != 0 || cases[3].Seconds != 0 {
		t.Fatalf("edge cases: %+v", cases)
	}
	// 3. Oversized and malformed XML rejected
	if _, err := tp.parseJUnit([]byte(`<testsuite><testcase classname="tests.test_a" name="t"`)); err == nil {
		t.Fatal("accepted truncated XML")
	}
	if _, err := tp.parseJUnit([]byte(`<!ENTITY x "y"><testsuite/>`)); err == nil {
		t.Fatal("accepted ENTITY")
	}
	// 4. parseJUnitCasesArray with all escapes including surrogates
	escRaw := []byte(`[
		["tests/test_a.py","test_esc[\"\\\/\b\f\n\r\t\u0021\u00e9\u2603]","pass",1.25,false,""],
		["tests/test_a.py","test_emoji[\uD83D\uDE00]","fail",0.5,true,"fp\n1"]
	]`)
	var parsed []junitCase
	if err := parseJUnitCasesArray(escRaw, &parsed, nil); err != nil {
		t.Fatal(err)
	}
	var stdParsed []junitCase
	if err := json.Unmarshal(escRaw, &stdParsed); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(parsed, stdParsed) {
		t.Fatalf("escaped mismatch:\ngot:  %+v\nwant: %+v", parsed, stdParsed)
	}
	// 5. streamReportsFile straddling 256 KB buffer boundary + out-of-order keys + corrupt file
	path := filepath.Join(t.TempDir(), "reports.json")
	var bigCases []junitCase
	if err := json.Unmarshal(makeJUnitCasesJSON(6000, 50), &bigCases); err != nil {
		t.Fatal(err)
	}
	// Write with "tests" before "id" to verify key-order independence.
	testsJSON, _ := json.Marshal(bigCases)
	doc := fmt.Sprintf(`{"from":"2026-12-01","to":"2026-12-10","sources":[],"reports":[{"tests":%s,"id":"r1","source":"GitHub Actions","stage":"ready","lane":"ubuntu","sha":"abc","at":"2026-12-05","pr":7}]}`, testsJSON)
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	var gotCases []junitCase
	var gotMeta junitReportMeta
	from, to, _, err := streamReportsFile(path, func(meta junitReportMeta, cases []junitCase) error {
		gotMeta = meta
		gotCases = append(gotCases, cases...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if from != "2026-12-01" || to != "2026-12-10" || gotMeta.ID != "r1" || gotMeta.PR != 7 || !reflect.DeepEqual(gotCases, bigCases) {
		t.Fatalf("stream mismatch: from=%q to=%q meta=%+v len=%d", from, to, gotMeta, len(gotCases))
	}
	// Truncated file must return error
	truncPath := filepath.Join(t.TempDir(), "trunc.json")
	if err := os.WriteFile(truncPath, []byte(doc[:len(doc)/2]), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := streamReportsFile(truncPath, func(_ junitReportMeta, _ []junitCase) error { return nil }); err == nil {
		t.Fatal("accepted truncated reports file")
	}
}

func Test10WHW2_RenderTestsPageJSWithNode(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}
	setup10WHW2Project(t, "")
	snap := makeLargeTestsSnapshot(2000, 200)
	// Add tricky test names with quotes, backslashes, HTML chars, unicode
	snap.Evidence.Tests[0].Name = `test_tricky["a\b"&<c>]`
	snap.Suggestions.Move[0] = snap.Evidence.Tests[0]
	if err := saveCompactJSON(testsInventoryCache(), snap); err != nil {
		t.Fatal(err)
	}
	html, err := renderTestsPage()
	if err != nil {
		t.Fatal(err)
	}
	// Extract JSON data and inline script
	const dataStart = `<script type="application/json" id="evidence-data">`
	di := strings.Index(html, dataStart)
	if di < 0 {
		t.Fatal("missing evidence-data script")
	}
	rest := html[di+len(dataStart):]
	de := strings.Index(rest, `</script>`)
	if de < 0 {
		t.Fatal("missing evidence-data closing tag")
	}
	jsonPayload := rest[:de]
	scriptStart := strings.Index(rest[de:], `<script>`)
	if scriptStart < 0 {
		t.Fatal("missing main script")
	}
	scriptBody := rest[de+scriptStart+len(`<script>`):]
	scriptEnd := strings.Index(scriptBody, `</script>`)
	if scriptEnd < 0 {
		t.Fatal("missing main script end")
	}
	jsCode := scriptBody[:scriptEnd]

	harness := `
const jsonText = ` + jsonQuote(jsonPayload) + `;
function makeEl(tag) {
  return {
    tag, value: '', textContent: '', disabled: false, className: '', href: '', scope: '', colSpan: 0,
    children: [], listeners: {},
    append(...xs) { this.children.push(...xs); },
    replaceChildren(...xs) { this.children = [...xs]; },
    insertRow() { const tr = makeEl('tr'); this.children.push(tr); return tr; },
    insertCell() { const td = makeEl('td'); this.children.push(td); return td; },
    get lastElementChild() { return this.children[this.children.length - 1]; },
    addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); },
    fire(ev) { for (const fn of (this.listeners[ev] || [])) fn(); },
  };
}
const els = {
  '#evidence-data': Object.assign(makeEl('script'), {textContent: jsonText}),
  '#view': Object.assign(makeEl('select'), {value: 'never'}),
  '#search': Object.assign(makeEl('input'), {value: ''}),
  '#next': makeEl('button'),
  '#prev': makeEl('button'),
  '#results': makeEl('tbody'),
  '#count': makeEl('span'),
};
globalThis.document = {
  querySelector: (s) => els[s],
  createElement: (t) => makeEl(t),
};
` + jsCode + `
const out = {};
for (const v of ['never', 'real', 'flaky', 'failed', 'move', 'all', 'files']) {
  els['#view'].value = v;
  els['#search'].value = '';
  els['#view'].fire('change');
  out[v] = {count: els['#count'].textContent, rows: els['#results'].children.length, nextDisabled: els['#next'].disabled};
}
// Verify tricky quote/backslash/HTML test name found in move view
els['#view'].value = 'move';
els['#search'].value = 'tricky';
els['#view'].fire('change');
out.moveSearch = {count: els['#count'].textContent, first: els['#results'].children[0].children[0].children[0].textContent};
// Verify search + pagination cache hit on 'never' view
els['#view'].value = 'never';
els['#search'].value = 'area 0';
els['#search'].fire('input');
const beforeNext = els['#count'].textContent;
els['#next'].fire('click');
const afterNext = els['#count'].textContent;
els['#prev'].fire('click');
const afterPrev = els['#count'].textContent;
out.neverSearchPaging = {beforeNext, afterNext, afterPrev};
// Verify pagination on 'all'
els['#view'].value = 'all';
els['#search'].value = '';
els['#view'].fire('change');
const t0 = performance.now();
for (let i = 0; i < 40; i++) els['#next'].fire('click');
for (let i = 0; i < 40; i++) els['#prev'].fire('click');
out.pageCount = els['#count'].textContent;
out.pagingMs = performance.now() - t0;
console.log(JSON.stringify(out));
`
	cmd := exec.Command(nodeBin)
	cmd.Stdin = strings.NewReader(harness)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node failed: %v\n%s", err, out)
	}
	var res map[string]any
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("bad node json: %v\n%s", err, out)
	}
	moveSearch := res["moveSearch"].(map[string]any)
	if moveSearch["first"] != `test_tricky["a\b"&<c>]` {
		t.Fatalf("moveSearch = %+v", moveSearch)
	}
	nsp := res["neverSearchPaging"].(map[string]any)
	if nsp["beforeNext"] != nsp["afterPrev"] || nsp["beforeNext"] == nsp["afterNext"] {
		t.Fatalf("neverSearchPaging = %+v", nsp)
	}
	if res["pageCount"] != "1–25 of 2,000" {
		t.Fatalf("pageCount = %v", res["pageCount"])
	}
	t.Logf("Node.js JS verification OK: %s", strings.TrimSpace(string(out)))
}

func Test10WHW2_CacheWritesAtomicAndNoTempFiles(t *testing.T) {
	setup10WHW2Project(t, "")
	dir := testsInventoryRunCache()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const n = 200
	if err := parallel(n, 14, func(i int) error {
		jobs := []actionsJob{{ID: int64(i), Name: fmt.Sprintf("job-%d", i), Conclusion: "success"}}
		return saveCacheJSON(attemptPath(int64(i), 1), jobs)
	}); err != nil {
		t.Fatal(err)
	}
	// Verify every file decodes cleanly and no temp files remain.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != n {
		t.Fatalf("got %d files in cache dir, want %d", len(entries), n)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("leftover temp file %q", e.Name())
		}
	}
	for i := range n {
		jobs, ok, err := readAttempt(int64(i), 1)
		if err != nil || !ok || len(jobs) != 1 || jobs[0].ID != int64(i) {
			t.Fatalf("readAttempt(%d): ok=%v jobs=%+v err=%v", i, ok, jobs, err)
		}
	}
	// Concurrent overwrites of the same path via WriteFileAtomicNoSync must stay valid JSON.
	shared := filepath.Join(dir, "shared.json")
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for j := range 25 {
				payload := []byte(fmt.Sprintf(`{"w":%d,"j":%d}`, w, j))
				if err := state.WriteFileAtomicNoSync(shared, payload, 0o644); err != nil {
					t.Errorf("WriteFileAtomicNoSync: %v", err)
				}
			}
		}(w)
	}
	wg.Wait()
	var m map[string]int
	if err := state.ReadJSON(shared, &m); err != nil {
		t.Fatalf("shared file corrupt after concurrent overwrites: %v", err)
	}
}

func Test10WHW2_HostedReportsHTTP2AuthStripRetryStallAndFallback(t *testing.T) {
	_, tp := setup10WHW2Project(t, `
[tests]
artifact_pattern = 'junit-([^-]+)-shard-\d+'
artifact_xml_names = ["junit.xml"]
[tests.hosted_workflows."ci.yml"]
pull_request = "ready"
`)
	// 1. Cross-host redirect must strip Authorization + deterministic ordering + 1 stalled shard (150ms).
	_, _, blobAuthSeen, apiHits := setupHostedReportsServers(t, 40, 1*time.Millisecond, 1040, 150*time.Millisecond)
	run := actionsRun{ID: 1, Path: ".github/workflows/ci.yml", Event: "pull_request", RunAttempt: 1, HeadSHA: "deadbeef"}
	t0 := time.Now()
	reps, err := tp.hostedReports(context.Background(), &run)
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(reps) != 40 {
		t.Fatalf("got %d reports, want 40", len(reps))
	}
	if got := blobAuthSeen.Load(); got != 0 {
		t.Fatalf("SECURITY BUG: Authorization header leaked to cross-host Blob server %d times", got)
	}
	if apiHits.Load() < 41 {
		t.Fatalf("expected direct HTTP/2 API calls, got %d hits", apiHits.Load())
	}
	// Verify deterministic slice ordering matches artifact IDs 1001..1040.
	for i, r := range reps {
		wantID := fmt.Sprintf("artifact:%d", 1000+i+1)
		if r.ID != wantID {
			t.Fatalf("report[%d].ID = %q, want %q", i, r.ID, wantID)
		}
	}
	t.Logf("40 shards (with 1x150ms stalled shard) completed in %v; blobAuthSeen=0", elapsed)

	// 2. Stalled shard exceeding context deadline must cancel cleanly without hanging.
	_ = os.RemoveAll(testsReportsCacheDir())
	setupHostedReportsServers(t, 8, 1*time.Millisecond, 2005, 10*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	run2 := actionsRun{ID: 2, Path: ".github/workflows/ci.yml", Event: "pull_request", RunAttempt: 1, HeadSHA: "aaa"}
	start := time.Now()
	_, err = tp.hostedReports(ctx, &run2)
	if err == nil {
		t.Fatal("expected timeout error for stalled shard")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("stalled shard took too long to abort: %v", time.Since(start))
	}

	// 3. 429 / 503 with Retry-After: 0 must retry and succeed.
	_ = os.RemoveAll(testsReportsCacheDir())
	zipPayload := makeZippedJUnit(t, makeJUnitXML(5))
	var artTries atomic.Int32
	retrySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/artifacts") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"artifacts":   []artifactRecord{{ID: 9001, Name: "junit-ubuntu-shard-01", SizeInBytes: int64(len(zipPayload)), CreatedAt: "2026-12-20T00:00:00Z"}},
			})
			return
		}
		if artTries.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write(zipPayload)
	}))
	defer retrySrv.Close()
	Patch(t, &jobsAPIHost, retrySrv.URL)
	origTr := http.DefaultTransport
	tr := origTr.(*http.Transport).Clone()
	pool := x509.NewCertPool()
	pool.AddCert(retrySrv.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	Patch(t, &http.DefaultTransport, http.RoundTripper(tr))
	tokRunner := NewFakeRunner()
	tokRunner.Handle("gh", Reply("tok\n", 0))
	a := *app
	a.Runner = tokRunner
	a.Clock = NewFakeClock(time.Now())
	Patch(t, &app, &a)
	reps, err = tp.hostedReports(context.Background(), &actionsRun{ID: 9, Path: ".github/workflows/ci.yml", Event: "pull_request", RunAttempt: 1})
	if err != nil || len(reps) != 1 || artTries.Load() != 2 {
		t.Fatalf("retry test: reps=%d tries=%d err=%v", len(reps), artTries.Load(), err)
	}

	// 4. Fallback to `gh api` when app.Runner is mocked on default jobsAPIHost or token fails.
	_ = os.RemoveAll(testsReportsCacheDir())
	Patch(t, &jobsAPIHost, "https://api.github.com")
	var ghAPICalls atomic.Int32
	fbRunner := NewFakeRunner()
	fbRunner.Handle("gh", func(inv *Invocation) int {
		if inv.Prefix("auth", "token") {
			return 1 // token unavailable
		}
		ghAPICalls.Add(1)
		if strings.Contains(strings.Join(inv.Args, " "), "/artifacts") && !strings.Contains(strings.Join(inv.Args, " "), "/zip") {
			inv.Printf(`[{"total_count":1,"artifacts":[{"id":55,"name":"junit-ubuntu-shard-01","size_in_bytes":%d,"created_at":"2026-12-20T00:00:00Z"}]}]`, len(zipPayload))
			return 0
		}
		_, _ = inv.Stdout.Write(zipPayload)
		return 0
	})
	a2 := *app
	a2.Runner = fbRunner
	Patch(t, &app, &a2)
	reps, err = tp.hostedReports(context.Background(), &actionsRun{ID: 5, Path: ".github/workflows/ci.yml", Event: "pull_request", RunAttempt: 1})
	if err != nil || len(reps) != 1 || ghAPICalls.Load() != 2 {
		t.Fatalf("gh api fallback: reps=%d calls=%d err=%v", len(reps), ghAPICalls.Load(), err)
	}
}

func Test10WHW2_RenderTestsPageByteForByteParity(t *testing.T) {
	_, tp := setup10WHW2Project(t, "")

	checkParity := func(label string, expectFast bool) {
		t.Helper()
		fastHTML, usedFast, err := renderTestsPageFast(tp)
		if err != nil {
			t.Fatalf("%s: renderTestsPageFast err: %v", label, err)
		}
		if usedFast != expectFast {
			t.Fatalf("%s: usedFast=%v, want %v", label, usedFast, expectFast)
		}
		gotHTML, err := renderTestsPage()
		if err != nil {
			t.Fatalf("%s: renderTestsPage err: %v", label, err)
		}
		slowHTML, err := renderTestsPageSlow(tp)
		if err != nil {
			t.Fatalf("%s: renderTestsPageSlow err: %v", label, err)
		}
		if gotHTML != slowHTML {
			// Find first differing byte for clear diagnostics
			n := min(len(gotHTML), len(slowHTML))
			diff := n
			for i := range n {
				if gotHTML[i] != slowHTML[i] {
					diff = i
					break
				}
			}
			lo := max(0, diff-40)
			t.Fatalf("%s: HTML mismatch at byte %d (len got=%d want=%d):\ngot:  %q\nwant: %q",
				label, diff, len(gotHTML), len(slowHTML),
				gotHTML[lo:min(len(gotHTML), diff+60)], slowHTML[lo:min(len(slowHTML), diff+60)])
		}
		if expectFast && fastHTML != slowHTML {
			t.Fatalf("%s: fastHTML != slowHTML", label)
		}
	}

	// 1. Missing snapshot file -> fallback, byte-for-byte identical.
	checkParity("missing", false)

	// 2. Large compact snapshot with HTML/script/unicode characters -> fast splice, byte-for-byte identical!
	snap := makeLargeTestsSnapshot(2000, 200)
	snap.Evidence.Tests[0].Name = "test_xss</script><img src=x&y>\u2028\u2029\"'\\"
	snap.Suggestions.Move[0] = snap.Evidence.Tests[0]
	if err := saveCompactJSON(testsInventoryCache(), snap); err != nil {
		t.Fatal(err)
	}
	checkParity("compact_2000_html_escapes", true)

	// 3. Pretty-printed (non-compact) snapshot -> safe fallback, byte-for-byte identical!
	if err := state.WriteJSON(testsInventoryCache(), snap); err != nil {
		t.Fatal(err)
	}
	checkParity("pretty_printed_fallback", false)

	// 4. Null tests and files arrays -> fast splice handles null as [], byte-for-byte identical!
	nullSnap := snap
	nullSnap.Evidence.Tests = nil
	nullSnap.Evidence.Files = nil
	nullSnap.Suggestions.Move = nil
	if err := saveCompactJSON(testsInventoryCache(), nullSnap); err != nil {
		t.Fatal(err)
	}
	checkParity("null_arrays", true)

	// 5. Empty tests and files arrays -> fast splice, byte-for-byte identical!
	emptySnap := snap
	emptySnap.Evidence.Tests = []*testRow{}
	emptySnap.Evidence.Files = []fileRow{}
	emptySnap.Suggestions.Move = []*testRow{}
	if err := saveCompactJSON(testsInventoryCache(), emptySnap); err != nil {
		t.Fatal(err)
	}
	checkParity("empty_arrays", true)
}

func Test10WHW2_ParseJUnitDeepEqualAndFallbacks(t *testing.T) {
	_, tp := setup10WHW2Project(t, "")
	// 1. Exact DeepEqual parity on 50,000 testcases between fast UTF-8 scanner and encoding/xml!
	bigXML := makeJUnitXML(50_000)
	fastCases, ok, err := tp.parseJUnitFast(bigXML)
	if err != nil || !ok {
		t.Fatalf("parseJUnitFast: ok=%v err=%v", ok, err)
	}
	xmlCases, err := tp.parseJUnitXML(bigXML)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fastCases, xmlCases) {
		t.Fatalf("fast vs xml mismatch: len fast=%d xml=%d", len(fastCases), len(xmlCases))
	}

	// 2. Verify namespace, CDATA, and non-UTF-8 trigger fallback and match parseJUnitXML.
	fallbackInputs := []struct {
		name string
		xml  []byte
	}{
		{"namespace", []byte(`<testsuites xmlns="urn:junit"><testsuite><testcase classname="tests.test_ns" name="test_a" time="0.25"/></testsuite></testsuites>`)},
		{"cdata", []byte(`<testsuite><testcase classname="tests.test_cd" name="test_b" time="1.0"><failure><![CDATA[err <1> & 2]]></failure></testcase></testsuite>`)},
		{"latin1", []byte("<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><testsuite><testcase classname=\"tests.test_l\" name=\"caf\xe9\" time=\"0.5\"/></testsuite>")},
		{"file_attr", []byte(`<testsuite><testcase classname="" file="tests\win\test_w.py" name="test_w" time="0.125"><error>line1` + "\n" + `No space left on device</error></testcase></testsuite>`)},
		{"multiline_msg_attr", []byte(`<testsuite><testcase classname="tests.test_m" name="test_m" time="0.2"><failure message="line1` + "\n" + `line2"/></testcase></testsuite>`)},
		{"system_out_child", []byte(`<testsuite><testcase classname="tests.test_so" name="test_so" time="0.3"><system-out>hello <nested/> world</system-out><skipped/></testcase></testsuite>`)},
	}
	for _, tc := range fallbackInputs {
		got, err := tp.parseJUnit(tc.xml)
		want, wantErr := tp.parseJUnitXML(tc.xml)
		if (err != nil) != (wantErr != nil) || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got=(%+v, %v), want=(%+v, %v)", tc.name, got, err, want, wantErr)
		}
	}

	// 3. Fuzz-verify parseCaseSecondsBytes bit-for-bit parity against caseSeconds.
	timeSamples := []string{
		"", " ", "0", "0.0", "0.000", "0.0000", "0.00001", "0.00004", "0.00005", "0.00006",
		"0.01235", "0.01245", "0.012350", "0.012351", "0.012349", "0.125", "1", "2.5",
		"123.456789", " 3.14159 ", "-1", "-0.001", "NaN", "Inf", "+Inf", "1e-3", "1.23e+2",
		"99999999999.9999", "0.99999", "9.99999", "10.00005",
	}
	for _, s := range timeSamples {
		got := parseCaseSecondsBytes([]byte(s))
		want := caseSeconds(s)
		if got != want {
			t.Errorf("parseCaseSecondsBytes(%q) = %.17g, want %.17g", s, got, want)
		}
	}

	// 4. Oversized (> 16 MiB) rejected immediately.
	oversized := make([]byte, maxJUnitXML+1)
	if _, err := tp.parseJUnit(oversized); err == nil {
		t.Fatal("accepted oversized XML")
	}
}

func Test10WHW2_ListWorkflowRunsHeavySplitNoDeadlock(t *testing.T) {
	setup10WHW2Project(t, `
[tests.workflow_events]
"ci.yml" = ["pull_request", "merge_group", "push", "schedule"]
`)
	// Every window > 1 day splits, so 4 events * 4 weeks = 16 initial windows
	// (> workflowListWorkers=12) ALL split concurrently! Must never deadlock.
	runner := NewFakeRunner()
	runner.Handle("gh", func(inv *Invocation) int {
		var created string
		for i, arg := range inv.Args {
			if arg == "-f" && i+1 < len(inv.Args) {
				if v, ok := strings.CutPrefix(inv.Args[i+1], "created="); ok {
					created = v
				}
			}
		}
		leftStr, rightStr, _ := strings.Cut(created, "..")
		l, _ := time.Parse(time.RFC3339, leftStr)
		r, _ := time.Parse(time.RFC3339, rightStr)
		if r.Sub(l) > 2*24*time.Hour {
			inv.Printf(`[{"total_count":1500,"workflow_runs":[{"id":1}]}]`)
			return 0
		}
		inv.Printf(`[{"total_count":1,"workflow_runs":[{"id":%d}]}]`, l.Unix())
		return 0
	})
	a := *app
	a.Runner = runner
	Patch(t, &app, &a)

	end := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	start := end.Add(-28 * 24 * time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runs, err := listWorkflowsRuns(ctx, []string{"ci.yml"}, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) == 0 {
		t.Fatal("expected non-empty runs")
	}
}

func Test10WHW2_ListWorkflowRunsPreservesRealErrorOnSplitCancel(t *testing.T) {
	setup10WHW2Project(t, "")
	runner := NewFakeRunner()
	runner.Handle("gh", func(inv *Invocation) int {
		var created string
		for i, arg := range inv.Args {
			if arg == "-f" && i+1 < len(inv.Args) {
				if v, ok := strings.CutPrefix(inv.Args[i+1], "created="); ok {
					created = v
				}
			}
		}
		leftStr, rightStr, _ := strings.Cut(created, "..")
		l, _ := time.Parse(time.RFC3339, leftStr)
		r, _ := time.Parse(time.RFC3339, rightStr)
		if r.Sub(l) > 4*24*time.Hour {
			inv.Printf(`[{"total_count":1500,"workflow_runs":[{"id":1}]}]`)
			return 0
		}
		fmt.Fprintln(inv.Stderr, "simulated API failure")
		return 1
	})
	a := *app
	a.Runner = runner
	Patch(t, &app, &a)

	end := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	start := end.Add(-7 * 24 * time.Hour)
	_, err := listWorkflowRuns(context.Background(), start, end, "ci.yml")
	if err == nil {
		t.Fatal("expected error from failing split child")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("got context.Canceled instead of child API error: %v", err)
	}
	if !strings.Contains(err.Error(), "simulated API failure") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func Test10WHW2_RenderTestsPageRejectsCorruptEvidenceJSON(t *testing.T) {
	_, tp := setup10WHW2Project(t, "")
	validSnap := makeLargeTestsSnapshot(25, 25)
	validRaw, err := state.Marshal(validSnap)
	if err != nil {
		t.Fatal(err)
	}

	corruptPayloads := []struct {
		name string
		raw  []byte
	}{
		{"garbage_in_tests", bytes.Replace(validRaw, []byte(`"tests":[{`), []byte(`"tests":[{garbage},{`), 1)},
		{"trailing_comma_in_tests", bytes.Replace(validRaw, []byte(`"tests":[{`), []byte(`"tests":[{},`), 1)},
		{"bad_escape_in_tests", bytes.Replace(validRaw, []byte(`test_case_00000`), []byte(`test_\x`), 1)},
		{"garbage_after_20_files", bytes.Replace(validRaw, []byte(`test_file_0022.py"`), []byte(`test_file_0022.py",garbage`), 1)},
	}
	for _, tc := range corruptPayloads {
		t.Run(tc.name, func(t *testing.T) {
			if bytes.Equal(tc.raw, validRaw) {
				t.Fatalf("test setup bug: payload %s unchanged", tc.name)
			}
			if err := os.WriteFile(testsInventoryCache(), tc.raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, ok, _ := renderTestsPageFast(tp); ok {
				t.Fatalf("renderTestsPageFast accepted corrupt JSON (%s)", tc.name)
			}
			if _, err := renderTestsPage(); err == nil {
				t.Fatalf("renderTestsPage succeeded on corrupt JSON (%s)", tc.name)
			}
		})
	}
}

func Test10WHW2_ParseJUnitCasesArrayRejectsCorruptAndTrailing(t *testing.T) {
	dir := t.TempDir()
	badInputs := []struct {
		name string
		data string
	}{
		{"empty", ""},
		{"whitespace", "   \n\t "},
		{"trailing_after_empty", "[]garbage"},
		{"trailing_after_case", `[["a.py","t","pass",0.1,false,""]]garbage`},
		{"trailing_after_null", "null trailing"},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			var cases []junitCase
			if err := parseJUnitCasesArray([]byte(tc.data), &cases, nil); err == nil {
				t.Fatalf("parseJUnitCasesArray(%q) unexpectedly succeeded", tc.data)
			}
			path := filepath.Join(dir, tc.name+".json")
			if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := readCachedCases(path); err == nil || ok {
				t.Fatalf("readCachedCases(%q): ok=%v err=%v, want error", tc.name, ok, err)
			}
		})
	}
}
