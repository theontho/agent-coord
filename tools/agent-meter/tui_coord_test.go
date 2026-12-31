package meter

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func boolPtr(b bool) *bool { return &b }

func coordStatusFixture(host string) map[string]any {
	return map[string]any{
		"leases": []any{
			map[string]any{
				"id":        "L101",
				"agent":     "worker-alpha",
				"label":     "cargo-build",
				"cores":     4.0,
				"mem_bytes": float64(8 * GiB),
				"since":     1700000000.0,
				"exclusive": true,
				"host":      host,
			},
			map[string]any{
				"id":        "L102",
				"agent":     "worker-beta",
				"label":     "go-test",
				"cores":     2.0,
				"mem_bytes": float64(2 * GiB),
				"since":     1700000020.0,
				"host":      host,
			},
		},
		"queue": []any{
			map[string]any{
				"id":        "L103",
				"agent":     "worker-gamma",
				"label":     "cargo-clippy",
				"cores":     6.0,
				"mem_bytes": float64(12 * GiB),
				"since":     1700000030.0,
				"host":      host,
			},
		},
		"locks": map[string]any{
			"gpu-0": map[string]any{
				"agent":  "worker-alpha",
				"reason": "shader bake",
				"host":   host,
			},
			"nas-sync": map[string]any{
				"agent":  "worker-beta",
				"reason": "mirror weights",
				"host":   host,
			},
		},
		"ports": []any{
			map[string]any{
				"base":  4200.0,
				"count": 10.0,
				"cwd":   "/home/user/src/demo-app",
				"agent": "worker-alpha",
				"lease": "L101",
				"since": 1700000000.0,
			},
		},
		"disk_pool": map[string]any{
			"fs":    "btrfs",
			"path":  "/var/cache/builds",
			"mount": "/var",
			"slots": []any{
				map[string]any{
					"name":  "slot-0",
					"size":  float64(16 * GiB),
					"state": "held",
					"lease": "L101",
					"agent": "worker-alpha",
					"path":  "/var/cache/builds/slot-0",
				},
				map[string]any{
					"name":  "slot-1",
					"size":  float64(16 * GiB),
					"state": "free",
				},
			},
		},
		"disks": map[string]any{
			"/var": map[string]any{
				"free":     float64(80 * GiB),
				"reserved": float64(16 * GiB),
			},
		},
		"cgroups": map[string]any{
			"cgroup_path": "/user.slice/agents.slice",
			"controllers": []any{"memory", "cpu"},
		},
	}
}

func coordAgentsFixture(host string, now int64) []TuiRegisteredAgent {
	return []TuiRegisteredAgent{
		{
			Name:       "worker-alpha",
			CLI:        "claude",
			PID:        14201,
			Cwd:        "/home/user/src/demo-app",
			Host:       host,
			LastSeen:   float64(now - 12),
			InSlice:    boolPtr(true),
			Cgroup:     "/user.slice/agents.slice/claude.scope",
			SliceKnown: true,
		},
		{
			Name:       "worker-outside",
			CLI:        "codex",
			PID:        18890,
			Cwd:        "/home/user/src/other-app",
			Host:       host,
			LastSeen:   float64(now - 45),
			InSlice:    boolPtr(false),
			Cgroup:     "/user.slice/user-1000.slice/session.scope",
			SliceKnown: true,
		},
	}
}

func TestTuiCoordExtractorsAndParsers(t *testing.T) {
	st := coordStatusFixture("devbox-a")
	ports := extractStatusPorts(st, "devbox-a")
	if len(ports) != 1 || ports[0].Base != 4200 || ports[0].Count != 10 || ports[0].Agent != "worker-alpha" {
		t.Fatalf("unexpected ports: %+v", ports)
	}
	pools := extractStatusDiskPools(st, "devbox-a")
	if len(pools) != 1 || pools[0].FS != "btrfs" || len(pools[0].Slots) != 2 {
		t.Fatalf("unexpected disk pools: %+v", pools)
	}
	mounts := extractStatusDiskMounts(st, "devbox-a")
	if len(mounts) != 1 || mounts[0].Mount != "/var" || mounts[0].Reserved != 16*GiB {
		t.Fatalf("unexpected disk mounts: %+v", mounts)
	}
	cg := extractStatusCgroupSummary(st, "devbox-a")
	if cg == nil || len(cg.Controllers) != 2 {
		t.Fatalf("unexpected cgroup summary: %+v", cg)
	}
	if _, err := parseCoordMemInput("4G"); err != nil {
		t.Fatalf("parseCoordMemInput(4G): %v", err)
	}
	if _, err := parseCoordMemInput("512MiB"); err != nil {
		t.Fatalf("parseCoordMemInput(512MiB): %v", err)
	}
	if _, err := parseCoordMemInput("bad"); err == nil {
		t.Fatal("expected parseCoordMemInput(bad) error")
	}
}

func TestTuiCoordPanelsStatesAndGeometry(t *testing.T) {
	isolateHome(t, t.TempDir())
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()

	// 1. Loading state (agents unloaded while status is cold)
	cold := newColdTestModel(now, false, nil)
	cold.tab = tuiTabLeases
	for _, sz := range [][2]int{{150, 42}, {44, 24}} {
		for _, color := range []bool{true, false} {
			frame := cold.renderFrame(sz[0], sz[1], color)
			lbl := fmt.Sprintf("cold/%dx%d/color=%v", sz[0], sz[1], color)
			assertAgentCoordFrameGeometry(t, frame, sz[0], sz[1], lbl)
			assertOnlyTerminalText(t, lbl, frame, color)
			plain := stripANSI(frame)
			if !strings.Contains(strings.ToLower(plain), "loading") {
				t.Fatalf("%s: expected loading text, got:\n%s", lbl, plain)
			}
		}
	}

	// 2. Error state (agents fetch failed, status loaded empty)
	errm := newColdTestModel(now, false, nil)
	errm.tab = tuiTabLeases
	errm.snap.loadedStatus = true
	errm.snap.status = map[string]any{}
	errm.snap.loadedAgents = true
	errm.snap.agentsErr = "daemon socket refused at /home/user/.local/state"
	for _, sz := range [][2]int{{150, 42}, {44, 24}} {
		frame := errm.renderFrame(sz[0], sz[1], false)
		assertAgentCoordFrameGeometry(t, frame, sz[0], sz[1], "err")
		if !strings.Contains(stripANSI(frame), "daemon socket refused") {
			t.Fatalf("expected agent error banner in %dx%d frame:\n%s", sz[0], sz[1], stripANSI(frame))
		}
	}

	// 3. Cached + Refreshing indicator on Registered Agents
	refm := newColdTestModel(now, false, nil)
	refm.tab = tuiTabLeases
	refm.snap.loadedStatus = true
	refm.snap.status = coordStatusFixture("devbox-a")
	refm.snap.loadedAgents = true
	refm.snap.agents = coordAgentsFixture("devbox-a", now)
	refm.refreshingAgents = true
	frameRef := refm.renderFrame(150, 42, false)
	assertAgentCoordFrameGeometry(t, frameRef, 150, 42, "refreshing")
	plainRef := stripANSI(refm.renderFrame(150, 80, false))
	for _, want := range []string{
		"Port Allocations",
		"4200-4209",
		"Disk Pool & Mounts",
		"btrfs",
		"Registered Agents",
		"agents.slice",
		"memory,cpu",
		"worker-alpha",
		"in-slice",
		"outside",
		"refreshing...",
	} {
		if !strings.Contains(plainRef, want) {
			t.Fatalf("expected %q in frame:\n%s", want, plainRef)
		}
	}
	// Mobile size check with populated extras.
	for _, color := range []bool{true, false} {
		mob := refm.renderFrame(44, 24, color)
		lbl := fmt.Sprintf("populated/44x24/color=%v", color)
		assertAgentCoordFrameGeometry(t, mob, 44, 24, lbl)
		assertOnlyTerminalText(t, lbl, mob, color)
		assertTuiBoxBordersAligned(t, lbl, mob, 44, 24)
	}

	// 4. True empty state
	empt := newColdTestModel(now, false, nil)
	empt.tab = tuiTabLeases
	empt.snap.loadedStatus = true
	empt.snap.status = map[string]any{}
	empt.snap.loadedAgents = true
	empt.snap.agents = nil
	plainEmpt := stripANSI(empt.renderFrame(150, 42, false))
	if !strings.Contains(plainEmpt, "0 registered") || !strings.Contains(plainEmpt, "No registered agent CLIs") {
		t.Fatalf("expected explicit empty agents box, got:\n%s", plainEmpt)
	}

	// 5. Fleet mode HOST columns across Ports, Disk Pool, and Agents
	flm := newColdTestModel(now, true, []string{"local", "peer-b"})
	flm.tab = tuiTabLeases
	flm.snap.host = "devbox-a"
	flm.snap.loadedStatus = true
	flm.snap.status = coordStatusFixture("devbox-a")
	flm.snap.loadedAgents = true
	flm.snap.agents = coordAgentsFixture("devbox-a", now)
	flm.snap.loadedFleet = true
	flm.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{{Host: "devbox-a", Local: true, Online: true}, {Host: "peer-b", Online: true}},
		Ports: append(
			extractStatusPorts(coordStatusFixture("devbox-a"), "devbox-a"),
			TuiPortBlock{Base: 4300, Count: 10, Cwd: "/home/user/src/peer-app", Agent: "peer-agent", Host: "peer-b"},
		),
		DiskPools: []TuiDiskPool{
			{FS: "ext4", Path: "/tmp/peer-pool", Mount: "/tmp", FreeBytes: 40 * GiB, Host: "peer-b"},
		},
		Agents: coordAgentsFixture("peer-b", now),
	}
	for _, sz := range [][2]int{{150, 42}, {44, 24}} {
		for _, color := range []bool{true, false} {
			frameFl := flm.renderFrame(sz[0], sz[1], color)
			lbl := fmt.Sprintf("fleet/%dx%d/color=%v", sz[0], sz[1], color)
			assertAgentCoordFrameGeometry(t, frameFl, sz[0], sz[1], lbl)
			assertOnlyTerminalText(t, lbl, frameFl, color)
			if sz[0] >= 120 {
				plainFl := stripANSI(flm.renderFrame(sz[0], 80, color))
				if !strings.Contains(plainFl, "HOST") || !strings.Contains(plainFl, "peer-b") || !strings.Contains(plainFl, "4300-4309") {
					t.Fatalf("expected fleet HOST column and peer-b data in:\n%s", plainFl)
				}
			}
		}
	}
}

func TestTuiCoordPrivacyRedaction(t *testing.T) {
	isolateHome(t, t.TempDir())
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()

	m := newColdTestModel(now, false, nil)
	m.tab = tuiTabLeases
	m.snap.loadedStatus = true
	m.snap.status = coordStatusFixture("devbox-a")
	m.snap.loadedAgents = true
	m.snap.agents = coordAgentsFixture("devbox-a", now)
	m.snap.loadedPeaks = true
	m.snap.peaks = []TuiSizingPeak{
		{Label: "secret-cargo-job", Runs: 4, OK: 3, OOMBumps: 1, MemPeakMax: 9 * GiB, SuggestMem: 11 * GiB, CoresPeakMax: 3.5, SuggestCores: 4.0},
	}
	m.snap.loadedReport = true
	m.snap.reportBy = "label"
	m.snap.reportGroups = []TuiReportGroup{
		{Group: "secret-cargo-job", Jobs: 4, WaitAvgS: 3, RunAvgS: 22, CoresUsedAvg: 3.2, MemPeakP95: 9 * GiB, Efficiency: 82},
	}

	secrets := []string{
		"worker-alpha",
		"worker-outside",
		"/home/user/src/demo-app",
		"/home/user/src/other-app",
		"/var/cache/builds",
		"secret-cargo-job",
		"gpu-0",
		"L101",
	}

	for _, priv := range []int{1, 2} {
		m.privacy = priv
		m.coordPeaks = tuiCoordPeaksModal{}
		m.coordWhy = tuiCoordWhyModal{}
		plainMain := stripANSI(m.renderFrame(150, 80, false))
		for _, tok := range secrets {
			if tok == "L101" && priv == 1 {
				continue // opaque lease IDs are redacted at level 2
			}
			if strings.Contains(plainMain, tok) {
				t.Errorf("privacy=%d leaked %q on 5:Jobs main view:\n%s", priv, tok, plainMain)
			}
		}

		// Peaks modal redaction
		m.coordPeaks = tuiCoordPeaksModal{open: true, mode: 0}
		plainPeaks := stripANSI(m.renderFrame(150, 42, false))
		if strings.Contains(plainPeaks, "secret-cargo-job") {
			t.Errorf("privacy=%d leaked label in Peaks modal:\n%s", priv, plainPeaks)
		}

		// Report modal redaction
		m.coordPeaks = tuiCoordPeaksModal{open: true, mode: 1, byIdx: 0}
		plainRpt := stripANSI(m.renderFrame(150, 42, false))
		if strings.Contains(plainRpt, "secret-cargo-job") {
			t.Errorf("privacy=%d leaked group in Report modal:\n%s", priv, plainRpt)
		}

		// Why modal redaction
		m.coordPeaks = tuiCoordPeaksModal{}
		m.coordWhy = tuiCoordWhyModal{
			open:    true,
			leaseID: "L103",
			host:    "devbox-a",
			result: &TuiWhyResult{
				ID:       "L103",
				Host:     "devbox-a",
				State:    "queued",
				Agent:    "worker-alpha",
				Label:    "secret-cargo-job",
				Blocking: []string{"gpu-0 held by worker-alpha", "L101"},
				Rules: []TuiWhyRule{
					{Rule: "cpu-budget", OK: false, Detail: "need 6.0c for worker-alpha /home/user/src/demo-app", Holders: []string{"L101"}},
				},
			},
		}
		plainWhy := stripANSI(m.renderFrame(150, 42, false))
		for _, tok := range []string{"worker-alpha", "/home/user/src/demo-app", "gpu-0"} {
			if strings.Contains(plainWhy, tok) {
				t.Errorf("privacy=%d leaked %q in Why modal:\n%s", priv, tok, plainWhy)
			}
		}
		if priv == 2 && strings.Contains(plainWhy, "L101") {
			t.Errorf("privacy=2 leaked lease token in Why modal:\n%s", plainWhy)
		}
	}
}

func TestTuiCoordModalsAndDumpReplay(t *testing.T) {
	isolateHome(t, t.TempDir())
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()

	origAction := tuiCoordActionFn
	origWhy := tuiCoordWhyFn
	origCheck := tuiCoordCheckFn
	origPeaks := tuiFetchPeaksFn
	origReport := tuiFetchReportFn
	origAgents := tuiFetchAgentsFn
	t.Cleanup(func() {
		tuiCoordActionFn = origAction
		tuiCoordWhyFn = origWhy
		tuiCoordCheckFn = origCheck
		tuiFetchPeaksFn = origPeaks
		tuiFetchReportFn = origReport
		tuiFetchAgentsFn = origAgents
	})

	var actions []string
	tuiCoordActionFn = func(host, kind, target, agent string, headroom float64) error {
		actions = append(actions, fmt.Sprintf("%s:%s:%s:%.0f", host, kind, target, headroom))
		return nil
	}
	tuiCoordWhyFn = func(host, leaseID string) (*TuiWhyResult, error) {
		return &TuiWhyResult{
			ID:       leaseID,
			Host:     host,
			State:    "queued",
			Agent:    "worker-alpha",
			Label:    "cargo-clippy",
			Blocking: []string{"waiting for worker-alpha"},
			Rules:    []TuiWhyRule{{Rule: "cpu-fit", OK: false, Detail: "free 2.0c < need 6.0c"}},
		}, nil
	}
	tuiCoordCheckFn = func(host string, cores float64, mem int64, label string, locks []string, exclusive bool) (*TuiCheckResult, error) {
		return &TuiCheckResult{
			Host:      host,
			OK:        !exclusive,
			Reason:    map[bool]string{true: "wait: exclusive", false: "start-now"}[exclusive],
			Cores:     cores,
			FreeCores: 6.0,
			FreeMem:   12 * GiB,
			Warning:   "headroom verified",
		}, nil
	}

	m := newColdTestModel(now, false, nil)
	m.tab = tuiTabLeases
	m.snap.loadedStatus = true
	m.snap.status = coordStatusFixture("devbox-a")
	m.snap.loadedAgents = true
	m.snap.agents = coordAgentsFixture("devbox-a", now)

	// 1. Guarded release cancel vs confirm
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'x'})
	if !m.coordConfirm.open || m.coordConfirm.action.kind != "release" {
		t.Fatalf("expected release confirm modal, got %+v", m.coordConfirm)
	}
	assertTuiBoxBordersAligned(t, "release-confirm-wide", m.renderFrame(150, 42, false), 150, 42)
	assertTuiBoxBordersAligned(t, "release-confirm-mobile", m.renderFrame(44, 24, true), 44, 24)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'n'})
	if m.coordConfirm.open || len(actions) != 0 {
		t.Fatalf("expected release cancel without action, got open=%v actions=%v", m.coordConfirm.open, actions)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'x'})
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'y'})
	if m.coordConfirm.open || !m.statusNeedsRefresh || len(actions) != 1 || !strings.Contains(actions[0], "release:L101") {
		t.Fatalf("expected release execution, got open=%v refresh=%v actions=%v", m.coordConfirm.open, m.statusNeedsRefresh, actions)
	}

	// 2. Guarded demote rejects non-exclusive lease, accepts exclusive lease
	m.cursor[tuiTabLeases] = 1 // non-exclusive lease-run-02
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'd'})
	if m.coordConfirm.open || !strings.Contains(m.notice, "not an --exclusive") {
		t.Fatalf("expected non-exclusive demote rejection, got notice=%q open=%v", m.notice, m.coordConfirm.open)
	}
	m.cursor[tuiTabLeases] = 0 // exclusive lease-run-01
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'd'})
	if !m.coordConfirm.open || m.coordConfirm.action.kind != "demote" {
		t.Fatalf("expected demote confirm modal, got %+v", m.coordConfirm)
	}
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if len(actions) != 2 || !strings.Contains(actions[1], "demote:L101:2") {
		t.Fatalf("expected demote action, got actions=%v", actions)
	}

	// 3. Multi-lock picker + unlock confirmation
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'u'})
	if !m.coordConfirm.open || !m.coordConfirm.pickLock || len(m.coordConfirm.locks) != 2 {
		t.Fatalf("expected multi-lock picker, got %+v", m.coordConfirm)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'j'})
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	// Multi-lock picker returns sorted lock names (gpu-0, nas-sync)
	if m.coordConfirm.pickLock || m.coordConfirm.action.target != "nas-sync" {
		t.Fatalf("expected second lock nas-sync selected, got %+v", m.coordConfirm)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'y'})
	if len(actions) != 3 || !strings.Contains(actions[2], "unlock:nas-sync") {
		t.Fatalf("expected unlock nas-sync action, got actions=%v", actions)
	}

	// 4. Action failure stays in modal with error message
	tuiCoordActionFn = func(host, kind, target, agent string, headroom float64) error {
		return errors.New("lock busy")
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'x'})
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'y'})
	if !m.coordConfirm.open || m.coordConfirm.errMsg != "lock busy" {
		t.Fatalf("expected modal to stay open with error, got %+v", m.coordConfirm)
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})

	// 5. Why modal & Check modal validation
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'y'})
	if !m.coordWhy.open || !m.coordWhyNeedsFetch {
		t.Fatalf("expected why modal open with fetch flag, got %+v", m.coordWhy)
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})

	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'C'})
	if !m.coordCheck.open {
		t.Fatal("expected check modal open")
	}
	// Clear cores -> invalid cores error
	m.handleKey(tuiKeyEvent{kind: keyCtrlU})
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !strings.Contains(m.coordCheck.errMsg, "invalid --cores") {
		t.Fatalf("expected invalid --cores error, got %q", m.coordCheck.errMsg)
	}
	// Enter valid cores, submit
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '4'})
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !m.coordCheckNeedsFetch || !m.coordCheck.loading {
		t.Fatalf("expected valid check submission, got %+v", m.coordCheck)
	}
	assertAgentCoordFrameGeometry(t, m.renderFrame(150, 42, false), 150, 42, "check-wide")
	assertAgentCoordFrameGeometry(t, m.renderFrame(44, 24, true), 44, 24, "check-mobile")
	m.handleKey(tuiKeyEvent{kind: keyEsc})

	// 6. --dump key replay exercises Peaks & Report fetchers
	tuiFetchAgentsFn = func() ([]TuiRegisteredAgent, string) { return coordAgentsFixture("devbox-a", now), "" }
	tuiFetchPeaksFn = func() ([]TuiSizingPeak, string) {
		return []TuiSizingPeak{{Label: "go-test", Runs: 3, OK: 3, MemPeakMax: 2 * GiB, SuggestMem: 3 * GiB, CoresPeakMax: 2, SuggestCores: 2}}, ""
	}
	tuiFetchReportFn = func(days int, by string) ([]TuiReportGroup, string) {
		return []TuiReportGroup{{Group: "go-test", Jobs: 3, Efficiency: 91}}, ""
	}
	origOut := stdout
	var out strings.Builder
	stdout = &out
	t.Cleanup(func() { stdout = origOut })
	a, err := parseArgs([]string{"tui", "--tab", "jobs", "--dump", "150x42", "--no-color", "--local"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	a.Keys = "P\tb"
	if err := cmdTUI(a); err != nil {
		t.Fatalf("cmdTUI --dump P+Tab+b: %v", err)
	}
	plainDump := stripANSI(out.String())
	if !strings.Contains(plainDump, "Job Efficiency Report") || !strings.Contains(plainDump, "go-test") {
		t.Fatalf("expected dumped Report modal, got:\n%s", plainDump)
	}
}
