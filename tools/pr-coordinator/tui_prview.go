package prcoord

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	tuiDefaultLogMaxBytes = 256 * 1024
	tuiDefaultLogMaxLines = 2000
)

// tuiLogFile represents one discovered log file for a PR.
type tuiLogFile struct {
	Path    string
	Name    string
	Size    int64
	ModTime time.Time
	Stat    tuiFileStat
}

// tuiLogTail is a bounded tail snapshot of one log file.
type tuiLogTail struct {
	Path       string
	Name       string
	Lines      []string
	TotalBytes int64
	Truncated  bool
	ModTime    time.Time
	Stat       tuiFileStat
	Err        string
}

var reRetryLogRef = regexp.MustCompile(`(?:(?:[A-Za-z]:[/\\])?[^\s,;:'"()]*[/\\])?(retry-[A-Za-z0-9_.\-]+\.log)`)

// tuiRetryLogCandidates extracts candidate retry-*.log paths from notes:
// insideDir for files directly in <dataDir>/logs and outsideDir for absolute
// paths elsewhere inside dataDir (whose creation/removal doesn't update logsDir mtime).
func tuiRetryLogCandidates(dataDir string, notes ...string) (insideDir []string, outsideDir []string) {
	if dataDir == "" {
		return nil, nil
	}
	logsDir := filepath.Join(dataDir, "logs")
	resolvedData := Resolve(dataDir)
	resolvedLogs := Resolve(logsDir)
	seen := map[string]bool{}
	for _, note := range notes {
		if note == "" {
			continue
		}
		for _, m := range reRetryLogRef.FindAllStringSubmatch(note, -1) {
			if len(m) >= 2 && m[1] != "" {
				p := filepath.Clean(filepath.Join(logsDir, m[1]))
				if !seen[p] {
					seen[p] = true
					insideDir = append(insideDir, p)
				}
			}
			if len(m) >= 1 && m[0] != "" {
				cand := filepath.Clean(m[0])
				if filepath.IsAbs(cand) && isRelativeTo(Resolve(cand), resolvedData) {
					if !seen[cand] {
						seen[cand] = true
						if Resolve(filepath.Dir(cand)) == resolvedLogs {
							insideDir = append(insideDir, cand)
						} else {
							outsideDir = append(outsideDir, cand)
						}
					}
				}
			}
		}
	}
	return insideDir, outsideDir
}

// tuiDiscoverPRLogs finds all certification, retry, and stack-merge logs in
// <dataDir>/logs/ associated with prNum, sorted newest-first by mtime.
func tuiDiscoverPRLogs(dataDir string, prNum int, notes ...string) []tuiLogFile {
	logs, _ := tuiDiscoverPRLogsWithErr(dataDir, prNum, notes...)
	return logs
}

// tuiDiscoverPRLogsWithErr discovers PR logs and also returns any non-ErrNotExist
// error encountered while reading <dataDir>/logs/ so callers never disguise a
// permission/IO error as "No log found".
func tuiDiscoverPRLogsWithErr(dataDir string, prNum int, notes ...string) ([]tuiLogFile, string) {
	if dataDir == "" || prNum <= 0 {
		return nil, ""
	}
	logsDir := filepath.Join(dataDir, "logs")
	seen := map[string]bool{}
	var out []tuiLogFile
	var dirErr string

	addPath := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if seen[clean] {
			return
		}
		fi, err := os.Stat(clean)
		if err != nil || fi.IsDir() {
			return
		}
		seen[clean] = true
		out = append(out, tuiLogFile{
			Path:    clean,
			Name:    filepath.Base(clean),
			Size:    fi.Size(),
			ModTime: fi.ModTime(),
			Stat:    tuiFileStatFromInfo(fi),
		})
	}

	// Scan <data>/logs/ for known PR log filename patterns.
	if entries, err := os.ReadDir(logsDir); err == nil {
		pCert := fmt.Sprintf("cert-%d-", prNum)
		pCertPR := fmt.Sprintf("cert-pr-%d-", prNum)
		pStack := fmt.Sprintf("stack-merge-%d-", prNum)
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if (strings.HasPrefix(name, pCert) && strings.HasSuffix(name, ".log")) ||
				(strings.HasPrefix(name, pCertPR) && strings.HasSuffix(name, ".log")) ||
				(strings.HasPrefix(name, pStack) && strings.HasSuffix(name, ".json")) {
				addPath(filepath.Join(logsDir, name))
			}
		}
	} else if fi, serr := os.Stat(logsDir); serr == nil && !fi.IsDir() {
		dirErr = fmt.Sprintf("read %s: not a directory", logsDir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		dirErr = err.Error()
	}

	// Discover retry-*.log files referenced in train.Note / pr.Note.
	insideRetry, outsideRetry := tuiRetryLogCandidates(dataDir, notes...)
	for _, p := range insideRetry {
		addPath(p)
	}
	for _, p := range outsideRetry {
		addPath(p)
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].ModTime.Equal(out[j].ModTime) {
			return out[i].ModTime.After(out[j].ModTime)
		}
		return out[i].Name < out[j].Name
	})
	return out, dirErr
}

// tuiReadLogTail reads at most maxBytes from the end of path and keeps at most
// maxLines lines, staying bounded on arbitrarily large log files.
func tuiReadLogTail(path string, maxBytes int64, maxLines int) tuiLogTail {
	if maxBytes <= 0 {
		maxBytes = tuiDefaultLogMaxBytes
	}
	if maxLines <= 0 {
		maxLines = tuiDefaultLogMaxLines
	}
	tail := tuiLogTail{
		Path: path,
		Name: filepath.Base(path),
	}
	f, err := os.Open(path)
	if err != nil {
		tail.Err = err.Error()
		return tail
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		tail.Err = err.Error()
		return tail
	}
	tail.TotalBytes = fi.Size()
	tail.ModTime = fi.ModTime()
	tail.Stat = tuiFileStatFromInfo(fi)

	var start int64
	if fi.Size() > maxBytes {
		start = fi.Size() - maxBytes
		tail.Truncated = true
	}
	readLen := fi.Size() - start
	if readLen <= 0 {
		return tail
	}
	data := make([]byte, readLen)
	n, err := f.ReadAt(data, start)
	if err != nil && !errors.Is(err, io.EOF) {
		tail.Err = err.Error()
		return tail
	}
	data = data[:n]

	// When we seeked mid-file, discard the partial first line.
	if start > 0 {
		if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
			data = data[nl+1:]
		}
	}

	// Normalize CRLF and bare CR to LF in-place only when CR is present.
	if bytes.IndexByte(data, '\r') >= 0 {
		w := 0
		for i := 0; i < len(data); i++ {
			if data[i] == '\r' {
				if i+1 < len(data) && data[i+1] == '\n' {
					continue
				}
				data[w] = '\n'
				w++
			} else {
				data[w] = data[i]
				w++
			}
		}
		data = data[:w]
	}

	// Match strings.TrimSuffix(raw, "\n").
	if len(data) > 0 && data[len(data)-1] == '\n' {
		data = data[:len(data)-1]
	}
	if len(data) == 0 {
		return tail
	}

	// Reverse-scan newlines so we only slice and sanitize the last maxLines lines.
	nlCount := 0
	for i := len(data) - 1; i >= 0; i-- {
		if data[i] == '\n' {
			nlCount++
			if nlCount == maxLines {
				tail.Truncated = true
				data = data[i+1:]
				nlCount = maxLines - 1
				break
			}
		}
	}

	kept := string(data)
	lines := make([]string, 0, nlCount+1)
	// Strip control characters except tab (expanded to spaces) so raw logs
	// cannot inject terminal escapes or shift line widths.
	for {
		nl := strings.IndexByte(kept, '\n')
		if nl < 0 {
			lines = append(lines, tuiSanitizeLogLine(kept))
			break
		}
		lines = append(lines, tuiSanitizeLogLine(kept[:nl]))
		kept = kept[nl+1:]
	}
	tail.Lines = lines
	return tail
}

func tuiSanitizeLogLine(s string) string {
	if s == "" {
		return ""
	}
	asciiClean := true
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b >= 0x7f {
			asciiClean = false
			break
		}
	}
	if asciiClean {
		return s
	}
	s = stripAllEscapes(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteString("    ")
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			// drop non-printable C0/C1 control characters
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// tuiLoadPRLifecycle lazily loads only the single lcSeries for prNum from
// <dataDir>/lifecycle.json without decoding unrelated PRs or allocating their
// segments/waste slices.
func tuiLoadPRLifecycle(dataDir string, prNum int) *lcSeries {
	if dataDir == "" || prNum <= 0 {
		return nil
	}
	f, err := os.Open(filepath.Join(dataDir, "lifecycle.json"))
	if err != nil {
		return nil
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil
		}
		if key != "prs" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil
			}
			continue
		}
		arrTok, err := dec.Token()
		if err != nil {
			return nil
		}
		if delim, ok := arrTok.(json.Delim); !ok || delim != '[' {
			return nil
		}
		for dec.More() {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return nil
			}
			var hdr struct {
				Number int `json:"number"`
			}
			if json.Unmarshal(raw, &hdr) == nil && hdr.Number == prNum {
				var series lcSeries
				if json.Unmarshal(raw, &series) == nil {
					return &series
				}
				return nil
			}
		}
		return nil
	}
	return nil
}

func tuiFormatBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024.0)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024.0*1024.0))
	}
}

func tuiFormatDurShort(sec int) string {
	if sec < 0 {
		sec = 0
	}
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	if sec < 3600 {
		return fmt.Sprintf("%dm", sec/60)
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}

// RenderFullScreenPRView renders the full-screen PR & Certification Detail +
// Bounded Live Log Tail view. It always returns exactly height lines.
func RenderFullScreenPRView(
	pr tuiPRRow,
	dataDir string,
	logs []tuiLogFile,
	logIdx int,
	tail *tuiLogTail,
	follow bool,
	logScroll *int,
	width, height int,
	pal tuiPalette,
) []string {
	return RenderFullScreenPRViewWithLogErr(pr, dataDir, logs, logIdx, tail, "", follow, logScroll, width, height, pal)
}

// RenderFullScreenPRViewWithLogErr renders the full-screen PR view, surfacing
// any non-ErrNotExist error from reading <dataDir>/logs/ instead of a fake empty state.
func RenderFullScreenPRViewWithLogErr(
	pr tuiPRRow,
	dataDir string,
	logs []tuiLogFile,
	logIdx int,
	tail *tuiLogTail,
	logDirErr string,
	follow bool,
	logScroll *int,
	width, height int,
	pal tuiPalette,
) []string {
	if height <= 0 {
		return nil
	}
	compact := width < 72

	var lines []string

	// ---- Top title & stage strip ----
	stageBadge := tuiStageBadge(pr.Stage, pal)
	headShort := pr.Head
	if len(headShort) > 9 {
		headShort = headShort[:9]
	}
	titleRight := pr.Bucket
	if pr.Priority {
		titleRight = "PRIORITY · " + titleRight
	}
	if pr.Queue != "" {
		titleRight = "QUEUE:" + strings.ToLower(pr.Queue)
	}
	lines = append(lines, tuiSectionRule(fmt.Sprintf("PR #%d · %s", pr.Number, pr.Title), titleRight, width, pal.color))

	// ---- Metadata & Readiness block ----
	var meta1 []string
	meta1 = append(meta1, pal.dim+"Stage:"+pal.reset+" "+stageBadge)
	if pr.Author != "" {
		meta1 = append(meta1, pal.dim+"Author:"+pal.reset+" "+pr.Author)
	}
	if pr.Branch != "" {
		meta1 = append(meta1, pal.dim+"Branch:"+pal.reset+" "+pal.cyan+pr.Branch+pal.reset)
	}
	if headShort != "" {
		meta1 = append(meta1, pal.dim+"Head:"+pal.reset+" "+headShort)
	}
	if pr.Machine != "" {
		meta1 = append(meta1, pal.dim+"Host:"+pal.reset+" "+pr.Machine)
	}
	lines = append(lines, " "+strings.Join(meta1, "  "))

	var meta2 []string
	if pr.Merge != "" {
		mClr := pal.dim
		switch pr.Merge {
		case "CLEAN":
			mClr = pal.green
		case "DIRTY":
			mClr = pal.red
		case "BLOCKED", "BEHIND", "UNSTABLE":
			mClr = pal.yellow
		}
		meta2 = append(meta2, pal.dim+"Merge:"+pal.reset+" "+mClr+pr.Merge+pal.reset)
	}
	if pr.Queue != "" {
		meta2 = append(meta2, pal.dim+"Queue:"+pal.reset+" "+pal.cyan+strings.ToLower(pr.Queue)+pal.reset)
	} else if pr.Auto {
		meta2 = append(meta2, pal.green+"auto-merge:on"+pal.reset)
	}
	if pr.Stack != nil {
		if pr.Stack.Unknown {
			meta2 = append(meta2, pal.yellow+"stack:unknown"+pal.reset)
		} else {
			meta2 = append(meta2, fmt.Sprintf("%sstack #%d (%d/%d)%s", pal.magenta, pr.Stack.Number, pr.Stack.Position, pr.Stack.Size, pal.reset))
		}
	}
	if pr.LaneHolder {
		meta2 = append(meta2, pal.magenta+"holds-lane"+pal.reset)
	}
	if pr.CopilotOnHead || pr.ReviewRounds > 0 || pr.Unresolved > 0 {
		revClr := pal.dim
		if pr.ReviewRounds >= 4 || pr.Unresolved > 0 {
			revClr = pal.yellow
		} else if pr.CopilotOnHead {
			revClr = pal.green
		}
		onHead := "no"
		if pr.CopilotOnHead {
			onHead = "on-head"
		}
		meta2 = append(meta2, fmt.Sprintf("%sReview:%s %s%s · %d rnd · %d open%s",
			pal.dim, pal.reset, revClr, onHead, pr.ReviewRounds, pr.Unresolved, pal.reset))
	}
	if len(meta2) > 0 {
		lines = append(lines, " "+strings.Join(meta2, "  "))
	}

	if len(pr.Labels) > 0 || len(pr.Issues) > 0 {
		var parts []string
		if len(pr.Issues) > 0 {
			iss := make([]string, len(pr.Issues))
			for i, n := range pr.Issues {
				iss[i] = fmt.Sprintf("#%d", n)
			}
			parts = append(parts, pal.dim+"Issues:"+pal.reset+" "+pal.cyan+strings.Join(iss, " ")+pal.reset)
		}
		if len(pr.Labels) > 0 {
			parts = append(parts, pal.dim+"Labels:"+pal.reset+" "+strings.Join(pr.Labels, ", "))
		}
		lines = append(lines, " "+strings.Join(parts, "  "))
	}

	if pr.Train != nil {
		tr := pr.Train
		tLine := fmt.Sprintf(" %sTrain:%s %s", pal.dim, pal.reset, tuiStageBadge(tr.Stage, pal))
		if tr.Worktree != "" && !compact {
			tLine += "  " + pal.dim + "wt:" + pal.reset + " " + tr.Worktree
		}
		if tr.Note != "" {
			tLine += "  " + pal.dim + tr.Note + pal.reset
		}
		lines = append(lines, tLine)
	} else if pr.Note != "" {
		lines = append(lines, " "+pal.dim+"Note:"+pal.reset+" "+pr.Note)
	}

	// Graph waits & conflicts (including conflicting file list).
	if len(pr.WaitsFor) > 0 || len(pr.Blocking) > 0 || len(pr.Conflicts) > 0 {
		var gParts []string
		if len(pr.WaitsFor) > 0 {
			ws := make([]string, len(pr.WaitsFor))
			for i, n := range pr.WaitsFor {
				ws[i] = fmt.Sprintf("#%d", n)
			}
			gParts = append(gParts, pal.red+"Waits for: "+strings.Join(ws, ", ")+pal.reset)
		}
		if len(pr.Blocking) > 0 {
			bs := make([]string, len(pr.Blocking))
			for i, n := range pr.Blocking {
				bs[i] = fmt.Sprintf("#%d", n)
			}
			gParts = append(gParts, pal.yellow+"Blocking: "+strings.Join(bs, ", ")+pal.reset)
		}
		if len(gParts) > 0 {
			lines = append(lines, " "+strings.Join(gParts, "  "))
		}
		maxConf := 2
		if height >= 30 {
			maxConf = 4
		}
		for i, c := range pr.Conflicts {
			if i >= maxConf {
				lines = append(lines, fmt.Sprintf(" %s+%d more conflicts%s", pal.dim, len(pr.Conflicts)-maxConf, pal.reset))
				break
			}
			fileStr := ""
			if len(c.Files) > 0 {
				fileStr = " [" + strings.Join(c.Files, ", ") + "]"
			}
			lines = append(lines, fmt.Sprintf(" %sConflict #%d:%s %s%s%s",
				pal.red, c.Other, pal.reset, truncateRunes(c.OtherTitle, max(12, width/3)), pal.dim, fileStr+pal.reset))
		}
	}

	// ---- Certification & Check Matrix ----
	// Keep enough budget for the log pane below (at least 5 rows when height >= 16).
	minLogRows := 5
	if height < 16 {
		minLogRows = 3
	}
	certBudget := max(0, height-len(lines)-minLogRows)
	if certBudget >= 2 {
		certRight := fmt.Sprintf("%d local · %d certs · %d failing", len(pr.Local), len(pr.Certs), len(pr.Failing))
		lines = append(lines, tuiSectionRule("Certification & Checks", certRight, width, pal.color))
		certBudget--

		var matrix []string
		// Local status contexts (local-ci/*).
		if len(pr.Local) > 0 {
			keys := make([]string, 0, len(pr.Local))
			for k := range pr.Local {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var pills []string
			for _, k := range keys {
				st := pr.Local[k]
				clr := pal.dim
				switch strings.ToUpper(st) {
				case "SUCCESS":
					clr = pal.green
				case "FAILURE", "ERROR":
					clr = pal.red
				case "PENDING":
					clr = pal.yellow
				}
				pills = append(pills, fmt.Sprintf("%s:%s%s%s", k, clr, strings.ToLower(st), pal.reset))
			}
			matrix = append(matrix, " "+pal.dim+"Statuses:"+pal.reset+" "+strings.Join(pills, "  "))
		}

		// state.Certs rows (using precomputed SHAMatch so privacy redaction preserves ✓/≠).
		certRows := pr.CertRows
		if len(certRows) == 0 && len(pr.Certs) > 0 {
			certRows = make([]tuiPRCertRow, len(pr.Certs))
			for i, c := range pr.Certs {
				certRows[i] = tuiPRCertRow{Cert: c, SHAMatch: tuiComputeSHAMatch(c.SHA, pr.Head)}
			}
		}
		for _, cr := range certRows {
			c := cr.Cert
			shaMatch := pal.dim + "-" + pal.reset
			switch cr.SHAMatch {
			case 1:
				shaMatch = pal.green + "✓" + pal.reset
			case -1:
				shaMatch = pal.red + "≠" + pal.reset
			}
			stClr := pal.dim
			switch c.Status {
			case "passed", "ok", "success":
				stClr = pal.green
			case "running", "queued":
				stClr = pal.cyan
			case "failed", "error":
				stClr = pal.red
			}
			cSHA := c.SHA
			if len(cSHA) > 9 {
				cSHA = cSHA[:9]
			}
			if compact {
				matrix = append(matrix, fmt.Sprintf(" %s%-10s%s %s%-8s%s %s %s",
					pal.bold, truncateRunes(c.Target, 10), pal.reset,
					stClr, truncateRunes(c.Status, 8), pal.reset,
					shaMatch, c.Host))
			} else {
				pid := ""
				if !c.PID.IsZero() {
					pid = " pid:" + c.PID.String()
				}
				matrix = append(matrix, fmt.Sprintf(" %-14s %s%-10s%s %s %-9s  host:%-12s %s%s%s",
					truncateRunes(c.Target, 14), stClr, truncateRunes(c.Status, 10), pal.reset,
					shaMatch, cSHA, truncateRunes(c.Host, 12), pal.dim, c.At+pid, pal.reset))
			}
		}

		// Failing hosted checks.
		if len(pr.Failing) > 0 {
			matrix = append(matrix, " "+pal.red+"Failing checks:"+pal.reset+" "+strings.Join(pr.Failing, ", "))
		}

		// Optional lifecycle.json phase durations & waste summary.
		if pr.Lifecycle != nil {
			lc := pr.Lifecycle
			phaseDur := map[string]int{}
			var phaseOrder []string
			for _, seg := range lc.Segments {
				end := seg.Start
				if seg.End != nil {
					end = *seg.End
				}
				if end > seg.Start {
					if _, seen := phaseDur[seg.Phase]; !seen {
						phaseOrder = append(phaseOrder, seg.Phase)
					}
					phaseDur[seg.Phase] += end - seg.Start
				}
			}
			if len(phaseOrder) > 0 || len(lc.Waste) > 0 {
				var parts []string
				for _, ph := range phaseOrder {
					parts = append(parts, fmt.Sprintf("%s:%s", ph, tuiFormatDurShort(phaseDur[ph])))
				}
				if len(lc.Waste) > 0 {
					parts = append(parts, fmt.Sprintf("%swaste:%d%s", pal.yellow, len(lc.Waste), pal.reset))
				}
				matrix = append(matrix, " "+pal.dim+"Lifecycle:"+pal.reset+" "+strings.Join(parts, "  "))
			}
		}

		if len(matrix) == 0 {
			matrix = append(matrix, " "+pal.dim+"No local certification or failing check records for this PR."+pal.reset)
		}
		maxMatrix := min(len(matrix), max(1, certBudget))
		lines = append(lines, matrix[:maxMatrix]...)
	}

	// ---- Bounded Live Log Tail Pane ----
	remH := height - len(lines)
	if remH >= 2 {
		logTitle := "Log Tail"
		logRight := "none"
		if len(logs) > 0 && logIdx >= 0 && logIdx < len(logs) {
			name := logs[logIdx].Name
			if tail != nil && tail.Name != "" {
				name = tail.Name
			}
			if len(logs) > 1 {
				logTitle = fmt.Sprintf("Log [%d/%d] %s", logIdx+1, len(logs), name)
			} else {
				logTitle = "Log: " + name
			}
			var rParts []string
			if follow {
				rParts = append(rParts, "FOLLOW")
			} else {
				rParts = append(rParts, "PAUSED")
			}
			if tail != nil {
				sz := tuiFormatBytes(tail.TotalBytes)
				if tail.Truncated {
					sz = "tail " + sz
				}
				rParts = append(rParts, sz)
			}
			logRight = strings.Join(rParts, " · ")
		}

		bodyRows := remH - 1
		var logBody []string
		switch {
		case len(logs) == 0 && logDirErr != "":
			logRight = "error"
			logBody = append(logBody, fmt.Sprintf(" %sError reading logs dir: %s%s", pal.red, logDirErr, pal.reset))
		case len(logs) == 0 || tail == nil:
			dirDisp := filepath.Join(dataDir, "logs")
			if dataDir == "" {
				dirDisp = "<data>/logs"
			}
			prSuffix := fmt.Sprintf(" for PR #%d", pr.Number)
			maxDir := max(10, width-len(" No log found in ")-len(prSuffix)-1)
			if tuiStringWidth(dirDisp) > maxDir {
				runes := []rune(dirDisp)
				w := 1 // leading '…'
				start := len(runes)
				for start > 0 {
					rw := tuiRuneWidth(runes[start-1])
					if w+rw > maxDir {
						break
					}
					w += rw
					start--
				}
				dirDisp = "…" + string(runes[start:])
			}
			logBody = append(logBody, fmt.Sprintf(" %sNo log found in %s%s%s", pal.dim, dirDisp, prSuffix, pal.reset))
		case tail.Err != "":
			logBody = append(logBody, fmt.Sprintf(" %sError reading log: %s%s", pal.red, tail.Err, pal.reset))
		case len(tail.Lines) == 0:
			logBody = append(logBody, " "+pal.dim+"(log file is empty)"+pal.reset)
		default:
			total := len(tail.Lines)
			maxScroll := max(0, total-bodyRows)
			sc := 0
			if logScroll != nil {
				sc = *logScroll
			}
			if follow {
				sc = maxScroll
			}
			if sc < 0 {
				sc = 0
			} else if sc > maxScroll {
				sc = maxScroll
			}
			if logScroll != nil {
				*logScroll = sc
			}
			if maxScroll > 0 {
				logRight = fmt.Sprintf("%s · ↕ %d-%d/%d", logRight, sc+1, min(total, sc+bodyRows), total)
			} else {
				logRight = fmt.Sprintf("%s · %dL", logRight, total)
			}
			end := min(total, sc+bodyRows)
			for i := sc; i < end; i++ {
				ln := tail.Lines[i]
				low := strings.ToLower(ln)
				clr := ""
				switch {
				case strings.Contains(low, "fail") || strings.Contains(low, "error") || strings.Contains(low, "panic"):
					clr = pal.red
				case strings.Contains(low, "warn"):
					clr = pal.yellow
				case strings.Contains(low, "pass") || strings.Contains(low, "success") || strings.Contains(low, "ok "):
					clr = pal.green
				}
				numPrefix := pal.dim + fmt.Sprintf("%4d ", i+1) + pal.reset
				if compact {
					numPrefix = " "
				}
				if clr != "" {
					logBody = append(logBody, numPrefix+clr+ln+pal.reset)
				} else {
					logBody = append(logBody, numPrefix+ln)
				}
			}
		}

		lines = append(lines, tuiSectionRule(logTitle, logRight, width, pal.color))
		lines = append(lines, logBody...)
	}

	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return lines
}

// Helper to keep slices import used cleanly if needed in future expansions.
var _ = slices.Contains[[]string, string]
var _ = strconv.Itoa
