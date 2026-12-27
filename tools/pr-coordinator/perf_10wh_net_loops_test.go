package prcoord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// perfEnv sets up an isolated project, fake runner, and fake clock for
// testing.TB (both *testing.T and *testing.B).
type perfEnv struct {
	tb       testing.TB
	root     string
	data     string
	checkout string
	cfgPath  string
	runner   *FakeRunner
	clock    *FakeClock
	env      []string
	project  *Project
}

func newPerfEnv(tb testing.TB, extraTOML string) *perfEnv {
	tb.Helper()
	root, err := filepath.EvalSymlinks(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	data := filepath.Join(root, "state")
	checkout := filepath.Join(root, "checkout")
	if err := os.MkdirAll(filepath.Join(data, "locks"), 0o700); err != nil {
		tb.Fatal(err)
	}
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		tb.Fatal(err)
	}
	cfgPath := filepath.Join(root, "project.toml")
	cfgText := DefaultConfig(checkout, root) + extraTOML
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o644); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, formatFile), []byte(fmt.Sprintf(`{"version": %d}`, dataFormatVersion)), 0o644); err != nil {
		tb.Fatal(err)
	}
	runner := NewFakeRunner()
	clock := NewFakeClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	env := append(baseEnv(),
		"HOME="+filepath.Join(root, "home"),
		"USERPROFILE="+filepath.Join(root, "home"),
		"XDG_STATE_HOME="+filepath.Join(root, "xdg"),
		"XDG_CONFIG_HOME="+filepath.Join(root, "settings"),
	)
	runner.Env = env
	pe := &perfEnv{
		tb:       tb,
		root:     root,
		data:     data,
		checkout: checkout,
		cfgPath:  cfgPath,
		runner:   runner,
		clock:    clock,
		env:      env,
	}
	runner.Handle("pr-coord", func(inv *Invocation) int {
		return runApp(inv.Ctx, &App{
			Stdin: inv.Stdin, Stdout: inv.Stdout, Stderr: inv.Stderr,
			Environ: inv.Env, Runner: runner, Clock: clock, Executable: "pr-coord",
		}, inv.Args[1:])
	})
	p, err := NewProject("gadgets", ProjectOpts{ConfigFile: cfgPath, DataDir: data, ReadConfig: true})
	if err != nil {
		tb.Fatal(err)
	}
	pe.project = p
	oldP, oldApp := P, app
	P = p
	app = &App{
		Stdin: strings.NewReader(""), Stdout: &syncBuffer{}, Stderr: &syncBuffer{},
		Environ: env, Runner: runner, Clock: clock, Executable: "pr-coord",
	}
	tb.Cleanup(func() {
		P = oldP
		app = oldApp
	})
	return pe
}

func (pe *perfEnv) resetAppBuffers() {
	app.Stdout = &syncBuffer{}
	app.Stderr = &syncBuffer{}
}

// concTracker tracks call count and peak concurrent calls.
type concTracker struct {
	calls   atomic.Int64
	current atomic.Int64
	peak    atomic.Int64
}

func (ct *concTracker) enter() func() {
	ct.calls.Add(1)
	cur := ct.current.Add(1)
	for {
		prev := ct.peak.Load()
		if cur <= prev || ct.peak.CompareAndSwap(prev, cur) {
			break
		}
	}
	return func() { ct.current.Add(-1) }
}

func (ct *concTracker) reset() {
	ct.calls.Store(0)
	ct.current.Store(0)
	ct.peak.Store(0)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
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

// 1. collectHostsMain: 20 hosts (15 healthy w/ 10 tmux agents + 5 dead hosts w/ exit 255 & process_probe)
func Benchmark10WHCollectHosts(b *testing.B) {
	var toml strings.Builder
	for i := range 20 {
		fmt.Fprintf(&toml, "\n[hosts.h%02d]\nssh = \"ssh-h%02d\"\nagent_coord = true\nprocess_probe = \"ps aux\"\n", i, i)
	}
	pe := newPerfEnv(b, toml.String())
	now := float64(pe.clock.Now().Unix())
	launched := now - 120
	var agents []state.Agent
	for i := range 10 {
		key := fmt.Sprintf("h%02d", i)
		agents = append(agents, state.Agent{
			Name:       fmt.Sprintf("worker-%02d", i),
			Status:     "working",
			Machine:    key,
			LaunchHost: key,
			LaunchedAt: &launched,
		})
	}
	if err := state.Save(statePath(), &state.State{Agents: agents}); err != nil {
		b.Fatal(err)
	}

	var tr concTracker
	pe.runner.Handle("agent-coord", func(inv *Invocation) int {
		inv.Printf(`{"leases":[],"queue":[],"busy_cores":0,"locks":{}}`)
		return 0
	})
	pe.runner.Handle("ssh", func(inv *Invocation) int {
		defer tr.enter()()
		args := strings.Join(inv.Args, " ")
		// Last 5 hosts (h15..h19) are dead/unreachable (exit 255).
		for i := 15; i < 20; i++ {
			if strings.Contains(args, fmt.Sprintf("ssh-h%02d", i)) {
				if !sleepCtx(inv.Ctx, 25*time.Millisecond) {
					return ExitTimeout
				}
				return 255
			}
		}
		if !sleepCtx(inv.Ctx, 15*time.Millisecond) {
			return ExitTimeout
		}
		if strings.Contains(args, "tmux list-windows") {
			for i := range 10 {
				if strings.Contains(args, fmt.Sprintf("ssh-h%02d", i)) {
					inv.Printf("PRCOORD-TMUX\nagent-worker-%02d main\n", i)
					return 0
				}
			}
			inv.Printf("PRCOORD-TMUX\n")
			return 0
		}
		inv.Printf(`{"leases":[],"queue":[],"busy_cores":0,"locks":{}}`)
		return 0
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.reset()
		if code := collectHostsMain(nil); code != 0 {
			b.Fatalf("collectHostsMain exited %d", code)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(tr.calls.Load()), "ssh-calls/op")
	b.ReportMetric(float64(tr.peak.Load()), "peak-conc")
}

// 2a. triageRows: 100 PRs (60 stacked in 12 stacks of 5 + 40 unstacked)
func Benchmark10WHTriageRows(b *testing.B) {
	pe := newPerfEnv(b, "")
	nums := make([]int, 100)
	for i := range 100 {
		nums[i] = 100 + i
	}
	var tr concTracker
	prNumRe := regexp.MustCompile(`p(\d+):pullRequest\(number:(\d+)\)`)
	stackReqRe := regexp.MustCompile(`stacks\?pull_request=(\d+)`)

	pe.runner.Handle("gh", func(inv *Invocation) int {
		defer tr.enter()()
		if !sleepCtx(inv.Ctx, 10*time.Millisecond) {
			return ExitTimeout
		}
		args := strings.Join(inv.Args, " ")
		if inv.Prefix("api", "graphql") {
			matches := prNumRe.FindAllStringSubmatch(args, -1)
			var buf bytes.Buffer
			buf.WriteString(`{"data":{"repository":{`)
			for idx, m := range matches {
				if idx > 0 {
					buf.WriteByte(',')
				}
				n := m[2]
				fmt.Fprintf(&buf, `"p%s":{"number":%s,"title":"PR %s","isDraft":false,"author":{"login":"owner"},"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","headRefName":"br-%s","headRefOid":"%040s","reviewThreads":{"nodes":[]},"reviews":{"nodes":[]},"labels":{"nodes":[]},"closingIssuesReferences":{"nodes":[]},"commits":{"nodes":[]}}`, n, n, n, n, n)
			}
			buf.WriteString(`}}}`)
			inv.Printf("%s", buf.String())
			return 0
		}
		if m := stackReqRe.FindStringSubmatch(args); m != nil {
			n, _ := strconv.Atoi(m[1])
			// PRs 100..159 are 12 stacks of 5 PRs each; 160..199 are unstacked.
			if n >= 100 && n < 160 {
				stackIdx := (n - 100) / 5
				stackNum := 500 + stackIdx
				basePR := 100 + stackIdx*5
				var members []string
				for k := range 5 {
					members = append(members, fmt.Sprintf(`{"number":%d,"state":"open","draft":false,"head":{"ref":"br-%d","sha":"%040d"}}`, basePR+k, basePR+k, basePR+k))
				}
				inv.Printf("HTTP/2 200\r\n\r\n[{\"number\":%d,\"base\":{\"ref\":\"trunk\"},\"pull_requests\":[%s]}]", stackNum, strings.Join(members, ","))
				return 0
			}
			inv.Printf("HTTP/2 200\r\n\r\n[]")
			return 0
		}
		return 1
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.reset()
		rows, err := triageRows(context.Background(), nums)
		if err != nil || len(rows) != 100 {
			b.Fatalf("triageRows: len=%d err=%v", len(rows), err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(tr.calls.Load()), "gh-calls/op")
	b.ReportMetric(float64(tr.peak.Load()), "peak-conc")
}

// 2b. loopsSuperviseCycle: 60 PRs (queued, dropped, failed_checks, waiting priority)
func Benchmark10WHLoopsSuperviseCycle(b *testing.B) {
	pe := newPerfEnv(b, "")
	var triageLines strings.Builder
	for i := range 60 {
		n := 200 + i
		fmt.Fprintf(&triageLines, `{"n":%d,"title":"PR %d","draft":false,"stack":null,"merge":"CLEAN","mergeable":"MERGEABLE","head":"%09d","branch":"br-%d","local":{},"failing":[],"auto":false,"machine":[],"labels":[],"issues":[]}`+"\n", n, n, n, n)
	}
	triageOutput := triageLines.String()

	var ghTr, selfTr concTracker
	singlePRRe := regexp.MustCompile(`pullRequest\(number:(\d+)\)`)
	aliasPRRe := regexp.MustCompile(`p(\d+):pullRequest\(number:(\d+)\)`)

	makePRJSON := func(n int) string {
		switch n % 4 {
		case 0: // queued
			return fmt.Sprintf(`{"id":"PR_%d","state":"OPEN","isDraft":false,"author":{"__typename":"User","login":"owner"},"isCrossRepository":false,"baseRefName":"trunk","headRefName":"br-%d","headRefOid":"%040d","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED","mergeQueueEntry":{"position":%d},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}},"timelineItems":{"nodes":[]}}`, n, n, n, (n%10)+1)
		case 1: // priority waiting for author
			return fmt.Sprintf(`{"id":"PR_%d","state":"OPEN","isDraft":false,"author":{"__typename":"User","login":"collab"},"isCrossRepository":false,"baseRefName":"trunk","headRefName":"br-%d","headRefOid":"%040d","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED","labels":{"nodes":[{"name":"priority"}],"pageInfo":{"hasNextPage":false}},"reviewRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}},"timelineItems":{"nodes":[]}}`, n, n, n)
		case 2: // owner PR with failed_checks removal
			return fmt.Sprintf(`{"id":"PR_%d","state":"OPEN","isDraft":false,"author":{"__typename":"User","login":"owner"},"isCrossRepository":false,"baseRefName":"trunk","headRefName":"br-%d","headRefOid":"%040d","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED","labels":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}},"timelineItems":{"nodes":[{"__typename":"RemovedFromMergeQueueEvent","reason":"failed_checks","createdAt":"2026-12-01T11:00:00Z"}]}}`, n, n, n)
		default: // owner PR not yet reviewed (no queue removal)
			return fmt.Sprintf(`{"id":"PR_%d","state":"OPEN","isDraft":false,"author":{"__typename":"User","login":"owner"},"isCrossRepository":false,"baseRefName":"trunk","headRefName":"br-%d","headRefOid":"%040d","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"REVIEW_REQUIRED","labels":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}},"timelineItems":{"nodes":[]}}`, n, n, n)
		}
	}

	pe.runner.Handle("git", Reply("", 0))
	pe.runner.Handle("ps", Reply("", 1))
	pe.runner.Handle("pr-coord", func(inv *Invocation) int {
		sub := inv.Args[len(inv.Args)-1]
		if sub == "triage" {
			inv.Printf("%s", triageOutput)
			return 0
		}
		if sub == "sync" {
			return 0
		}
		defer selfTr.enter()()
		return runApp(inv.Ctx, &App{
			Stdin: inv.Stdin, Stdout: inv.Stdout, Stderr: inv.Stderr,
			Environ: inv.Env, Runner: pe.runner, Clock: pe.clock, Executable: "pr-coord",
		}, inv.Args[1:])
	})
	pe.runner.Handle("gh", func(inv *Invocation) int {
		defer ghTr.enter()()
		if !sleepCtx(inv.Ctx, 10*time.Millisecond) {
			return ExitTimeout
		}
		args := strings.Join(inv.Args, " ")
		switch {
		case inv.Prefix("pr", "list"):
			inv.Printf(`[]`)
			return 0
		case inv.Prefix("api", "graphql") && strings.Contains(args, "mergeQueue("):
			inv.Printf(`{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`)
			return 0
		case inv.Prefix("api", "graphql"):
			if aliases := aliasPRRe.FindAllStringSubmatch(args, -1); len(aliases) > 0 {
				var buf bytes.Buffer
				buf.WriteString(`{"data":{"repository":{`)
				for idx, m := range aliases {
					if idx > 0 {
						buf.WriteByte(',')
					}
					n, _ := strconv.Atoi(m[2])
					fmt.Fprintf(&buf, `"p%d":%s`, n, makePRJSON(n))
				}
				buf.WriteString(`}}}`)
				inv.Printf("%s", buf.String())
				return 0
			}
			if m := singlePRRe.FindStringSubmatch(args); m != nil {
				n, _ := strconv.Atoi(m[1])
				inv.Printf(`{"data":{"repository":{"pullRequest":%s}}}`, makePRJSON(n))
				return 0
			}
		case inv.Prefix("api") && strings.Contains(args, "stacks?pull_request="):
			inv.Printf("HTTP/2 200\r\n\r\n[]")
			return 0
		}
		return 1
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ghTr.reset()
		selfTr.reset()
		pe.resetAppBuffers()
		if err := loopsSuperviseCycle(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(ghTr.calls.Load()), "gh-calls/op")
	b.ReportMetric(float64(selfTr.calls.Load()), "subproc/op")
	b.ReportMetric(float64(ghTr.peak.Load()), "peak-conc")
}

// 3a. yieldRunners: 50 runs (cancel 30 unstarted + recover 30 cancelled)
func Benchmark10WHYieldRunners(b *testing.B) {
	pe := newPerfEnv(b, "")
	now := pe.clock.Now().UTC().Truncate(time.Second)
	oldCreated := now.Add(-15 * time.Minute).Format(time.RFC3339)
	recentCreated := now.Add(-1 * time.Minute).Format(time.RFC3339)

	var prsJSON strings.Builder
	prsJSON.WriteString(`[{"headRefName":"prio-br","headRefOid":"p111","labels":[{"name":"priority"}],"author":{"login":"collab"},"isCrossRepository":false}`)
	for i := range 30 {
		fmt.Fprintf(&prsJSON, `,{"headRefName":"agent-%d","headRefOid":"sha-%d","labels":[],"author":{"login":"owner"},"isCrossRepository":false}`, i, i)
	}
	prsJSON.WriteByte(']')

	var queuedRuns, inProgRuns strings.Builder
	queuedRuns.WriteString(`{"workflow_runs":[{"id":1000,"name":"CI","event":"pull_request","status":"queued","head_branch":"prio-br","head_sha":"p111","head_repository":{"full_name":"example/gadgets"}}`)
	for i := range 30 {
		fmt.Fprintf(&queuedRuns, `,{"id":%d,"name":"CI","event":"pull_request","status":"queued","head_branch":"agent-%d","head_sha":"sha-%d","head_repository":{"full_name":"example/gadgets"}}`, 2000+i, i, i)
	}
	queuedRuns.WriteString(`]}`)
	inProgRuns.WriteString(`{"workflow_runs":[`)
	for i := range 19 {
		if i > 0 {
			inProgRuns.WriteByte(',')
		}
		fmt.Fprintf(&inProgRuns, `{"id":%d,"name":"CI","event":"pull_request","status":"in_progress","head_branch":"other-%d","head_sha":"osha-%d","head_repository":{"full_name":"example/gadgets"}}`, 3000+i, i, i)
	}
	inProgRuns.WriteString(`]}`)

	var starving atomic.Bool
	var tr concTracker
	runIDRe := regexp.MustCompile(`actions/runs/(\d+)`)

	pe.runner.Handle("gh", func(inv *Invocation) int {
		defer tr.enter()()
		if !sleepCtx(inv.Ctx, 10*time.Millisecond) {
			return ExitTimeout
		}
		switch {
		case inv.Prefix("pr", "list"):
			inv.Printf("%s", prsJSON.String())
			return 0
		case inv.Prefix("api", "repos/example/gadgets/actions/runs?status=queued&per_page=100"):
			if starving.Load() {
				inv.Printf("%s", queuedRuns.String())
			} else {
				inv.Printf(`{"workflow_runs":[]}`)
			}
			return 0
		case inv.Prefix("api", "repos/example/gadgets/actions/runs?status=in_progress&per_page=100"):
			if starving.Load() {
				inv.Printf("%s", inProgRuns.String())
			} else {
				inv.Printf(`{"workflow_runs":[]}`)
			}
			return 0
		case inv.Prefix("run", "cancel"), inv.Prefix("run", "rerun"):
			return 0
		case inv.Prefix("run", "view"):
			inv.Printf(`{"jobs":[{"name":"test","status":"completed","conclusion":"cancelled"}]}`)
			return 0
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "/jobs"):
			m := runIDRe.FindStringSubmatch(inv.Args[2])
			id, _ := strconv.Atoi(m[1])
			switch {
			case id == 1000:
				inv.Printf(`{"jobs":[{"name":"build","status":"queued","labels":["ubuntu-latest"],"created_at":"%s"}]}`, oldCreated)
			case id >= 2000 && id < 3000:
				if starving.Load() {
					inv.Printf(`{"jobs":[{"name":"test","status":"queued","labels":["macos-14"],"created_at":"%s"}]}`, recentCreated)
				} else {
					inv.Printf(`{"jobs":[{"name":"test","status":"completed","conclusion":"cancelled","labels":["macos-14"],"created_at":"%s"}]}`, recentCreated)
				}
			default:
				inv.Printf(`{"jobs":[{"name":"run","status":"in_progress","labels":["ubuntu-latest"],"created_at":"%s"}]}`, recentCreated)
			}
			return 0
		case inv.Prefix("api") && runIDRe.MatchString(inv.Args[2]):
			m := runIDRe.FindStringSubmatch(inv.Args[2])
			id, _ := strconv.Atoi(m[1])
			idx := id - 2000
			inv.Printf(`{"id":%d,"event":"pull_request","status":"completed","conclusion":"cancelled","head_branch":"agent-%d","head_sha":"sha-%d","head_repository":{"full_name":"example/gadgets"}}`, id, idx, idx)
			return 0
		}
		return 1
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.reset()
		os.Remove(yieldRunnersYield())
		os.Remove(yieldRunnersCancelled())
		starving.Store(true)
		if err := yieldRunners(context.Background()); err != nil {
			b.Fatal(err)
		}
		starving.Store(false)
		if err := yieldRunners(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(tr.calls.Load()), "gh-calls/op")
	b.ReportMetric(float64(tr.peak.Load()), "peak-conc")
}

// 3b. cancelStale: 50 stale hosted runs on old heads
func Benchmark10WHCancelStale(b *testing.B) {
	pe := newPerfEnv(b, "")
	var prsJSON, runsJSON strings.Builder
	prsJSON.WriteByte('[')
	runsJSON.WriteString(`{"workflow_runs":[`)
	for i := range 50 {
		if i > 0 {
			prsJSON.WriteByte(',')
			runsJSON.WriteByte(',')
		}
		fmt.Fprintf(&prsJSON, `{"number":%d,"headRefName":"feat-%d","headRefOid":"newsha%034d","labels":[],"author":{"login":"owner"},"isCrossRepository":false}`, 100+i, i, i)
		fmt.Fprintf(&runsJSON, `{"id":%d,"name":"CI","head_branch":"feat-%d","head_sha":"oldsha%034d","head_repository":{"full_name":"example/gadgets"}}`, 5000+i, i, i)
	}
	prsJSON.WriteByte(']')
	runsJSON.WriteString(`]}`)

	var tr concTracker
	pe.runner.Handle("ps", Reply("", 0))
	pe.runner.Handle("gh", func(inv *Invocation) int {
		defer tr.enter()()
		if !sleepCtx(inv.Ctx, 10*time.Millisecond) {
			return ExitTimeout
		}
		switch {
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "status=queued"):
			inv.Printf("%s", runsJSON.String())
			return 0
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "status=in_progress"):
			inv.Printf(`{"workflow_runs":[]}`)
			return 0
		case inv.Prefix("pr", "list"):
			inv.Printf("%s", prsJSON.String())
			return 0
		case inv.Prefix("run", "cancel"):
			return 0
		}
		return 1
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.reset()
		if err := cancelStale(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(tr.calls.Load()), "gh-calls/op")
	b.ReportMetric(float64(tr.peak.Load()), "peak-conc")
}

// 3c. reconcile: 40 dead certs across 20 unique SHAs
func Benchmark10WHReconcile(b *testing.B) {
	pe := newPerfEnv(b, "")
	var certs []state.Cert
	for i := range 40 {
		certs = append(certs, state.Cert{
			PR:     100 + i,
			Target: "linux",
			Status: "running",
			SHA:    fmt.Sprintf("%040x", (i%20)+1),
			Host:   "box",
			PID:    state.NumberID(5000 + i),
		})
	}
	var ghTr, psTr concTracker
	pe.runner.Handle("ps", func(inv *Invocation) int {
		defer psTr.enter()()
		sleepCtx(inv.Ctx, 5*time.Millisecond)
		return 1
	})
	pe.runner.Handle("gh", func(inv *Invocation) int {
		defer ghTr.enter()()
		sleepCtx(inv.Ctx, 10*time.Millisecond)
		inv.Printf(`[{"context":"local-cert/linux","state":"success"}]`)
		return 0
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := state.Save(statePath(), &state.State{Certs: append([]state.Cert(nil), certs...)}); err != nil {
			b.Fatal(err)
		}
		ghTr.reset()
		psTr.reset()
		b.StartTimer()
		if err := reconcile(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(ghTr.calls.Load()+psTr.calls.Load()), "calls/op")
	b.ReportMetric(float64(ghTr.peak.Load()), "gh-peak-conc")
}

// 4. efficiency_github: 7d window, 2 pages/day runs, 2 search qualifiers (2 pages each), 60 PR timelines, 24 attempts
func Benchmark10WHEfficiencyGitHub(b *testing.B) {
	pe := newPerfEnv(b, "")
	lo := int(time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC).Unix())
	hi := lo + 7*86400

	var tr concTracker
	var searchCur, searchPeak atomic.Int64
	prAliasRe := regexp.MustCompile(`p(\d+):pullRequest\(number:(\d+)\)`)

	g := &GitHub{Project: pe.project}
	g.API = func(ctx context.Context, path string, args ...string) ([]byte, error) {
		defer tr.enter()()
		if strings.HasPrefix(path, "search/issues") {
			cur := searchCur.Add(1)
			for {
				prev := searchPeak.Load()
				if cur <= prev || searchPeak.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer searchCur.Add(-1)
		}
		if !sleepCtx(ctx, 10*time.Millisecond) {
			return nil, ctx.Err()
		}
		if path == "graphql" {
			q := strings.Join(args, " ")
			matches := prAliasRe.FindAllStringSubmatch(q, -1)
			var buf bytes.Buffer
			buf.WriteString(`{"data":{"repository":{`)
			for idx, m := range matches {
				if idx > 0 {
					buf.WriteByte(',')
				}
				n, _ := strconv.Atoi(m[2])
				created := isoUTC(float64(lo - 3600))
				merged := isoUTC(float64(hi - 60))
				fmt.Fprintf(&buf, `"p%d":{"createdAt":%q,"closedAt":%q,"mergedAt":%q,"isDraft":false,"headRefName":"br-%d","headRefOid":"sha-%d","headRepository":{"databaseId":1},"timelineItems":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"__typename":"PullRequestReview","submittedAt":%q,"isCopilotCodeReview":true,"author":{"login":"copilot-pull-request-reviewer"}}]}}`,
					n, created, merged, merged, n, n, isoUTC(float64(lo+3600)))
			}
			buf.WriteString(`}}}`)
			return buf.Bytes(), nil
		}
		if strings.Contains(path, "/attempts/") {
			return []byte(`{"head_sha":"sha-1","conclusion":"failure","updated_at":"2026-11-23T01:00:00Z"}`), nil
		}
		u, err := url.Parse(path)
		if err != nil {
			return nil, err
		}
		q := u.Query()
		pageNum, _ := strconv.Atoi(q.Get("page"))
		if pageNum == 0 {
			pageNum = 1
		}
		if strings.HasPrefix(path, "search/issues") {
			// 105 items across 2 pages (numbers 1..105).
			var items []map[string]int
			if pageNum == 1 {
				for i := range 100 {
					items = append(items, map[string]int{"number": 1 + i})
				}
			} else {
				for i := 100; i < 105; i++ {
					items = append(items, map[string]int{"number": 1 + i})
				}
			}
			return json.Marshal(map[string]any{"total_count": 105, "items": items})
		}
		// actions/runs: 7 days, 110 runs per day (2 pages per day). First 4 runs of each day (28 total) have run_attempt=2!
		parts := strings.Split(q.Get("created"), "..")
		dayStartF, _ := parseStamp(parts[0])
		dayIdx := (int(dayStartF) - lo) / 86400
		if dayIdx < 0 {
			dayIdx = 0
		}
		startIdx, endIdx := 0, 100
		if pageNum == 2 {
			startIdx, endIdx = 100, 110
		}
		var runs []map[string]any
		for i := startIdx; i < endIdx; i++ {
			id := int64(dayIdx*1000 + i + 1)
			prNum := 1 + (i % 60)
			attempt := 1
			if i < 4 {
				attempt = 2
			}
			runs = append(runs, map[string]any{
				"id":              id,
				"event":           "pull_request",
				"name":            "CI",
				"conclusion":      "success",
				"head_sha":        fmt.Sprintf("sha-%d", prNum),
				"head_branch":     fmt.Sprintf("br-%d", prNum),
				"run_attempt":     attempt,
				"created_at":      isoUTC(float64(lo + dayIdx*86400 + 1800)),
				"updated_at":      isoUTC(float64(lo + dayIdx*86400 + 3600)),
				"head_repository": map[string]int64{"id": 1},
				"repository":      map[string]int64{"id": 1},
				"pull_requests":   []map[string]any{{"number": prNum, "base": map[string]any{"repo": map[string]int64{"id": 1}}}},
			})
		}
		return json.Marshal(map[string]any{"total_count": 110, "workflow_runs": runs})
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.reset()
		searchCur.Store(0)
		searchPeak.Store(0)
		m, err := g.Collect(context.Background(), lo, hi, nil)
		if err != nil || m["merged_prs"] == nil {
			b.Fatalf("Collect failed: %v %+v", err, m)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(tr.calls.Load()), "api-calls/op")
	b.ReportMetric(float64(tr.peak.Load()), "peak-conc")
	b.ReportMetric(float64(searchPeak.Load()), "search-peak")
}

// 5. laneAcquire: 8 holders + 12 queued + 10 priority (waitFor)
func Benchmark10WHLaneAcquire(b *testing.B) {
	pe := newPerfEnv(b, "")
	now := int(pe.clock.Now().Unix())
	var holdersBuf strings.Builder
	for i := 1; i <= 8; i++ {
		fmt.Fprintf(&holdersBuf, "%d %d\n", i, now-10)
	}
	var prioBuf strings.Builder
	for i := 31; i <= 40; i++ {
		fmt.Fprintf(&prioBuf, "%d\n", i)
	}
	if err := os.WriteFile(filepath.Join(pe.data, "locks", "lane.priority"), []byte(prioBuf.String()), 0o644); err != nil {
		b.Fatal(err)
	}

	var mqNodes []string
	for i := 9; i <= 20; i++ {
		mqNodes = append(mqNodes, fmt.Sprintf(`{"pullRequest":{"number":%d}}`, i))
	}
	mqResp := fmt.Sprintf(`{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[%s],"pageInfo":{"hasNextPage":false}}}}}}`, strings.Join(mqNodes, ","))

	var ghTr, gitTr concTracker
	aliasPRRe := regexp.MustCompile(`p(\d+):pullRequest\(number:(\d+)\)`)

	pe.runner.Handle("gh", func(inv *Invocation) int {
		defer ghTr.enter()()
		if !sleepCtx(inv.Ctx, 10*time.Millisecond) {
			return ExitTimeout
		}
		args := strings.Join(inv.Args, " ")
		switch {
		case inv.Prefix("api", "graphql") && strings.Contains(args, "mergeQueue("):
			inv.Printf("%s", mqResp)
			return 0
		case inv.Prefix("api", "graphql"):
			matches := aliasPRRe.FindAllStringSubmatch(args, -1)
			var buf bytes.Buffer
			buf.WriteString(`{"data":{"repository":{`)
			for idx, m := range matches {
				if idx > 0 {
					buf.WriteByte(',')
				}
				fmt.Fprintf(&buf, `"p%s":{"state":"OPEN"}`, m[2])
			}
			buf.WriteString(`}}}`)
			inv.Printf("%s", buf.String())
			return 0
		case inv.Prefix("pr", "view"):
			inv.Printf(`{"state":"OPEN"}`)
			return 0
		case inv.Prefix("api", "--paginate"):
			inv.Printf("generated.txt\n")
			return 0
		}
		return 1
	})
	pe.runner.Handle("git", func(inv *Invocation) int {
		defer gitTr.enter()()
		if !sleepCtx(inv.Ctx, 10*time.Millisecond) {
			return ExitTimeout
		}
		if inv.Has("merge-tree") {
			inv.Printf("clean-tree\n")
		}
		return 0
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := os.WriteFile(laneHolders(), []byte(holdersBuf.String()), 0o644); err != nil {
			b.Fatal(err)
		}
		ghTr.reset()
		gitTr.reset()
		pe.resetAppBuffers()
		b.StartTimer()
		ok, err := laneAcquire(context.Background(), 99)
		if err != nil || !ok {
			b.Fatalf("laneAcquire: ok=%v err=%v", ok, err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(ghTr.calls.Load()), "gh-calls/op")
	b.ReportMetric(float64(gitTr.calls.Load()), "git-calls/op")
	b.ReportMetric(float64(max(ghTr.peak.Load(), gitTr.peak.Load())), "peak-conc")
}

// 6a. trainSettleParked: 100 parked PRs (50 merged + 50 closed)
func Benchmark10WHTrainSettleParked(b *testing.B) {
	pe := newPerfEnv(b, "")
	var rows []state.TrainEntry
	for i := range 100 {
		rows = append(rows, state.TrainEntry{
			PR:       100 + i,
			Worktree: filepath.Join(pe.root, fmt.Sprintf("wt-%d", 100+i)),
			Stage:    "blocked",
			Note:     "waiting",
		})
	}
	var selfTr concTracker
	pe.runner.Handle("pr-coord", func(inv *Invocation) int {
		defer selfTr.enter()()
		return runApp(inv.Ctx, &App{
			Stdin: inv.Stdin, Stdout: inv.Stdout, Stderr: inv.Stderr,
			Environ: inv.Env, Runner: pe.runner, Clock: pe.clock, Executable: "pr-coord",
		}, inv.Args[1:])
	})
	aliasPRRe := regexp.MustCompile(`p(\d+):pullRequest\(number:(\d+)\)`)
	pe.runner.Handle("gh", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		matches := aliasPRRe.FindAllStringSubmatch(args, -1)
		var buf bytes.Buffer
		buf.WriteString(`{"data":{"repository":{`)
		for idx, m := range matches {
			if idx > 0 {
				buf.WriteByte(',')
			}
			n, _ := strconv.Atoi(m[2])
			st := "MERGED"
			if n%2 == 1 {
				st = "CLOSED"
			}
			fmt.Fprintf(&buf, `"p%d":{"state":%q}`, n, st)
		}
		buf.WriteString(`}}}`)
		inv.Printf("%s", buf.String())
		return 0
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := state.SaveTrain(trainPath(), append([]state.TrainEntry(nil), rows...)); err != nil {
			b.Fatal(err)
		}
		if err := state.Save(statePath(), &state.State{}); err != nil {
			b.Fatal(err)
		}
		selfTr.reset()
		b.StartTimer()
		if err := trainSettleParked(context.Background(), map[int]chan struct{}{}); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(selfTr.calls.Load()), "subproc/op")
}

// 6b. trainFixedOnMain: 10 commits before + 10 commits after
func Benchmark10WHTrainFixedOnMain(b *testing.B) {
	pe := newPerfEnv(b, "")
	pe.project.Cfg.Landing.MainHistoryCommits = 10
	var beforeSHAs, afterSHAs []string
	for i := range 10 {
		beforeSHAs = append(beforeSHAs, fmt.Sprintf("b%039d", i))
		afterSHAs = append(afterSHAs, fmt.Sprintf("a%039d", i))
	}
	pe.runner.Handle("git", func(inv *Invocation) int {
		switch {
		case inv.Has("rev-parse"):
			inv.Printf("%s\n", afterSHAs[0])
			return 0
		case inv.Has("merge-base"):
			inv.Printf("%s\n", beforeSHAs[0])
			return 0
		case inv.Has("rev-list"):
			if inv.Has("^" + beforeSHAs[0]) {
				inv.Printf("%s\n", strings.Join(afterSHAs, "\n"))
			} else {
				inv.Printf("%s\n", strings.Join(beforeSHAs, "\n"))
			}
			return 0
		}
		return 1
	})
	var tr concTracker
	pe.runner.Handle("gh", func(inv *Invocation) int {
		defer tr.enter()()
		if !sleepCtx(inv.Ctx, 10*time.Millisecond) {
			return ExitTimeout
		}
		path := inv.Args[2]
		switch {
		case strings.Contains(path, beforeSHAs[7]):
			inv.Printf(`[{"check_runs":[{"name":"unit","status":"completed","conclusion":"failure"}]}]`)
		case strings.Contains(path, afterSHAs[7]):
			inv.Printf(`[{"check_runs":[{"name":"unit","status":"completed","conclusion":"success"}]}]`)
		default:
			inv.Printf(`[{"check_runs":[]}]`)
		}
		return 0
	})

	rows := []CheckRow{{Bucket: "fail", Name: "unit"}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.reset()
		fixed, err := trainFixedOnMain(context.Background(), "headsha", rows)
		if err != nil || len(fixed) != 1 || fixed[0] != "unit" {
			b.Fatalf("trainFixedOnMain: fixed=%v err=%v", fixed, err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(tr.calls.Load()), "gh-calls/op")
	b.ReportMetric(float64(tr.peak.Load()), "peak-conc")
}

// 7. eventsEligibleIssue: 200 creator-only issues under gh api user HTTP 502 outage
func Benchmark10WHEventsEligibleIssueOutage(b *testing.B) {
	pe := newPerfEnv(b, "")
	var issuesJSON strings.Builder
	issuesJSON.WriteByte('[')
	for i := range 200 {
		if i > 0 {
			issuesJSON.WriteByte(',')
		}
		fmt.Fprintf(&issuesJSON, `{"number":%d,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"owner"}}`, i+1)
	}
	issuesJSON.WriteByte(']')

	var userCalls atomic.Int64
	pe.runner.Handle("gh", func(inv *Invocation) int {
		if inv.Prefix("issue", "list") {
			inv.Printf("%s", issuesJSON.String())
			return 0
		}
		if inv.Prefix("api", "user") {
			userCalls.Add(1)
			sleepCtx(inv.Ctx, 5*time.Millisecond)
			inv.Errorf("gh: HTTP 502 Bad Gateway\n")
			return 1
		}
		return 1
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		userCalls.Store(0)
		pe.project.signedInLoginMu.Lock()
		pe.project.signedInLogin = ""
		pe.project.signedInLoginMu.Unlock()
		pe.resetAppBuffers()
		num, err := eventsEligibleIssue(context.Background())
		if err != nil || num != 0 {
			b.Fatalf("eventsEligibleIssue: num=%d err=%v", num, err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(userCalls.Load()), "user-calls/op")
}

// 8. certHostStates: 10 slot hosts (4 offline exit-255 + 5 busy + 1 available at index 9), all agent_coord=true
func Benchmark10WHCertHostStates(b *testing.B) {
	var toml strings.Builder
	var slots []string
	for i := range 10 {
		name := fmt.Sprintf("slot%02d", i)
		slots = append(slots, name)
		fmt.Fprintf(&toml, "\n[hosts.%s]\nssh = \"ssh-%s\"\nagent_coord = true\nslots = 1\n", name, name)
	}
	pe := newPerfEnv(b, toml.String())
	var tr concTracker
	pe.runner.Handle("agent-coord", Reply(`{}`, 0))
	pe.runner.Handle("ssh", func(inv *Invocation) int {
		defer tr.enter()()
		args := strings.Join(inv.Args, " ")
		for i := range 4 {
			if strings.Contains(args, fmt.Sprintf("ssh-slot%02d", i)) {
				sleepCtx(inv.Ctx, 25*time.Millisecond)
				return 255
			}
		}
		sleepCtx(inv.Ctx, 15*time.Millisecond)
		if strings.Contains(args, "exit 0") {
			return 0
		}
		for i := 4; i < 9; i++ {
			if strings.Contains(args, fmt.Sprintf("ssh-slot%02d", i)) {
				inv.Printf(`{"leases":[{"locks":["slot%02d"],"label":"certification","expect":300}]}`, i)
				return 0
			}
		}
		inv.Printf(`{}`)
		return 0
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.reset()
		var got []string
		for key, st := range certHostStates(context.Background(), slots) {
			got = append(got, key+":"+st)
		}
		if len(got) != 10 || got[0] != "slot00:offline" || got[4] != "slot04:busy" || got[9] != "slot09:" {
			b.Fatalf("unexpected states: %v", got)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(tr.calls.Load()), "ssh-calls/op")
	b.ReportMetric(float64(tr.peak.Load()), "peak-conc")
}

// ---- Bad-condition, correctness, determinism & concurrency tests ----

func Test10WHCollectHostsDeadSSHAndFallbacks(t *testing.T) {
	pe := newPerfEnv(t, `
[hosts.dead255]
ssh = "ssh-dead255"
agent_coord = true
process_probe = "ps aux"

[hosts.deadtimeout]
ssh = "ssh-deadtimeout"
agent_coord = true
process_probe = "ps aux"

[hosts.diffprobe]
ssh = "ssh-diff-main"
agent_coord = true
process_probe = "ps aux"
process_probe_ssh = "ssh-diff-alt"

[hosts.nocord]
ssh = "ssh-nocord"
agent_coord = true
process_probe = "ps aux"

[hosts.healthy]
ssh = "ssh-healthy"
agent_coord = true
`)
	launched := float64(pe.clock.Now().Unix()) - 60
	if err := state.Save(statePath(), &state.State{
		Agents: []state.Agent{
			{Name: "alive-a", Status: "working", Machine: "healthy", LaunchHost: "healthy", LaunchedAt: &launched},
			{Name: "dead-a", Status: "working", Machine: "healthy", LaunchHost: "healthy", LaunchedAt: &launched},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	sshCalls := map[string]int{}
	pe.runner.Handle("agent-coord", Reply(`{"leases":[],"queue":[],"busy_cores":0,"locks":{}}`, 0))
	pe.runner.Handle("ssh", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		var host string
		for _, h := range []string{"ssh-dead255", "ssh-deadtimeout", "ssh-diff-main", "ssh-diff-alt", "ssh-nocord", "ssh-healthy"} {
			if strings.Contains(args, h) {
				host = h
				break
			}
		}
		mu.Lock()
		sshCalls[host]++
		mu.Unlock()
		switch host {
		case "ssh-dead255":
			return 255
		case "ssh-deadtimeout":
			return ExitTimeout
		case "ssh-diff-main":
			return 255
		case "ssh-diff-alt":
			inv.Printf("0.1 0.1 0.1\n")
			return 0
		case "ssh-nocord":
			if strings.Contains(args, "ps aux") {
				inv.Printf("0.2 0.2 0.2\n")
				return 0
			}
			return 127 // SSH works, agent-coord missing
		case "ssh-healthy":
			if strings.Contains(args, "tmux list-windows") {
				inv.Printf("PRCOORD-TMUX\nagent-alive-a main\n")
				return 0
			}
			inv.Printf(`{"leases":[],"queue":[],"busy_cores":0,"locks":{}}`)
			return 0
		}
		return 1
	})

	if code := collectHostsMain(nil); code != 0 {
		t.Fatalf("collectHostsMain exited %d", code)
	}

	// Dead hosts on same SSH target must NOT amplify into 3 serial SSH calls.
	if sshCalls["ssh-dead255"] != 1 {
		t.Fatalf("ssh-dead255 calls = %d, want 1", sshCalls["ssh-dead255"])
	}
	if sshCalls["ssh-deadtimeout"] != 1 {
		t.Fatalf("ssh-deadtimeout calls = %d, want 1", sshCalls["ssh-deadtimeout"])
	}
	// Different ProcessProbeSSH target must still be probed.
	if sshCalls["ssh-diff-main"] != 1 || sshCalls["ssh-diff-alt"] != 1 {
		t.Fatalf("diffprobe calls = main:%d alt:%d, want 1,1", sshCalls["ssh-diff-main"], sshCalls["ssh-diff-alt"])
	}
	// Non-255 failure (agent-coord missing) must still try legacy status + process probe.
	if sshCalls["ssh-nocord"] != 3 {
		t.Fatalf("ssh-nocord calls = %d, want 3 (json + legacy + process_probe)", sshCalls["ssh-nocord"])
	}
	// Healthy host gets status --json + tmux agent liveness probe.
	if sshCalls["ssh-healthy"] != 2 {
		t.Fatalf("ssh-healthy calls = %d, want 2", sshCalls["ssh-healthy"])
	}

	s, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	if s.Hosts["dead255"].Reachable || s.Hosts["deadtimeout"].Reachable {
		t.Fatalf("dead hosts should be unreachable: %+v %+v", s.Hosts["dead255"], s.Hosts["deadtimeout"])
	}
	if !s.Hosts["diffprobe"].Reachable || s.Hosts["diffprobe"].Activity() {
		t.Fatalf("diffprobe should be reachable with ActivityKnown=false: %+v", s.Hosts["diffprobe"])
	}
	if !s.Hosts["nocord"].Reachable || s.Hosts["nocord"].Activity() {
		t.Fatalf("nocord should be reachable with ActivityKnown=false: %+v", s.Hosts["nocord"])
	}
	agentStatus := map[string]string{}
	for _, a := range s.Agents {
		agentStatus[a.Name] = a.Status
	}
	if agentStatus["alive-a"] != "working" || agentStatus["dead-a"] != "lost" {
		t.Fatalf("agent statuses = %+v", agentStatus)
	}
}

func Test10WHTriageRowsStackDedupAndErrors(t *testing.T) {
	pe := newPerfEnv(t, "")
	prNumRe := regexp.MustCompile(`p(\d+):pullRequest\(number:(\d+)\)`)
	stackReqRe := regexp.MustCompile(`stacks\?pull_request=(\d+)`)

	var stackCalls atomic.Int64
	pe.runner.Handle("gh", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		if inv.Prefix("api", "graphql") {
			matches := prNumRe.FindAllStringSubmatch(args, -1)
			var buf bytes.Buffer
			buf.WriteString(`{"data":{"repository":{`)
			for idx, m := range matches {
				if idx > 0 {
					buf.WriteByte(',')
				}
				n := m[2]
				fmt.Fprintf(&buf, `"p%s":{"number":%s,"title":"PR %s","isDraft":false,"author":{"login":"owner"},"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","headRefName":"br-%s","headRefOid":"%040s","reviewThreads":{"nodes":[]},"reviews":{"nodes":[]},"labels":{"nodes":[]},"closingIssuesReferences":{"nodes":[]},"commits":{"nodes":[]}}`, n, n, n, n, n)
			}
			buf.WriteString(`}}}`)
			inv.Printf("%s", buf.String())
			return 0
		}
		if m := stackReqRe.FindStringSubmatch(args); m != nil {
			stackCalls.Add(1)
			n, _ := strconv.Atoi(m[1])
			// 1..4 in stack 90, 5..8 in stack 91, 9 fails with HTTP 500, 10..12 unstacked.
			switch {
			case n >= 1 && n <= 4:
				inv.Printf("HTTP/2 200\r\n\r\n[{\"number\":90,\"base\":{\"ref\":\"trunk\"},\"pull_requests\":[{\"number\":1},{\"number\":2},{\"number\":3},{\"number\":4}]}]")
				return 0
			case n >= 5 && n <= 8:
				inv.Printf("HTTP/2 200\r\n\r\n[{\"number\":91,\"base\":{\"ref\":\"trunk\"},\"pull_requests\":[{\"number\":5},{\"number\":6},{\"number\":7},{\"number\":8}]}]")
				return 0
			case n == 9:
				inv.Printf("HTTP/2 500\r\n\r\n{\"message\":\"boom\"}")
				return 1
			default:
				inv.Printf("HTTP/2 200\r\n\r\n[]")
				return 0
			}
		}
		return 1
	})

	nums := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	rows, err := triageRows(context.Background(), nums)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(nums) {
		t.Fatalf("len(rows) = %d, want %d", len(rows), len(nums))
	}
	for i, n := range nums {
		if rows[i].N != n {
			t.Fatalf("row %d has N=%d, want %d", i, rows[i].N, n)
		}
	}
	for i := range 4 {
		st := rows[i].Stack
		if st == nil || st.Number != 90 || st.Position != i+1 || st.Size != 4 {
			t.Fatalf("PR #%d stack = %+v, want stack 90 pos %d/4", i+1, st, i+1)
		}
	}
	for i := range 4 {
		st := rows[4+i].Stack
		if st == nil || st.Number != 91 || st.Position != i+1 || st.Size != 4 {
			t.Fatalf("PR #%d stack = %+v, want stack 91 pos %d/4", 5+i, st, i+1)
		}
	}
	if rows[8].Stack == nil || !rows[8].Stack.Unknown {
		t.Fatalf("PR #9 should have Unknown stack on HTTP 500, got %+v", rows[8].Stack)
	}
	for i := 9; i < 12; i++ {
		if rows[i].Stack != nil {
			t.Fatalf("PR #%d should be unstacked, got %+v", i+1, rows[i].Stack)
		}
	}
	if calls := stackCalls.Load(); calls >= int64(len(nums)) {
		t.Fatalf("expected stack deduplication (< %d calls), got %d", len(nums), calls)
	}
}

func Test10WHLoopsSuperviseBatchFailClosedAndCollectParallel(t *testing.T) {
	pe := newPerfEnv(t, "")
	// PR 1: labels.pageInfo.hasNextPage=true (must be fail-closed skipped!)
	// PR 2: stacked priority PR ("stack":{"number":77,"position":1,"size":2}) -> must NOT call stacks API or mark waiting!
	// PR 3: priority PR with "stack":{"unknown":true} -> MUST fail-closed call stacks API!
	// PR 4: unstacked priority PR ("stack":null) -> skips stacks API and marks waiting!
	// PR 5: owner PR with failed_checks timeline -> marked fixing via batched timeline!
	triageOut := strings.Join([]string{
		`{"n":1,"stack":null}`,
		`{"n":2,"stack":{"number":77,"position":1,"size":2}}`,
		`{"n":3,"stack":{"unknown":true}}`,
		`{"n":4,"stack":null}`,
		`{"n":5,"stack":null}`,
	}, "\n") + "\n"

	var stackCallsFor []int
	var mu sync.Mutex
	var gqlBatchCalls atomic.Int64
	var selfSpawns atomic.Int64

	pe.runner.Handle("git", Reply("", 0))
	pe.runner.Handle("ps", Reply("", 1))
	pe.runner.Handle("pr-coord", func(inv *Invocation) int {
		sub := inv.Args[len(inv.Args)-1]
		if sub == "triage" {
			inv.Printf("%s", triageOut)
			return 0
		}
		if sub == "sync" {
			return 0
		}
		selfSpawns.Add(1)
		return runApp(inv.Ctx, &App{
			Stdin: inv.Stdin, Stdout: inv.Stdout, Stderr: inv.Stderr,
			Environ: inv.Env, Runner: pe.runner, Clock: pe.clock, Executable: "pr-coord",
		}, inv.Args[1:])
	})
	stackReqRe := regexp.MustCompile(`stacks\?pull_request=(\d+)`)
	pe.runner.Handle("gh", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		switch {
		case inv.Prefix("pr", "list"):
			inv.Printf(`[]`)
			return 0
		case inv.Prefix("api", "graphql") && strings.Contains(args, "mergeQueue("):
			inv.Printf(`{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`)
			return 0
		case inv.Prefix("api", "graphql"):
			gqlBatchCalls.Add(1)
			inv.Printf(`{"data":{"repository":{
				"p1":{"id":"PR_1","state":"OPEN","isDraft":false,"author":{"__typename":"User","login":"owner"},"baseRefName":"trunk","headRefName":"b1","headRefOid":"sha1","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED","mergeQueueEntry":{"position":1},"labels":{"nodes":[],"pageInfo":{"hasNextPage":true}},"reviewRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}},"timelineItems":{"nodes":[]}},
				"p2":{"id":"PR_2","state":"OPEN","isDraft":false,"author":{"__typename":"User","login":"collab"},"baseRefName":"trunk","headRefName":"b2","headRefOid":"sha2","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED","labels":{"nodes":[{"name":"priority"}],"pageInfo":{"hasNextPage":false}},"reviewRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}},"timelineItems":{"nodes":[]}},
				"p3":{"id":"PR_3","state":"OPEN","isDraft":false,"author":{"__typename":"User","login":"collab"},"baseRefName":"trunk","headRefName":"b3","headRefOid":"sha3","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED","labels":{"nodes":[{"name":"priority"}],"pageInfo":{"hasNextPage":false}},"reviewRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}},"timelineItems":{"nodes":[]}},
				"p4":{"id":"PR_4","state":"OPEN","isDraft":false,"author":{"__typename":"User","login":"collab"},"baseRefName":"trunk","headRefName":"b4","headRefOid":"sha4","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED","labels":{"nodes":[{"name":"priority"}],"pageInfo":{"hasNextPage":false}},"reviewRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}},"timelineItems":{"nodes":[]}},
				"p5":{"id":"PR_5","state":"OPEN","isDraft":false,"author":{"__typename":"User","login":"owner"},"baseRefName":"trunk","headRefName":"b5","headRefOid":"sha5","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED","labels":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}},"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}},"timelineItems":{"nodes":[{"__typename":"RemovedFromMergeQueueEvent","reason":"failed_checks","createdAt":"2026-12-01T11:00:00Z"}]}}
			}}}`)
			return 0
		case inv.Prefix("api") && stackReqRe.MatchString(args):
			m := stackReqRe.FindStringSubmatch(args)
			n, _ := strconv.Atoi(m[1])
			mu.Lock()
			stackCallsFor = append(stackCallsFor, n)
			mu.Unlock()
			inv.Printf("HTTP/2 500\r\n\r\n{\"message\":\"unavailable\"}")
			return 1
		}
		return 1
	})

	if err := loopsSuperviseCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gqlBatchCalls.Load() != 1 {
		t.Fatalf("expected 1 batched GraphQL query for 5 PRs, got %d", gqlBatchCalls.Load())
	}
	if selfSpawns.Load() != 0 {
		t.Fatalf("expected 0 child pr-coord spawns for pr/log/reconcile/headline, got %d", selfSpawns.Load())
	}
	// Only PR #3 (stack: unknown) should have called stacks API.
	if !slices.Equal(stackCallsFor, []int{3}) {
		t.Fatalf("stackCallsFor = %v, want [3]", stackCallsFor)
	}
	s, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	stages := map[int]string{}
	for _, pr := range s.PRs {
		stages[pr.Number] = pr.Stage
	}
	if _, exists := stages[1]; exists {
		t.Fatalf("PR #1 with labels.hasNextPage=true must be skipped fail-closed, got %q", stages[1])
	}
	if _, exists := stages[2]; exists {
		t.Fatalf("PR #2 in stack #77 must not be modified by priority handler, got %q", stages[2])
	}
	if _, exists := stages[3]; exists {
		t.Fatalf("PR #3 with failing stack lookup must fail closed, got %q", stages[3])
	}
	if stages[4] != "waiting" || stages[5] != "fixing" {
		t.Fatalf("stages = %+v, want #4=waiting #5=fixing", stages)
	}

	// Verify loopsCollectCycle overlaps hosts with GitHub jobs when not rate-limited.
	var ct concTracker
	pe.runner.Handle("pr-coord", func(inv *Invocation) int {
		defer ct.enter()()
		sleepCtx(inv.Ctx, 25*time.Millisecond)
		return 0
	})
	if err := loopsCollectCycle(context.Background(), 1, true); err != nil {
		t.Fatal(err)
	}
	if ct.peak.Load() < 2 {
		t.Fatalf("loopsCollectCycle peak concurrency = %d, want >= 2 (hosts concurrent with GitHub jobs)", ct.peak.Load())
	}
}

func Test10WHYieldCancelReconcileRateLimitPause(t *testing.T) {
	pe := newPerfEnv(t, "")
	// Pre-populate 15 cancelled runs for recovery; trip githubPause after 2 API calls.
	var cancelled []yieldCancelled
	for i := range 15 {
		cancelled = append(cancelled, yieldCancelled{ID: int64(4000 + i), Branch: fmt.Sprintf("br-%d", i), SHA: fmt.Sprintf("sha-%d", i), At: "11:00"})
	}
	if err := state.WriteJSON(yieldRunnersCancelled(), cancelled); err != nil {
		t.Fatal(err)
	}
	var prsJSON strings.Builder
	prsJSON.WriteByte('[')
	for i := range 15 {
		if i > 0 {
			prsJSON.WriteByte(',')
		}
		fmt.Fprintf(&prsJSON, `{"headRefName":"br-%d","headRefOid":"sha-%d","labels":[],"author":{"login":"owner"},"isCrossRepository":false}`, i, i)
	}
	prsJSON.WriteByte(']')

	var runCalls atomic.Int64
	pe.runner.Handle("gh", func(inv *Invocation) int {
		switch {
		case inv.Prefix("pr", "list"):
			inv.Printf("%s", prsJSON.String())
			return 0
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "actions/runs?status="):
			inv.Printf(`{"workflow_runs":[]}`)
			return 0
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "actions/runs/4"):
			if runCalls.Add(1) == 1 {
				// Returning exit 1 with "rate limit" in stderr automatically activates githubPause.
				inv.Errorf("gh: You have exceeded a secondary rate limit (HTTP 403)\n")
				return 1
			}
			sleepCtx(inv.Ctx, 5*time.Millisecond)
			inv.Printf(`{"id":4000,"event":"pull_request","status":"completed","conclusion":"cancelled","head_branch":"br-0","head_sha":"sha-0","head_repository":{"full_name":"example/gadgets"}}`)
			return 0
		case inv.Prefix("run", "view"):
			inv.Printf(`{"jobs":[{"name":"test","status":"completed","conclusion":"cancelled"}]}`)
			return 0
		case inv.Prefix("run", "rerun"):
			return 0
		}
		return 1
	})

	err := yieldRunners(context.Background())
	if err == nil {
		t.Fatal("expected yieldRunners recovery to return rate-limit error")
	}
	// Crucial data-safety invariant: unrecovered entries must NOT be dropped from yield_cancelled.json!
	var remaining []yieldCancelled
	if err := state.ReadJSON(yieldRunnersCancelled(), &remaining); err != nil {
		t.Fatal(err)
	}
	if len(remaining) == 0 {
		t.Fatal("yield_cancelled.json lost entries when recovery hit rate limit")
	}

	// Verify reconcile also respects githubPause() and does not fire all SHAs.
	var certs []state.Cert
	for i := range 10 {
		certs = append(certs, state.Cert{PR: i + 1, Target: "linux", Status: "running", SHA: fmt.Sprintf("%040x", i+1), Host: "box", PID: state.NumberID(9000 + i)})
	}
	if err := state.Save(statePath(), &state.State{Certs: certs}); err != nil {
		t.Fatal(err)
	}
	var statusCalls atomic.Int64
	pe.runner.Handle("ps", Reply("", 1))
	pe.runner.Handle("gh", func(inv *Invocation) int {
		statusCalls.Add(1)
		inv.Printf(`[]`)
		return 0
	})
	if err := reconcile(context.Background()); err == nil {
		t.Fatal("expected reconcile to stop on active githubPause")
	}
	if statusCalls.Load() != 0 {
		t.Fatalf("reconcile made %d gh calls while githubPause active, want 0", statusCalls.Load())
	}
}

func Test10WHEfficiencyGitHubConcurrencyBudgetAndMissingAttempts(t *testing.T) {
	pe := newPerfEnv(t, "")
	lo := int(time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC).Unix())
	hi := lo + 4*86400

	// Test real g.api() path (through FakeRunner gh) with concurrent missing attempts + search cap <= 2.
	var searchCur, searchPeak atomic.Int64
	prAliasRe := regexp.MustCompile(`p(\d+):pullRequest\(number:(\d+)\)`)

	pe.runner.Handle("gh", func(inv *Invocation) int {
		path := inv.Args[2]
		if strings.HasPrefix(path, "search/issues") {
			cur := searchCur.Add(1)
			for {
				prev := searchPeak.Load()
				if cur <= prev || searchPeak.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer searchCur.Add(-1)
			sleepCtx(inv.Ctx, 15*time.Millisecond)
			u, _ := url.Parse(path)
			q := u.Query()
			_, spanStr, _ := strings.Cut(strings.TrimPrefix(q.Get("q"), "repo:example/gadgets is:pr "), ":")
			span := strings.Split(spanStr, "..")
			b, _ := parseStamp(span[0])
			e, _ := parseStamp(span[1])
			// Trigger a split on the full 4-day range to prove recursive split still respects searchPeak <= 2!
			if int(e)-int(b) > 2*86400 {
				inv.Printf(`{"total_count":1000,"items":[]}`)
				return 0
			}
			inv.Printf(`{"total_count":1,"items":[{"number":1}]}`)
			return 0
		}
		if path == "graphql" {
			args := strings.Join(inv.Args, " ")
			matches := prAliasRe.FindAllStringSubmatch(args, -1)
			var buf bytes.Buffer
			buf.WriteString(`{"data":{"repository":{`)
			for idx, m := range matches {
				if idx > 0 {
					buf.WriteByte(',')
				}
				n := m[2]
				fmt.Fprintf(&buf, `"p%s":{"createdAt":%q,"closedAt":%q,"mergedAt":%q,"isDraft":false,"headRefName":"br-%s","headRefOid":"sha-%s","headRepository":{"databaseId":1},"timelineItems":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}`,
					n, isoUTC(float64(lo-3600)), isoUTC(float64(hi-60)), isoUTC(float64(hi-60)), n, n)
			}
			buf.WriteString(`}}}`)
			inv.Printf("%s", buf.String())
			return 0
		}
		if strings.Contains(path, "/attempts/") {
			inv.Errorf("gh: Not Found (HTTP 404)\n")
			return 1
		}
		// actions/runs: 1 multi-attempt run per day (4 total -> 4 missing attempts).
		u, _ := url.Parse(path)
		parts := strings.Split(u.Query().Get("created"), "..")
		dayStartF, _ := parseStamp(parts[0])
		dayIdx := max(0, (int(dayStartF)-lo)/86400)
		inv.Printf(`{"total_count":1,"workflow_runs":[{"id":%d,"event":"pull_request","name":"CI","conclusion":"success","head_sha":"sha-1","head_branch":"br-1","run_attempt":2,"created_at":%q,"updated_at":%q,"head_repository":{"id":1},"repository":{"id":1},"pull_requests":[{"number":1,"base":{"repo":{"id":1}}}]}]}`,
			100+dayIdx, isoUTC(float64(lo+dayIdx*86400+600)), isoUTC(float64(lo+dayIdx*86400+1200)))
		return 0
	})

	g := &GitHub{Project: pe.project}
	if _, err := g.Collect(context.Background(), lo, hi, nil); err != nil {
		t.Fatal(err)
	}
	if searchPeak.Load() > 2 {
		t.Fatalf("search/issues peak concurrency = %d, must be <= 2", searchPeak.Load())
	}
	if g.MissingAttempts != 4 {
		t.Fatalf("MissingAttempts = %d, want 4", g.MissingAttempts)
	}
	if g.Calls <= 0 {
		t.Fatalf("Calls = %d, want > 0", g.Calls)
	}

	// Verify 1,500-call budget enforcement.
	gBudget := &GitHub{Project: pe.project, Calls: 1500}
	if _, err := gBudget.Window(context.Background(), "repos/example/gadgets/actions/runs", "workflow_runs", "created", lo, lo+86400, ""); err == nil || !strings.Contains(err.Error(), "1,500") {
		t.Fatalf("expected 1,500 call budget error, got %v", err)
	}
}

func Test10WHLaneAcquireDeterministicFirstBlocker(t *testing.T) {
	pe := newPerfEnv(t, "")
	now := int(pe.clock.Now().Unix())
	if err := os.WriteFile(laneHolders(), []byte(fmt.Sprintf("10 %d\n20 %d\n30 %d\n", now-10, now-10, now-10)), 0o644); err != nil {
		t.Fatal(err)
	}
	var fetchCalls atomic.Int64
	var gqlOpenCalls atomic.Int64
	aliasPRRe := regexp.MustCompile(`p(\d+):pullRequest\(number:(\d+)\)`)

	pe.runner.Handle("gh", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		switch {
		case inv.Prefix("api", "graphql") && strings.Contains(args, "mergeQueue("):
			inv.Printf(`{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`)
			return 0
		case inv.Prefix("api", "graphql"):
			gqlOpenCalls.Add(1)
			matches := aliasPRRe.FindAllStringSubmatch(args, -1)
			var buf bytes.Buffer
			buf.WriteString(`{"data":{"repository":{`)
			for idx, m := range matches {
				if idx > 0 {
					buf.WriteByte(',')
				}
				fmt.Fprintf(&buf, `"p%s":{"state":"OPEN"}`, m[2])
			}
			buf.WriteString(`}}}`)
			inv.Printf("%s", buf.String())
			return 0
		case inv.Prefix("api", "--paginate"):
			inv.Printf("generated.txt\n")
			return 0
		}
		return 1
	})
	pe.runner.Handle("git", func(inv *Invocation) int {
		if inv.Has("fetch") {
			fetchCalls.Add(1)
			return 0
		}
		if inv.Has("merge-tree") {
			args := strings.Join(inv.Args, " ")
			// #10 conflicts slowly (40ms), #20 conflicts fast (5ms), #30 is clean.
			// Deterministic first blocker MUST still be #10!
			switch {
			case strings.Contains(args, "refs/coord/lane/10"):
				sleepCtx(inv.Ctx, 40*time.Millisecond)
				inv.Printf("CONFLICT in #10\n")
				return 1
			case strings.Contains(args, "refs/coord/lane/20"):
				sleepCtx(inv.Ctx, 5*time.Millisecond)
				inv.Printf("CONFLICT in #20\n")
				return 1
			default:
				return 0
			}
		}
		return 0
	})

	ok, err := laneAcquire(context.Background(), 99)
	if err != nil || ok {
		t.Fatalf("laneAcquire: ok=%v err=%v, want false, nil", ok, err)
	}
	if gqlOpenCalls.Load() != 1 {
		t.Fatalf("expected 1 batched GraphQL open-PR call, got %d", gqlOpenCalls.Load())
	}
	if fetchCalls.Load() != 1 {
		t.Fatalf("expected 1 batched git fetch call, got %d", fetchCalls.Load())
	}
	sim, err := os.ReadFile(filepath.Join(pe.data, "locks", "lane-sim-99.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(sim), "Blocked by #10\n") {
		t.Fatalf("expected deterministic first blocker #10, got:\n%s", string(sim))
	}
}

func Test10WHTrainSettleAndMainConclusionsUnknownHistory(t *testing.T) {
	pe := newPerfEnv(t, "")
	pe.project.Cfg.Landing.MainHistoryCommits = 6
	var shas []string
	for i := range 6 {
		shas = append(shas, fmt.Sprintf("c%039d", i))
	}
	pe.runner.Handle("git", func(inv *Invocation) int {
		if inv.Has("rev-list") {
			inv.Printf("%s\n", strings.Join(shas, "\n"))
			return 0
		}
		return 1
	})
	// Commit 0 has no matching check, commit 1 fails HTTP 500 (!ok), commit 2 has success.
	// Fail-closed invariant: must stop at commit 1 (!ok) and NOT use commit 2!
	pe.runner.Handle("gh", func(inv *Invocation) int {
		path := inv.Args[2]
		switch {
		case strings.Contains(path, shas[0]):
			inv.Printf(`[{"check_runs":[]}]`)
			return 0
		case strings.Contains(path, shas[1]):
			inv.Errorf("HTTP 500 error\n")
			return 1
		case strings.Contains(path, shas[2]):
			inv.Printf(`[{"check_runs":[{"name":"unit","status":"completed","conclusion":"success"}]}]`)
			return 0
		default:
			inv.Printf(`[{"check_runs":[]}]`)
			return 0
		}
	})
	found, err := trainMainConclusions(context.Background(), shas[0], []string{"unit"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := found["unit"]; got != "" {
		t.Fatalf("unknown history at commit 1 must stop fail-closed, got %q", got)
	}
}

func Test10WHEventsEligibleIssueNegativeCachePerCallAndRecovery(t *testing.T) {
	pe := newPerfEnv(t, "")
	var issuesJSON strings.Builder
	issuesJSON.WriteByte('[')
	for i := range 50 {
		if i > 0 {
			issuesJSON.WriteByte(',')
		}
		fmt.Fprintf(&issuesJSON, `{"number":%d,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"owner"}}`, i+1)
	}
	issuesJSON.WriteByte(']')

	var failUser atomic.Bool
	failUser.Store(true)
	var userCalls atomic.Int64
	pe.runner.Handle("gh", func(inv *Invocation) int {
		if inv.Prefix("issue", "list") {
			inv.Printf("%s", issuesJSON.String())
			return 0
		}
		if inv.Prefix("api", "user") {
			userCalls.Add(1)
			if failUser.Load() {
				inv.Errorf("HTTP 502 Bad Gateway\n")
				return 1
			}
			inv.Printf("owner\n")
			return 0
		}
		return 1
	})

	// Poll 1: outage -> must call `gh api user` ONCE (not 50 times) and return 0.
	n, err := eventsEligibleIssue(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("poll 1: n=%d err=%v", n, err)
	}
	if userCalls.Load() != 1 {
		t.Fatalf("poll 1 userCalls = %d, want 1", userCalls.Load())
	}

	// Poll 2: GitHub recovers -> must retry `gh api user` and return #1!
	failUser.Store(false)
	n, err = eventsEligibleIssue(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("poll 2: n=%d err=%v, want 1", n, err)
	}
	if userCalls.Load() != 2 {
		t.Fatalf("poll 2 userCalls = %d, want 2", userCalls.Load())
	}
}

func Test10WHCertHostStatesCollapsedSSHOrderAndEarlyBreak(t *testing.T) {
	pe := newPerfEnv(t, `
[hosts.a]
ssh = "ssh-a"
agent_coord = true
slots = 1
[hosts.b]
ssh = "ssh-b"
agent_coord = true
slots = 1
[hosts.c]
ssh = "ssh-c"
agent_coord = true
slots = 1
[hosts.d]
ssh = "ssh-d"
agent_coord = true
slots = 1
`)
	var sshCalls atomic.Int64
	var cancelledSlow atomic.Bool
	pe.runner.Handle("agent-coord", Reply(`{}`, 0))
	pe.runner.Handle("ssh", func(inv *Invocation) int {
		sshCalls.Add(1)
		args := strings.Join(inv.Args, " ")
		switch {
		case strings.Contains(args, "ssh-a"):
			// Slow available host (30ms) — must STILL be yielded BEFORE faster b/c!
			sleepCtx(inv.Ctx, 30*time.Millisecond)
			inv.Printf(`{}`)
			return 0
		case strings.Contains(args, "ssh-b"):
			// Fast non-255 agent-coord exit -> host is reachable & available.
			return 1
		case strings.Contains(args, "ssh-c"):
			// Fast exit 255 -> offline.
			return 255
		case strings.Contains(args, "ssh-d"):
			// Blackholed host; should observe cancellation on early break.
			if !sleepCtx(inv.Ctx, 5*time.Second) {
				cancelledSlow.Store(true)
				return ExitTimeout
			}
			return 255
		}
		return 1
	})

	// 1. Early break on first available host ("a") cancels slow host "d" promptly.
	start := time.Now()
	var seen []string
	for key, st := range certHostStates(context.Background(), []string{"a", "b", "c", "d"}) {
		seen = append(seen, key+":"+st)
		if st == "" {
			break
		}
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("early break waited %s for blackholed slot d", elapsed)
	}
	if !slices.Equal(seen, []string{"a:"}) {
		t.Fatalf("seen = %v, want [a:]", seen)
	}
	if !cancelledSlow.Load() {
		t.Fatal("expected blackholed slot d probe to be cancelled on early break")
	}

	// 2. Full scan over a,b,c preserves exact preference order and uses 1 SSH call per host (3 total).
	sshCalls.Store(0)
	seen = nil
	for key, st := range certHostStates(context.Background(), []string{"a", "b", "c"}) {
		seen = append(seen, key+":"+st)
	}
	if !slices.Equal(seen, []string{"a:", "b:", "c:offline"}) {
		t.Fatalf("full scan = %v, want [a: b: c:offline]", seen)
	}
	if sshCalls.Load() != 3 {
		t.Fatalf("sshCalls = %d, want 3 (1 collapsed SSH call per agent_coord host)", sshCalls.Load())
	}
}

func Test10WHConstrainedGOMAXPROCS1(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	t.Run("CollectHosts", Test10WHCollectHostsDeadSSHAndFallbacks)
	t.Run("TriageRows", Test10WHTriageRowsStackDedupAndErrors)
	t.Run("LoopsSupervise", Test10WHLoopsSuperviseBatchFailClosedAndCollectParallel)
	t.Run("LaneAcquire", Test10WHLaneAcquireDeterministicFirstBlocker)
	t.Run("CertHostStates", Test10WHCertHostStatesCollapsedSSHOrderAndEarlyBreak)
}

func Test10WHCollectHostsLocalProcessProbeFallback(t *testing.T) {
	pe := newPerfEnv(t, `
[hosts.localbox]
agent_coord = true
process_probe = "ps aux"
`)
	pe.runner.Handle("agent-coord", Reply("", 1))
	pe.runner.Handle("sh", func(inv *Invocation) int {
		inv.Printf("120.0 05:00 build-worker\n0.4 0.3 0.2\n")
		return 0
	})
	if code := collectHostsMain(nil); code != 0 {
		t.Fatalf("collectHostsMain exited %d", code)
	}
	s, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	h := s.Hosts["localbox"]
	if h == nil || !h.Reachable || h.Activity() {
		t.Fatalf("localbox = %+v, want Reachable=true with ActivityKnown=false", h)
	}
	if len(h.Leases) != 1 || h.Leases[0].Label != "build-worker" {
		t.Fatalf("localbox leases = %+v, want build-worker from process_probe fallback", h.Leases)
	}
}

func Test10WHCertHostStatesCancelledDoesNotYieldAvailable(t *testing.T) {
	pe := newPerfEnv(t, `
[hosts.a]
ssh = "ssh-a"
agent_coord = true
slots = 1
[hosts.b]
ssh = "ssh-b"
agent_coord = true
slots = 1
`)
	pe.runner.Handle("agent-coord", Reply(`{}`, 0))
	ctx, cancel := context.WithCancel(context.Background())
	pe.runner.Handle("ssh", func(inv *Invocation) int {
		cancel()
		sleepCtx(inv.Ctx, 20*time.Millisecond)
		inv.Printf(`{}`)
		return 0
	})

	var yielded []string
	for key, st := range certHostStates(ctx, []string{"a", "b"}) {
		yielded = append(yielded, key+":"+st)
	}
	if len(yielded) != 0 {
		t.Fatalf("cancelled certHostStates yielded %v, want empty (never yield unprobed availability)", yielded)
	}
}

func Test10WHTrainMainConclusionsSpeculativeOlderFailureDoesNotCancelNewer(t *testing.T) {
	pe := newPerfEnv(t, "")
	pe.project.Cfg.Landing.MainHistoryCommits = 4
	shas := []string{
		"a" + strings.Repeat("0", 39),
		"b" + strings.Repeat("0", 39),
		"c" + strings.Repeat("0", 39),
		"d" + strings.Repeat("0", 39),
	}
	pe.runner.Handle("git", func(inv *Invocation) int {
		if inv.Has("rev-list") {
			inv.Printf("%s\n", strings.Join(shas, "\n"))
			return 0
		}
		return 1
	})
	pe.runner.Handle("gh", func(inv *Invocation) int {
		path := inv.Args[2]
		switch {
		case strings.Contains(path, shas[0]):
			// Newer commit takes slightly longer, supplies every check.
			if !sleepCtx(inv.Ctx, 20*time.Millisecond) {
				return ExitTimeout
			}
			inv.Printf(`[{"check_runs":[{"name":"unit","status":"completed","conclusion":"success"}]}]`)
			return 0
		case strings.Contains(path, shas[2]):
			// Older speculative commit fails immediately with malformed JSON.
			inv.Printf(`{not-json`)
			return 0
		default:
			inv.Printf(`[{"check_runs":[]}]`)
			return 0
		}
	})

	found, err := trainMainConclusions(context.Background(), shas[0], []string{"unit"}, "")
	if err != nil {
		t.Fatalf("trainMainConclusions failed when older speculative commit failed: %v", err)
	}
	if found["unit"] != "success" {
		t.Fatalf("found[unit] = %q, want success", found["unit"])
	}
}

func Test10WHTriageRowsStopsStackQueriesOnRateLimitPause(t *testing.T) {
	pe := newPerfEnv(t, "")
	prNumRe := regexp.MustCompile(`p(\d+):pullRequest\(number:(\d+)\)`)
	stackReqRe := regexp.MustCompile(`stacks\?pull_request=(\d+)`)

	var stackCalls atomic.Int64
	pe.runner.Handle("gh", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		if inv.Prefix("api", "graphql") {
			matches := prNumRe.FindAllStringSubmatch(args, -1)
			var buf bytes.Buffer
			buf.WriteString(`{"data":{"repository":{`)
			for idx, m := range matches {
				if idx > 0 {
					buf.WriteByte(',')
				}
				n := m[2]
				fmt.Fprintf(&buf, `"p%s":{"number":%s,"title":"PR %s","isDraft":false,"author":{"login":"owner"},"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","headRefName":"br-%s","headRefOid":"%040s","reviewThreads":{"nodes":[]},"reviews":{"nodes":[]},"labels":{"nodes":[]},"closingIssuesReferences":{"nodes":[]},"commits":{"nodes":[]}}`, n, n, n, n, n)
			}
			buf.WriteString(`}}}`)
			inv.Printf("%s", buf.String())
			return 0
		}
		if stackReqRe.MatchString(args) {
			stackCalls.Add(1)
			inv.Errorf("gh: You have exceeded a secondary rate limit (HTTP 403)\n")
			return 1
		}
		return 1
	})

	nums := make([]int, 24)
	for i := range nums {
		nums[i] = i + 1
	}
	rows, err := triageRows(context.Background(), nums)
	if err != nil {
		t.Fatal(err)
	}
	if calls := stackCalls.Load(); calls > triageStackConcurrency {
		t.Fatalf("stackCalls = %d after secondary rate limit, expected <= %d", calls, triageStackConcurrency)
	}
	for _, r := range rows {
		if r.Stack == nil || !r.Stack.Unknown {
			t.Fatalf("PR #%d must have explicit unknown stack after rate limit, got %+v", r.N, r.Stack)
		}
	}
}

func Test10WHYieldRunnersDurableCancelAndRootError(t *testing.T) {
	pe := newPerfEnv(t, "")
	now := pe.clock.Now().UTC().Truncate(time.Second)
	oldCreated := now.Add(-15 * time.Minute).Format(time.RFC3339)
	recentCreated := now.Add(-1 * time.Minute).Format(time.RFC3339)

	var seenOnDisk atomic.Bool
	pe.runner.Handle("gh", func(inv *Invocation) int {
		switch {
		case inv.Prefix("pr", "list"):
			inv.Printf(`[
				{"headRefName":"prio","headRefOid":"p1","labels":[{"name":"priority"}],"author":{"login":"collab"},"isCrossRepository":false},
				{"headRefName":"a1","headRefOid":"s1","labels":[],"author":{"login":"owner"},"isCrossRepository":false},
				{"headRefName":"a2","headRefOid":"s2","labels":[],"author":{"login":"owner"},"isCrossRepository":false}
			]`)
			return 0
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "status=queued"):
			inv.Printf(`{"workflow_runs":[
				{"id":10,"name":"CI","event":"pull_request","status":"queued","head_branch":"prio","head_sha":"p1","head_repository":{"full_name":"example/gadgets"}},
				{"id":11,"name":"CI","event":"pull_request","status":"queued","head_branch":"a1","head_sha":"s1","head_repository":{"full_name":"example/gadgets"}},
				{"id":12,"name":"CI","event":"pull_request","status":"queued","head_branch":"a2","head_sha":"s2","head_repository":{"full_name":"example/gadgets"}}
			]}`)
			return 0
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "status=in_progress"):
			inv.Printf(`{"workflow_runs":[]}`)
			return 0
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "/10/jobs"):
			inv.Printf(`{"jobs":[{"name":"build","status":"queued","labels":["ubuntu-latest"],"created_at":%q}]}`, oldCreated)
			return 0
		case inv.Prefix("api") && strings.Contains(inv.Args[2], "/jobs"):
			inv.Printf(`{"jobs":[{"name":"test","status":"queued","labels":["macos-14"],"created_at":%q}]}`, recentCreated)
			return 0
		case inv.Prefix("run", "cancel", "11"):
			return 0
		case inv.Prefix("run", "cancel", "12"):
			// Wait briefly for run 11's cancellation to persist before returning timeout.
			deadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(deadline) {
				var rows []yieldCancelled
				if state.ReadJSON(yieldRunnersCancelled(), &rows) == nil && len(rows) == 1 && rows[0].ID == 11 {
					seenOnDisk.Store(true)
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			return ExitTimeout
		}
		return 1
	})

	err := yieldRunners(context.Background())
	if err == nil {
		t.Fatal("expected yieldRunners to return error from stalled cancel")
	}
	if !seenOnDisk.Load() {
		t.Fatal("expected run 11 to be durably persisted to yield_cancelled.json while run 12 was still running")
	}
	var rows []yieldCancelled
	if rerr := state.ReadJSON(yieldRunnersCancelled(), &rows); rerr != nil || len(rows) != 1 || rows[0].ID != 11 {
		t.Fatalf("yield_cancelled.json = %+v, err=%v; want [{ID:11}]", rows, rerr)
	}
}
