package meter

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// encodeCompactHistoryPayload encodes a valid Protocol 4 `C` compact history
// response payload (matching decodeBedsideHistory in bedside_client.go).
func encodeCompactHistoryPayload(start int64, step, nb uint32, tier string, series []BedsideHistorySeries) []byte {
	var b []byte
	b = binary.LittleEndian.AppendUint64(b, uint64(start))
	b = binary.LittleEndian.AppendUint32(b, step)
	b = binary.LittleEndian.AppendUint32(b, nb)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(tier)))
	b = append(b, tier...)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(series)))

	appendVarint := func(dst []byte, v uint64) []byte {
		for {
			c := byte(v & 0x7f)
			v >>= 7
			if v != 0 {
				dst = append(dst, c|0x80)
			} else {
				dst = append(dst, c)
				break
			}
		}
		return dst
	}
	appendSVarint := func(dst []byte, v int64) []byte {
		zz := uint64((v << 1) ^ (v >> 63))
		return appendVarint(dst, zz)
	}

	for _, s := range series {
		scale := s.Scale
		if scale == 0 {
			scale = 1
		}
		var body []byte
		var prev int64
		gap := uint64(0)
		for i := 0; i < int(nb); i++ {
			var bk BedsideHistoryBucket
			if i < len(s.Buckets) {
				bk = s.Buckets[i]
			}
			if !bk.Valid {
				gap++
				continue
			}
			body = appendVarint(body, gap)
			gap = 0
			n := bk.N
			if n <= 0 {
				n = 1
			}
			avgI := int64(bk.Avg * float64(scale))
			minI := int64(bk.Min * float64(scale))
			maxI := int64(bk.Max * float64(scale))
			if minI == 0 && bk.Min == 0 && bk.Avg > 0 {
				minI = avgI
			}
			if maxI == 0 && bk.Max == 0 && bk.Avg > 0 {
				maxI = avgI
			}
			body = appendVarint(body, uint64(n))
			body = appendSVarint(body, avgI-prev)
			body = appendSVarint(body, avgI-minI)
			body = appendSVarint(body, maxI-avgI)
			prev = avgI
		}
		if gap > 0 {
			body = appendVarint(body, gap)
		}

		b = binary.LittleEndian.AppendUint16(b, uint16(len(s.Name)))
		b = append(b, s.Name...)
		b = binary.LittleEndian.AppendUint32(b, scale)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(body)))
		b = append(b, body...)
	}
	return b
}

// serveFakeBedsideProto4Stream serves one Protocol 4 connection over any
// io.ReadWriteCloser (net.Pipe or stdio). Works on macOS, Linux, and Windows.
func serveFakeBedsideProto4Stream(rw io.ReadWriteCloser, infoText string, histFn func(start, end int64, step uint32, metrics []string) ([]byte, string)) {
	defer rw.Close()
	helloDone := false
	for {
		ty, payload, err := readBedsideFrame(rw)
		if err != nil {
			return
		}
		if !helloDone {
			if ty != bedsideReqHello || len(payload) != 4 || binary.LittleEndian.Uint32(payload) != bedsideProtoVersion {
				_ = writeBedsideFrame(rw, bedsideRespErr, []byte("Version 4: bad hello"))
				return
			}
			helloDone = true
			var ans [5]byte
			binary.LittleEndian.PutUint32(ans[0:4], bedsideProtoVersion)
			ans[4] = 0
			if err := writeBedsideFrame(rw, bedsideRespChallenge, ans[:]); err != nil {
				return
			}
			continue
		}
		switch ty {
		case bedsideReqInfo:
			if err := writeBedsideFrame(rw, bedsideRespInfo, []byte(infoText)); err != nil {
				return
			}
		case bedsideReqQuery:
			if len(payload) < 22 {
				_ = writeBedsideFrame(rw, bedsideRespErr, []byte("CorruptQuery"))
				continue
			}
			start := int64(binary.LittleEndian.Uint64(payload[0:8]))
			end := int64(binary.LittleEndian.Uint64(payload[8:16]))
			step := binary.LittleEndian.Uint32(payload[16:20])
			nm := int(binary.LittleEndian.Uint16(payload[20:22]))
			pos := 22
			metrics := make([]string, 0, nm)
			for i := 0; i < nm && pos+2 <= len(payload); i++ {
				l := int(binary.LittleEndian.Uint16(payload[pos : pos+2]))
				pos += 2
				if pos+l > len(payload) {
					break
				}
				metrics = append(metrics, string(payload[pos:pos+l]))
				pos += l
			}
			body, errMsg := histFn(start, end, step, metrics)
			if errMsg != "" {
				_ = writeBedsideFrame(rw, bedsideRespErr, []byte(errMsg))
				continue
			}
			if err := writeBedsideFrame(rw, bedsideRespCompact, body); err != nil {
				return
			}
		default:
			_ = writeBedsideFrame(rw, bedsideRespErr, []byte("UnknownRequest"))
		}
	}
}

func TestRemoteBedsideSSHTargetValidationAndCmdConstruction(t *testing.T) {
	valid := []string{
		"lin-omarchy",
		"mac@lin-omarchy.taile584c3.ts.net",
		"100.64.0.2",
		"[::1]",
		"user_1@box-02.lan",
	}
	for _, tgt := range valid {
		if err := validateRemoteBedsideSSHTarget(tgt); err != nil {
			t.Errorf("expected valid SSH target %q, got error: %v", tgt, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"-oProxyCommand=evil",
		"-Jjump",
		"--",
		"host with spaces",
		"host\tname",
		"host\nnewline",
		"host;rm -rf /",
		"host|cat",
		"host$(id)",
		"host`id`",
		"host'quote",
		`host"quote`,
	}
	for _, tgt := range invalid {
		if err := validateRemoteBedsideSSHTarget(tgt); err == nil {
			t.Errorf("expected invalid SSH target %q to be rejected", tgt)
		}
	}

	// Verify safe OpenSSH command construction reusing fleetSSHShareArgs with `--` separator before target.
	cmd := defaultBedsideSSHCmd(context.Background(), "mac@lin-omarchy.taile584c3.ts.net")
	wantArgs := append([]string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=3"}, fleetSSHShareArgs()...)
	wantArgs = append(wantArgs, "--", "mac@lin-omarchy.taile584c3.ts.net", bedsideRemoteStdioCmd)
	if !reflect.DeepEqual(cmd.Args, wantArgs) {
		t.Fatalf("ssh args = %#v, want %#v", cmd.Args, wantArgs)
	}

	// Leading-`-` targets must be rejected even before spawning ssh.
	if _, _, err := QueryRemoteBedsideHistoryOnce(context.Background(), "-oProxyCommand=evil", 100, 200, 1, []string{"cpu"}); err == nil {
		t.Fatal("expected QueryRemoteBedsideHistoryOnce to reject leading-dash target")
	}
}

func TestResolveRemoteBedsideSSHTarget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")

	cfgPath := filepath.Join(home, "config.toml")
	cfgBody := `
[fleet]
hosts = ["mac@lin-omarchy.taile584c3.ts.net", "lin-big-omarchy.taile584c3.ts.net"]

[hosts.gpu-rig]
ssh = "alice@100.64.0.9"
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_COORD_CONFIG", cfgPath)
	savedHost := fleetHostnameFn
	fleetHostnameFn = func() (string, error) { return "mac-work.local", nil }
	resetFleetHostnameCache()
	resetFleetConfigHostsCache()
	t.Cleanup(func() {
		fleetHostnameFn = savedHost
		resetFleetHostnameCache()
		resetFleetConfigHostsCache()
	})

	// 1. Resolve short name from [fleet] hosts config.
	got, err := resolveRemoteBedsideSSHTarget("lin-omarchy", nil)
	if err != nil || got != "mac@lin-omarchy.taile584c3.ts.net" {
		t.Fatalf("resolve lin-omarchy = (%q, %v), want mac@lin-omarchy.taile584c3.ts.net", got, err)
	}

	// 2. Resolve [hosts.<alias>] ssh = ... entry.
	got, err = resolveRemoteBedsideSSHTarget("gpu-rig", nil)
	if err != nil || got != "alice@100.64.0.9" {
		t.Fatalf("resolve gpu-rig = (%q, %v), want alice@100.64.0.9", got, err)
	}

	// 3. Explicit knownPeers takes priority over config fallback.
	got, err = resolveRemoteBedsideSSHTarget("lin-big-omarchy", []string{"custom@lin-big-omarchy.example.net"})
	if err != nil || got != "custom@lin-big-omarchy.example.net" {
		t.Fatalf("resolve with knownPeers = (%q, %v), want custom@lin-big-omarchy.example.net", got, err)
	}

	// 4. Unknown full SSH target passes through cleanly after validation.
	got, err = resolveRemoteBedsideSSHTarget("bob@adhoc-host.lan", nil)
	if err != nil || got != "bob@adhoc-host.lan" {
		t.Fatalf("resolve adhoc = (%q, %v), want bob@adhoc-host.lan", got, err)
	}

	// 5. Reject leading dash.
	if _, err := resolveRemoteBedsideSSHTarget("-oProxyCommand=id", nil); err == nil {
		t.Fatal("expected leading-dash host to be rejected")
	}
}

func TestRemoteBedsideJobAndSessionTelemetryEndToEnd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_COORD_CONFIG", filepath.Join(home, "nonexistent.toml"))
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")

	savedHost := fleetHostnameFn
	savedLocalHist := jobViewHistoryQueryFn
	savedDial := dialBedsideRemoteFn
	savedRemoteQuery := remoteBedsideHistoryQueryFn
	clearRemoteBedsideCache()
	resetFleetHostnameCache()
	resetFleetConfigHostsCache()
	t.Cleanup(func() {
		fleetHostnameFn = savedHost
		jobViewHistoryQueryFn = savedLocalHist
		dialBedsideRemoteFn = savedDial
		remoteBedsideHistoryQueryFn = savedRemoteQuery
		clearRemoteBedsideCache()
		resetFleetHostnameCache()
		resetFleetConfigHostsCache()
	})
	fleetHostnameFn = func() (string, error) { return "mac-work.local", nil }
	remoteBedsideHistoryQueryFn = QueryRemoteBedsideHistoryOnce

	// Ensure local bedside socket is NEVER dialed for remote jobs/sessions.
	jobViewHistoryQueryFn = func(_ context.Context, _ string, _, _ int64, _ uint32, _ []string) (*BedsideHistory, error) {
		t.Fatal("local bedside must not be queried for remote host")
		return nil, errors.New("unexpected local call")
	}

	var mu sync.Mutex
	var dialedTargets []string
	var lastMetrics []string
	dialBedsideRemoteFn = func(ctx context.Context, sshTarget string) (bedsideConn, error) {
		mu.Lock()
		dialedTargets = append(dialedTargets, sshTarget)
		mu.Unlock()
		clientConn, serverConn := net.Pipe()
		infoText := "host=lin-omarchy\nos=linux\ncores=16\nprice_per_kwh=0.20\ncurrency=$\ngpu_series.g0=nvidia,g0.u,g0.mem,g0.memt,g0.pw,g0.t\n"
		go serveFakeBedsideProto4Stream(serverConn, infoText, func(start, end int64, step uint32, metrics []string) ([]byte, string) {
			mu.Lock()
			lastMetrics = append([]string(nil), metrics...)
			mu.Unlock()
			payload := encodeCompactHistoryPayload(start, max(uint32(1), step), 4, "1s", []BedsideHistorySeries{
				{Name: "cpu", Scale: 10, Buckets: []BedsideHistoryBucket{
					{Valid: true, N: 1, Avg: 25.0},
					{Valid: true, N: 1, Avg: 50.0},
					{Valid: true, N: 1, Avg: 75.0},
					{Valid: true, N: 1, Avg: 40.0},
				}},
				{Name: "mem.used", Scale: 1, Buckets: []BedsideHistoryBucket{
					{Valid: true, N: 1, Avg: 8192},
					{Valid: true, N: 1, Avg: 12288},
					{Valid: true, N: 1, Avg: 16384},
					{Valid: true, N: 1, Avg: 10240},
				}},
				{Name: "p.wall", Scale: 10, Buckets: []BedsideHistoryBucket{
					{Valid: true, N: 1, Avg: 110.0},
					{Valid: true, N: 1, Avg: 165.5},
					{Valid: true, N: 1, Avg: 220.0},
					{Valid: true, N: 1, Avg: 140.0},
				}},
				{Name: "g0.u", Scale: 10, Buckets: []BedsideHistoryBucket{
					{Valid: true, N: 1, Avg: 10.0},
					{Valid: true, N: 1, Avg: 65.0},
					{Valid: true, N: 1, Avg: 90.0},
					{Valid: true, N: 1, Avg: 35.0},
				}},
			})
			return payload, ""
		})
		return clientConn, nil
	}

	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	peers := []string{"local", "mac@lin-omarchy.taile584c3.ts.net"}

	// 1. Remote Job View telemetry fetch & Braille graph rendering.
	remoteJob := TuiJobSummary{
		ID:            "L24767",
		Host:          "lin-omarchy",
		Label:         "cargo test --workspace",
		Agent:         "wt-remote",
		Repo:          "agent-coord",
		State:         "DONE",
		StartTS:       now - 600,
		EndTS:         now - 300,
		WallSec:       300,
		ResCores:      8,
		ResMemBytes:   16 * GiB,
		CoresAvg:      6.2,
		MemPeakBytes:  14 * GiB,
		EnergyTotalWh: 12.5,
	}
	// Pass hostCores=0 to prove remote BedsideInfo.Cores (16) is used automatically!
	jSer := FetchJobTimeSeriesWithPeers(context.Background(), remoteJob, 100, 0, 0, peers)
	if !jSer.Loaded || jSer.Err != "" {
		t.Fatalf("expected clean remote job series, got %+v", jSer)
	}
	if jSer.SSHTarget != "mac@lin-omarchy.taile584c3.ts.net" {
		t.Fatalf("expected resolved SSHTarget, got %q", jSer.SSHTarget)
	}
	if jSer.CPUIsPct || len(jSer.CPUCores) != 4 || !near(jSer.CPUMax, 12.0) { // 75% of 16 cores = 12.0 cores
		t.Fatalf("expected remote CPU scaled by 16 cores (max 12.0), got isPct=%v max=%.2f vals=%v", jSer.CPUIsPct, jSer.CPUMax, jSer.CPUCores)
	}
	if len(jSer.MemBytes) != 4 || !near(jSer.MemMaxBytes, 16384*float64(MiB)) {
		t.Fatalf("unexpected remote MemBytes: max=%.0f vals=%v", jSer.MemMaxBytes, jSer.MemBytes)
	}
	if jSer.PowerMetric != "p.wall" || !near(jSer.PowerMaxW, 220.0) {
		t.Fatalf("unexpected remote PowerW: metric=%q max=%.1f", jSer.PowerMetric, jSer.PowerMaxW)
	}
	if len(jSer.GPUPct) != 4 || !near(jSer.GPUMaxPct, 90.0) {
		t.Fatalf("unexpected remote GPUPct: max=%.1f vals=%v", jSer.GPUMaxPct, jSer.GPUPct)
	}

	jLines := RenderFullScreenJobViewWithState(remoteJob, &jSer, nil, remoteJob.Host, 120, 34, nil, makeTuiPalette(false), nil)
	jOut := stripANSI(strings.Join(jLines, "\n"))
	for _, want := range []string{"lin-omarchy · jobs · cargo test", "cpu cores", "memory", "power W", "gpu %"} {
		if !strings.Contains(jOut, want) {
			t.Fatalf("remote Job View missing %q:\n%s", want, jOut)
		}
	}
	if strings.Contains(jOut, "local-only") || strings.Contains(jOut, "unavailable") {
		t.Fatalf("remote Job View should render graphs, not error fallback:\n%s", jOut)
	}

	// 2. Remote Session View telemetry fetch & correlated host Braille graph rendering.
	cost := 1.25
	remoteSess := LinkedSession{
		Host:       "lin-omarchy",
		Kind:       "codex",
		Session:    "01a272b8-remote",
		Repo:       "agent-coord",
		Model:      "gpt-5.4",
		FirstTS:    now - 1800,
		LastTS:     now - 600,
		TotalUsage: TokenUsage{Input: 400000, Output: 50000, Cost: &cost, Turns: 12},
		OwnUsage:   TokenUsage{Input: 400000, Output: 50000, Cost: &cost, Turns: 12},
	}
	sSer := BuildSessionTimeSeriesWithPeers(context.Background(), nil, remoteSess, 100, 0, 0, peers)
	if !sSer.Loaded || sSer.HostErr != "" || !sSer.HasHostTelemetry {
		t.Fatalf("expected clean remote session host telemetry, got %+v", sSer)
	}
	if sSer.HostCPUIsPct || !near(sSer.HostCPUMax, 12.0) || !near(sSer.HostPowerMaxW, 220.0) {
		t.Fatalf("unexpected remote session host telemetry: cpuMax=%.2f pwrMax=%.1f", sSer.HostCPUMax, sSer.HostPowerMaxW)
	}

	// Render compact AND expanded (`g`) correlated host telemetry in Session View.
	stCompact := DefaultSessionViewState()
	sCompact := stripANSI(strings.Join(RenderFullScreenSessionView(remoteSess, &sSer, remoteSess.Host, 120, 34, &stCompact, makeTuiPalette(false), nil), "\n"))
	if !strings.Contains(sCompact, "correlated host cpu · mem · power (bedside)") {
		t.Fatalf("remote Session View compact missing correlated host graph:\n%s", sCompact)
	}
	stExpanded := DefaultSessionViewState()
	stExpanded.HostExpanded = true
	sExpanded := stripANSI(strings.Join(RenderFullScreenSessionView(remoteSess, &sSer, remoteSess.Host, 120, 40, &stExpanded, makeTuiPalette(false), nil), "\n"))
	for _, want := range []string{"host cpu cores (bedside)", "host memory (bedside)", "host power W (bedside)"} {
		if !strings.Contains(sExpanded, want) {
			t.Fatalf("remote Session View expanded missing %q:\n%s", want, sExpanded)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dialedTargets) != 2 || dialedTargets[0] != "mac@lin-omarchy.taile584c3.ts.net" || dialedTargets[1] != "mac@lin-omarchy.taile584c3.ts.net" {
		t.Fatalf("unexpected dialed targets: %+v", dialedTargets)
	}
	if len(lastMetrics) == 0 {
		t.Fatal("expected metrics list to be transmitted in Protocol 4 query")
	}
}

func TestRemoteBedsideLoadingAndErrorStatesWithPrivacy(t *testing.T) {
	savedHost := fleetHostnameFn
	fleetHostnameFn = func() (string, error) { return "mac-work.local", nil }
	resetFleetHostnameCache()
	t.Cleanup(func() {
		fleetHostnameFn = savedHost
		resetFleetHostnameCache()
	})

	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	remoteJob := TuiJobSummary{
		ID:      "L24767",
		Host:    "lin-omarchy",
		Label:   "cargo build",
		Repo:    "secret-repo",
		State:   "DONE",
		StartTS: now - 300,
		EndTS:   now - 60,
		WallSec: 240,
	}
	remoteSess := LinkedSession{
		Host:       "lin-omarchy",
		Kind:       "claude",
		Session:    "01a272b8-secret",
		Repo:       "secret-repo",
		FirstTS:    now - 600,
		LastTS:     now - 60,
		TotalUsage: TokenUsage{Input: 10000, Output: 2000, Turns: 4},
		OwnUsage:   TokenUsage{Input: 10000, Output: 2000, Turns: 4},
	}

	// 1. Privacy 0 loading states explicitly name the remote host.
	jLoad0 := stripANSI(strings.Join(RenderFullScreenJobViewWithState(remoteJob, nil, nil, remoteJob.Host, 120, 28, nil, makeTuiPalette(false), nil), "\n"))
	if !strings.Contains(jLoad0, "Loading remote bedside telemetry from lin-omarchy...") {
		t.Fatalf("remote Job View loading state missing host message:\n%s", jLoad0)
	}
	sLoad0 := stripANSI(strings.Join(RenderFullScreenSessionView(remoteSess, nil, remoteSess.Host, 120, 28, nil, makeTuiPalette(false), nil), "\n"))
	if !strings.Contains(sLoad0, "Loading remote bedside telemetry from lin-omarchy...") {
		t.Fatalf("remote Session View loading state missing host message:\n%s", sLoad0)
	}

	// 2. Privacy 0 error states show honest remote error (never "local-only" or fake graphs).
	errText := "ssh mac@lin-omarchy.taile584c3.ts.net: /home/mac/.local/bin/bedside: command not found"
	jErrSeries := &TuiJobSeries{
		JobID: remoteJob.ID, Host: "lin-omarchy", SSHTarget: "mac@lin-omarchy.taile584c3.ts.net",
		Loaded: true, Err: errText,
	}
	jErr0 := stripANSI(strings.Join(RenderFullScreenJobViewWithState(remoteJob, jErrSeries, nil, remoteJob.Host, 120, 28, nil, makeTuiPalette(false), nil), "\n"))
	if !strings.Contains(jErr0, "remote bedside telemetry unavailable on lin-omarchy") || !strings.Contains(jErr0, "command not found") {
		t.Fatalf("remote Job View error state missing honest error:\n%s", jErr0)
	}

	sErrSeries := &TuiSessionSeries{
		SessionID: remoteSess.Session, Host: "lin-omarchy", SSHTarget: "mac@lin-omarchy.taile584c3.ts.net",
		Loaded: true, StartTS: remoteSess.FirstTS, EndTS: remoteSess.LastTS,
		TokensPerMin: []float64{100, 200}, PeakTokensPerMin: 200,
		HostErr: errText,
	}
	sErr0 := stripANSI(strings.Join(RenderFullScreenSessionView(remoteSess, sErrSeries, remoteSess.Host, 120, 30, nil, makeTuiPalette(false), nil), "\n"))
	if !strings.Contains(sErr0, "host telemetry (lin-omarchy)") || !strings.Contains(sErr0, "command not found") {
		t.Fatalf("remote Session View error state missing honest error:\n%s", sErr0)
	}

	// 3. Privacy 1 & 2 scrub remote hostname, SSH target, and paths from loading, error, AND `g` notice!
	leaks := []string{"lin-omarchy", "taile584c3", "mac@lin-omarchy", "/home/mac", "secret-repo"}
	for _, level := range []int{1, 2} {
		jState := DefaultJobViewState()
		jState.Privacy = level
		jLoadP := stripANSI(strings.Join(RenderFullScreenJobViewWithState(remoteJob, nil, nil, remoteJob.Host, 120, 28, &jState, makeTuiPalette(false), nil), "\n"))
		if !strings.Contains(jLoadP, "Loading remote bedside telemetry from host-") {
			t.Fatalf("privacy=%d job loading missing redacted remote host:\n%s", level, jLoadP)
		}
		jErrP := stripANSI(strings.Join(RenderFullScreenJobViewWithState(remoteJob, jErrSeries, nil, remoteJob.Host, 120, 28, &jState, makeTuiPalette(false), nil), "\n"))
		if !strings.Contains(jErrP, "remote bedside telemetry unavailable on host-") {
			t.Fatalf("privacy=%d job error missing redacted remote host:\n%s", level, jErrP)
		}

		sState := DefaultSessionViewState()
		sState.Privacy = level
		sLoadP := stripANSI(strings.Join(RenderFullScreenSessionView(remoteSess, nil, remoteSess.Host, 120, 28, &sState, makeTuiPalette(false), nil), "\n"))
		if !strings.Contains(sLoadP, "Loading remote bedside telemetry from host-") {
			t.Fatalf("privacy=%d session loading missing redacted remote host:\n%s", level, sLoadP)
		}
		sErrP := stripANSI(strings.Join(RenderFullScreenSessionView(remoteSess, sErrSeries, remoteSess.Host, 120, 30, &sState, makeTuiPalette(false), nil), "\n"))
		if !strings.Contains(sErrP, "host telemetry (host-") {
			t.Fatalf("privacy=%d session error missing redacted remote host:\n%s", level, sErrP)
		}

		// Also verify `g` key notice scrubbing in tuiModel.
		m := newTuiModel(&Args{Privacy: level}, &ElasticConfig{})
		m.snap.host = "mac-work"
		m.openSessionViewFromTab(remoteSess)
		m.sessionViewSeries = sErrSeries
		m.sessionViewNeedsFetch = false
		m.handleSessionViewKey(tuiKeyEvent{kind: keyChar, ch: 'g'})
		fullFrame := stripANSI(m.renderFrame(120, 30, false))

		for _, frame := range []string{jLoadP, jErrP, sLoadP, sErrP, fullFrame} {
			for _, leak := range leaks {
				if strings.Contains(frame, leak) {
					t.Fatalf("privacy=%d leaked %q:\n%s", level, leak, frame)
				}
			}
		}
	}
}

func TestRemoteBedsideCacheHitTTLsAndReloadBypass(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_COORD_CONFIG", filepath.Join(home, "nonexistent.toml"))
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")

	savedHost := fleetHostnameFn
	savedRemoteQuery := remoteBedsideHistoryQueryFn
	savedNow := remoteBedsideNowFn
	savedCoreNow := nowFn
	clearRemoteBedsideCache()
	resetFleetHostnameCache()
	resetFleetConfigHostsCache()
	t.Cleanup(func() {
		fleetHostnameFn = savedHost
		remoteBedsideHistoryQueryFn = savedRemoteQuery
		remoteBedsideNowFn = savedNow
		nowFn = savedCoreNow
		clearRemoteBedsideCache()
		resetFleetHostnameCache()
		resetFleetConfigHostsCache()
	})
	fleetHostnameFn = func() (string, error) { return "mac-work.local", nil }

	curTime := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	remoteBedsideNowFn = func() time.Time { return curTime }
	nowFn = func() float64 { return float64(curTime.Unix()) }

	var calls atomic.Int32
	remoteBedsideHistoryQueryFn = func(_ context.Context, sshTarget string, start, end int64, step uint32, _ []string) (*BedsideHistory, BedsideInfo, error) {
		calls.Add(1)
		return &BedsideHistory{
			Start: start, Step: step, NB: 2, Tier: "1s",
			Series: []BedsideHistorySeries{
				{Name: "cpu", Scale: 10, Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 50}, {Valid: true, Avg: 60}}},
			},
		}, BedsideInfo{Host: "lin-omarchy", Cores: 12}, nil
	}

	// 1. Finished job caches for 60s across round-trip navigation.
	finJob := TuiJobSummary{
		ID: "L100", Host: "lin-omarchy", State: "DONE", Active: false,
		StartTS: curTime.Unix() - 900, EndTS: curTime.Unix() - 600, WallSec: 300,
	}
	_ = FetchJobTimeSeries(context.Background(), finJob, 100, 0, 0)
	if calls.Load() != 1 {
		t.Fatalf("expected 1 remote fetch, got %d", calls.Load())
	}
	curTime = curTime.Add(30 * time.Second)
	_ = FetchJobTimeSeries(context.Background(), finJob, 100, 0, 0)
	if calls.Load() != 1 {
		t.Fatalf("expected cache hit within 60s TTL, got %d calls", calls.Load())
	}

	// Pressing `r` in Job View invalidates cache and forces fresh fetch.
	m := newTuiModel(&Args{}, &ElasticConfig{})
	m.openJobViewFromTab(finJob)
	m.jobViewSeries = &TuiJobSeries{JobID: finJob.ID, Host: finJob.Host, Loaded: true}
	m.jobViewNeedsFetch = false
	m.handleJobViewKey(tuiKeyEvent{kind: keyChar, ch: 'r'})
	if !m.jobViewNeedsFetch || m.jobViewSeries != nil {
		t.Fatalf("expected r to clear series and set needsFetch")
	}
	_ = FetchJobTimeSeries(context.Background(), finJob, 100, 0, 0)
	if calls.Load() != 2 {
		t.Fatalf("expected cache bypass after r reload (2 calls), got %d", calls.Load())
	}

	// Expiry after 61s triggers fresh fetch.
	curTime = curTime.Add(61 * time.Second)
	_ = FetchJobTimeSeries(context.Background(), finJob, 100, 0, 0)
	if calls.Load() != 3 {
		t.Fatalf("expected cache expiry after 61s (3 calls), got %d", calls.Load())
	}

	// 2. Active job caches for 5s even if EndTS ticks by 2s, expires after 6s.
	actJob := TuiJobSummary{
		ID: "L200", Host: "lin-omarchy", State: "HELD", Active: true,
		StartTS: curTime.Unix() - 30, EndTS: curTime.Unix(), WallSec: 30,
	}
	_ = FetchJobTimeSeries(context.Background(), actJob, 100, 0, 0)
	if calls.Load() != 4 {
		t.Fatalf("expected 4 calls, got %d", calls.Load())
	}
	curTime = curTime.Add(2 * time.Second)
	actJob.EndTS = curTime.Unix()
	_ = FetchJobTimeSeries(context.Background(), actJob, 100, 0, 0)
	if calls.Load() != 4 {
		t.Fatalf("expected active job cache hit within 5s despite EndTS drift, got %d calls", calls.Load())
	}
	curTime = curTime.Add(6 * time.Second)
	actJob.EndTS = curTime.Unix()
	_ = FetchJobTimeSeries(context.Background(), actJob, 100, 0, 0)
	if calls.Load() != 5 {
		t.Fatalf("expected active job cache expiry after 6s (5 calls), got %d", calls.Load())
	}

	// 3. Remote session caches and `r` in Session View invalidates it.
	finSess := LinkedSession{
		Host: "lin-omarchy", Kind: "codex", Session: "sess-cache-1",
		FirstTS: curTime.Unix() - 1800, LastTS: curTime.Unix() - 900,
		TotalUsage: TokenUsage{Input: 1000, Output: 500, Turns: 2},
	}
	_ = BuildSessionTimeSeries(context.Background(), nil, finSess, 100, 0, 0)
	if calls.Load() != 6 {
		t.Fatalf("expected 6 calls, got %d", calls.Load())
	}
	_ = BuildSessionTimeSeries(context.Background(), nil, finSess, 100, 0, 0)
	if calls.Load() != 6 {
		t.Fatalf("expected session cache hit (6 calls), got %d", calls.Load())
	}
	m.openSessionViewFromTab(finSess)
	m.sessionViewSeries = &TuiSessionSeries{SessionID: finSess.Session, Host: finSess.Host, Loaded: true}
	m.sessionViewNeedsFetch = false
	m.handleSessionViewKey(tuiKeyEvent{kind: keyChar, ch: 'r'})
	_ = BuildSessionTimeSeries(context.Background(), nil, finSess, 100, 0, 0)
	if calls.Load() != 7 {
		t.Fatalf("expected session cache bypass after r reload (7 calls), got %d", calls.Load())
	}
}

// TestBedsideStdioHelperProcess is a subprocess helper used by
// TestBedsideStdioConnSubprocessLifecycleAndErrors to test real os.Pipe I/O,
// Protocol 4 framing, stderr reporting, and clean process reaping on all OSes.
func TestBedsideStdioHelperProcess(t *testing.T) {
	mode := os.Getenv("AGENT_COORD_TEST_BEDSIDE_STDIO_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "proto4":
		rw := struct {
			io.Reader
			io.Writer
			io.Closer
		}{
			Reader: os.Stdin,
			Writer: os.Stdout,
			Closer: io.NopCloser(nil),
		}
		infoText := "host=stdio-box\nos=linux\ncores=8\n"
		serveFakeBedsideProto4Stream(rw, infoText, func(start, end int64, step uint32, _ []string) ([]byte, string) {
			return encodeCompactHistoryPayload(start, max(uint32(1), step), 2, "1s", []BedsideHistorySeries{
				{Name: "cpu", Scale: 10, Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 50.0}, {Valid: true, Avg: 75.0}}},
				{Name: "p.wall", Scale: 10, Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 95.0}, {Valid: true, Avg: 105.0}}},
			}), ""
		})
		os.Exit(0)
	case "missing":
		_, _ = fmt.Fprintln(os.Stderr, "sh: bedside: command not found")
		os.Exit(127)
	case "hang":
		// Block until killed or stdin closed.
		buf := make([]byte, 16)
		for {
			_, err := os.Stdin.Read(buf)
			if err != nil {
				time.Sleep(5 * time.Second)
				os.Exit(0)
			}
		}
	}
}

func TestBedsideStdioConnSubprocessLifecycleAndErrors(t *testing.T) {
	savedCmdFn := bedsideSSHCmdFn
	savedDialFn := dialBedsideRemoteFn
	t.Cleanup(func() {
		bedsideSSHCmdFn = savedCmdFn
		dialBedsideRemoteFn = savedDialFn
	})
	dialBedsideRemoteFn = dialBedsideSSH

	makeHelperCmd := func(mode string) func(context.Context, string) *exec.Cmd {
		return func(ctx context.Context, _ string) *exec.Cmd {
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBedsideStdioHelperProcess$")
			cmd.Env = append(os.Environ(), "AGENT_COORD_TEST_BEDSIDE_STDIO_MODE="+mode)
			return cmd
		}
	}

	// 1. Happy path over real stdin/stdout pipes: Protocol 4 handshake + Info + Query + clean reap.
	bedsideSSHCmdFn = makeHelperCmd("proto4")
	hist, info, err := QueryRemoteBedsideHistoryOnce(context.Background(), "stdio-box", 1000, 1010, 5, []string{"cpu", "p.wall"})
	if err != nil {
		t.Fatalf("QueryRemoteBedsideHistoryOnce(proto4) failed: %v", err)
	}
	if info.Host != "stdio-box" || info.Cores != 8 {
		t.Fatalf("unexpected stdio BedsideInfo: %+v", info)
	}
	if hist == nil || len(hist.Series) != 2 {
		t.Fatalf("unexpected stdio BedsideHistory: %+v", hist)
	}

	// 2. Missing bedside binary: stderr message surfaces cleanly instead of raw EOF.
	bedsideSSHCmdFn = makeHelperCmd("missing")
	_, _, err = QueryRemoteBedsideHistoryOnce(context.Background(), "stdio-box", 1000, 1010, 5, []string{"cpu"})
	if err == nil || !strings.Contains(err.Error(), "bedside: command not found") {
		t.Fatalf("expected stderr diagnostic for missing bedside, got: %v", err)
	}

	// 3. Hung subprocess: context deadline aborts Read and reaps process promptly.
	bedsideSSHCmdFn = makeHelperCmd("hang")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	conn, err := dialBedsideSSH(ctx, "stdio-box")
	if err != nil {
		t.Fatalf("dialBedsideSSH(hang) failed: %v", err)
	}
	stdioConn := conn.(*bedsideStdioConn)
	buf := make([]byte, 8)
	_, err = conn.Read(buf)
	if err == nil {
		t.Fatal("expected deadline/cancel error reading from hung subprocess")
	}
	_ = conn.Close()
	select {
	case <-stdioConn.waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("hung stdio subprocess was not reaped promptly")
	}
}

func TestRemoteBedsideCachedFastPathNeverDials(t *testing.T) {
	savedHost := fleetHostnameFn
	savedRemoteQuery := remoteBedsideHistoryQueryFn
	savedLocalHist := jobViewHistoryQueryFn
	savedNow := remoteBedsideNowFn
	savedCoreNow := nowFn
	clearRemoteBedsideCache()
	resetFleetHostnameCache()
	t.Cleanup(func() {
		fleetHostnameFn = savedHost
		remoteBedsideHistoryQueryFn = savedRemoteQuery
		jobViewHistoryQueryFn = savedLocalHist
		remoteBedsideNowFn = savedNow
		nowFn = savedCoreNow
		clearRemoteBedsideCache()
		resetFleetHostnameCache()
	})
	fleetHostnameFn = func() (string, error) { return "mac-work.local", nil }

	curTime := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	remoteBedsideNowFn = func() time.Time { return curTime }
	nowFn = func() float64 { return float64(curTime.Unix()) }

	remoteBedsideHistoryQueryFn = func(_ context.Context, _ string, _, _ int64, _ uint32, _ []string) (*BedsideHistory, BedsideInfo, error) {
		t.Fatal("cache-only synchronous fast path must NEVER dial remote bedside")
		return nil, BedsideInfo{}, errors.New("unexpected remote dial")
	}
	jobViewHistoryQueryFn = func(_ context.Context, _ string, _, _ int64, _ uint32, _ []string) (*BedsideHistory, error) {
		t.Fatal("cache-only synchronous fast path must NEVER dial local bedside")
		return nil, errors.New("unexpected local dial")
	}

	job := TuiJobSummary{
		ID: "L555", Host: "lin-omarchy", State: "DONE",
		StartTS: curTime.Unix() - 300, EndTS: curTime.Unix() - 60, WallSec: 240,
	}
	sess := LinkedSession{
		Host: "lin-omarchy", Kind: "codex", Session: "sess-fast-1",
		FirstTS: curTime.Unix() - 600, LastTS: curTime.Unix() - 120,
		TotalUsage: TokenUsage{Input: 2000, Output: 500, Turns: 3},
	}

	// 1. Cold cache misses cleanly with zero dials.
	if _, hit := tryCachedRemoteJobTimeSeries(job, 100, 0, 0); hit {
		t.Fatal("expected cold job cache miss")
	}
	if _, hit := tryCachedRemoteSessionTimeSeries(sess, 100, 0, 0); hit {
		t.Fatal("expected cold session cache miss")
	}

	// 2. Populated cache serves directly in-memory with zero dials.
	hist := &BedsideHistory{
		Start: job.StartTS, Step: 10, NB: 2, Tier: "1s",
		Series: []BedsideHistorySeries{
			{Name: "cpu", Scale: 10, Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 50.0}, {Valid: true, Avg: 25.0}}},
		},
	}
	info := BedsideInfo{Host: "lin-omarchy", Cores: 16}
	remoteBedsideCachePut(job.Host, "job", job.ID, job.StartTS, job.EndTS, false, hist, info, "mac@lin-omarchy.ts.net")
	remoteBedsideCachePut(sess.Host, "session", sess.Session, sess.FirstTS, sess.LastTS, true, hist, info, "mac@lin-omarchy.ts.net")

	jSer, hit := tryCachedRemoteJobTimeSeries(job, 100, 0, 0)
	if !hit || !jSer.Loaded || jSer.Err != "" || !near(jSer.CPUMax, 8.0) || jSer.SSHTarget != "mac@lin-omarchy.ts.net" {
		t.Fatalf("unexpected cached job series: hit=%v %+v", hit, jSer)
	}
	sSer, hit := tryCachedRemoteSessionTimeSeries(sess, 100, 0, 0)
	if !hit || !sSer.Loaded || !sSer.HasHostTelemetry || !near(sSer.HostCPUMax, 8.0) || sSer.SSHTarget != "mac@lin-omarchy.ts.net" {
		t.Fatalf("unexpected cached session series: hit=%v %+v", hit, sSer)
	}

	// 3. Expired cache misses cleanly without dialing.
	curTime = curTime.Add(61 * time.Second)
	if _, hit := tryCachedRemoteJobTimeSeries(job, 100, 0, 0); hit {
		t.Fatal("expected expired job cache miss")
	}
	if _, hit := tryCachedRemoteSessionTimeSeries(sess, 100, 0, 0); hit {
		t.Fatal("expected expired session cache miss")
	}
}

func TestRemoteBedsideCopilotReviewRegressions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_COORD_CONFIG", filepath.Join(home, "nonexistent.toml"))
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")

	savedHost := fleetHostnameFn
	clearRemoteBedsideCache()
	resetFleetHostnameCache()
	resetFleetConfigHostsCache()
	t.Cleanup(func() {
		fleetHostnameFn = savedHost
		clearRemoteBedsideCache()
		resetFleetHostnameCache()
		resetFleetConfigHostsCache()
	})
	fleetHostnameFn = func() (string, error) { return "mac-work.local", nil }

	// 1. IPv4 peers must match full host part and NEVER shorten 100.64.0.x -> "100".
	ipPeers := []string{"alice@100.64.0.2", "alice@100.64.0.3"}
	got, err := resolveRemoteBedsideSSHTarget("100.64.0.3", ipPeers)
	if err != nil || got != "alice@100.64.0.3" {
		t.Fatalf("resolve 100.64.0.3 = (%q, %v), want alice@100.64.0.3", got, err)
	}
	got, err = resolveRemoteBedsideSSHTarget("100.64.0.4", ipPeers)
	if err != nil || got != "100.64.0.4" {
		t.Fatalf("resolve unknown IP 100.64.0.4 = (%q, %v), want 100.64.0.4", got, err)
	}
	// Ambiguous short hostname across two distinct FQDNs must not arbitrarily pick the first.
	ambigPeers := []string{"alice@compute.lab.internal", "bob@compute.prod.internal"}
	got, err = resolveRemoteBedsideSSHTarget("compute", ambigPeers)
	if err != nil || got != "compute" {
		t.Fatalf("resolve ambiguous short name = (%q, %v), want compute", got, err)
	}

	// 2. Cache keys & invalidation must isolate distinct IPv4 hosts (100.64.0.2 vs 100.64.0.3).
	hist2 := &BedsideHistory{Start: 1000, Step: 1, NB: 1, Tier: "1s", Series: []BedsideHistorySeries{{Name: "cpu", Scale: 10, Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 20}}}}}
	hist3 := &BedsideHistory{Start: 1000, Step: 1, NB: 1, Tier: "1s", Series: []BedsideHistorySeries{{Name: "cpu", Scale: 10, Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 80}}}}}
	remoteBedsideCachePut("user@100.64.0.2", "job", "L1", 1000, 1100, false, hist2, BedsideInfo{Host: "box2", Cores: 8}, "user@100.64.0.2")
	remoteBedsideCachePut("user@100.64.0.3", "job", "L1", 1000, 1100, false, hist3, BedsideInfo{Host: "box3", Cores: 16}, "user@100.64.0.3")

	gotH2, gotI2, gotT2, ok2 := remoteBedsideCacheGet("100.64.0.2", "job", "L1", 1000, 1100, false)
	gotH3, gotI3, gotT3, ok3 := remoteBedsideCacheGet("100.64.0.3", "job", "L1", 1000, 1100, false)
	if !ok2 || !ok3 || gotI2.Host != "box2" || gotI3.Host != "box3" || gotT2 != "user@100.64.0.2" || gotT3 != "user@100.64.0.3" || gotH2 == gotH3 {
		t.Fatalf("IPv4 cache entries collided: (%+v, %q, %v) vs (%+v, %q, %v)", gotI2, gotT2, ok2, gotI3, gotT3, ok3)
	}
	invalidateRemoteBedsideCache("100.64.0.2", "job", "L1")
	if _, _, _, still2 := remoteBedsideCacheGet("100.64.0.2", "job", "L1", 1000, 1100, false); still2 {
		t.Fatal("expected 100.64.0.2 cache entry to be invalidated")
	}
	if _, _, _, still3 := remoteBedsideCacheGet("100.64.0.3", "job", "L1", 1000, 1100, false); !still3 {
		t.Fatal("invalidating 100.64.0.2 must not evict 100.64.0.3")
	}

	// 3. Longest-first notice redaction prevents short peer "compute" from breaking
	// full target "compute.private.example.com" scrubbing, and IP targets never touch "100%".
	for _, level := range []int{1, 2} {
		m := newTuiModel(&Args{Privacy: level}, &ElasticConfig{})
		m.snap.host = "mac-work"
		m.fleetPeers = []string{"compute", "alice@100.64.0.2"}
		m.openSessionViewFromTab(LinkedSession{Host: "compute", Kind: "codex", Session: "s1", FirstTS: 1000, LastTS: 1100})
		m.sessionViewSeries = &TuiSessionSeries{
			SessionID: "s1", Host: "compute", SSHTarget: "mac@compute.private.example.com",
			Loaded:  true,
			HostErr: "ssh mac@compute.private.example.com: connection refused (100% packet loss)",
		}
		m.sessionViewNeedsFetch = false
		m.handleSessionViewKey(tuiKeyEvent{kind: keyChar, ch: 'g'})
		scrubbed := m.displayFooterNotice()
		if strings.Contains(scrubbed, "private.example.com") || strings.Contains(scrubbed, "compute") {
			t.Fatalf("privacy=%d leaked domain or host in notice: %q", level, scrubbed)
		}
		if !strings.Contains(scrubbed, "100% packet loss") {
			t.Fatalf("privacy=%d corrupted numeric text with IPv4 octet: %q", level, scrubbed)
		}
	}

	// 4. Tight Job View fallback panel reserves enough rows for multi-line wrapped errors.
	tightJob := TuiJobSummary{
		ID: "L99", Host: "lin-omarchy", State: "DONE",
		CoresAvg: 4.0, ResCores: 8.0, MemPeakBytes: 4 * GiB, ResMemBytes: 8 * GiB,
		HasGPU: true, GPUSMAvg: 50, EnergyTotalWh: 2.5, WattsAvg: 80,
		WaitSec: 5, IOReadBytes: 10 * MiB, HasPSI: true, PSICPUS: 1.2,
	}
	longErr := "ssh mac@lin-omarchy.taile584c3.ts.net: /home/mac/.local/bin/bedside: command not found"
	fbLines := jobViewRenderFallbackPanel(tightJob, longErr, "lin-omarchy", true, 56, 6, makeTuiPalette(false))
	fbOut := stripANSI(strings.Join(fbLines, "\n"))
	if len(fbLines) != 6 {
		t.Fatalf("expected exact midH=6 lines, got %d", len(fbLines))
	}
	if !strings.Contains(fbOut, "command not found") {
		t.Fatalf("tight fallback panel dropped wrapped error tail:\n%s", fbOut)
	}
}
