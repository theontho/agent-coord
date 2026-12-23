package meter

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEntrypointsHelpAndVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		fn   func([]string) int
		want string
	}{
		{"agent-meter", RunMeter, "agent-meter"},
		{"agent-quota", RunQuota, "agent-quota"},
		{"agent-top", RunTop, "agent-top"},
	} {
		outBuf, _ := captureOutput(t)
		assertEq(t, tc.fn([]string{"--version"}), 0, tc.name+" --version")
		if !strings.HasPrefix(strings.TrimSpace(outBuf.String()), tc.want+" ") {
			t.Fatalf("%s --version = %q", tc.name, outBuf.String())
		}
		outBuf.Reset()
		assertEq(t, tc.fn([]string{"--help"}), 0, tc.name+" --help")
		if !strings.Contains(outBuf.String(), tc.want) {
			t.Fatalf("%s --help missing %q", tc.name, tc.want)
		}
	}
}

func TestServeUnixJSONRoundTripAndHijackGuard(t *testing.T) {
	if windows {
		t.Skip("Unix socket")
	}
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "meter.sock")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serveUnixJSON(ctx, sock, func(req map[string]any) map[string]any {
			return map[string]any{"ok": true, "echo": str(req["op"])}
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	var conn net.Conn
	var err error
	for time.Now().Before(deadline) {
		conn, err = net.DialTimeout("unix", sock, 200*time.Millisecond)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		cancel()
		t.Fatalf("daemon never listened: %v", err)
	}
	_, _ = conn.Write([]byte(`{"op":"ping"}` + "\n"))
	line, err := bufio.NewReader(conn).ReadString('\n')
	_ = conn.Close()
	if err != nil {
		cancel()
		t.Fatalf("read reply: %v", err)
	}
	var rep map[string]any
	if err := json.Unmarshal([]byte(line), &rep); err != nil || rep["echo"] != "ping" {
		cancel()
		t.Fatalf("unexpected reply: %q (%v)", line, err)
	}

	// Second daemon on same socket must refuse to hijack it.
	if err := serveUnixJSON(ctx, sock, func(map[string]any) map[string]any { return nil }); err == nil || !strings.Contains(err.Error(), "already listening") {
		cancel()
		t.Fatalf("expected hijack guard error, got %v", err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serveUnixJSON exited with %v", err)
	}
}

func TestSplitReviewRegressions(t *testing.T) {
	// 1. quotaSocketPath appends "sock" under AGENT_QUOTA_RUNTIME_DIR.
	t.Setenv("AGENT_QUOTA_SOCK", "")
	t.Setenv("AGENT_QUOTA_RUNTIME_DIR", "/tmp/aq-run")
	assertEq(t, quotaSocketPath(), filepath.Join("/tmp/aq-run", "sock"))

	// 2. Per-tool config resolution isolates agent-meter vs agent-quota configs.
	cfgBase := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgBase)
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_METER_CONFIG", "")
	t.Setenv("AGENT_QUOTA_CONFIG", "")
	meterCfg := filepath.Join(cfgBase, "agent-meter", "config.toml")
	quotaCfg := filepath.Join(cfgBase, "agent-quota", "config.toml")
	_ = os.MkdirAll(filepath.Dir(meterCfg), 0o700)
	_ = os.MkdirAll(filepath.Dir(quotaCfg), 0o700)
	_ = os.WriteFile(meterCfg, []byte(""), 0o600)
	_ = os.WriteFile(quotaCfg, []byte(""), 0o600)
	assertEq(t, configFileFor("agent-meter"), meterCfg)
	assertEq(t, configFileFor("agent-quota"), quotaCfg)

	// 3. AGENT_METER_STATE_DIR does not move coordinator StateFile / HistoryFile.
	coordDir := filepath.Dir(StateFile)
	t.Setenv("AGENT_METER_STATE_DIR", "/tmp/meter-only-state")
	assertEq(t, meterStateDir(), "/tmp/meter-only-state")
	assertEq(t, filepath.Dir(StateFile), coordDir)

	// 4. TUI accepts --bedside-dir and --bedside-compare.
	a, err := parseArgs([]string{"tui", "--bedside-dir", "/tmp/bs", "--bedside-compare"})
	if err != nil || a.BedsideDir != "/tmp/bs" || !a.BedsideCompare {
		t.Fatalf("tui bedside flags: a=%+v err=%v", a, err)
	}

	// 5. jobsFromHistory preserves compact exit code ("x") and telemetry keys.
	recs := jobsFromHistory([]map[string]any{
		{"event": "ended", "id": "L9", "time": 2000.0, "agent": "a", "label": "b", "cores": 2.0, "mem": float64(GiB),
			"wait": 0.0, "run": 10.0, "code": 1.0, "mem_peak": float64(512 * MiB), "energy_wh": 1.25, "cost_usd": 0.001, "currency": "$"},
	})
	assertEq(t, len(recs), 1)
	assertEq(t, fv(recs[0]["x"]), 1.0)
	assertEq(t, fv(recs[0]["mu"]), float64(512*MiB))
	assertEq(t, fv(recs[0]["ew"]), 1.25)

	// 6. alerts dispatches history alert events within --since.
	now := 5000.0
	setConst(t, &nowFn, func() float64 { return now })
	setConst(t, &readHistoryFn, func(since float64, _ string) []map[string]any {
		return []map[string]any{
			{"event": "alert", "time": 4900.0, "kind": alertLongWait, "subject": "L1", "detail": "waited"},
			{"event": "ended", "time": 4950.0, "id": "L1"},
		}
	})
	outBuf, _ := captureOutput(t)
	assertEq(t, run([]string{"alerts", "--since", "1h", "--json"}), 0)
	if !strings.Contains(outBuf.String(), `"event":"alert"`) || strings.Contains(outBuf.String(), `"event":"ended"`) {
		t.Fatalf("unexpected alerts output: %q", outBuf.String())
	}

	// 7. jobs --top truncates newest-first while preserving window totals.
	setConst(t, &readJobsFn, func(float64, string) []map[string]any {
		return []map[string]any{
			{"id": "L1", "t": 4800.0, "ew": 1.0, "cost": 0.01, "cur": "$"},
			{"id": "L2", "t": 4900.0, "ew": 2.0, "cost": 0.02, "cur": "$"},
			{"id": "L3", "t": 4950.0, "ew": 3.0, "cost": 0.03, "cur": "$"},
		}
	})
	outBuf.Reset()
	assertEq(t, run([]string{"jobs", "--since", "1h", "--top", "2", "--json"}), 0)
	var jwrap map[string]any
	if err := json.Unmarshal(outBuf.Bytes(), &jwrap); err != nil {
		t.Fatalf("jobs json: %v (%s)", err, outBuf.String())
	}
	assertEq(t, fv(jwrap["window_jobs_total"]), 3.0)
	assertEq(t, fv(jwrap["window_energy_wh"]), 6.0)
	jlist, _ := jwrap["jobs"].([]any)
	assertEq(t, len(jlist), 2)
	assertEq(t, str(jlist[0].(map[string]any)["id"]), "L3")
}
