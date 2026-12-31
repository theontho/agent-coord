package prcoord

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

type tuiEfficiencyReportItem struct {
	Week   string
	Report efficiencyReport
}

type tuiReportsOpMsg struct {
	seq      uint64
	projName string
	kind     string // "report" or "azure"
	err      string
	notice   string
}

var (
	tuiRefreshEfficiencyFn = func(ctx context.Context, proj *Project, week string, now time.Time) error {
		if proj == nil {
			return errors.New("no project configured")
		}
		if week == "" {
			week = efficiencyReportWeekOf(int(now.Unix()))
		}
		if err := efficiencyReportPublish(ctx, proj, week, efficiencyReportPublishOpts{Now: int(now.Unix())}); err != nil {
			return err
		}
		_, _, err := tuiRunPRCoordSubcmdFn(ctx, proj, "lifecycle")
		return err
	}
	tuiRefreshAzureBudgetFn = func(ctx context.Context, proj *Project, now time.Time) error {
		if proj == nil {
			return errors.New("no project configured")
		}
		return azureBudgetRefresh(ctx, proj, now.UTC())
	}
)

func tuiLoadEfficiencyReports(dataDir string) ([]tuiEfficiencyReportItem, string) {
	if dataDir == "" {
		return nil, ""
	}
	dir := filepath.Join(dataDir, "efficiency")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ""
		}
		return nil, "efficiency/: " + err.Error()
	}
	var names []string
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		names = append(names, de.Name())
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	out := make([]tuiEfficiencyReportItem, 0, len(names))
	for _, name := range names {
		full := filepath.Join(dir, name)
		var rep efficiencyReport
		if err := state.ReadJSON(full, &rep); err != nil {
			return out, fmt.Sprintf("efficiency/%s: %v", name, err)
		}
		wk := cmp.Or(rep.Week, strings.TrimSuffix(name, ".json"))
		out = append(out, tuiEfficiencyReportItem{Week: wk, Report: rep})
	}
	return out, ""
}

func tuiLoadLifecycleFullAndFlow(dataDir string) (lcSnapshot, *lcFlow, string) {
	var snap lcSnapshot
	if dataDir == "" {
		return snap, nil, ""
	}
	lcPath := filepath.Join(dataDir, "lifecycle.json")
	raw, err := os.ReadFile(lcPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return snap, nil, ""
		}
		return snap, nil, "lifecycle.json: " + err.Error()
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return snap, nil, "lifecycle.json: " + err.Error()
	}
	var cache map[string]*lcRecord
	cachePath := filepath.Join(dataDir, "lifecycle-cache.json")
	if cRaw, cErr := os.ReadFile(cachePath); cErr == nil && len(strings.TrimSpace(string(cRaw))) > 0 {
		if uErr := json.Unmarshal(cRaw, &cache); uErr != nil {
			return snap, nil, "lifecycle-cache.json: " + uErr.Error()
		}
	} else if cErr != nil && !errors.Is(cErr, fs.ErrNotExist) {
		return snap, nil, "lifecycle-cache.json: " + cErr.Error()
	}
	var hist lcHistory
	histPath := filepath.Join(dataDir, "lifecycle-coord-history.json")
	if hRaw, hErr := os.ReadFile(histPath); hErr == nil && len(strings.TrimSpace(string(hRaw))) > 0 {
		if uErr := json.Unmarshal(hRaw, &hist); uErr != nil {
			return snap, nil, "lifecycle-coord-history.json: " + uErr.Error()
		}
	} else if hErr != nil && !errors.Is(hErr, fs.ErrNotExist) {
		return snap, nil, "lifecycle-coord-history.json: " + hErr.Error()
	}
	if len(snap.PRs) == 0 {
		return snap, nil, ""
	}
	flow := lifecycleFlowOverview(&snap, cache, &hist)
	return snap, flow, ""
}

func (m *tuiModel) ensureReportsLifecycleFlow() {
	if m.snap.dataDir == "" || m.snap.lifecycleErr != "" {
		return
	}
	lcPath := filepath.Join(m.snap.dataDir, "lifecycle.json")
	st := tuiStatFile(lcPath)
	if !m.reportsFlowLoaded || st != m.reportsFlowStat {
		if !st.exists {
			m.reportsFlowCache = nil
			m.reportsFlowErr = ""
		} else {
			_, flow, err := tuiLoadLifecycleFullAndFlow(m.snap.dataDir)
			m.reportsFlowCache = flow
			m.reportsFlowErr = err
		}
		m.reportsFlowStat = st
		m.reportsFlowLoaded = true
	}
	m.snap.lifecycleFlow = m.reportsFlowCache
	if m.reportsFlowErr != "" {
		m.snap.lifecycleErr = m.reportsFlowErr
	}
}

func formatEfficiencyNum(v *float64) string {
	if v == nil {
		return "-"
	}
	if *v == float64(int64(*v)) {
		return fmt.Sprintf("%.0f", *v)
	}
	return fmt.Sprintf("%.2f", *v)
}

func formatEfficiencyDelta(v *float64) string {
	if v == nil {
		return "-"
	}
	sign := "+"
	if *v < 0 {
		sign = ""
	}
	if *v == float64(int64(*v)) {
		return fmt.Sprintf("%s%.0f", sign, *v)
	}
	return fmt.Sprintf("%s%.2f", sign, *v)
}

func formatReportSeconds(sec int) string {
	if sec < 0 {
		return "-"
	}
	return tuiFormatAge(int64(sec))
}

func formatLcTimesShort(lt lcTimes) string {
	if lt.N == 0 {
		return "- (-)"
	}
	med := "-"
	if lt.Median != nil {
		med = formatReportSeconds(*lt.Median)
	}
	p90 := "-"
	if lt.P90 != nil {
		p90 = formatReportSeconds(*lt.P90)
	}
	return fmt.Sprintf("%s / %s (n=%d)", med, p90, lt.N)
}

func (m *tuiModel) currentReportWeek() string {
	if len(m.snap.efficiencyReports) > 0 {
		idx := max(0, min(m.reportWeekIdx, len(m.snap.efficiencyReports)-1))
		return m.snap.efficiencyReports[idx].Week
	}
	now := m.snap.now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return efficiencyReportWeekOf(int(now.Unix()))
}

func (m *tuiModel) renderReportsTab(width, bodyH, bodyStartRow int, pal tuiPalette) ([]string, string) {
	if !m.snap.loadedLocal {
		topBox := tuiBox("Lifecycle & Efficiency Report", "loading...", []string{" " + pal.yellow + "Loading retained efficiency & lifecycle reports..." + pal.reset}, width, pal)
		botBox := tuiBox("Azure & Runner Budget", "loading...", []string{" " + pal.yellow + "Loading Azure credit & runner budget..." + pal.reset}, width, pal)
		return append(topBox, botBox...), ""
	}

	innerW := max(16, width-4)
	compact := width < 76

	// Budget box renders at the bottom (35-42% height when room permits).
	budgetLines := m.buildAzureBudgetLines(width, innerW, compact, pal)
	budgetRight := tuiAzureBudgetRightNote(m.snap.azure, m.refreshingBudget)
	budgetBox := tuiBox("Azure & Runner Budget", budgetRight, budgetLines, width, pal)

	remH := max(6, bodyH-len(budgetBox))

	var repTitle, repRight string
	var repRows []string
	var scrollHint string

	if m.reportsMode == 0 {
		// Efficiency Report mode
		reports := m.snap.efficiencyReports
		if len(reports) > 0 {
			if m.reportWeekIdx < 0 {
				m.reportWeekIdx = 0
			}
			if m.reportWeekIdx >= len(reports) {
				m.reportWeekIdx = len(reports) - 1
			}
			item := reports[m.reportWeekIdx]
			repTitle = fmt.Sprintf("Efficiency Report (%s)", item.Week)
			if item.Report.PartialWeek {
				repTitle += " [partial]"
			}
			repRight = fmt.Sprintf("%d/%d wks · v:lifecycle", m.reportWeekIdx+1, len(reports))
			if m.refreshingReport {
				repRight = "refreshing... · " + repRight
			}
			if m.snap.efficiencyErr != "" {
				repRows = append(repRows, " "+pal.red+"Error: "+truncateRunes(m.snap.efficiencyErr, max(10, innerW-10))+pal.reset)
			}
			keys := item.Report.Metrics.Keys
			if len(keys) == 0 {
				for k := range item.Report.Metrics.Rows {
					keys = append(keys, k)
				}
				sort.Strings(keys)
			}
			if len(keys) == 0 {
				repRows = append(repRows, " "+pal.dim+"Report contains no metric rows."+pal.reset)
			} else {
				if compact {
					repRows = append(repRows, fmt.Sprintf(" %s%-18s %7s %7s%s", pal.bold, "METRIC", "VAL", "DELTA", pal.reset))
				} else {
					repRows = append(repRows, fmt.Sprintf(" %s%-44s %8s %8s %8s %8s%s",
						pal.bold, "METRIC", "VALUE", "PREV", "DELTA", "TARGET", pal.reset))
				}
				for _, k := range keys {
					row := item.Report.Metrics.Rows[k]
					label, ok := efficiencyLabel(k)
					if !ok {
						label = k
					}
					if compact {
						repRows = append(repRows, fmt.Sprintf(" %-18s %7s %7s",
							truncateRunes(label, 18), formatEfficiencyNum(row.Value), formatEfficiencyDelta(row.Delta)))
					} else {
						lblW := max(22, min(44, innerW-38))
						repRows = append(repRows, fmt.Sprintf(" %-*s %8s %8s %8s %8s",
							lblW, truncateRunes(label, lblW),
							formatEfficiencyNum(row.Value),
							formatEfficiencyNum(row.Previous),
							formatEfficiencyDelta(row.Delta),
							formatEfficiencyNum(row.TargetMax)))
					}
				}
			}
			for _, note := range item.Report.CoverageNotes {
				repRows = append(repRows, " "+pal.dim+"Note: "+truncateRunes(note, max(10, innerW-8))+pal.reset)
			}
		} else {
			repTitle = "Efficiency Report"
			if m.refreshingReport {
				repRight = "refreshing..."
			} else {
				repRight = "v:lifecycle"
			}
			if m.snap.efficiencyErr != "" {
				repRight = "error"
				repRows = append(repRows, " "+pal.red+"Error reading efficiency reports: "+truncateRunes(m.snap.efficiencyErr, max(10, innerW-34))+pal.reset)
			} else {
				repRight = "0 reports"
				repRows = append(repRows, " "+pal.dim+"No retained weekly efficiency reports in DATA/efficiency/ (R to generate)."+pal.reset)
			}
		}
	} else {
		// Lifecycle Flow mode
		repTitle = "Lifecycle Flow & Phase Timings"
		repRight = "v:efficiency"
		if m.snap.lifecycleErr != "" {
			repRight = "error"
			repRows = append(repRows, " "+pal.red+"Error reading lifecycle data: "+truncateRunes(m.snap.lifecycleErr, max(10, innerW-32))+pal.reset)
		} else if m.snap.lifecycleFlow == nil && len(m.snap.lifecycle.ReviewRounds) == 0 {
			repRight = "empty"
			repRows = append(repRows, " "+pal.dim+"No lifecycle snapshot collected yet (R to refresh)."+pal.reset)
		} else {
			flow := m.snap.lifecycleFlow
			if flow != nil {
				repRight = fmt.Sprintf("%d PR(s) · v:efficiency", len(flow.Rows))
				repRows = append(repRows, fmt.Sprintf(" %sCycle%s full=%s  push=%s  ready=%s",
					pal.bold, pal.reset,
					formatLcTimesShort(flow.Full),
					formatLcTimesShort(flow.PushOnly),
					formatLcTimesShort(flow.Ready)))
				if !compact && len(flow.Loops) > 0 {
					var loopParts []string
					loopKeys := make([]string, 0, len(flow.Loops))
					for k := range flow.Loops {
						loopKeys = append(loopKeys, k)
					}
					sort.Strings(loopKeys)
					for _, k := range loopKeys {
						if flow.Loops[k] > 0 {
							loopParts = append(loopParts, fmt.Sprintf("%s=%d", k, flow.Loops[k]))
						}
					}
					if len(loopParts) > 0 {
						repRows = append(repRows, " "+pal.yellow+"Rework loops:"+pal.reset+" "+strings.Join(loopParts, " · "))
					}
				}
				if compact {
					repRows = append(repRows, fmt.Sprintf(" %s%-9s %7s %7s%s", pal.bold, "STAGE", "MED", "P90", pal.reset))
				} else {
					repRows = append(repRows, fmt.Sprintf(" %s%-14s %4s %10s %10s%s", pal.bold, "STAGE", "N", "MEDIAN", "P90", pal.reset))
				}
				for _, st := range lifecycleFlowStages {
					lt := flow.Stages[st]
					if lt.N == 0 {
						continue
					}
					med, p90 := "-", "-"
					if lt.Median != nil {
						med = formatReportSeconds(*lt.Median)
					}
					if lt.P90 != nil {
						p90 = formatReportSeconds(*lt.P90)
					}
					if compact {
						repRows = append(repRows, fmt.Sprintf(" %-9s %7s %7s", st, med, p90))
					} else {
						repRows = append(repRows, fmt.Sprintf(" %-14s %4d %10s %10s", st, lt.N, med, p90))
					}
				}
				if len(flow.Rows) > 0 && !compact {
					repRows = append(repRows, " "+pal.bold+"Recent PR Flow:"+pal.reset)
					limit := min(8, len(flow.Rows))
					for _, fr := range flow.Rows[:limit] {
						repRows = append(repRows, fmt.Sprintf("  #%-5d %-10s %s",
							fr.Number, truncateRunes(fr.Current, 10),
							truncateRunes(fr.Title, max(12, innerW-20))))
					}
				}
			} else if len(m.snap.lifecycle.ReviewRounds) > 0 {
				repRight = fmt.Sprintf("%d PR rounds · v:efficiency", len(m.snap.lifecycle.ReviewRounds))
				for _, rr := range m.snap.lifecycle.ReviewRounds {
					repRows = append(repRows, fmt.Sprintf(" PR #%-5d  Copilot rounds: %d", rr.PR, rr.Rounds))
				}
			}
		}
		if m.refreshingReport {
			repRight = "refreshing... · " + repRight
		}
	}

	if len(m.reportsLastMsg) > 0 {
		repRows = append(repRows, " "+pal.cyan+"Last refresh: "+truncateRunes(m.reportsLastMsg, max(10, innerW-16))+pal.reset)
	}
	if len(m.reportsLastErr) > 0 {
		repRows = append(repRows, " "+pal.red+"Refresh error: "+truncateRunes(m.reportsLastErr, max(10, innerW-17))+pal.reset)
	}

	listCap := max(1, remH-2)
	repRows, scrollHint = tuiSliceScrollable(repRows, &m.scroll[tuiTabReports], listCap)
	for len(repRows) < listCap && len(budgetBox)+len(repRows)+2 < bodyH {
		repRows = append(repRows, "")
	}
	topBox := tuiBox(repTitle, repRight, repRows, width, pal)
	out := append(topBox, budgetBox...)
	return out, scrollHint
}

func tuiAzureBudgetRightNote(az azureBudgetValue, refreshing bool) string {
	note := cmp.Or(az.Status, "unknown")
	if refreshing {
		note += " · refreshing..."
	}
	return note
}

func (m *tuiModel) buildAzureBudgetLines(width, innerW int, compact bool, pal tuiPalette) []string {
	var lines []string
	az := m.snap.azure
	switch az.Status {
	case "estimated":
		rem := "-"
		if az.RemainingUSD != nil {
			rem = "$" + groupedDecimal(*az.RemainingUSD, 2)
		}
		capStr := ""
		if m.snap.azureCreditUSD > 0 {
			capStr = fmt.Sprintf(" / $%s", groupedDecimal(m.snap.azureCreditUSD, 2))
		}
		if compact {
			lines = append(lines, fmt.Sprintf(" Azure %s (%dd) %.2fx", rem, az.DaysToReset, az.UseItScore))
		} else {
			lines = append(lines, fmt.Sprintf(" %sAzure Credit:%s %s%s remaining · resets %s (%dd) · use-it %.2f×",
				pal.bold, pal.reset, rem, capStr, cmp.Or(az.ResetDate, "-"), az.DaysToReset, az.UseItScore))
		}
	case "disabled":
		lines = append(lines, " "+pal.dim+"Azure Credit: disabled (configure [azure_budget] in config.toml)"+pal.reset)
	case "missing":
		lines = append(lines, " "+pal.yellow+"Azure Credit: no cached budget yet (B to query Azure)"+pal.reset)
	default:
		lines = append(lines, fmt.Sprintf(" %sAzure Credit:%s status=%s (B to refresh)", pal.yellow, pal.reset, cmp.Or(az.Status, "unavailable")))
	}

	if m.snap.state != nil {
		var runTotal, waitTotal float64
		if m.snap.state.Runners != nil {
			for _, v := range m.snap.state.Runners.Running {
				runTotal += v
			}
			for _, v := range m.snap.state.Runners.Waiting {
				waitTotal += v
			}
		}
		if m.snap.runnerLimit > 0 || m.snap.state.Runners != nil || len(m.snap.state.RunnerHistory) > 0 {
			lines = append(lines, fmt.Sprintf(" Runners: %.0fr/%.0fw (limit %.0f) · %d samples",
				runTotal, waitTotal, m.snap.runnerLimit, len(m.snap.state.RunnerHistory)))
		}
		if m.snap.state.Runners != nil && !compact {
			osKeys := make([]string, 0, len(m.snap.state.Runners.Running))
			for k := range m.snap.state.Runners.Running {
				osKeys = append(osKeys, k)
			}
			sort.Strings(osKeys)
			var parts []string
			for _, k := range osKeys {
				r := m.snap.state.Runners.Running[k]
				w := m.snap.state.Runners.Waiting[k]
				parts = append(parts, fmt.Sprintf("%s:%.0fr/%.0fw", k, r, w))
			}
			if len(parts) > 0 {
				lines = append(lines, "  "+pal.cyan+"By OS:"+pal.reset+" "+truncateRunes(strings.Join(parts, "  "), max(12, innerW-9)))
			}
		}
		if len(m.snap.state.RunnerHistory) > 0 && innerW >= 28 {
			hist := m.snap.state.RunnerHistory
			vals := make([]float64, len(hist))
			mx := m.snap.runnerLimit
			for i, pt := range hist {
				vals[i] = pt.Running + pt.Waiting
				if vals[i] > mx {
					mx = vals[i]
				}
			}
			sparkW := min(28, max(10, innerW-20))
			spark := RenderBrailleGraph(vals, tuiNiceTop(max(1.0, mx)), sparkW, 1, tuiGradCPU, pal.color)
			if len(spark) > 0 {
				lines = append(lines, "  "+pal.dim+"History:"+pal.reset+" "+spark[0])
			}
		}
	}
	return lines
}
