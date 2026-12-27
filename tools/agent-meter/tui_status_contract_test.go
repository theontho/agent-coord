package meter

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// realStatusReply is a status reply matching agent-coord's JSON wire contract:
// two leases, one holding a named lock, and a request waiting for that lock.
func realStatusReply(t *testing.T) map[string]any {
	t.Helper()
	now := float64(time.Now().Unix())
	raw := map[string]any{
		"capacity": map[string]any{"cores": 12.0, "mem": float64(16 * GiB)},
		"free":     map[string]any{"cores": 10.0, "mem": float64(12 * GiB)},
		"leases": []any{
			map[string]any{
				"id": "L1", "agent": "alpha-worktree", "label": "nightly bench",
				"cores": 1.0, "mem": float64(2 * GiB), "started": now - 60,
				"locks": []any{"studio-vm"},
			},
			map[string]any{
				"id": "L2", "agent": "beta-worktree", "label": "unit tests",
				"cores": 1.0, "mem": float64(2 * GiB), "started": now - 30,
			},
		},
		"queue": []any{
			map[string]any{
				"id": "L3", "agent": "gamma-worktree", "label": "vm smoke",
				"cores": 1.0, "mem": float64(2 * GiB), "asked": now - 10,
				"locks":  []any{"studio-vm"},
				"reason": "studio-vm is held by alpha-worktree (nightly bench)",
			},
		},
		"locks": map[string]any{
			"studio-vm": map[string]any{"agent": "alpha-worktree", "reason": "nightly bench", "since": now - 60},
		},
	}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// realStatusModel shows st on the Jobs tab with the waiting request's drawer
// open, either as this machine's status or as a fleet peer's.
func realStatusModel(t *testing.T, st map[string]any, fleet bool) *tuiModel {
	t.Helper()
	now := time.Now().Unix()
	md := buildFleetAllTabsTestModel(now, fleet)
	if fleet {
		md.snap.fleet.Leases, md.snap.fleet.Queue, md.snap.fleet.Locks = extractHostStatusItems(st, "lin-box-a")
		md.snap.status = nil
	} else {
		md.snap.status = st
		md.snap.loadedStatus = true
	}
	md.tab = tuiTabLeases
	md.detailOpen[tuiTabLeases] = true
	md.cursor[tuiTabLeases] = len(tuiMapSlice(st, "leases")) // requests follow the leases
	md.bumpSnapGen()
	return md
}

func TestJobsDrawerSaysWhyARequestWaits(t *testing.T) {
	t.Parallel()
	st := realStatusReply(t)
	want := str(tuiMapSlice(st, "queue")[0]["reason"])
	if !strings.Contains(want, "studio-vm is held by alpha-worktree") {
		t.Fatalf("coordinator's reason = %q", want)
	}
	for _, fleet := range []bool{false, true} {
		for privacy := 0; privacy <= 2; privacy++ {
			md := realStatusModel(t, st, fleet)
			md.privacy = privacy
			frame := md.renderFrame(150, 60, false)
			tag := fmt.Sprintf("fleet=%v privacy=%d", fleet, privacy)
			if !strings.Contains(frame, "Waiting: ") {
				t.Fatalf("%s: drawer does not say why the request waits:\n%s", tag, frame)
			}
			if privacy == 0 && !strings.Contains(frame, "Waiting: "+want) {
				t.Fatalf("%s: want %q in:\n%s", tag, want, frame)
			}
			if privacy > 0 && (strings.Contains(frame, "alpha-worktree") || strings.Contains(frame, "studio-vm")) {
				t.Fatalf("%s: the reason names an agent or lock:\n%s", tag, frame)
			}
		}
	}
}

// The README names the tabs and Usage groupings in the order the keys use.
func TestReadmeMatchesTuiTabs(t *testing.T) {
	data, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(string(data)), " ")
	want := fmt.Sprintf("`1`–`%d` / `Tab` switch views (`%s`)", tuiTabCount, strings.Join(tuiTabNames[:], "`, `"))
	if !strings.Contains(text, want) {
		t.Errorf("README lacks %q", want)
	}
	if want := "(`" + strings.Join(tuiUsageGroups, "`/`") + "`)"; !strings.Contains(text, want) {
		t.Errorf("README lacks %q", want)
	}
}
