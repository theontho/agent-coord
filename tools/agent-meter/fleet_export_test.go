//go:build !windows

package meter

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakePeer puts an "ssh" on PATH that runs the remote command here, in a home
// directory whose agent-coord is the shell script given.
func fakePeer(t *testing.T, agentCoord string) (calls func() []string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	log := filepath.Join(root, "calls")
	write := func(path, text string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "bin", "ssh"), `for cmd; do :; done
HOME=`+sshQuote(home)+` exec /bin/sh -c "$cmd"
`)
	write(filepath.Join(home, ".local", "bin", "agent-coord"), `echo "$*" >>`+sshQuote(log)+"\n"+agentCoord)
	t.Setenv("PATH", filepath.Join(root, "bin")+":/usr/bin:/bin")
	setConst(t, &fleetSSHRunFn, defaultFleetSSHRun)
	resetFleetPeerQuotaMemCache()
	t.Cleanup(resetFleetPeerQuotaMemCache)
	return func() []string {
		data, _ := os.ReadFile(log)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

// oldAgentCoord answers like a version without fleet-export.
const oldAgentCoord = `case "$1 $*" in
fleet-export*) echo "agent-coord: error: invalid choice" >&2; exit 2 ;;
status*) echo '{"capacity":{"cores":8,"mem":1},"free":{"cores":4,"mem":1},"leases":[{"id":"L1","agent":"w"}]}' ;;
inbox*) echo '{"messages":[{"id":1,"text":"hi","from":"w","to":"all","time":1797221000}]}' ;;
alerts*) echo '{"event":"alert","kind":"stall","time":1797221000}'; echo '{"event":"alert","kind":"idle","time":1797221001}' ;;
quota*) echo '{"accounts":[{"provider":"claude","name":"claude","account":"a@x","status":"ok","source":"live","fetched_at":1797221000,"windows":[{"name":"5h"}]}]}' ;;
credits*) echo '{"accounts":[]}' ;;
*--rollup*) exit 2 ;;
*--sessions*--limit*) exit 2 ;;
*--sessions*) echo '{"sessions":[{"kind":"claude","session":"s1"}]}' ;;
"usage usage"*) SLOW; echo '{"by":"agent","rows":[{"key":"claude","input":7,"total":7,"turns":1}],"totals":{"key":"total","input":7,"total":7,"turns":1}}' ;;
jobs*) echo '[]' ;;
esac
`

func collectFakePeer(timeout time.Duration) FleetSnapshot {
	return CollectFleet(context.Background(), nil, FleetOptions{ExplicitHosts: "peer-box", Timeout: timeout, Now: 1797222000})
}

func TestFleetReadsPeerWithoutFleetExport(t *testing.T) {
	calls := fakePeer(t, strings.Replace(oldAgentCoord, "SLOW", ":", 1))
	snap := collectFakePeer(20 * time.Second)
	h := snap.Hosts[0]
	if !h.Online || h.Error != "" || h.LeasesCount != 1 || snap.Usage.Totals.Total != 7 || len(snap.Alerts) != 2 ||
		len(snap.InboxMessages) != 1 || len(snap.Linked.Sessions) != 1 || len(snap.Quotas) != 1 || len(snap.Daily) == 0 {
		t.Fatalf("old peer: %d alerts, %d messages, %d sessions, %d quotas, %d days, host %+v\ncalls: %q", len(snap.Alerts),
			len(snap.InboxMessages), len(snap.Linked.Sessions), len(snap.Quotas), len(snap.Daily), h, calls())
	}
}

func TestFleetAsksPeerOnce(t *testing.T) {
	calls := fakePeer(t, `echo '{"status":{"leases":[{"id":"L1"}]},"usage":{"totals":{"total":9},"rows":[{"key":"claude","input":9,"total":9}]}}'`)
	snap := collectFakePeer(20 * time.Second)
	if h := snap.Hosts[0]; !h.Online || h.LeasesCount != 1 || snap.Usage.Totals.Total != 9 {
		t.Fatalf("snapshot: %+v", snap)
	}
	if got := calls(); len(got) != 1 || got[0] != "fleet-export --since 7d --by agent" {
		t.Fatalf("calls = %q, want one fleet-export", got)
	}
}

// A peer too slow with one report still shows what it sent before it.
func TestFleetKeepsWhatASlowPeerSent(t *testing.T) {
	fakePeer(t, strings.Replace(oldAgentCoord, "SLOW", "sleep 0.55", 1))
	start := time.Now()
	snap := collectFakePeer(450 * time.Millisecond)
	if took := time.Since(start); took >= 2*time.Second {
		t.Errorf("took %v with a timeout of 450ms", took)
	}
	h := snap.Hosts[0]
	if !h.Online || h.LeasesCount != 1 || len(snap.Quotas) != 1 || len(snap.InboxMessages) != 1 {
		t.Fatalf("snapshot: %+v", snap)
	}
	if allOffline, msg := summarizeFleetErrors(&snap); allOffline || !strings.Contains(msg, "peer-box: partial data") {
		t.Fatalf("errors = %v %q, want the partial answer named", allOffline, msg)
	}
}

// A host that ignores its deadline does not hold up the others.
func TestFleetDoesNotWaitForStuckLocalScan(t *testing.T) {
	setConst(t, &fleetStragglerGrace, 10*time.Millisecond)
	setConst(t, &fleetSSHRunFn, func(context.Context, string, ...string) ([]byte, error) {
		return []byte(`{"status":{"leases":[{"id":"L1"}]}}`), nil
	})
	release := make(chan struct{})
	defer close(release)
	setConst(t, &fleetLocalCollectFn, func(context.Context, *ElasticConfig, FleetOptions, int64) fleetHostResult {
		<-release
		return fleetHostResult{}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	snap := CollectFleet(ctx, nil, FleetOptions{Hosts: []string{"local", "peer-box"}, Now: 1797222000})
	if len(snap.Hosts) != 2 || snap.Hosts[0].Online || snap.Hosts[0].Error != "timed out" || !snap.Hosts[1].Online {
		t.Fatalf("hosts = %+v", snap.Hosts)
	}
}

func TestCompleteSections(t *testing.T) {
	t.Parallel()
	const whole = `{"status":{"a":[1,2]},"inbox":null,"usage":{"by":"x"}}`
	want := map[int]string{}
	for i := 0; i <= len(whole); i++ {
		switch {
		case i == len(whole):
			want[i] = whole
		case i >= strings.Index(whole, `,"inbox"`) && i < strings.Index(whole, `,"usage"`):
			want[i] = `{"status":{"a":[1,2]}}`
		}
	}
	for i, w := range want {
		got := string(completeSections([]byte(whole[:i])))
		if got != w && got != `{"status":{"a":[1,2]},"inbox":null}` {
			t.Errorf("cut at %d: %s, want %s", i, got, w)
		}
	}
	if got := completeSections([]byte(`{"status":{"a":`)); got != nil {
		t.Errorf("nothing complete, got %s", got)
	}
}

// fleet-export prints the members the collector reads, each in the form of its
// own subcommand.
func TestFleetExportMatchesCollector(t *testing.T) {
	now := float64(time.Now().Unix())
	setConst(t, &callFn, func(req map[string]any, _ string, _ float64, _ bool) (map[string]any, error) {
		switch str(req["op"]) {
		case "status":
			return map[string]any{
				"capacity": map[string]any{"cores": 8.0, "mem": float64(16 * GiB)},
				"free":     map[string]any{"cores": 7.0, "mem": float64(14 * GiB)},
				"leases": []any{
					map[string]any{"id": "L1", "agent": "alpha", "label": "job", "cores": 1.0, "mem": float64(2 * GiB), "started": now - 10},
				},
				"queue":  []any{},
				"alerts": []any{},
			}, nil
		case "inbox":
			return map[string]any{
				"messages": []any{
					map[string]any{"id": 1.0, "time": now, "from": "alpha", "to": "all", "text": "hello"},
				},
				"read": map[string]any{},
			}, nil
		case "usage":
			return map[string]any{"error": "not here"}, nil
		default:
			return map[string]any{}, nil
		}
	})
	t.Setenv("HOME", t.TempDir())
	for _, since := range []string{"7d", "2h"} {
		var buf bytes.Buffer
		old := stdout
		stdout = &buf
		code := run([]string{"fleet-export", "--since", since, "--agent", "claude"})
		stdout = old
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		p, err := parseFleetRemotePayload(buf.Bytes())
		if err != nil || p.partial {
			t.Fatalf("since %s: %v\n%s", since, err, buf.String())
		}
		for name, raw := range map[string]json.RawMessage{"inbox": p.Inbox, "alerts": p.Alerts, "quotas": p.Quotas,
			"credits": p.Credits, "jobs": p.Jobs, "linked": p.Linked} {
			if len(raw) == 0 || string(raw) == "null" {
				t.Errorf("since %s: no %s in %s", since, name, buf.String())
			}
		}
		if p.Rollup == nil || p.Rollup.Version != usageRollupVersion || p.Usage == nil {
			t.Errorf("since %s: rollup %v, usage %v", since, p.Rollup, p.Usage)
		}
		if len(tuiMapSlice(p.Status, "leases")) != 1 {
			t.Errorf("status = %v", p.Status)
		}
		if msgs, errText := parseFleetInboxJSONWithErr(p.Inbox, "h"); errText != "" || len(msgs) != 1 {
			t.Errorf("inbox = %v %q", msgs, errText)
		}
	}
}

func TestFleetSSHSharesOneConnection(t *testing.T) {
	args := strings.Join(fleetSSHArgs("h", "x"), " ")
	for _, want := range []string{"ControlMaster=auto", "ControlPersist=60", "ServerAliveInterval=5", "ServerAliveCountMax=2"} {
		if !strings.Contains(args, want) {
			t.Errorf("ssh args %q lack %s", args, want)
		}
	}
	setConst(t, &StateFile, "/nonexistent/"+strings.Repeat("d", 100)+"/state.json")
	fallbackArgs := strings.Join(fleetSSHShareArgs(), " ")
	for _, want := range []string{"ControlMaster=auto", "ControlPersist=60", "ServerAliveInterval=5", "ServerAliveCountMax=2", "ControlPath=/tmp/ac-ssh-"} {
		if !strings.Contains(fallbackArgs, want) {
			t.Errorf("long StateFile fallback ssh args %q lack %s", fallbackArgs, want)
		}
	}
}
