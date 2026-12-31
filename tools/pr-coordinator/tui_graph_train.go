package prcoord

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

type tuiGraphRow struct {
	Number    int
	Title     string
	Draft     bool
	Queue     string
	Merge     string
	Holder    bool
	Labels    []string
	Conflicts []GraphConflict
	WaitsFor  []int
	Blocks    []int
	Train     *state.TrainEntry
}

func (m *tuiModel) buildGraphRows() []tuiGraphRow {
	if m.snap.graph == nil {
		return nil
	}
	trainByPR := make(map[int]*state.TrainEntry, len(m.snap.train))
	for i := range m.snap.train {
		tr := m.snap.train[i]
		trainByPR[tr.PR] = &tr
	}
	holderSet := make(map[int]bool, len(m.snap.laneHolders))
	for _, n := range m.snap.laneHolders {
		holderSet[n] = true
	}

	rows := make([]tuiGraphRow, 0, len(m.snap.graph.Nodes))
	idxByNum := make(map[int]int, len(m.snap.graph.Nodes))
	for _, nd := range m.snap.graph.Nodes {
		q := ""
		if nd.Queue != nil {
			q = *nd.Queue
		}
		mg := ""
		if nd.Merge != nil {
			mg = *nd.Merge
		}
		idxByNum[nd.N] = len(rows)
		rows = append(rows, tuiGraphRow{
			Number: nd.N,
			Title:  nd.Title,
			Draft:  nd.Draft,
			Queue:  q,
			Merge:  mg,
			Holder: nd.Holder || holderSet[nd.N],
			Labels: slices.Clone(nd.Labels),
			Train:  trainByPR[nd.N],
		})
	}
	for _, cf := range m.snap.graph.Conflicts {
		if idx, ok := idxByNum[cf.A]; ok {
			rows[idx].Conflicts = append(rows[idx].Conflicts, cf)
		}
		if idx, ok := idxByNum[cf.B]; ok {
			rev := GraphConflict{A: cf.B, B: cf.A, Files: cf.Files}
			rows[idx].Conflicts = append(rows[idx].Conflicts, rev)
		}
	}
	for _, w := range m.snap.graph.Waits {
		if idx, ok := idxByNum[w.From]; ok {
			rows[idx].WaitsFor = append(rows[idx].WaitsFor, w.To)
		}
		if idx, ok := idxByNum[w.To]; ok {
			rows[idx].Blocks = append(rows[idx].Blocks, w.From)
		}
	}
	for i := range rows {
		sort.Ints(rows[i].WaitsFor)
		sort.Ints(rows[i].Blocks)
	}
	return rows
}

func (m *tuiModel) graphTabCount() int {
	if !m.snap.loadedLocal {
		return 0
	}
	if m.graphFocusTrain {
		return len(m.snap.train)
	}
	return len(m.buildGraphRows())
}

func (m *tuiModel) selectedGraphOrTrainPR() (int, string, *state.TrainEntry) {
	if m.graphFocusTrain {
		if len(m.snap.train) == 0 {
			return 0, "", nil
		}
		idx := max(0, min(m.cursor[tuiTabGraph], len(m.snap.train)-1))
		tr := m.snap.train[idx]
		return tr.PR, tr.Stage, &tr
	}
	rows := m.buildGraphRows()
	if len(rows) > 0 {
		idx := max(0, min(m.cursor[tuiTabGraph], len(rows)-1))
		r := rows[idx]
		stage := r.Queue
		if r.Train != nil && r.Train.Stage != "" {
			stage = r.Train.Stage
		}
		return r.Number, stage, r.Train
	}
	if len(m.snap.train) > 0 {
		tr := m.snap.train[0]
		return tr.PR, tr.Stage, &tr
	}
	return 0, "", nil
}

func (m *tuiModel) renderGraphTab(width, bodyH, bodyStartRow int, pal tuiPalette) ([]string, string) {
	if !m.snap.loadedLocal {
		gBox := tuiBox("PR Dependency Graph", "loading...", []string{" " + pal.yellow + "Loading PR dependency graph..." + pal.reset}, width, pal)
		tBox := tuiBox("Merge Train & Landing Controls", "loading...", []string{" " + pal.yellow + "Loading merge train queue..." + pal.reset}, width, pal)
		return append(gBox, tBox...), ""
	}

	innerW := max(16, width-4)
	compact := width < 76
	rows := m.buildGraphRows()

	// Build bottom Merge Train box first so we know remaining height for Graph + Detail.
	trainLines := m.buildMergeTrainLines(innerW, compact, pal)
	trainRight := fmt.Sprintf("%d queued", len(m.snap.train))
	if m.snap.holdActive {
		trainRight = "HOLD · " + trainRight
	}
	if m.graphFocusTrain {
		trainRight = "[TRAIN FOCUS] " + trainRight
	}
	if m.snap.trainErr != "" {
		trainRight = "error"
	}
	trainBox := tuiBox("Merge Train & Landing Controls", trainRight, trainLines, width, pal)

	remH := max(5, bodyH-len(trainBox))
	showDetail := !m.graphFocusTrain && len(rows) > 0 && ((m.detailOpen[tuiTabGraph] && remH >= 9) || remH >= 15)
	detailH := 0
	if showDetail {
		detailH = min(8, max(5, remH/3))
	}
	graphBoxH := max(4, remH-detailH)

	var gLines []string
	var scrollHint string
	gRight := "0 nodes"
	if m.snap.graph != nil {
		gRight = fmt.Sprintf("%d PRs · %d edges · %d conf",
			len(rows), len(m.snap.graph.Waits), len(m.snap.graph.Conflicts))
		if m.snap.graph.At != "" && !compact {
			gRight += " · " + tuiAgeFromString(m.snap.graph.At, m.snap.now)
		}
	}
	if m.refreshingGraph {
		gRight = "refreshing... · " + gRight
	}

	if m.snap.graphErr != "" {
		gRight = "error"
		gLines = append(gLines, " "+pal.red+"Error decoding state.graph: "+truncateRunes(m.snap.graphErr, max(10, innerW-30))+pal.reset)
	} else if m.snap.stateErr != "" && len(rows) == 0 {
		gRight = "error"
		gLines = append(gLines, " "+pal.red+"Error loading state.json: "+truncateRunes(m.snap.stateErr, max(10, innerW-30))+pal.reset)
	} else if len(rows) == 0 {
		gLines = append(gLines, " "+pal.dim+"No dependency graph nodes computed yet (u to run graph)."+pal.reset)
	} else {
		visRows := max(1, graphBoxH-3)
		if !m.graphFocusTrain {
			m.clampScroll(tuiTabGraph, len(rows), visRows)
		}
		start := 0
		if !m.graphFocusTrain {
			start = m.scroll[tuiTabGraph]
		}
		end := min(len(rows), start+visRows)
		if !m.graphFocusTrain {
			m.layout.setList(tuiTabGraph, bodyStartRow+2, start, end-start)
			if len(rows) > visRows {
				scrollHint = fmt.Sprintf("↕ %d-%d/%d", start+1, end, len(rows))
			}
		}
		if compact {
			gLines = append(gLines, fmt.Sprintf(" %s%-5s %-6s %-14s %s%s", pal.bold, "PR", "ROLE", "DEPS", "TITLE", pal.reset))
		} else {
			gLines = append(gLines, fmt.Sprintf(" %s%-6s %-8s %-12s %-20s %s%s", pal.bold, "PR", "STAGE", "MERGE/Q", "EDGES", "TITLE", pal.reset))
		}
		for i := start; i < end; i++ {
			r := rows[i]
			selected := !m.graphFocusTrain && i == m.cursor[tuiTabGraph]
			edgeStr := formatGraphEdges(r)
			role := cmp.Or(r.Queue, "-")
			if r.Holder {
				role = "●lane"
			} else if r.Draft {
				role = "draft"
			}
			var line string
			if compact {
				titleW := max(6, innerW-30)
				line = fmt.Sprintf(" #%-4d %-6s %-14s %s",
					r.Number, truncateRunes(role, 6), truncateRunes(edgeStr, 14), truncateRunes(r.Title, titleW))
			} else {
				titleW := max(10, innerW-52)
				st := "-"
				if r.Train != nil {
					st = r.Train.Stage
				} else if r.Merge != "" {
					st = r.Merge
				}
				line = fmt.Sprintf(" #%-5d %-8s %-12s %-20s %s",
					r.Number,
					truncateRunes(role, 8),
					truncateRunes(st, 12),
					truncateRunes(edgeStr, 20),
					truncateRunes(r.Title, titleW))
			}
			gLines = append(gLines, tuiSelectRow(line, selected, pal))
		}
	}
	if scrollHint != "" {
		gRight = scrollHint + " · " + gRight
	}
	for len(gLines) < max(1, graphBoxH-2) {
		gLines = append(gLines, "")
	}
	out := tuiBox("PR Dependency Graph", gRight, gLines, width, pal)

	if detailH > 0 && len(rows) > 0 {
		sel := rows[min(m.cursor[tuiTabGraph], len(rows)-1)]
		var dLines []string
		dLines = append(dLines, fmt.Sprintf(" %s#%d%s %s", pal.bold, sel.Number, pal.reset, truncateRunes(sel.Title, max(12, innerW-12))))
		if len(sel.Labels) > 0 {
			dLines = append(dLines, " "+pal.dim+"Labels:"+pal.reset+" "+strings.Join(sel.Labels, ", "))
		}
		if len(sel.WaitsFor) > 0 || len(sel.Blocks) > 0 {
			dLines = append(dLines, fmt.Sprintf(" %sEdges:%s waits=%s  blocks=%s",
				pal.cyan, pal.reset, formatIntRefs(sel.WaitsFor), formatIntRefs(sel.Blocks)))
		}
		for _, cf := range sel.Conflicts {
			dLines = append(dLines, fmt.Sprintf(" %s⚡ Conflict #%d:%s %s",
				pal.red, cf.B, pal.reset, truncateRunes(strings.Join(cf.Files, ", "), max(10, innerW-20))))
		}
		if sel.Train != nil {
			dLines = append(dLines, fmt.Sprintf(" %sTrain:%s stage=%s head=%s %s",
				pal.yellow, pal.reset, cmp.Or(sel.Train.Stage, "queued"),
				truncateRunes(sel.Train.Head, 8), sel.Train.Note))
		}
		maxD := max(1, detailH-2)
		if len(dLines) > maxD {
			dLines = dLines[:maxD]
		}
		out = append(out, tuiBox(fmt.Sprintf("Node Details (#%d)", sel.Number), cmp.Or(sel.Queue, "open"), dLines, width, pal)...)
	}

	out = append(out, trainBox...)
	return out, scrollHint
}

func (m *tuiModel) buildMergeTrainLines(innerW int, compact bool, pal tuiPalette) []string {
	var lines []string
	holdState := pal.green + "UNHELD" + pal.reset
	if m.snap.holdActive {
		holdState = pal.red + pal.bold + "HOLD ACTIVE (locks/hold)" + pal.reset
	}
	yieldStr := ""
	if m.snap.yieldActive {
		yieldStr = "  " + pal.yellow + "YIELD ACTIVE" + pal.reset
	}
	lanes := "-"
	if len(m.snap.laneHolders) > 0 {
		lanes = formatIntRefs(m.snap.laneHolders)
	}
	if compact {
		lines = append(lines, fmt.Sprintf(" %s  lanes:%s", holdState, lanes))
	} else {
		lines = append(lines, fmt.Sprintf(" Status: %s%s  lanes=%s  (v:focus a:add T:retry x:rm H:hold u:graph)",
			holdState, yieldStr, lanes))
	}
	if m.snap.trainErr != "" {
		lines = append(lines, " "+pal.red+"Error train.json: "+truncateRunes(m.snap.trainErr, max(10, innerW-20))+pal.reset)
	}
	if m.snap.locksErr != "" {
		lines = append(lines, " "+pal.red+"Error locks: "+truncateRunes(m.snap.locksErr, max(10, innerW-15))+pal.reset)
	}
	if len(m.snap.train) == 0 {
		if m.snap.trainErr == "" && m.snap.stateErr == "" && m.snap.locksErr == "" {
			lines = append(lines, " "+pal.dim+"Merge train is empty (select a PR node and press 'a' to add)."+pal.reset)
		} else if m.snap.stateErr != "" && m.snap.trainErr == "" {
			lines = append(lines, " "+pal.red+"Error loading state.json: "+truncateRunes(m.snap.stateErr, max(10, innerW-25))+pal.reset)
		}
		return lines
	}
	limit := min(6, len(m.snap.train))
	for i := 0; i < limit; i++ {
		tr := m.snap.train[i]
		sel := m.graphFocusTrain && i == m.cursor[tuiTabGraph]
		head := tr.Head
		if len(head) > 8 {
			head = head[:8]
		}
		var row string
		if compact {
			row = fmt.Sprintf(" #%-4d %-7s %s", tr.PR, truncateRunes(cmp.Or(tr.Stage, "queued"), 7),
				truncateRunes(tr.Note, max(6, innerW-16)))
		} else {
			row = fmt.Sprintf(" #%-5d %-9s %-8s %-20s %s",
				tr.PR,
				truncateRunes(cmp.Or(tr.Stage, "queued"), 9),
				cmp.Or(head, "-"),
				truncateRunes(cmp.Or(tr.Note, tr.Added), 20),
				truncateRunes(tr.Worktree, max(8, innerW-49)))
		}
		lines = append(lines, tuiSelectRow(row, sel, pal))
	}
	if len(m.snap.train) > limit {
		lines = append(lines, fmt.Sprintf(" %s... %d more train entries%s", pal.dim, len(m.snap.train)-limit, pal.reset))
	}
	return lines
}

func formatGraphEdges(r tuiGraphRow) string {
	var parts []string
	if len(r.WaitsFor) > 0 {
		parts = append(parts, "▶"+formatIntRefs(r.WaitsFor))
	}
	if len(r.Blocks) > 0 {
		parts = append(parts, "◀"+formatIntRefs(r.Blocks))
	}
	if len(r.Conflicts) > 0 {
		nums := make([]int, 0, len(r.Conflicts))
		for _, c := range r.Conflicts {
			nums = append(nums, c.B)
		}
		parts = append(parts, "⚡"+formatIntRefs(nums))
	}
	if len(parts) == 0 {
		return "independent"
	}
	return strings.Join(parts, " ")
}

func formatIntRefs(nums []int) string {
	if len(nums) == 0 {
		return "-"
	}
	s := make([]string, len(nums))
	for i, n := range nums {
		s[i] = "#" + strconv.Itoa(n)
	}
	return strings.Join(s, ",")
}
