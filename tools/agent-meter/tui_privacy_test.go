package meter

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// secretMark starts every planted secret; no aliases or labels contain it.
const secretMark = "zqx"

// Fields the TUI may show at any privacy level. A field that is in neither
// list below gets a secret planted, so a new one has to be redacted or listed
// here before a tab can show it.
var publicFields = wordSet(`Kind Provider State Status Model TopModel Currency CoordCurrency Unit CreditsUnit
	PeriodLabel HumanBytes Agent.AgentStorageEntry By AgentFilter UnpricedModels Event Why Stage Date Day
	usageBy usageAgent usageSince linkedSince linkedAgent jobsSince bedsideSince bedsideAgent PaceText
	Name.QuotaWindow Name.QuotaBreakdown Key.agent Plan.AccountQuota Local
	kind state event currency FS reportBy`)

// Free text is scrubbed of addresses and paths, not replaced.
var freeTextFields = wordSet(`Note Error Summary Text Detail Subject Warnings InboxErr AlertsErr Plan.OrgCreditAccount
	statusErr usageErr linkedErr jobsErr bedsideErr quotaErr orgCreditsErr storageErr fleetErr inboxErr alertsErr
	agentsErr peaksErr reportErr detail subject`)

// Lease IDs are shown at level 1.
var idFields = wordSet(`ID id Lease lease`)

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(s) {
		out[w] = true
	}
	return out
}

type secretPlanter struct {
	level int
	marks map[string]string // original -> secret, so equal names stay equal
}

func (p *secretPlanter) secret(orig string) string {
	s, ok := p.marks[orig]
	if !ok {
		s = fmt.Sprintf("%s%dz", secretMark, len(p.marks)+1)
		p.marks[orig] = s
	}
	return s
}

// plant walks v, whose field is called name in type owner.
func (p *secretPlanter) plant(v reflect.Value, name, owner string) {
	if v.Type() == reflect.TypeOf(time.Time{}) {
		return
	}
	if v.CanAddr() && !v.CanSet() {
		v = reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
	}
	switch v.Kind() {
	case reflect.String:
		qualified := name + "." + owner
		switch {
		case v.Len() == 0 || publicFields[name] || publicFields[qualified]:
		case idFields[name] && p.level < 2:
		case name == "reason" && owner == "map" && strings.HasPrefix(v.String(), "waiting for "), strings.Contains(v.String(), " is held by "):
			// The coordinator's own sentence; see TestJobsDrawerSaysWhyARequestWaits.
		case name == "Source":
			v.SetString("cached@" + p.secret(v.String()))
		case freeTextFields[name] || freeTextFields[qualified]:
			s := p.secret(v.String())
			v.SetString(fmt.Sprintf("mail %s@%s.com or see /Users/%s/x", s, s, s))
		default:
			v.SetString(p.secret(v.String()))
		}
	case reflect.Pointer:
		if !v.IsNil() {
			p.plant(v.Elem(), name, owner)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			p.plant(v.Field(i), f.Name, v.Type().Name())
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			p.plant(v.Index(i), name, owner)
		}
	case reflect.Interface:
		if !v.IsNil() {
			n := reflect.New(v.Elem().Type()).Elem()
			n.Set(v.Elem())
			p.plant(n, name, owner)
			v.Set(n)
		}
	case reflect.Map:
		if v.IsNil() || v.Type().Key().Kind() != reflect.String {
			return
		}
		out := reflect.MakeMap(v.Type())
		for it := v.MapRange(); it.Next(); {
			k := it.Key().String()
			if v.Type().Elem().Kind() != reflect.Interface || name == "locks" {
				if name != "provAnalytics" && name != "ByCurrency" {
					k = p.secret(k)
				}
			}
			e := reflect.New(v.Type().Elem()).Elem()
			e.Set(it.Value())
			p.plant(e, k, "map")
			out.SetMapIndex(reflect.ValueOf(k).Convert(v.Type().Key()), e)
		}
		v.Set(out)
	}
}

func secretTuiModel(t *testing.T, now int64, fleetOn bool, level int) *tuiModel {
	t.Helper()
	md := buildFleetAllTabsTestModel(now, fleetOn)
	if !fleetOn {
		md.snap.status = realStatusReply(t)
	}
	md.snap.status["locks"] = map[string]any{"studio-vm": map[string]any{"agent": "claude-1", "reason": "recording"}}
	md.snap.loadedStatus = true
	md.snap.linked.PRs = []LinkedPR{{Key: "alpha-app#42", Project: "alpha-app", Number: 42, Title: "Add the thing", Agents: []string{"worktree-a"}, LinkedSessions: []string{"sess-mac-1001"}, SessionCount: 1}}
	md.snap.fleet.Linked.PRs = md.snap.linked.PRs
	for i := range md.snap.quotas {
		md.snap.quotas[i].Payable = &QuotaPayable{Summary: "paid by"}
		md.snap.quotas[i].Note = "note"
	}
	md.snap.inboxMessages = []TuiInboxMessage{{ID: 7, Host: "lin-box-a", From: "codex-a", To: "claude-1", Text: "text", Time: float64(now - 60)}}
	md.snap.alerts = []TuiAlertItem{{Kind: "stall", Host: "lin-box-a", Subject: "subject", Detail: "detail", Agent: "codex-a", Lease: "L401", Time: float64(now - 30), Event: "active", Active: true}}
	md.snap.loadedInbox, md.snap.loadedAlerts = true, true
	md.snap.inboxFleet, md.snap.alertsFleet = fleetOn, fleetOn
	md.snap.fleet.InboxMessages, md.snap.fleet.Alerts = md.snap.inboxMessages, md.snap.alerts
	md.snap.fleet.Hosts[2].Error = "unreachable"
	md.snap.orgCreditsErr, md.snap.storageErr = "failed", "failed"
	p := &secretPlanter{level: level, marks: map[string]string{}}
	p.plant(reflect.ValueOf(&md.snap).Elem(), "snap", "tuiModel")
	p.plant(reflect.ValueOf(&md.fleetPeers).Elem(), "fleetPeers", "tuiModel")
	p.plant(reflect.ValueOf(&md.cachedFleetPeers).Elem(), "fleetPeers", "tuiModel")
	md.privacy = level
	md.bumpSnapGen()
	return md
}

// Whatever a data source put into a name, title, path or lock, no tab shows it
// once privacy is on.
func TestPrivacyHidesEveryPlantedName(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	mark := regexp.MustCompile(secretMark + `[0-9]+z`)
	for _, fleetOn := range []bool{false, true} {
		for level := 1; level <= 2; level++ {
			md := secretTuiModel(t, now, fleetOn, level)
			origUsageKeys := make([]string, len(md.snap.usage.Rows))
			for i, r := range md.snap.usage.Rows {
				origUsageKeys[i] = r.Key
			}
			for _, sz := range [][2]int{{150, 120}, {44, 24}} {
				for tab := tuiTab(0); tab < tuiTabCount; tab++ {
					for _, by := range []string{"repo", "host", "pr", "agent"} {
						if by != "agent" && tab != tuiTabUsage {
							continue
						}
						md.tab = tab
						md.detailOpen[tab] = true
						md.groupIdx = tuiUsageGroupIndex(by)
						md.snap.usageBy, md.snap.usage.By = by, by
						if by == "agent" {
							for i := range md.snap.usage.Rows {
								md.snap.usage.Rows[i].Key = []string{"claude", "codex", "grok"}[i]
							}
							md.bumpSnapGen()
						}
						rows := max(1, md.rowCount(tab))
						for row := 0; row < rows; row++ {
							md.cursor[tab] = row
							frame := md.renderFrame(sz[0], sz[1], false)
							if s := mark.FindString(frame); s != "" {
								at := strings.Index(frame, s)
								line := frame[strings.LastIndex(frame[:at], "\n")+1:]
								line, _, _ = strings.Cut(line, "\n")
								t.Errorf("fleet=%v privacy=%d %dx%d %s by %s row %d shows a planted name: %q",
									fleetOn, level, sz[0], sz[1], tuiTabNames[tab], by, row, line)
								break
							}
						}
						if by == "agent" {
							for i := range md.snap.usage.Rows {
								md.snap.usage.Rows[i].Key = origUsageKeys[i]
							}
							md.bumpSnapGen()
						}
					}
				}
			}
		}
	}
}

func TestPrivacyAlertDetailHidesLocksAndHolders(t *testing.T) {
	t.Parallel()
	snap := tuiSnapshot{
		status: map[string]any{"locks": map[string]any{"studio-vm": map[string]any{"agent": "worktree-a", "reason": "x"}}},
		alerts: []TuiAlertItem{{Kind: "long-wait", Subject: "L3", Detail: "waiting 12 min: studio-vm is held by worktree-a; my-studio-vm is free"}},
	}
	red, _ := tuiRedactSnapshotWithPeers(snap, 1, "agent", nil)
	if got := red.alerts[0].Detail; got != "waiting 12 min: lock-1 is held by agent-1; my-studio-vm is free" {
		t.Fatalf("detail = %q", got)
	}
}
