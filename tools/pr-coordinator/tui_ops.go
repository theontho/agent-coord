package prcoord

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

type tuiOpDoneMsg struct {
	seq        uint64
	projName   string
	opKind     string
	output     string
	err        string
	reload     bool
	openOutput bool
}

type tuiRemoteProbeDoneMsg struct {
	hostKey string
	output  string
	err     string
	agents  map[string]bool
	at      time.Time
}

type tuiRemoteAgentProbe struct {
	Output string
	Err    string
	Agents map[string]bool
	At     time.Time
}

type tuiActionModalKind int

const (
	tuiModalNone tuiActionModalKind = iota
	tuiModalMaintMenu
	tuiModalConfirm
	tuiModalOutput
)

type tuiPendingOp struct {
	kind       string // "wt-clean-dry", "wt-clean-apply", "cancel-stale", "yield-runners", "triage", "graph", "train-add", "train-retry", "train-remove", "toggle-hold", "remote-agent-stop", "agent-env-stop"
	title      string
	summary    string
	args       []string
	hostKey    string
	agentName  string
	needsNet   bool
	applyAfter *tuiPendingOp
}

type tuiActionModal struct {
	open      bool
	kind      tuiActionModalKind
	menuIdx   int
	pending   tuiPendingOp
	output    string
	errMsg    string
	scroll    int
	executing bool
}

var (
	tuiRunPRCoordSubcmdFn = defaultTuiRunPRCoordSubcmd
	tuiToggleHoldFn       = defaultTuiToggleHold
	tuiProbeRemoteEnvFn   = defaultTuiProbeRemoteEnv
)

func defaultTuiRunPRCoordSubcmd(ctx context.Context, proj *Project, subcmdAndArgs ...string) (string, int, error) {
	if proj == nil {
		return "", 1, errors.New("no project configured")
	}
	exe, err := os.Executable()
	if err != nil {
		return "", 1, fmt.Errorf("resolve pr-coord executable: %w", err)
	}
	argv := make([]string, 0, len(subcmdAndArgs)+3)
	argv = append(argv, exe, "--project", proj.Name)
	argv = append(argv, subcmdAndArgs...)
	var outBuf, errBuf bytes.Buffer
	code, runErr := RunCmd(ctx, app.Runner, &Cmd{
		Args:   argv,
		Env:    app.Environ,
		Stdout: &outBuf,
		Stderr: &errBuf,
	})
	combined := strings.TrimSpace(outBuf.String())
	errText := strings.TrimSpace(errBuf.String())
	if errText != "" {
		if combined != "" {
			combined += "\n" + errText
		} else {
			combined = errText
		}
	}
	if runErr != nil {
		return combined, code, runErr
	}
	if code != 0 {
		msg := errText
		if msg == "" {
			msg = fmt.Sprintf("%s exited %d", subcmdAndArgs[0], code)
		}
		return combined, code, errors.New(msg)
	}
	return combined, 0, nil
}

func defaultTuiToggleHold(proj *Project, hold bool, reason string) error {
	if proj == nil {
		return errors.New("no project configured")
	}
	holdPath := filepath.Join(proj.Data, "locks", "hold")
	if !hold {
		err := os.Remove(holdPath)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(holdPath), 0o755); err != nil {
		return err
	}
	body := strings.TrimSpace(reason)
	if body == "" {
		body = "tui hold " + time.Now().UTC().Format(time.RFC3339)
	}
	return state.WriteFileAtomic(holdPath, []byte(body+"\n"))
}

func tuiHostIsWindows(proj *Project, h tuiHostRow) bool {
	if proj != nil {
		if ch, ok := proj.Host(h.Key); ok && ch.Windows {
			return true
		}
	}
	return strings.HasPrefix(strings.ToLower(h.Platform), "windows")
}

func defaultTuiProbeRemoteEnv(ctx context.Context, proj *Project, host tuiHostRow) tuiRemoteAgentProbe {
	res := tuiRemoteAgentProbe{At: time.Now()}
	if proj == nil || host.SSH == "" {
		res.Err = "host has no SSH target"
		return res
	}
	isWin := tuiHostIsWindows(proj, host)
	if isWin && host.RemoteAgents {
		out, _, err := tuiRunPRCoordSubcmdFn(ctx, proj, "remote-agent", host.Key, "--list")
		res.Output = out
		if err != nil {
			res.Err = err.Error()
		}
		return res
	}
	agents := agentProbeHost(host.SSH, isWin)
	res.Agents = agents
	if len(agents) == 0 {
		res.Output = fmt.Sprintf("No running agent processes detected on %s.", host.Display)
	} else {
		names := make([]string, 0, len(agents))
		for k := range agents {
			names = append(names, k)
		}
		sort.Strings(names)
		res.Output = fmt.Sprintf("Live agent session(s) on %s: %s", host.Display, strings.Join(names, ", "))
	}
	return res
}

type tuiMaintMenuEntry struct {
	key   string
	label string
	desc  string
	op    tuiPendingOp
}

func (m *tuiModel) maintMenuEntries() []tuiMaintMenuEntry {
	return []tuiMaintMenuEntry{
		{
			key:   "worktree-clean",
			label: "worktree-clean (dry-run preview first)",
			desc:  "List eligible finished worktrees before removing any",
			op: tuiPendingOp{
				kind:    "wt-clean-dry",
				title:   "Worktree Clean (Dry-Run)",
				summary: "Scan and preview finished managed worktrees (no deletion yet)",
				args:    []string{"worktree-clean"},
				applyAfter: &tuiPendingOp{
					kind:    "wt-clean-apply",
					title:   "Apply Worktree Clean (--apply)",
					summary: "Remove eligible finished worktrees printed in dry-run preview",
					args:    []string{"worktree-clean", "--apply"},
				},
			},
		},
		{
			key:   "cancel-stale",
			label: "cancel-stale",
			desc:  "Cancel superseded or stale GitHub workflow runs",
			op: tuiPendingOp{
				kind:     "cancel-stale",
				title:    "Cancel Stale CI Runs",
				summary:  "Cancel obsolete hosted workflow runs for open PRs",
				args:     []string{"cancel-stale"},
				needsNet: true,
			},
		},
		{
			key:   "yield-runners",
			label: "yield-runners",
			desc:  "Check hosted runner saturation and yield non-priority PRs",
			op: tuiPendingOp{
				kind:     "yield-runners",
				title:    "Yield Hosted Runners",
				summary:  "Sample hosted runner usage and update yield state",
				args:     []string{"yield-runners"},
				needsNet: true,
			},
		},
		{
			key:   "triage",
			label: "triage",
			desc:  "Refresh GitHub open PRs, check statuses, and triage cache",
			op: tuiPendingOp{
				kind:     "triage",
				title:    "Run PR Triage",
				summary:  "Fetch latest open PR metadata & checks into triage.jsonl",
				args:     []string{"triage"},
				needsNet: true,
			},
		},
	}
}

func (m *tuiModel) openMaintenanceMenu() {
	if !m.snap.loadedLocal {
		m.notice = "wait for local state to finish loading"
		return
	}
	m.modal = tuiActionModal{
		open: true,
		kind: tuiModalMaintMenu,
	}
}

func (m *tuiModel) openConfirmOp(op tuiPendingOp) {
	if op.needsNet && m.offline {
		m.notice = "offline mode: " + op.title + " requires network/GitHub"
		return
	}
	m.modal = tuiActionModal{
		open:    true,
		kind:    tuiModalConfirm,
		pending: op,
	}
}

func (m *tuiModel) triggerGraphRefresh() {
	if m.offline {
		m.notice = "offline mode: graph refresh requires git fetch/GitHub"
		return
	}
	m.openConfirmOp(tuiPendingOp{
		kind:     "graph",
		title:    "Recompute PR Dependency Graph",
		summary:  "Run `pr-coord graph` to update conflict and wait edges in state.json",
		args:     []string{"graph"},
		needsNet: true,
	})
}

func (m *tuiModel) triggerTrainAddPR() {
	prNum, _, _ := m.selectedGraphOrTrainPR()
	if prNum == 0 && m.tab == tuiTabPRs {
		prs := m.filteredPRs()
		if len(prs) > 0 {
			prNum = prs[min(m.cursor[tuiTabPRs], len(prs)-1)].Number
		}
	}
	if prNum <= 0 {
		m.notice = "no PR selected to add to merge train"
		return
	}
	m.openConfirmOp(tuiPendingOp{
		kind:     "train-add",
		title:    fmt.Sprintf("Add PR #%d to Merge Train", prNum),
		summary:  fmt.Sprintf("Run `pr-coord train add %d`", prNum),
		args:     []string{"train", "add", strconv.Itoa(prNum)},
		needsNet: true,
	})
}

func (m *tuiModel) triggerTrainRetryPR() {
	prNum, stage, _ := m.selectedGraphOrTrainPR()
	if prNum <= 0 {
		m.notice = "no PR selected to retry on merge train"
		return
	}
	m.openConfirmOp(tuiPendingOp{
		kind:     "train-retry",
		title:    fmt.Sprintf("Retry PR #%d on Merge Train", prNum),
		summary:  fmt.Sprintf("Run `pr-coord train retry %d` (current stage: %s)", prNum, cmp.Or(stage, "unknown")),
		args:     []string{"train", "retry", strconv.Itoa(prNum)},
		needsNet: true,
	})
}

func (m *tuiModel) triggerTrainRemovePR() {
	prNum, stage, _ := m.selectedGraphOrTrainPR()
	if prNum <= 0 {
		m.notice = "no PR selected to remove from merge train"
		return
	}
	m.openConfirmOp(tuiPendingOp{
		kind:    "train-remove",
		title:   fmt.Sprintf("Remove PR #%d from Merge Train", prNum),
		summary: fmt.Sprintf("Run `pr-coord train remove %d` (current stage: %s)", prNum, cmp.Or(stage, "unknown")),
		args:    []string{"train", "remove", strconv.Itoa(prNum)},
	})
}

func (m *tuiModel) triggerToggleHold() {
	if !m.snap.loadedLocal {
		m.notice = "wait for local state to finish loading"
		return
	}
	if m.snap.holdActive {
		m.openConfirmOp(tuiPendingOp{
			kind:    "toggle-hold",
			title:   "Release Landing Hold",
			summary: "Remove locks/hold so the merge train may land ready PRs",
		})
	} else {
		m.openConfirmOp(tuiPendingOp{
			kind:    "toggle-hold",
			title:   "Activate Landing Hold",
			summary: "Create locks/hold to pause all automatic merges",
		})
	}
}

func (m *tuiModel) triggerHostProbe() {
	if m.offline {
		m.notice = "offline mode: remote SSH probe disabled"
		return
	}
	if len(m.snap.hosts) == 0 {
		m.notice = "no host selected"
		return
	}
	h := m.snap.hosts[min(m.cursor[tuiTabHosts], len(m.snap.hosts)-1)]
	if h.SSH == "" {
		m.notice = h.Display + " is local (no SSH target)"
		return
	}
	m.probingHostKey = h.Key
	m.notice = "probing remote agents on " + h.Display + "..."
}

func (m *tuiModel) triggerHostStopAgent() {
	if m.offline {
		m.notice = "offline mode: stopping remote agent requires SSH"
		return
	}
	if len(m.snap.hosts) == 0 {
		m.notice = "no host selected"
		return
	}
	h := m.snap.hosts[min(m.cursor[tuiTabHosts], len(m.snap.hosts)-1)]
	if !h.RemoteAgents && h.SSH == "" {
		m.notice = h.Display + " has no remote agent environment configured"
		return
	}
	if len(h.Agents) > 0 {
		ag := h.Agents[0]
		m.openConfirmOp(tuiPendingOp{
			kind:      "remote-agent-stop",
			title:     fmt.Sprintf("Stop Remote Agent %s on %s", ag.Name, h.Display),
			summary:   fmt.Sprintf("Run `pr-coord remote-agent %s --stop %s`", h.Key, ag.Name),
			args:      []string{"remote-agent", h.Key, "--stop", ag.Name},
			hostKey:   h.Key,
			agentName: ag.Name,
			needsNet:  true,
		})
		return
	}
	m.openConfirmOp(tuiPendingOp{
		kind:     "agent-env-stop",
		title:    fmt.Sprintf("Stop Agent Env on %s", h.Display),
		summary:  fmt.Sprintf("Run `pr-coord agent-env %s --stop`", h.Key),
		args:     []string{"agent-env", h.Key, "--stop"},
		hostKey:  h.Key,
		needsNet: true,
	})
}

func (m *tuiModel) handleActionModalKey(ev tuiKeyEvent) tuiKeyAction {
	var act tuiKeyAction
	if !m.modal.open {
		return act
	}
	if ev.kind == keyEsc {
		m.modal = tuiActionModal{}
		return act
	}
	switch m.modal.kind {
	case tuiModalMaintMenu:
		entries := m.maintMenuEntries()
		switch ev.kind {
		case keyUp:
			if m.modal.menuIdx > 0 {
				m.modal.menuIdx--
			}
		case keyDown:
			if m.modal.menuIdx < len(entries)-1 {
				m.modal.menuIdx++
			}
		case keyEnter:
			e := entries[min(m.modal.menuIdx, len(entries)-1)]
			if e.op.needsNet && m.offline {
				m.modal.errMsg = "offline mode: " + e.label + " requires network/GitHub"
				return act
			}
			m.modal.kind = tuiModalConfirm
			m.modal.pending = e.op
			m.modal.errMsg = ""
			m.modal.output = ""
		case keyChar:
			switch ev.ch {
			case 'j':
				if m.modal.menuIdx < len(entries)-1 {
					m.modal.menuIdx++
				}
			case 'k':
				if m.modal.menuIdx > 0 {
					m.modal.menuIdx--
				}
			case '1', '2', '3', '4':
				idx := int(ev.ch - '1')
				if idx < len(entries) {
					m.modal.menuIdx = idx
					e := entries[idx]
					if e.op.needsNet && m.offline {
						m.modal.errMsg = "offline mode: " + e.label + " requires network/GitHub"
						return act
					}
					m.modal.kind = tuiModalConfirm
					m.modal.pending = e.op
					m.modal.errMsg = ""
					m.modal.output = ""
				}
			case 'M', 'q':
				m.modal = tuiActionModal{}
			}
		}
	case tuiModalConfirm:
		confirm := func() {
			if m.modal.executing {
				return
			}
			if m.modal.pending.needsNet && m.offline {
				m.modal.errMsg = "offline mode enabled"
				return
			}
			m.modal.executing = true
			m.modal.errMsg = ""
			m.pendingOpExec = &m.modal.pending
		}
		switch ev.kind {
		case keyEnter:
			confirm()
		case keyChar:
			switch ev.ch {
			case 'y', 'Y':
				confirm()
			case 'n', 'N', 'q':
				m.modal = tuiActionModal{}
				m.notice = "action cancelled"
			}
		}
	case tuiModalOutput:
		switch ev.kind {
		case keyEnter:
			m.modal = tuiActionModal{}
		case keyUp:
			m.modal.scroll = max(0, m.modal.scroll-1)
		case keyDown:
			m.modal.scroll++
		case keyPgUp:
			m.modal.scroll = max(0, m.modal.scroll-8)
		case keyPgDn:
			m.modal.scroll += 8
		case keyChar:
			switch ev.ch {
			case 'j':
				m.modal.scroll++
			case 'k':
				m.modal.scroll = max(0, m.modal.scroll-1)
			case 'a', 'A':
				if m.modal.pending.applyAfter != nil {
					next := *m.modal.pending.applyAfter
					m.modal.kind = tuiModalConfirm
					m.modal.pending = next
					m.modal.errMsg = ""
					m.modal.scroll = 0
				}
			case 'q', 'M':
				m.modal = tuiActionModal{}
			}
		}
	}
	return act
}

func (m *tuiModel) executePendingOp(ctx context.Context) tuiOpDoneMsg {
	if m.pendingOpExec == nil {
		return tuiOpDoneMsg{}
	}
	op := *m.pendingOpExec
	m.pendingOpExec = nil
	res := tuiOpDoneMsg{
		projName:   m.snap.projectName,
		opKind:     op.kind,
		openOutput: true,
	}
	if op.needsNet && m.offline {
		res.err = "offline mode enabled"
		return res
	}
	switch op.kind {
	case "toggle-hold":
		nextHold := !m.snap.holdActive
		if err := tuiToggleHoldFn(m.proj, nextHold, "tui hold toggle"); err != nil {
			res.err = err.Error()
		} else {
			if nextHold {
				res.output = "Activated locks/hold (landing paused)."
			} else {
				res.output = "Removed locks/hold (landing resumed)."
			}
			res.reload = true
		}
		return res
	default:
		out, _, err := tuiRunPRCoordSubcmdFn(ctx, m.proj, op.args...)
		res.output = out
		if err != nil {
			res.err = err.Error()
		} else {
			res.reload = true
		}
		return res
	}
}

func (m *tuiModel) applyOpResult(res tuiOpDoneMsg) {
	m.modal.executing = false
	if res.err != "" {
		m.modal.open = true
		m.modal.kind = tuiModalOutput
		m.modal.output = res.output
		m.modal.errMsg = res.err
		return
	}
	if m.modal.pending.applyAfter != nil {
		m.modal.open = true
		m.modal.kind = tuiModalOutput
		m.modal.output = cmp.Or(res.output, "(no eligible finished worktrees found)")
		m.modal.errMsg = ""
		m.modal.scroll = 0
		return
	}
	if res.output != "" && (res.opKind == "cancel-stale" || res.opKind == "yield-runners" || res.opKind == "triage" || res.opKind == "wt-clean-apply") {
		m.modal.open = true
		m.modal.kind = tuiModalOutput
		m.modal.output = res.output
		m.modal.errMsg = ""
		m.modal.scroll = 0
	} else {
		m.modal = tuiActionModal{}
		if res.output != "" {
			firstLine := strings.Split(res.output, "\n")[0]
			m.notice = firstLine
		} else {
			m.notice = res.opKind + " complete"
		}
	}
}

func (m *tuiModel) renderActionModal(width, bodyH int, redactor *tuiPrivacyRedactor, pal tuiPalette) ([]string, string) {
	innerW := max(18, width-4)
	redact := func(s string) string {
		if redactor == nil || s == "" {
			return s
		}
		return redactor.redactFreeText(s)
	}

	var title, note string
	var rows []string
	var scrollHint string

	switch m.modal.kind {
	case tuiModalMaintMenu:
		title = "Maintenance & Operator Actions"
		note = "j/k · Enter · Esc"
		if m.offline {
			note = "OFFLINE · " + note
		}
		entries := m.maintMenuEntries()
		for i, e := range entries {
			badge := ""
			if e.op.needsNet && m.offline {
				badge = " [offline]"
			}
			line := fmt.Sprintf(" [%d] %-34s %s%s", i+1, e.label, e.desc, badge)
			if width < 76 {
				line = fmt.Sprintf(" [%d] %s%s", i+1, e.key, badge)
			}
			rows = append(rows, tuiSelectRow(truncateRunes(line, innerW), i == m.modal.menuIdx, pal))
		}
		if m.modal.errMsg != "" {
			rows = append(rows, " "+pal.red+redact(m.modal.errMsg)+pal.reset)
		}
	case tuiModalConfirm:
		title = redact(m.modal.pending.title)
		note = "y/Enter confirm · n/Esc cancel"
		rows = append(rows, " "+pal.bold+"Action:"+pal.reset+" "+redact(m.modal.pending.summary))
		if len(m.modal.pending.args) > 0 {
			rows = append(rows, " "+pal.dim+"Command:"+pal.reset+" pr-coord "+redact(strings.Join(m.modal.pending.args, " ")))
		}
		if m.modal.executing {
			rows = append(rows, " "+pal.yellow+"Executing command..."+pal.reset)
		} else {
			rows = append(rows, " "+pal.yellow+"Confirm execution? [y/Enter] yes · [n/Esc] cancel"+pal.reset)
		}
		if m.modal.errMsg != "" {
			rows = append(rows, " "+pal.red+"Error: "+redact(m.modal.errMsg)+pal.reset)
		}
	case tuiModalOutput:
		title = cmp.Or(redact(m.modal.pending.title), "Action Result")
		note = "Esc/Enter close"
		if m.modal.pending.applyAfter != nil && m.modal.errMsg == "" {
			note = "a:apply cleanup · Esc close"
		}
		if m.modal.errMsg != "" {
			rows = append(rows, " "+pal.red+"Error: "+redact(m.modal.errMsg)+pal.reset)
		}
		text := redact(m.modal.output)
		if text != "" {
			for _, ln := range splitLines(text) {
				rows = append(rows, " "+truncateRunes(ln, innerW-2))
			}
		}
		if m.modal.pending.applyAfter != nil && m.modal.errMsg == "" {
			rows = append(rows, "")
			rows = append(rows, " "+pal.yellow+"Dry-run complete. Press 'a' to confirm `worktree-clean --apply`, or Esc to close."+pal.reset)
		}
	}

	maxBody := max(1, bodyH-2)
	rows, scrollHint = tuiSliceScrollable(rows, &m.modal.scroll, maxBody)
	box := tuiBox(title, note, rows, width, pal)
	return box, scrollHint
}

func (m *tuiModel) renderHostsRemoteEnvLines(hosts []tuiHostRow, innerW int, pal tuiPalette) []string {
	var lines []string
	var remoteHosts []tuiHostRow
	for _, h := range hosts {
		if h.RemoteAgents || tuiHostIsWindows(m.proj, h) || h.SSH != "" {
			remoteHosts = append(remoteHosts, h)
		}
	}
	if len(remoteHosts) == 0 && (m.snap.state == nil || len(m.snap.state.Agents) == 0) {
		return nil
	}
	for _, h := range remoteHosts {
		kind := "posix"
		if tuiHostIsWindows(m.proj, h) {
			kind = "win-ps5.1"
		}
		probeInfo := "idle/unprobed"
		if p, ok := m.snap.remoteProbes[h.Key]; ok {
			if p.Err != "" {
				probeInfo = pal.red + "err: " + truncateRunes(p.Err, max(8, innerW-36)) + pal.reset
			} else if p.Output != "" {
				probeInfo = pal.green + truncateRunes(strings.Split(p.Output, "\n")[0], max(10, innerW-36)) + pal.reset
			}
		}
		lines = append(lines, fmt.Sprintf(" %senv%s   %-12s %-9s agents=%d  %s",
			pal.magenta, pal.reset,
			truncateRunes(h.Display, 12), kind, len(h.Agents), probeInfo))
	}
	return lines
}
