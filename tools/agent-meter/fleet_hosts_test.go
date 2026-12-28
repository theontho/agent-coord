package meter

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHostsInlineTableParsingAndMerging(t *testing.T) {
	resetFleetConfigHostsCache()
	resetFleetHostnameCache()
	defer resetFleetConfigHostsCache()
	defer resetFleetHostnameCache()
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_METER_CONFIG", "")
	t.Setenv("AGENT_QUOTA_CONFIG", "")
	t.Setenv("AGENT_TOP_CONFIG", "")

	origHostFn := fleetHostnameFn
	fleetHostnameFn = func() (string, error) { return "mac-mini-m6", nil }
	defer func() { fleetHostnameFn = origHostFn }()

	cfgText := `# my fleet
[fleet]
hosts = ["local", "mac@mac-m1-pro.ts.net", "mac@lin-minipc.ts.net"]

[hosts]
lin-minipc = { ssh = "mac@lin-minipc.ts.net", machine = "minipc" } # linux OS
win-minipc = { ssh = "mac@win-minipc.ts.net", machine = "minipc" }
lin-nas = "mac@lin-nas.ts.net"
rpi4-hermes = { ssh = "mac@rpi4-hermes.ts.net", disconnected = true }
`
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, cfgPath)

	specs := DiscoverFleetHostSpecs(nil, "")
	// Expected: local, mac-m1-pro, lin-minipc (merged, not duplicated), win-minipc, lin-nas, rpi4-hermes.
	assertEq(t, len(specs), 6)
	assertEq(t, specs[0].Local, true)
	assertEq(t, specs[1].Name, "mac-m1-pro")
	assertEq(t, specs[2].Name, "lin-minipc")
	assertEq(t, specs[2].Machine, "minipc")
	assertEq(t, specs[3].Name, "win-minipc")
	assertEq(t, specs[3].Machine, "minipc")
	assertEq(t, specs[4].Name, "lin-nas")
	assertEq(t, specs[4].Target, "mac@lin-nas.ts.net")
	assertEq(t, specs[5].Name, "rpi4-hermes")
	assertEq(t, specs[5].Disconnected, true)

	// Explicit --hosts overrides disconnected so CLI probes work on demand.
	explicit := DiscoverFleetHostSpecs(nil, "rpi4-hermes")
	assertEq(t, len(explicit), 1)
	assertEq(t, explicit[0].Target, "mac@rpi4-hermes.ts.net")
	assertEq(t, explicit[0].Disconnected, false)
}

func TestSaveFleetHostDisconnectedLossless(t *testing.T) {
	resetFleetConfigHostsCache()
	resetFleetHostnameCache()
	defer resetFleetConfigHostsCache()
	defer resetFleetHostnameCache()

	origHostFn := fleetHostnameFn
	fleetHostnameFn = func() (string, error) { return "mac-mini-m6", nil }
	defer func() { fleetHostnameFn = origHostFn }()

	orig := `# fleet comment
[fleet]
hosts = ["local", "mac@lin-nas.ts.net"]

[hosts]
lin-minipc = { ssh = "mac@lin-minipc.ts.net", machine = "minipc" }  # linux box
win-minipc = { ssh = "mac@win-minipc.ts.net", machine = "minipc" }
bare-box = "mac@bare-box.ts.net"

[hosts.sub-box]
ssh = "mac@sub-box.ts.net"
machine = "lab"

[quota]
hide_free = true
`
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, cfgPath)

	// 1. Toggle inline table entry on and off, keeping comment & machine.
	linSpec := FleetHostSpec{Name: "lin-minipc", Target: "mac@lin-minipc.ts.net", Machine: "minipc"}
	if err := SaveFleetHostDisconnected(cfgPath, linSpec, true); err != nil {
		t.Fatalf("disconnect inline failed: %v", err)
	}
	raw1, _ := os.ReadFile(cfgPath)
	s1 := string(raw1)
	if !strings.Contains(s1, `lin-minipc = { ssh = "mac@lin-minipc.ts.net", machine = "minipc", disconnected = true }  # linux box`) {
		t.Fatalf("unexpected inline disconnect:\n%s", s1)
	}
	if !strings.Contains(s1, "# fleet comment") || !strings.Contains(s1, "hide_free = true") {
		t.Fatalf("lost unrelated lines:\n%s", s1)
	}
	if err := SaveFleetHostDisconnected(cfgPath, linSpec, false); err != nil {
		t.Fatalf("reconnect inline failed: %v", err)
	}
	raw2, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(raw2), `lin-minipc = { ssh = "mac@lin-minipc.ts.net", machine = "minipc" }  # linux box`) {
		t.Fatalf("unexpected inline reconnect:\n%s", string(raw2))
	}

	// 2. Promote bare string entry when disconnecting.
	bareSpec := FleetHostSpec{Name: "bare-box", Target: "mac@bare-box.ts.net"}
	if err := SaveFleetHostDisconnected(cfgPath, bareSpec, true); err != nil {
		t.Fatalf("disconnect bare failed: %v", err)
	}
	raw3, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(raw3), `bare-box = { ssh = "mac@bare-box.ts.net", disconnected = true }`) {
		t.Fatalf("unexpected bare disconnect:\n%s", string(raw3))
	}

	// 3. Subtable [hosts.sub-box] disconnect and reconnect.
	subSpec := FleetHostSpec{Name: "sub-box", Target: "mac@sub-box.ts.net", Machine: "lab"}
	if err := SaveFleetHostDisconnected(cfgPath, subSpec, true); err != nil {
		t.Fatalf("disconnect subtable failed: %v", err)
	}
	specs := DiscoverFleetHostSpecs(nil, "")
	foundSub := false
	for _, sp := range specs {
		if sp.Name == "sub-box" {
			foundSub = true
			assertEq(t, sp.Disconnected, true)
			assertEq(t, sp.Machine, "lab")
		}
	}
	assertEq(t, foundSub, true)
	if err := SaveFleetHostDisconnected(cfgPath, subSpec, false); err != nil {
		t.Fatalf("reconnect subtable failed: %v", err)
	}
	for _, sp := range DiscoverFleetHostSpecs(nil, "") {
		if sp.Name == "sub-box" {
			assertEq(t, sp.Disconnected, false)
		}
	}

	// 4. Host originally only in [fleet] hosts = [...] gets added under [hosts]
	// and merges cleanly with zero duplicate entries.
	nasSpec := FleetHostSpec{Name: "lin-nas", Target: "mac@lin-nas.ts.net"}
	if err := SaveFleetHostDisconnected(cfgPath, nasSpec, true); err != nil {
		t.Fatalf("disconnect fleet-only host failed: %v", err)
	}
	nasCount := 0
	for _, sp := range DiscoverFleetHostSpecs(nil, "") {
		if sp.Name == "lin-nas" {
			nasCount++
			assertEq(t, sp.Disconnected, true)
		}
	}
	assertEq(t, nasCount, 1)

	// 5. Local host cannot be disconnected.
	if err := SaveFleetHostDisconnected(cfgPath, FleetHostSpec{Name: "local", Target: "local", Local: true}, true); err == nil {
		t.Fatal("expected error disconnecting local host")
	}
}

func TestCollectFleetMultiBootStandbyFailoverAndDisconnected(t *testing.T) {
	resetFleetConfigHostsCache()
	resetFleetMachineState()
	resetFleetOfflineBackoff()
	resetFleetHostnameCache()
	resetFleetPeerQuotaMemCache()
	defer resetFleetConfigHostsCache()
	defer resetFleetMachineState()
	defer resetFleetOfflineBackoff()
	defer resetFleetHostnameCache()
	defer resetFleetPeerQuotaMemCache()
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_METER_CONFIG", "")
	t.Setenv("AGENT_QUOTA_CONFIG", "")
	t.Setenv("AGENT_TOP_CONFIG", "")

	origHostFn := fleetHostnameFn
	origLocalFn := fleetLocalCollectFn
	origSSHFn := fleetSSHRunFn
	defer func() {
		fleetHostnameFn = origHostFn
		fleetLocalCollectFn = origLocalFn
		fleetSSHRunFn = origSSHFn
	}()

	fleetHostnameFn = func() (string, error) { return "mac-mini-m6", nil }
	fleetLocalCollectFn = func(ctx context.Context, cfg *ElasticConfig, opts FleetOptions, now int64) fleetHostResult {
		return fleetHostResult{
			summary: FleetHostSummary{Host: "mac-mini-m6", Local: true, Online: true, ActiveSessions: 2, FetchedAt: now},
		}
	}

	cfgText := `[hosts]
mac-m1-pro = { ssh = "mac@mac-m1-pro.ts.net" }
lin-minipc = { ssh = "mac@lin-minipc.ts.net", machine = "minipc" }
win-minipc = { ssh = "mac@win-minipc.ts.net", machine = "minipc" }
rpi4-hermes = { ssh = "mac@rpi4-hermes.ts.net", disconnected = true }
`
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, cfgPath)

	var mu sync.Mutex
	onlinePeers := map[string]bool{
		"mac@mac-m1-pro.ts.net": true,
		"mac@win-minipc.ts.net": true,
	}
	dialCount := map[string]int{}
	fleetSSHRunFn = func(ctx context.Context, host string, args ...string) ([]byte, error) {
		mu.Lock()
		dialCount[host]++
		up := onlinePeers[host]
		mu.Unlock()
		if !up {
			// Simulate slow unreachable peer that respects context cancellation.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
				return nil, errors.New("ssh: connect to host " + host + ": Operation timed out")
			}
		}
		return []byte(`{"status":{"capacity":{"cores":8,"mem":17179869184},"free":{"cores":6,"mem":8589934592}},"usage":{"by":"agent","rows":[],"totals":{}},"quotas":[]}`), nil
	}

	// Pass 1 (cold start): win-minipc wins; lin-minipc becomes standby; rpi4-hermes is never dialed.
	snap1 := CollectFleet(context.Background(), nil, FleetOptions{Now: 1700000000})
	assertEq(t, len(snap1.Hosts), 5)
	mu.Lock()
	assertEq(t, dialCount["mac@rpi4-hermes.ts.net"], 0)
	mu.Unlock()

	byProf := map[string]FleetHostSummary{}
	for _, h := range snap1.Hosts {
		byProf[fleetHostDisplayName(h)] = h
	}
	assertEq(t, byProf["mac-mini-m6"].Online, true)
	assertEq(t, byProf["mac-m1-pro"].Online, true)
	assertEq(t, byProf["win-minipc"].Online, true)
	assertEq(t, byProf["lin-minipc"].Online, false)
	assertEq(t, byProf["lin-minipc"].Standby, true)
	assertEq(t, byProf["lin-minipc"].StandbyFor, "win-minipc")
	assertEq(t, byProf["lin-minipc"].Error, "")
	assertEq(t, byProf["rpi4-hermes"].Disconnected, true)
	assertEq(t, byProf["rpi4-hermes"].Online, false)

	// Zero fleet errors when only standby & disconnected hosts are not online.
	allOff, errStr := summarizeFleetErrors(&snap1)
	assertEq(t, allOff, false)
	assertEq(t, errStr, "")

	// Pass 2 (warm standby): ZERO SSH dials to lin-minipc or rpi4-hermes!
	mu.Lock()
	dialCount = map[string]int{}
	mu.Unlock()
	snap2 := CollectFleet(context.Background(), nil, FleetOptions{Now: 1700000060})
	mu.Lock()
	assertEq(t, dialCount["mac@win-minipc.ts.net"], 1)
	assertEq(t, dialCount["mac@lin-minipc.ts.net"], 0)
	assertEq(t, dialCount["mac@rpi4-hermes.ts.net"], 0)
	mu.Unlock()
	for _, h := range snap2.Hosts {
		if fleetHostDisplayName(h) == "lin-minipc" {
			assertEq(t, h.Standby, true)
			assertEq(t, h.StandbyFor, "win-minipc")
		}
	}

	// Pass 3 (reboot failover): win-minipc goes offline, lin-minipc boots up.
	// CollectFleet fails over immediately in the same refresh!
	mu.Lock()
	onlinePeers["mac@win-minipc.ts.net"] = false
	onlinePeers["mac@lin-minipc.ts.net"] = true
	dialCount = map[string]int{}
	mu.Unlock()
	snap3 := CollectFleet(context.Background(), nil, FleetOptions{Now: 1700000120})
	byProf3 := map[string]FleetHostSummary{}
	for _, h := range snap3.Hosts {
		byProf3[fleetHostDisplayName(h)] = h
	}
	assertEq(t, byProf3["lin-minipc"].Online, true)
	assertEq(t, byProf3["lin-minipc"].Standby, false)
	assertEq(t, byProf3["win-minipc"].Online, false)
	assertEq(t, byProf3["win-minipc"].Standby, true)
	assertEq(t, byProf3["win-minipc"].StandbyFor, "lin-minipc")
	allOff3, errStr3 := summarizeFleetErrors(&snap3)
	assertEq(t, allOff3, false)
	assertEq(t, errStr3, "")

	// Pass 4 (both OSes powered off): reports one grouped error for "minipc".
	mu.Lock()
	onlinePeers["mac@lin-minipc.ts.net"] = false
	mu.Unlock()
	snap4 := CollectFleet(context.Background(), nil, FleetOptions{Now: 1700000180})
	allOff4, errStr4 := summarizeFleetErrors(&snap4)
	assertEq(t, allOff4, false)
	if !strings.Contains(errStr4, "minipc (lin-minipc, win-minipc)") {
		t.Fatalf("expected grouped multi-boot offline error, got %q", errStr4)
	}

	// FormatFleetUsageTable clusters multi-boot siblings with tree connectors.
	tbl := FormatFleetUsageTable(snap3)
	if !strings.Contains(tbl, "┌ lin-minipc [minipc]") || !strings.Contains(tbl, "└ win-minipc") || !strings.Contains(tbl, "disc") {
		t.Fatalf("unexpected FormatFleetUsageTable output:\n%s", tbl)
	}
}

func TestCollectFleetLocalMultiBootZeroDial(t *testing.T) {
	resetFleetConfigHostsCache()
	resetFleetMachineState()
	resetFleetHostnameCache()
	defer resetFleetConfigHostsCache()
	defer resetFleetMachineState()
	defer resetFleetHostnameCache()
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_METER_CONFIG", "")
	t.Setenv("AGENT_QUOTA_CONFIG", "")
	t.Setenv("AGENT_TOP_CONFIG", "")

	origHostFn := fleetHostnameFn
	origLocalFn := fleetLocalCollectFn
	origSSHFn := fleetSSHRunFn
	defer func() {
		fleetHostnameFn = origHostFn
		fleetLocalCollectFn = origLocalFn
		fleetSSHRunFn = origSSHFn
	}()

	fleetHostnameFn = func() (string, error) { return "lin-minipc", nil }
	fleetLocalCollectFn = func(ctx context.Context, cfg *ElasticConfig, opts FleetOptions, now int64) fleetHostResult {
		return fleetHostResult{
			summary: FleetHostSummary{Host: "lin-minipc", Local: true, Online: true, FetchedAt: now},
		}
	}
	dialed := 0
	fleetSSHRunFn = func(ctx context.Context, host string, args ...string) ([]byte, error) {
		dialed++
		return nil, errors.New("should not be dialed")
	}

	cfgText := `[hosts]
lin-minipc = { ssh = "mac@lin-minipc.ts.net", machine = "minipc" }
win-minipc = { ssh = "mac@win-minipc.ts.net", machine = "minipc" }
`
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, cfgPath)

	snap := CollectFleet(context.Background(), nil, FleetOptions{Now: 1700000000})
	assertEq(t, dialed, 0)
	assertEq(t, len(snap.Hosts), 2)
	assertEq(t, snap.Hosts[0].Local, true)
	assertEq(t, snap.Hosts[0].Online, true)
	assertEq(t, snap.Hosts[1].Standby, true)
	assertEq(t, snap.Hosts[1].StandbyFor, "lin-minipc")
}

func TestTUIHostsOverlayAndPrivacyAndCLI(t *testing.T) {
	resetFleetConfigHostsCache()
	resetFleetMachineState()
	resetFleetHostnameCache()
	defer resetFleetConfigHostsCache()
	defer resetFleetMachineState()
	defer resetFleetHostnameCache()
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_METER_CONFIG", "")
	t.Setenv("AGENT_QUOTA_CONFIG", "")
	t.Setenv("AGENT_TOP_CONFIG", "")

	origHostFn := fleetHostnameFn
	fleetHostnameFn = func() (string, error) { return "mac-mini-m6", nil }
	defer func() { fleetHostnameFn = origHostFn }()

	cfgText := `[hosts]
mac-m1-pro = { ssh = "mac@mac-m1-pro.ts.net" }
lin-minipc = { ssh = "mac@lin-minipc.ts.net", machine = "minipc" }
win-minipc = { ssh = "mac@win-minipc.ts.net", machine = "minipc" }
rpi4-hermes = { ssh = "mac@rpi4-hermes.ts.net", disconnected = true }
`
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, cfgPath)

	cfg := loadConfig(cfgPath)
	m := newTuiModel(&Args{}, cfg)
	m.snap.loadedStatus = true
	m.snap.loadedFleet = true
	m.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{
			{Host: "mac-mini-m6", Profile: "mac-mini-m6", Target: "local", Local: true, Online: true, ActiveSessions: 1},
			{Host: "mac@mac-m1-pro.ts.net", Profile: "mac-m1-pro", Target: "mac@mac-m1-pro.ts.net", Online: true, ActiveSessions: 2},
			{Host: "mac@win-minipc.ts.net", Profile: "win-minipc", Target: "mac@win-minipc.ts.net", Machine: "minipc", Online: true},
			{Host: "mac@lin-minipc.ts.net", Profile: "lin-minipc", Target: "mac@lin-minipc.ts.net", Machine: "minipc", Standby: true, StandbyFor: "win-minipc"},
			{Host: "mac@rpi4-hermes.ts.net", Profile: "rpi4-hermes", Target: "mac@rpi4-hermes.ts.net", Disconnected: true},
		},
	}
	m.projectErrors()
	assertEq(t, m.snap.fleetErr, "")
	online, expected := m.fleetHostCount()
	assertEq(t, online, 3)
	assertEq(t, expected, 3)

	// Overview shows compact Standby/Off strip and zero Fleet error; `o` expands it.
	ov1 := stripANSI(m.renderFrame(110, 24, false))
	if strings.Contains(ov1, "Fleet error") {
		t.Fatalf("unexpected Fleet error in overview:\n%s", ov1)
	}
	if !strings.Contains(ov1, "Standby/Off:") || !strings.Contains(ov1, "lin-minipc (win-minipc on)") || !strings.Contains(ov1, "rpi4-hermes (disc)") {
		t.Fatalf("missing compact standby/disc strip:\n%s", ov1)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'o'})
	assertEq(t, m.showOfflineHosts, true)
	ov2 := stripANSI(m.renderFrame(110, 26, false))
	if !strings.Contains(ov2, "standby (win-minipc online)") || !strings.Contains(ov2, "disconnected") {
		t.Fatalf("missing expanded standby/disc rows:\n%s", ov2)
	}

	// `H` on Overview opens Fleet Hosts Settings overlay with multi-boot connectors.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'H'})
	assertEq(t, m.showHosts, true)
	modal := stripANSI(m.renderFrame(110, 24, false))
	if !strings.Contains(modal, "Fleet Hosts Settings") || !strings.Contains(modal, "┌ win-minipc [minipc · 2 OS]") || !strings.Contains(modal, "└ lin-minipc") || !strings.Contains(modal, "[Reconnect]") {
		t.Fatalf("unexpected hosts modal:\n%s", modal)
	}

	// Privacy >= 1 hides raw machine group name, profile names, and config path in Hosts overlay.
	m.privacy = 1
	privModal := stripANSI(m.renderFrame(110, 24, false))
	for _, leak := range []string{"minipc", "win-minipc", "lin-minipc", "rpi4-hermes", "mac-m1-pro", cfgPath} {
		if strings.Contains(privModal, leak) {
			t.Fatalf("privacy leak %q in Hosts overlay:\n%s", leak, privModal)
		}
	}
	if !strings.Contains(privModal, "[multi-boot · 2 OS]") {
		t.Fatalf("expected masked multi-boot badge in privacy modal:\n%s", privModal)
	}
	m.privacy = 0

	// Toggle rpi4-hermes (last row) to reconnect via Enter -> persists to config.toml.
	rows := m.buildHostOverlayRows()
	for i, r := range rows {
		if r.Spec.Name == "rpi4-hermes" {
			m.hostsCursor = i
			break
		}
	}
	_, refresh, _ := m.handleKey(tuiKeyEvent{kind: keyEnter})
	assertEq(t, refresh, true)
	for _, sp := range DiscoverFleetHostSpecs(nil, "") {
		if sp.Name == "rpi4-hermes" {
			assertEq(t, sp.Disconnected, false)
		}
	}

	// Close overlay via Esc; on Quotas tab `H` still toggles hidden quotas while `S` opens Hosts overlay.
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	assertEq(t, m.showHosts, false)
	m.switchTab(tuiTabQuotas)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'H'})
	assertEq(t, m.showHiddenQuotas, true)
	assertEq(t, m.showHosts, false)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'S'})
	assertEq(t, m.showHosts, true)
	m.handleKey(tuiKeyEvent{kind: keyEsc})

	// CLI: agent-top hosts disconnect/reconnect round-trip.
	var buf bytes.Buffer
	origOut := stdout
	stdout = &buf
	defer func() { stdout = origOut }()

	if err := cmdHosts(&Args{}, []string{"disconnect", "rpi4-hermes"}); err != nil {
		t.Fatalf("cmdHosts disconnect failed: %v", err)
	}
	for _, sp := range DiscoverFleetHostSpecs(nil, "") {
		if sp.Name == "rpi4-hermes" {
			assertEq(t, sp.Disconnected, true)
		}
	}
	buf.Reset()
	if err := cmdHosts(&Args{}, nil); err != nil {
		t.Fatalf("cmdHosts list failed: %v", err)
	}
	if !strings.Contains(buf.String(), "┌ lin-minipc") || !strings.Contains(buf.String(), "disconnected") {
		t.Fatalf("unexpected cmdHosts list output:\n%s", buf.String())
	}
}

func TestFleetHostsReviewRegressions(t *testing.T) {
	resetFleetConfigHostsCache()
	resetFleetMachineState()
	resetFleetOfflineBackoff()
	resetFleetHostnameCache()
	resetFleetPeerQuotaMemCache()
	defer resetFleetConfigHostsCache()
	defer resetFleetMachineState()
	defer resetFleetOfflineBackoff()
	defer resetFleetHostnameCache()
	defer resetFleetPeerQuotaMemCache()
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_METER_CONFIG", "")
	t.Setenv("AGENT_QUOTA_CONFIG", "")
	t.Setenv("AGENT_TOP_CONFIG", "")

	origHostFn := fleetHostnameFn
	origPeerQuotasFn := fleetPeerQuotasFn
	defer func() {
		fleetHostnameFn = origHostFn
		fleetPeerQuotasFn = origPeerQuotasFn
	}()
	fleetHostnameFn = func() (string, error) { return "mac-mini-m6", nil }

	// 1. Distinct FQDNs sharing a short name are both preserved (no silent drop).
	fqdnCfg := filepath.Join(t.TempDir(), "fqdn.toml")
	if err := os.WriteFile(fqdnCfg, []byte("[fleet]\nhosts = [\"user@node.prod.example\", \"user@node.dev.example\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, fqdnCfg)
	fqdnSpecs := DiscoverFleetHostSpecs(nil, "")
	assertEq(t, len(fqdnSpecs), 3) // local + both distinct FQDNs
	assertEq(t, fqdnSpecs[1].Target, "user@node.prod.example")
	assertEq(t, fqdnSpecs[2].Target, "user@node.dev.example")

	// 2. Disconnecting a fleet-only IPv4 target writes a valid quoted dotted key.
	ipCfg := filepath.Join(t.TempDir(), "ip.toml")
	if err := os.WriteFile(ipCfg, []byte("[fleet]\nhosts = [\"user@192.0.2.10\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, ipCfg)
	if err := SaveFleetHostDisconnected(ipCfg, FleetHostSpec{Name: "192.0.2.10", Target: "user@192.0.2.10"}, true); err != nil {
		t.Fatalf("SaveFleetHostDisconnected IPv4 failed: %v", err)
	}
	ipSpecs := DiscoverFleetHostSpecs(nil, "")
	assertEq(t, len(ipSpecs), 2)
	assertEq(t, ipSpecs[1].Target, "user@192.0.2.10")
	assertEq(t, ipSpecs[1].Disconnected, true)

	// 3. Legacy top-level `hosts = [...]` migrates cleanly without corrupting TOML.
	legacyCfg := filepath.Join(t.TempDir(), "legacy.toml")
	if err := os.WriteFile(legacyCfg, []byte("hosts = [\"peer-a\", \"peer-b\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, legacyCfg)
	if err := SaveFleetHostDisconnected(legacyCfg, FleetHostSpec{Name: "peer-a", Target: "peer-a"}, true); err != nil {
		t.Fatalf("SaveFleetHostDisconnected legacy array failed: %v", err)
	}
	legacySpecs := DiscoverFleetHostSpecs(nil, "")
	assertEq(t, len(legacySpecs), 3) // local, peer-a (disc), peer-b
	foundA, foundB := false, false
	for _, s := range legacySpecs {
		if s.Target == "peer-a" {
			foundA = true
			assertEq(t, s.Disconnected, true)
		}
		if s.Target == "peer-b" {
			foundB = true
			assertEq(t, s.Disconnected, false)
		}
	}
	assertEq(t, foundA, true)
	assertEq(t, foundB, true)

	// 4. quota_host pointing at a disconnected host or standby sibling is NOT dialed.
	qCfg := filepath.Join(t.TempDir(), "quota.toml")
	qText := `[fleet]
quota_host = "rpi4-hermes"

[hosts]
lin-minipc = { ssh = "mac@lin-minipc.ts.net", machine = "minipc" }
win-minipc = { ssh = "mac@win-minipc.ts.net", machine = "minipc" }
rpi4-hermes = { ssh = "mac@rpi4-hermes.ts.net", disconnected = true }
`
	if err := os.WriteFile(qCfg, []byte(qText), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, qCfg)
	rememberActiveMachineSibling("minipc", "mac@win-minipc.ts.net")
	var quotaDialed []string
	fleetPeerQuotasFn = func(ctx context.Context, peers []string, timeout time.Duration) []fleetHostQuotas {
		quotaDialed = append([]string(nil), peers...)
		return nil
	}
	_ = collectFleetPeerQuotas(nil)
	assertEq(t, len(quotaDialed), 1)
	assertEq(t, quotaDialed[0], "mac@win-minipc.ts.net")

	// 5. FleetCache.Peek does not reuse stale online baseSnap after host disconnect.
	fc := NewFleetCache(DefaultFleetCacheTTL)
	nowSec := int64(1700000000)
	fc.now = func() time.Time { return time.Unix(nowSec, 0) }
	key1, _, sig1, _ := fleetCacheKeyAndHosts(nil, FleetOptions{SinceSec: 7 * 86400, By: "agent"})
	hostsKey1 := fleetHostsBaseKey(sig1, false)
	fc.entries[key1] = fleetCacheEntry{
		snap:      FleetSnapshot{FetchedAt: nowSec, SinceSec: 7 * 86400, By: "agent"},
		fetchedAt: time.Unix(nowSec, 0),
	}
	fc.baseSnaps[hostsKey1] = fleetCacheEntry{
		snap:      FleetSnapshot{FetchedAt: nowSec, SinceSec: 7 * 86400, By: "agent"},
		fetchedAt: time.Unix(nowSec, 0),
	}
	// Disconnect win-minipc externally (like CLI while TUI has fresh rollups).
	if err := SaveFleetHostDisconnected(qCfg, FleetHostSpec{Name: "win-minipc", Target: "mac@win-minipc.ts.net", Machine: "minipc"}, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := fc.Peek(nil, FleetOptions{SinceSec: 7 * 86400, By: "agent"}); ok {
		t.Fatal("expected FleetCache.Peek miss after host disconnected externally")
	}

	// 6. Privacy >= 1 scrubs raw machine name in grouped offline fleetErr AND keeps
	// Hosts overlay statuses/order aligned with handleHostsKey (no `loading…` drift).
	if err := SaveFleetHostDisconnected(qCfg, FleetHostSpec{Name: "win-minipc", Target: "mac@win-minipc.ts.net", Machine: "minipc"}, false); err != nil {
		t.Fatal(err)
	}
	m := newTuiModel(&Args{Privacy: 1}, loadConfig(qCfg))
	m.snap.loadedFleet = true
	m.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{
			{Host: "mac-mini-m6", Profile: "mac-mini-m6", Target: "local", Local: true, Online: true},
			{Host: "mac@lin-minipc.ts.net", Profile: "lin-minipc", Target: "mac@lin-minipc.ts.net", Machine: "minipc", Online: false, Error: "timed out"},
			{Host: "mac@win-minipc.ts.net", Profile: "win-minipc", Target: "mac@win-minipc.ts.net", Machine: "minipc", Online: false, Error: "timed out"},
			{Host: "mac@rpi4-hermes.ts.net", Profile: "rpi4-hermes", Target: "mac@rpi4-hermes.ts.net", Disconnected: true},
		},
	}
	m.projectErrors()
	redSnap, _ := tuiRedactSnapshotWithPeers(m.snap, 1, "agent", m.fleetPeers)
	for _, leak := range []string{"minipc", "lin-minipc", "win-minipc"} {
		if strings.Contains(redSnap.fleetErr, leak) {
			t.Fatalf("privacy leak %q in fleetErr: %q", leak, redSnap.fleetErr)
		}
	}

	// Switch win-minipc online and verify Hosts modal under privacy=1 renders
	// `online` and `standby (...)` (not `loading…`) matching unredacted row order.
	m.snap.fleet.Hosts[2].Online = true
	m.snap.fleet.Hosts[2].Error = ""
	m.snap.fleet.Hosts[1].Standby = true
	m.snap.fleet.Hosts[1].StandbyFor = "win-minipc"
	m.snap.fleet.Hosts[1].Error = ""
	m.openHostsOverlay()
	privFrame := stripANSI(m.renderFrame(110, 24, false))
	if strings.Contains(privFrame, "loading…") {
		t.Fatalf("Hosts overlay showed loading… under privacy=1:\n%s", privFrame)
	}
	if !strings.Contains(privFrame, "standby (") {
		t.Fatalf("Hosts overlay lost standby status under privacy=1:\n%s", privFrame)
	}

	// 7. Explicit --hosts mode disables disconnect toggle with clear notice.
	mExp := newTuiModel(&Args{Hosts: "mac@win-minipc.ts.net"}, loadConfig(qCfg))
	mExp.openHostsOverlay()
	mExp.hostsCursor = 0
	_, refExp, _ := mExp.handleKey(tuiKeyEvent{kind: keyEnter})
	assertEq(t, refExp, false)
	if !strings.Contains(mExp.notice, "--hosts override active") {
		t.Fatalf("expected --hosts override notice, got %q", mExp.notice)
	}
	expFrame := stripANSI(mExp.renderFrame(110, 24, false))
	if !strings.Contains(expFrame, "(--hosts)") {
		t.Fatalf("expected (--hosts) action in overlay:\n%s", expFrame)
	}

	// 8. Multicall argv[0] dispatch, remote script preference, and clickable Standby/Off strip.
	assertEq(t, multicallToolName("/usr/local/bin/agent-meter"), "agent-meter")
	assertEq(t, multicallToolName("/Users/mac/.local/bin/agent-quota"), "agent-quota")
	assertEq(t, multicallToolName("C:\\bin\\agent-top.exe"), "agent-top")
	assertEq(t, multicallToolName("C:\\bin\\AGENT-TOP.EXE"), "agent-top")
	assertEq(t, multicallToolName("agent-quota.EXE"), "agent-quota")
	assertEq(t, multicallToolName("unknown-bin"), "agent-meter")

	remoteScript := buildFleetRemoteScript(7*86400, "agent", "", false)
	if !strings.Contains(remoteScript, "command -v agent-top") || !strings.Contains(remoteScript, "agent-top fleet-export") {
		t.Fatalf("expected buildFleetRemoteScript to prefer agent-top fleet-export: %s", remoteScript)
	}
	if !strings.Contains(fleetPeerQuotaScript, "command -v agent-quota") {
		t.Fatalf("expected fleetPeerQuotaScript to prefer agent-quota: %s", fleetPeerQuotaScript)
	}

	// Overview Fleet strip omits trailing `(1 standby, 1 disc)` since Standby/Off sits below,
	// and clicking Standby/Off toggles expand while clicking `H hosts` opens Hosts Settings.
	mClick := newTuiModel(&Args{}, loadConfig(qCfg))
	mClick.snap.loadedStatus = true
	mClick.snap.loadedFleet = true
	mClick.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{
			{Host: "mac-mini-m6", Profile: "mac-mini-m6", Target: "local", Local: true, Online: true, LatencyMS: 12},
			{Host: "mac@win-minipc.ts.net", Profile: "win-minipc", Target: "mac@win-minipc.ts.net", Machine: "minipc", Online: true, LatencyMS: 48},
			{Host: "mac@lin-minipc.ts.net", Profile: "lin-minipc", Target: "mac@lin-minipc.ts.net", Machine: "minipc", Standby: true, StandbyFor: "win-minipc"},
			{Host: "mac@rpi4-hermes.ts.net", Profile: "rpi4-hermes", Target: "mac@rpi4-hermes.ts.net", Disconnected: true},
		},
	}
	ov := stripANSI(mClick.renderFrame(110, 24, false))
	if strings.Contains(ov, "(1 standby, 1 disc)") {
		t.Fatalf("Overview Fleet strip should omit redundant folded summary:\n%s", ov)
	}
	// Locate the Standby/Off row and click it to toggle expand, then click `H hosts` to open overlay.
	ovLines := strings.Split(ov, "\n")
	standbyRow := -1
	hostsCol := -1
	for i, ln := range ovLines {
		if strings.Contains(ln, "Standby/Off:") {
			standbyRow = i + 1 // 1-based screen row
			if idx := strings.Index(ln, "H hosts"); idx >= 0 {
				hostsCol = len([]rune(ln[:idx])) + 2
			}
			break
		}
	}
	if standbyRow < 0 || hostsCol < 0 {
		t.Fatalf("could not find Standby/Off row in overview:\n%s", ov)
	}
	mClick.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 6, mouseRow: standbyRow})
	assertEq(t, mClick.showOfflineHosts, true)
	mClick.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: hostsCol, mouseRow: standbyRow})
	assertEq(t, mClick.showHosts, true)
	hostsFrame := stripANSI(mClick.renderFrame(110, 24, false))
	if !strings.Contains(hostsFrame, "Latency") || !strings.Contains(hostsFrame, "48ms") {
		t.Fatalf("expected Latency column with 48ms in wide Hosts overlay:\n%s", hostsFrame)
	}
}

func TestCollectRemoteFleetHostPowerShellFallbackAndCache(t *testing.T) {
	resetPowerShellFleetPeers()
	defer resetPowerShellFleetPeers()

	origSSHFn := fleetSSHRunFn
	defer func() { fleetSSHRunFn = origSSHFn }()

	var calls []string
	fleetSSHRunFn = func(ctx context.Context, host string, args ...string) ([]byte, error) {
		script := ""
		if len(args) > 0 {
			script = args[0]
		}
		calls = append(calls, script)
		if strings.HasPrefix(script, "PATH=") {
			return nil, errors.New("At line:1 char:34")
		}
		if strings.HasPrefix(script, "$env:Path") {
			return []byte(`{"status":{"capacity":{"cores":12,"mem":64365678592},"free":{"cores":11,"mem":60000000000}},"usage":{"by":"agent","rows":[],"totals":{}}}`), nil
		}
		return nil, errors.New("unexpected script")
	}

	// Pass 1: POSIX fails with PowerShell ParserError, immediately retries PowerShell and succeeds.
	r1 := collectRemoteFleetHost(context.Background(), "mac@win-minipc.ts.net", FleetOptions{SinceSec: 7 * 86400, By: "agent"}, 1700000000)
	assertEq(t, r1.summary.Online, true)
	assertEq(t, len(calls), 2)
	assertEq(t, strings.HasPrefix(calls[0], "PATH="), true)
	assertEq(t, strings.HasPrefix(calls[1], "$env:Path"), true)

	// Pass 2: remembered as PowerShell peer -> goes straight to PowerShell in 1 call!
	calls = nil
	r2 := collectRemoteFleetHost(context.Background(), "mac@win-minipc.ts.net", FleetOptions{SinceSec: 7 * 86400, By: "agent", AgentFilter: "claude"}, 1700000060)
	assertEq(t, r2.summary.Online, true)
	assertEq(t, len(calls), 1)
	assertEq(t, strings.Contains(calls[0], `'--agent', 'claude'`), true)

	// psQuote safely escapes single quotes.
	assertEq(t, psQuote("a'b"), "'a''b'")
}

func TestFleetOfflineBackoffAndHostsGroupCLI(t *testing.T) {
	resetFleetConfigHostsCache()
	resetFleetMachineState()
	resetFleetOfflineBackoff()
	resetFleetHostnameCache()
	resetFleetPeerQuotaMemCache()
	defer resetFleetConfigHostsCache()
	defer resetFleetMachineState()
	defer resetFleetOfflineBackoff()
	defer resetFleetHostnameCache()
	defer resetFleetPeerQuotaMemCache()
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_METER_CONFIG", "")
	t.Setenv("AGENT_QUOTA_CONFIG", "")
	t.Setenv("AGENT_TOP_CONFIG", "")

	origHostFn := fleetHostnameFn
	origLocalFn := fleetLocalCollectFn
	origSSHFn := fleetSSHRunFn
	origBackoffNow := fleetBackoffNowFn
	origPeerQuotasFn := fleetPeerQuotasFn
	defer func() {
		fleetHostnameFn = origHostFn
		fleetLocalCollectFn = origLocalFn
		fleetSSHRunFn = origSSHFn
		fleetBackoffNowFn = origBackoffNow
		fleetPeerQuotasFn = origPeerQuotasFn
	}()

	fleetHostnameFn = func() (string, error) { return "mac-mini-m6", nil }
	fleetLocalCollectFn = func(ctx context.Context, cfg *ElasticConfig, opts FleetOptions, now int64) fleetHostResult {
		return fleetHostResult{summary: FleetHostSummary{Host: "mac-mini-m6", Local: true, Online: true, FetchedAt: now}}
	}

	// Verify exponential backoff schedule: 30s -> 1m -> 2m -> 4m -> 5m cap.
	assertEq(t, fleetOfflineBackoffDelay(1), 30*time.Second)
	assertEq(t, fleetOfflineBackoffDelay(2), 1*time.Minute)
	assertEq(t, fleetOfflineBackoffDelay(3), 2*time.Minute)
	assertEq(t, fleetOfflineBackoffDelay(4), 4*time.Minute)
	assertEq(t, fleetOfflineBackoffDelay(5), 5*time.Minute)

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgText := `# fleet
[hosts]
mac-m1-pro = { ssh = "mac@mac-m1-pro.ts.net" } # laptop
lin-minipc = { ssh = "mac@lin-minipc.ts.net" }
`
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, cfgPath)

	curTime := time.Unix(1700000000, 0)
	fleetBackoffNowFn = func() time.Time { return curTime }

	var mu sync.Mutex
	dials := map[string]int{}
	laptopUp := false
	fleetSSHRunFn = func(ctx context.Context, host string, args ...string) ([]byte, error) {
		mu.Lock()
		dials[host]++
		up := laptopUp || host == "mac@lin-minipc.ts.net"
		mu.Unlock()
		if !up {
			return nil, errors.New("ssh: Operation timed out")
		}
		return []byte(`{"status":{"capacity":{"cores":8,"mem":17179869184},"free":{"cores":6,"mem":8589934592}},"usage":{"by":"agent","rows":[],"totals":{}}}`), nil
	}

	// Pass 1: laptop fails -> enters 30s backoff.
	_ = CollectFleet(context.Background(), nil, FleetOptions{Now: curTime.Unix()})
	assertEq(t, dials["mac@mac-m1-pro.ts.net"], 1)

	// Pass 2 (10s later): laptop is skipped (0 dials), cached error preserved.
	curTime = curTime.Add(10 * time.Second)
	snap2 := CollectFleet(context.Background(), nil, FleetOptions{Now: curTime.Unix()})
	assertEq(t, dials["mac@mac-m1-pro.ts.net"], 1)
	for _, h := range snap2.Hosts {
		if fleetHostDisplayName(h) == "mac-m1-pro" {
			assertEq(t, h.Online, false)
			assertEq(t, strings.Contains(h.Error, "Operation timed out"), true)
		}
	}

	// collectFleetPeerQuotas also skips the backed-off laptop.
	var quotaPeers []string
	fleetPeerQuotasFn = func(ctx context.Context, peers []string, timeout time.Duration) []fleetHostQuotas {
		quotaPeers = append([]string(nil), peers...)
		return nil
	}
	_ = collectFleetPeerQuotas(nil)
	for _, p := range quotaPeers {
		if strings.Contains(p, "mac-m1-pro") {
			t.Fatalf("expected backed-off laptop to be skipped in quota peer pull: %v", quotaPeers)
		}
	}

	// Explicit --hosts bypasses backoff immediately.
	_ = CollectFleet(context.Background(), nil, FleetOptions{ExplicitHosts: "mac@mac-m1-pro.ts.net", Now: curTime.Unix()})
	assertEq(t, dials["mac@mac-m1-pro.ts.net"], 2)

	// Resetting backoff (like pressing `r` in TUI) wakes the laptop immediately.
	laptopUp = true
	resetFleetOfflineBackoff()
	snap3 := CollectFleet(context.Background(), nil, FleetOptions{Now: curTime.Unix()})
	assertEq(t, dials["mac@mac-m1-pro.ts.net"], 3)
	for _, h := range snap3.Hosts {
		if fleetHostDisplayName(h) == "mac-m1-pro" {
			assertEq(t, h.Online, true)
		}
	}

	// CLI: agent-top hosts group / ungroup persists losslessly while preserving comments.
	var buf bytes.Buffer
	origOut := stdout
	stdout = &buf
	defer func() { stdout = origOut }()

	if err := cmdHosts(&Args{}, []string{"group", "lin-minipc", "minipc"}); err != nil {
		t.Fatalf("cmdHosts group failed: %v", err)
	}
	for _, sp := range DiscoverFleetHostSpecs(nil, "") {
		if sp.Name == "lin-minipc" {
			assertEq(t, sp.Machine, "minipc")
		}
	}
	if err := cmdHosts(&Args{}, []string{"group", "mac-m1-pro", "laptop"}); err != nil {
		t.Fatalf("cmdHosts group mac-m1-pro failed: %v", err)
	}
	raw, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(raw), `mac-m1-pro = { ssh = "mac@mac-m1-pro.ts.net", machine = "laptop" }  # laptop`) {
		t.Fatalf("expected lossless comment preservation on group:\n%s", string(raw))
	}
	if err := cmdHosts(&Args{}, []string{"ungroup", "mac-m1-pro"}); err != nil {
		t.Fatalf("cmdHosts ungroup failed: %v", err)
	}
	for _, sp := range DiscoverFleetHostSpecs(nil, "") {
		if sp.Name == "mac-m1-pro" {
			assertEq(t, sp.Machine, "")
		}
	}

	// Standalone defaultPullFleetPeerQuotas records backoff on failure and clears on success.
	resetFleetOfflineBackoff()
	pullErr := errors.New("ssh: Operation timed out")
	fleetSSHRunFn = func(ctx context.Context, host string, args ...string) ([]byte, error) {
		if pullErr != nil {
			return nil, pullErr
		}
		return []byte(`{"accounts":[]}`), nil
	}
	_ = defaultPullFleetPeerQuotas(context.Background(), []string{"mac@sleepy.ts.net"}, time.Second)
	skip, _ := checkFleetOfflineBackoff("mac@sleepy.ts.net")
	assertEq(t, skip, true)
	pullErr = nil
	_ = defaultPullFleetPeerQuotas(context.Background(), []string{"mac@sleepy.ts.net"}, time.Second)
	skipAfter, _ := checkFleetOfflineBackoff("mac@sleepy.ts.net")
	assertEq(t, skipAfter, false)

	// Preserving explicit `[hosts] local = { machine = "laptop" }` on group/ungroup.
	localCfg := filepath.Join(t.TempDir(), "local-group.toml")
	if err := os.WriteFile(localCfg, []byte("[hosts]\nlocal = { machine = \"laptop\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, localCfg)
	if err := cmdHosts(&Args{}, []string{"ungroup", "local"}); err != nil {
		t.Fatalf("cmdHosts ungroup local failed: %v", err)
	}
	for _, sp := range DiscoverFleetHostSpecs(nil, "") {
		if sp.Local {
			assertEq(t, sp.Machine, "")
		}
	}
	if err := cmdHosts(&Args{}, []string{"group", "local", "workstation"}); err != nil {
		t.Fatalf("cmdHosts group local failed: %v", err)
	}
	localRaw, _ := os.ReadFile(localCfg)
	assertEq(t, strings.Count(string(localRaw), "machine ="), 1)
	assertEq(t, strings.Contains(string(localRaw), `local = { machine = "workstation" }`), true)

	// Long-offline sleeping laptop (>= 5m continuously unreachable) folds quietly
	// into Standby/Off without raising red Fleet error banners when other hosts are online.
	resetFleetOfflineBackoff()
	setConst(t, &ConfigFile, cfgPath)
	laptopUp = false
	curTime = time.Unix(1700010000, 0)
	fleetSSHRunFn = func(ctx context.Context, host string, args ...string) ([]byte, error) {
		if host == "mac@lin-minipc.ts.net" {
			return []byte(`{"status":{"capacity":{"cores":8,"mem":17179869184},"free":{"cores":6,"mem":8589934592}},"usage":{"by":"agent","rows":[],"totals":{}}}`), nil
		}
		return nil, errors.New("ssh: Operation timed out")
	}
	// Failure 1 (t=0): fresh offline -> NOT quiet yet, triggers fleetErr.
	sFresh := CollectFleet(context.Background(), nil, FleetOptions{Now: curTime.Unix()})
	_, freshErr := summarizeFleetErrors(&sFresh)
	if !strings.Contains(freshErr, "mac-m1-pro") {
		t.Fatalf("expected fresh offline error for mac-m1-pro, got %q", freshErr)
	}
	// Advance 6 minutes (> 5m threshold) -> laptop folds into QuietOffline!
	curTime = curTime.Add(6 * time.Minute)
	sQuiet := CollectFleet(context.Background(), nil, FleetOptions{Now: curTime.Unix()})
	var quietFound bool
	for _, h := range sQuiet.Hosts {
		if fleetHostDisplayName(h) == "mac-m1-pro" {
			quietFound = true
			assertEq(t, h.QuietOffline, true)
		}
	}
	assertEq(t, quietFound, true)
	allOffQuiet, quietErr := summarizeFleetErrors(&sQuiet)
	assertEq(t, allOffQuiet, false)
	assertEq(t, quietErr, "")

	mQ := newTuiModel(&Args{}, loadConfig(cfgPath))
	mQ.snap.loadedStatus = true
	mQ.snap.loadedFleet = true
	mQ.snap.fleet = &sQuiet
	mQ.projectErrors()
	assertEq(t, mQ.snap.fleetErr, "")
	ovQ := stripANSI(mQ.renderFrame(110, 24, false))
	if strings.Contains(ovQ, "Fleet error") {
		t.Fatalf("unexpected Fleet error for quiet-offline laptop:\n%s", ovQ)
	}
	if !strings.Contains(ovQ, "Standby/Off:") || !strings.Contains(ovQ, "mac-m1-pro (offline)") {
		t.Fatalf("expected quiet-offline laptop folded into Standby/Off:\n%s", ovQ)
	}
	mQ.openHostsOverlay()
	hostsQ := stripANSI(mQ.renderFrame(110, 24, false))
	if !strings.Contains(hostsQ, "offline (quiet)") {
		t.Fatalf("expected offline (quiet) in Hosts overlay:\n%s", hostsQ)
	}

	// fleetHostCount includes QuietOffline hosts whenever online == 0 (e.g.
	// include_local = false with 1 quiet-offline + 1 newly failed reports 0/2).
	mOutage := newTuiModel(&Args{}, loadConfig(cfgPath))
	mOutage.snap.loadedFleet = true
	mOutage.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{
			{Host: "mac@mac-m1-pro.ts.net", Profile: "mac-m1-pro", Online: false, QuietOffline: true, Error: "timed out"},
			{Host: "mac@lin-minipc.ts.net", Profile: "lin-minipc", Online: false, Error: "timed out"},
		},
	}
	onOut, totOut := mOutage.fleetHostCount()
	assertEq(t, onOut, 0)
	assertEq(t, totOut, 2)
	allOffOut, errOut := summarizeFleetErrors(mOutage.snap.fleet)
	assertEq(t, allOffOut, true)
	if !strings.Contains(errOut, "mac-m1-pro") || !strings.Contains(errOut, "lin-minipc") {
		t.Fatalf("expected full outage summary including quiet host, got %q", errOut)
	}
}
