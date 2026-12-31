package meter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ---------------------------------------------------------------- Coordinator Parity Types

// TuiPortBlock represents one sticky or lease-bound TCP port block from agent-coord.
type TuiPortBlock struct {
	Host  string  `json:"host,omitempty"`
	Base  int     `json:"base"`
	Count int     `json:"count"`
	Agent string  `json:"agent"`
	Lease string  `json:"lease,omitempty"`
	Cwd   string  `json:"cwd,omitempty"`
	Since float64 `json:"since,omitempty"`
}

// TuiDiskSlot represents one pre-provisioned quota slot in a disk pool.
type TuiDiskSlot struct {
	Name   string  `json:"name"`
	Path   string  `json:"path,omitempty"`
	Size   int64   `json:"size"`
	State  string  `json:"state"`
	Lease  string  `json:"lease,omitempty"`
	Agent  string  `json:"agent,omitempty"`
	Since  float64 `json:"since,omitempty"`
	KeptAt float64 `json:"kept_at,omitempty"`
}

// TuiDiskPool summarizes a host's disk pool and its slot reservations.
type TuiDiskPool struct {
	Host          string        `json:"host,omitempty"`
	FS            string        `json:"fs,omitempty"`
	Path          string        `json:"path,omitempty"`
	Mount         string        `json:"mount,omitempty"`
	Dataset       string        `json:"dataset,omitempty"`
	Owner         string        `json:"owner,omitempty"`
	Slots         []TuiDiskSlot `json:"slots,omitempty"`
	FreeBytes     int64         `json:"free_bytes,omitempty"`
	ReservedBytes int64         `json:"reserved_bytes,omitempty"`
}

// TuiDiskMount summarizes per-mount free and reserved space from status["disks"].
type TuiDiskMount struct {
	Host     string `json:"host,omitempty"`
	Mount    string `json:"mount"`
	Free     int64  `json:"free"`
	Reserved int64  `json:"reserved"`
	Device   string `json:"device,omitempty"`
}

// TuiCgroupSummary captures Linux delegation and agents.slice RAM ceiling telemetry.
type TuiCgroupSummary struct {
	Host             string
	CgroupPath       string
	Controllers      []string
	CPUSetDelegated  bool
	CPUSetCPUs       string
	IODelegated      bool
	SliceMemCurrent  int64
	SliceMemMax      int64
	SliceMemReadable bool
}

// TuiRegisteredAgent represents one registered coding-agent CLI from `op: agents`.
type TuiRegisteredAgent struct {
	Host       string  `json:"host,omitempty"`
	Name       string  `json:"name"`
	CLI        string  `json:"cli,omitempty"`
	PID        int     `json:"pid,omitempty"`
	Cwd        string  `json:"cwd,omitempty"`
	LastSeen   float64 `json:"last_seen,omitempty"`
	InSlice    *bool   `json:"in_slice,omitempty"`
	Cgroup     string  `json:"cgroup,omitempty"`
	SliceKnown bool    `json:"slice_known,omitempty"`
}

// TuiSizingPeak holds learned per-label peak sizing statistics (`history --peaks`).
type TuiSizingPeak struct {
	Label        string  `json:"label"`
	Runs         int     `json:"runs"`
	OK           int     `json:"ok"`
	MemSamples   int     `json:"mem_samples"`
	OOMBumps     int     `json:"oom_bumps"`
	MemPeakMax   int64   `json:"mem_peak_max"`
	MemPeakLast  int64   `json:"mem_peak_last"`
	SuggestMem   int64   `json:"suggest_mem"`
	CoresPeakMax float64 `json:"cores_peak_max"`
	SuggestCores float64 `json:"suggest_cores"`
	LastTime     float64 `json:"last_time"`
}

// TuiReportGroup holds one grouped efficiency row (`report --by ...`).
type TuiReportGroup struct {
	Group        string  `json:"group"`
	Jobs         int     `json:"jobs"`
	WaitAvgS     float64 `json:"wait_avg_s"`
	RunAvgS      float64 `json:"run_avg_s"`
	CoresReqAvg  float64 `json:"cores_req_avg"`
	CoresUsedAvg float64 `json:"cores_used_avg"`
	MemReqAvg    int64   `json:"mem_req_avg"`
	MemPeakP95   int64   `json:"mem_peak_p95"`
	OOMKills     int     `json:"oom_kills"`
	Failed       int     `json:"failed"`
	Efficiency   float64 `json:"efficiency"`
	SuggestCores float64 `json:"suggest_cores"`
	SuggestMem   int64   `json:"suggest_mem"`
	EnergyWh     float64 `json:"energy_wh_total"`
	CostTotal    float64 `json:"cost_total"`
	Currency     string  `json:"currency,omitempty"`
}

// TuiWhyRule is one admission rule returned by `why` or `check --explain`.
type TuiWhyRule struct {
	Rule    string   `json:"rule"`
	OK      bool     `json:"ok"`
	Detail  string   `json:"detail"`
	Holders []string `json:"holders,omitempty"`
}

// TuiWhyResult holds `agent-coord why --json` diagnostics for a queued/held lease.
type TuiWhyResult struct {
	Host           string       `json:"host,omitempty"`
	ID             string       `json:"id"`
	State          string       `json:"state"`
	Agent          string       `json:"agent"`
	Label          string       `json:"label"`
	Position       int          `json:"position"`
	StartsNow      bool         `json:"starts_now"`
	ExpectedStart  float64      `json:"expected_start,omitempty"`
	ExpectedSource string       `json:"expected_source,omitempty"`
	Blocking       []string     `json:"blocking,omitempty"`
	Suggestions    []string     `json:"suggestions,omitempty"`
	Rules          []TuiWhyRule `json:"rules,omitempty"`
}

// TuiCheckResult holds `agent-coord check --explain --json` output.
type TuiCheckResult struct {
	Host        string       `json:"host,omitempty"`
	OK          bool         `json:"ok"`
	Reason      string       `json:"reason,omitempty"`
	Queue       int          `json:"queue"`
	Cores       float64      `json:"cores,omitempty"`
	FreeCores   float64      `json:"free_cores,omitempty"`
	FreeMem     int64        `json:"free_mem,omitempty"`
	Warning     string       `json:"warning,omitempty"`
	Blocking    []string     `json:"blocking,omitempty"`
	Suggestions []string     `json:"suggestions,omitempty"`
	Rules       []TuiWhyRule `json:"rules,omitempty"`
}

type tuiCoordConfirmAction struct {
	kind     string // "release", "unlock", "demote", "disk-pool-release"
	host     string
	target   string // lease ID, lock name, or slot name
	agent    string
	label    string
	reason   string
	headroom float64
}

type tuiCoordConfirmModal struct {
	open     bool
	pickLock bool // when unlocking with multiple locks, select which lock first
	lockIdx  int
	locks    []map[string]any
	action   tuiCoordConfirmAction
	errMsg   string
}

type tuiCoordWhyModal struct {
	open    bool
	loading bool
	host    string
	leaseID string
	result  *TuiWhyResult
	errMsg  string
	scroll  int
}

type tuiCoordCheckModal struct {
	open      bool
	field     int // 0=cores, 1=mem, 2=label, 3=locks, 4=exclusive, 5=host(fleet)
	cores     string
	mem       string
	label     string
	locks     string
	exclusive bool
	host      string
	loading   bool
	result    *TuiCheckResult
	errMsg    string
	scroll    int
}

type tuiCoordPeaksModal struct {
	open   bool
	mode   int // 0=peaks, 1=report
	byIdx  int // 0=label, 1=as, 2=repo
	scroll int
}

var tuiReportByChoices = []string{"label", "as", "repo"}

// ---------------------------------------------------------------- Injectable Data & Action Hooks

var (
	tuiFetchAgentsFn = defaultTuiFetchAgents
	tuiFetchPeaksFn  = defaultTuiFetchPeaks
	tuiFetchReportFn = defaultTuiFetchReport
	tuiCoordWhyFn    = defaultTuiCoordWhy
	tuiCoordCheckFn  = defaultTuiCoordCheck
	tuiCoordActionFn = defaultTuiCoordAction
)

func defaultTuiFetchAgents() ([]TuiRegisteredAgent, string) {
	rep, err := callFn(map[string]any{"op": "agents"}, "", 0)
	if err != nil {
		return nil, err.Error()
	}
	if errStr := str(rep["error"]); errStr != "" {
		return nil, errStr
	}
	agents := parseAgentsFromStatusList(tuiMapSlice(rep, "agents"), "")
	for i := range agents {
		if agents[i].PID > 0 {
			if in, cg, sup := pidInAgentsSlice(agents[i].PID); sup {
				v := in
				agents[i].InSlice = &v
				agents[i].Cgroup = cg
				agents[i].SliceKnown = true
			}
		}
	}
	return agents, ""
}

func parseAgentsFromStatusList(raw []map[string]any, hostLabel string) []TuiRegisteredAgent {
	if len(raw) == 0 {
		return nil
	}
	out := make([]TuiRegisteredAgent, 0, len(raw))
	for _, a := range raw {
		ag := TuiRegisteredAgent{
			Host:     firstNonEmpty(shortFleetHost(str(a["host"])), hostLabel),
			Name:     str(a["name"]),
			CLI:      str(a["cli"]),
			PID:      int(fv(a["pid"])),
			Cwd:      str(a["cwd"]),
			LastSeen: fv(a["last_seen"]),
			Cgroup:   str(a["cgroup"]),
		}
		if v, ok := a["in_slice"].(bool); ok {
			b := v
			ag.InSlice = &b
			ag.SliceKnown = true
		}
		if ag.Name != "" {
			out = append(out, ag)
		}
	}
	return out
}

func defaultTuiFetchPeaks() ([]TuiSizingPeak, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "agent-coord", "history", "--peaks", "--json").Output()
	if err == nil && len(out) > 0 {
		var raw map[string]TuiSizingPeak
		if json.Unmarshal(out, &raw) == nil {
			list := make([]TuiSizingPeak, 0, len(raw))
			for lbl, p := range raw {
				p.Label = lbl
				list = append(list, p)
			}
			sortSizingPeaks(list)
			return list, ""
		}
	}
	// In-process fallback from local job records when agent-coord CLI is unavailable.
	records := readJobs(0, "")
	if len(records) == 0 {
		return nil, ""
	}
	type agg struct {
		p          TuiSizingPeak
		memPeakSum int64
	}
	byLabel := map[string]*agg{}
	for _, r := range records {
		lbl := str(r["lb"])
		if lbl == "" {
			continue
		}
		a := byLabel[lbl]
		if a == nil {
			a = &agg{p: TuiSizingPeak{Label: lbl}}
			byLabel[lbl] = a
		}
		a.p.Runs++
		code := int(fv(r["exit"]))
		if code == 0 && !truthy(r["oom"]) {
			a.p.OK++
		}
		if truthy(r["oom"]) {
			a.p.OOMBumps++
		}
		if t := fv(r["t"]); t > a.p.LastTime {
			a.p.LastTime = t
		}
		if mp := int64(fv(r["mp"])); mp > 0 {
			a.p.MemSamples++
			a.p.MemPeakLast = mp
			if mp > a.p.MemPeakMax {
				a.p.MemPeakMax = mp
			}
			a.memPeakSum += mp
		}
		if cp := fv(r["cp"]); cp > a.p.CoresPeakMax {
			a.p.CoresPeakMax = cp
		}
	}
	list := make([]TuiSizingPeak, 0, len(byLabel))
	for _, a := range byLabel {
		if a.p.MemPeakMax > 0 {
			a.p.SuggestMem = int64(float64(a.p.MemPeakMax) * 1.15)
		}
		if a.p.CoresPeakMax > 0 {
			a.p.SuggestCores = a.p.CoresPeakMax
		}
		list = append(list, a.p)
	}
	sortSizingPeaks(list)
	return list, ""
}

func sortSizingPeaks(list []TuiSizingPeak) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].Runs != list[j].Runs {
			return list[i].Runs > list[j].Runs
		}
		if list[i].LastTime != list[j].LastTime {
			return list[i].LastTime > list[j].LastTime
		}
		return list[i].Label < list[j].Label
	})
}

func defaultTuiFetchReport(days int, by string) ([]TuiReportGroup, string) {
	if days <= 0 {
		days = 7
	}
	if by == "" {
		by = "label"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "agent-coord", "report", "--days", strconv.Itoa(days), "--by", by, "--json").Output()
	if err == nil && len(out) > 0 {
		var rep struct {
			Groups []TuiReportGroup `json:"groups"`
		}
		if json.Unmarshal(out, &rep) == nil {
			return rep.Groups, ""
		}
	}
	cutoff := nowFn() - float64(days)*86400
	records := readJobs(cutoff, "")
	if len(records) == 0 {
		return nil, ""
	}
	type acc struct {
		g         TuiReportGroup
		waitSum   float64
		runSum    float64
		cReqSum   float64
		cUsedSum  float64
		mReqSum   int64
		effSum    float64
		effCount  int
		memPeaks  []int64
		corePeaks []float64
	}
	groups := map[string]*acc{}
	for _, r := range records {
		var key string
		switch by {
		case "as":
			key = firstNonEmpty(str(r["as"]), "unknown")
		case "repo":
			key = firstNonEmpty(str(r["repo"]), "unknown")
		default:
			key = firstNonEmpty(str(r["lb"]), "unlabeled")
		}
		a := groups[key]
		if a == nil {
			a = &acc{g: TuiReportGroup{Group: key}}
			groups[key] = a
		}
		a.g.Jobs++
		a.waitSum += fv(r["w"])
		a.runSum += fv(r["r"])
		cReq := fv(r["c"])
		a.cReqSum += cReq
		mReq := int64(fv(r["m"]))
		a.mReqSum += mReq
		if ca := fv(r["ca"]); ca > 0 {
			a.cUsedSum += ca
		} else if cp := fv(r["cp"]); cp > 0 {
			a.cUsedSum += cp
		}
		if cp := fv(r["cp"]); cp > 0 {
			a.corePeaks = append(a.corePeaks, cp)
		}
		if mp := int64(fv(r["mp"])); mp > 0 {
			a.memPeaks = append(a.memPeaks, mp)
			if mReq > 0 {
				a.effSum += float64(mp) / float64(mReq)
				a.effCount++
			}
		}
		if truthy(r["oom"]) || int(fv(r["oom_kill"])) > 0 {
			a.g.OOMKills++
		}
		if int(fv(r["exit"])) != 0 {
			a.g.Failed++
		}
		if wh := fv(r["ew"]); wh > 0 {
			a.g.EnergyWh += wh
		}
		if usd := fv(r["ec"]); usd > 0 {
			a.g.CostTotal += usd
			if cur := str(r["cur"]); cur != "" {
				a.g.Currency = cur
			} else if a.g.Currency == "" {
				a.g.Currency = "$"
			}
		}
	}
	list := make([]TuiReportGroup, 0, len(groups))
	for _, a := range groups {
		n := float64(a.g.Jobs)
		a.g.WaitAvgS = a.waitSum / n
		a.g.RunAvgS = a.runSum / n
		a.g.CoresReqAvg = a.cReqSum / n
		a.g.CoresUsedAvg = a.cUsedSum / n
		a.g.MemReqAvg = a.mReqSum / int64(a.g.Jobs)
		if a.effCount > 0 {
			a.g.Efficiency = (a.effSum / float64(a.effCount)) * 100
		}
		if len(a.memPeaks) > 0 {
			sort.Slice(a.memPeaks, func(i, j int) bool { return a.memPeaks[i] < a.memPeaks[j] })
			idx := (len(a.memPeaks) - 1) * 95 / 100
			a.g.MemPeakP95 = a.memPeaks[idx]
			a.g.SuggestMem = int64(float64(a.g.MemPeakP95) * 1.15)
		}
		if len(a.corePeaks) > 0 {
			sort.Float64s(a.corePeaks)
			idx := (len(a.corePeaks) - 1) * 90 / 100
			a.g.SuggestCores = a.corePeaks[idx]
		}
		list = append(list, a.g)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Jobs != list[j].Jobs {
			return list[i].Jobs > list[j].Jobs
		}
		return list[i].Group < list[j].Group
	})
	return list, ""
}

func runRemoteCoordCmd(host string, args []string) ([]byte, error) {
	if strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\r\n") {
		return nil, errors.New("invalid remote host target")
	}
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, "agent-coord")
	for _, a := range args {
		parts = append(parts, sshQuote(a))
	}
	posixScript := `PATH="$HOME/.local/bin:$PATH"; ` + strings.Join(parts, " ")
	psScript := encodePowerShellCommand(psRunCommandScript(
		[]string{"agent-coord"},
		args,
		"agent-coord not found",
	))
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return runFleetPeerScript(ctx, host, posixScript, psScript)
}

func parseWhyResultMap(raw map[string]any, host string) (*TuiWhyResult, error) {
	if raw == nil {
		return nil, errors.New("empty response")
	}
	if e := str(raw["error"]); e != "" {
		return nil, errors.New(e)
	}
	res := &TuiWhyResult{
		Host:           host,
		ID:             str(raw["id"]),
		State:          str(raw["state"]),
		Agent:          str(raw["agent"]),
		Label:          str(raw["label"]),
		Position:       int(fv(raw["position"])),
		StartsNow:      truthy(raw["starts_now"]),
		ExpectedStart:  fv(raw["expected_start"]),
		ExpectedSource: str(raw["expected_source"]),
	}
	if bl, ok := raw["blocking"].([]any); ok {
		for _, b := range bl {
			if s := str(b); s != "" {
				res.Blocking = append(res.Blocking, s)
			}
		}
	}
	if sg, ok := raw["suggestions"].([]any); ok {
		for _, s := range sg {
			if txt := str(s); txt != "" {
				res.Suggestions = append(res.Suggestions, txt)
			}
		}
	}
	for _, rm := range tuiMapSlice(raw, "rules") {
		rule := TuiWhyRule{
			Rule:   str(rm["rule"]),
			OK:     truthy(rm["ok"]),
			Detail: str(rm["detail"]),
		}
		for _, hm := range tuiMapSlice(rm, "holders") {
			rule.Holders = append(rule.Holders, fmt.Sprintf("%s (%s · %s · %s)",
				str(hm["id"]), str(hm["agent"]), str(hm["label"]), humanBytesShort(fv(hm["mem"]))))
		}
		res.Rules = append(res.Rules, rule)
	}
	return res, nil
}

func defaultTuiCoordWhy(host, leaseID string) (*TuiWhyResult, error) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return nil, errors.New("no lease ID selected")
	}
	if host == "" || isLocalFleetTarget(host) {
		rep, err := callFn(map[string]any{"op": "why", "id": leaseID}, "", 0)
		if err != nil {
			return nil, err
		}
		return parseWhyResultMap(rep, "")
	}
	out, err := runRemoteCoordCmd(host, []string{"why", leaseID, "--json"})
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if uerr := json.Unmarshal(out, &raw); uerr != nil {
		return nil, fmt.Errorf("invalid why JSON: %w", uerr)
	}
	return parseWhyResultMap(raw, shortFleetHost(host))
}

func parseCheckResultMap(raw map[string]any, host string) (*TuiCheckResult, error) {
	if raw == nil {
		return nil, errors.New("empty response")
	}
	if e := str(raw["error"]); e != "" {
		return nil, errors.New(e)
	}
	res := &TuiCheckResult{
		Host:    host,
		OK:      truthy(raw["ok"]),
		Reason:  str(raw["reason"]),
		Queue:   int(fv(raw["queue"])),
		Cores:   fv(raw["cores"]),
		Warning: str(raw["warning"]),
	}
	if free, ok := raw["free"].(map[string]any); ok {
		res.FreeCores = fv(free["cores"])
		res.FreeMem = int64(fv(free["mem"]))
	}
	if bl, ok := raw["blocking"].([]any); ok {
		for _, b := range bl {
			if s := str(b); s != "" {
				res.Blocking = append(res.Blocking, s)
			}
		}
	}
	if sg, ok := raw["suggestions"].([]any); ok {
		for _, s := range sg {
			if txt := str(s); txt != "" {
				res.Suggestions = append(res.Suggestions, txt)
			}
		}
	}
	for _, rm := range tuiMapSlice(raw, "rules") {
		rule := TuiWhyRule{
			Rule:   str(rm["rule"]),
			OK:     truthy(rm["ok"]),
			Detail: str(rm["detail"]),
		}
		for _, hm := range tuiMapSlice(rm, "holders") {
			rule.Holders = append(rule.Holders, fmt.Sprintf("%s (%s · %s)", str(hm["id"]), str(hm["agent"]), str(hm["label"])))
		}
		res.Rules = append(res.Rules, rule)
	}
	return res, nil
}

func defaultTuiCoordCheck(host string, cores float64, mem int64, label string, locks []string, exclusive bool) (*TuiCheckResult, error) {
	if cores <= 0 {
		cores = 1
	}
	if mem <= 0 {
		mem = GiB
	}
	if host == "" || isLocalFleetTarget(host) {
		if locks == nil {
			locks = []string{}
		}
		rep, err := callFn(map[string]any{
			"op":        "check",
			"cores":     cores,
			"mem":       float64(mem),
			"label":     label,
			"locks":     locks,
			"exclusive": exclusive,
			"explain":   true,
			"agent":     defaultAgent(),
		}, "", 0)
		if err != nil {
			return nil, err
		}
		return parseCheckResultMap(rep, "")
	}
	args := []string{"check", "--cores", strconv.FormatFloat(cores, 'f', -1, 64), "--mem", fmt.Sprintf("%dM", max(1, mem/MiB)), "--explain", "--json"}
	if label != "" {
		args = append(args, "--label", label)
	}
	for _, lk := range locks {
		if lk != "" {
			args = append(args, "--lock", lk)
		}
	}
	if exclusive {
		args = append(args, "--exclusive")
	}
	out, err := runRemoteCoordCmd(host, args)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if uerr := json.Unmarshal(out, &raw); uerr != nil {
		return nil, fmt.Errorf("invalid check JSON: %w", uerr)
	}
	return parseCheckResultMap(raw, shortFleetHost(host))
}

func defaultTuiCoordAction(host, kind, target, agent string, headroom float64) error {
	sender := strings.TrimSpace(agent)
	if sender == "" {
		sender = defaultAgent()
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return errors.New("missing target")
	}
	if host == "" || isLocalFleetTarget(host) {
		var req map[string]any
		switch kind {
		case "release":
			req = map[string]any{"op": "release", "id": target, "agent": sender, "force": true}
		case "unlock":
			req = map[string]any{"op": "unlock", "name": target, "agent": sender, "force": true}
		case "demote":
			req = map[string]any{"op": "demote", "id": target, "agent": sender}
			if headroom > 0 {
				req["headroom"] = headroom
			}
		case "disk-pool-release":
			req = map[string]any{"op": "disk_pool", "action": "release", "slot": target, "agent": sender, "force": true}
		default:
			return fmt.Errorf("unknown action %q", kind)
		}
		rep, err := callFn(req, "", 2)
		if err != nil {
			return err
		}
		if e := str(rep["error"]); e != "" {
			return errors.New(e)
		}
		return nil
	}
	var args []string
	switch kind {
	case "release":
		args = []string{"--as", sender, "release", "--force", target}
	case "unlock":
		args = []string{"--as", sender, "unlock", "--force", target}
	case "demote":
		args = []string{"--as", sender, "demote"}
		if headroom > 0 {
			args = append(args, "--headroom", strconv.FormatFloat(headroom, 'f', -1, 64))
		}
		args = append(args, target)
	case "disk-pool-release":
		args = []string{"--as", sender, "disk-pool", "release", target}
	default:
		return fmt.Errorf("unknown action %q", kind)
	}
	_, err := runRemoteCoordCmd(host, args)
	return err
}

// ---------------------------------------------------------------- Status Extractors

func extractStatusPorts(status map[string]any, hostLabel string) []TuiPortBlock {
	raw := tuiMapSlice(status, "ports")
	if len(raw) == 0 {
		return nil
	}
	out := make([]TuiPortBlock, 0, len(raw))
	for _, p := range raw {
		base := int(fv(p["base"]))
		count := int(fv(p["count"]))
		if base <= 0 || count <= 0 {
			continue
		}
		out = append(out, TuiPortBlock{
			Host:  firstNonEmpty(shortFleetHost(str(p["host"])), hostLabel),
			Base:  base,
			Count: count,
			Agent: str(p["agent"]),
			Lease: str(p["lease"]),
			Cwd:   str(p["cwd"]),
			Since: fv(p["since"]),
		})
	}
	return out
}

func extractStatusDiskPools(status map[string]any, hostLabel string) []TuiDiskPool {
	if status == nil {
		return nil
	}
	dpMap, ok := status["disk_pool"].(map[string]any)
	if !ok || len(dpMap) == 0 {
		return nil
	}
	pool := TuiDiskPool{
		Host:    firstNonEmpty(shortFleetHost(str(dpMap["host"])), hostLabel),
		FS:      str(dpMap["fs"]),
		Path:    str(dpMap["path"]),
		Mount:   str(dpMap["mount"]),
		Dataset: str(dpMap["dataset"]),
		Owner:   str(dpMap["owner"]),
	}
	for _, sm := range tuiMapSlice(dpMap, "slots") {
		pool.Slots = append(pool.Slots, TuiDiskSlot{
			Name:   str(sm["name"]),
			Path:   str(sm["path"]),
			Size:   int64(fv(sm["size"])),
			State:  str(sm["state"]),
			Lease:  str(sm["lease"]),
			Agent:  str(sm["agent"]),
			Since:  fv(sm["since"]),
			KeptAt: fv(sm["kept_at"]),
		})
	}
	if disksMap, ok := status["disks"].(map[string]any); ok && pool.Mount != "" {
		if dm, ok := disksMap[pool.Mount].(map[string]any); ok {
			pool.FreeBytes = int64(fv(dm["free"]))
			pool.ReservedBytes = int64(fv(dm["reserved"]))
		}
	}
	return []TuiDiskPool{pool}
}

func extractStatusDiskMounts(status map[string]any, hostLabel string) []TuiDiskMount {
	if status == nil {
		return nil
	}
	dmMap, ok := status["disks"].(map[string]any)
	if !ok || len(dmMap) == 0 {
		return nil
	}
	mounts := make([]string, 0, len(dmMap))
	for m := range dmMap {
		mounts = append(mounts, m)
	}
	sort.Strings(mounts)
	out := make([]TuiDiskMount, 0, len(mounts))
	for _, m := range mounts {
		entry, ok := dmMap[m].(map[string]any)
		if !ok {
			continue
		}
		out = append(out, TuiDiskMount{
			Host:     hostLabel,
			Mount:    m,
			Free:     int64(fv(entry["free"])),
			Reserved: int64(fv(entry["reserved"])),
			Device:   str(entry["device"]),
		})
	}
	return out
}

func extractStatusCgroupSummary(status map[string]any, hostLabel string) *TuiCgroupSummary {
	if status == nil {
		return nil
	}
	cgMap, ok := status["cgroups"].(map[string]any)
	if !ok || len(cgMap) == 0 {
		return nil
	}
	s := &TuiCgroupSummary{
		Host:       hostLabel,
		CgroupPath: str(cgMap["cgroup_path"]),
	}
	if ctrls, ok := cgMap["controllers"].([]any); ok {
		for _, c := range ctrls {
			if name := str(c); name != "" {
				s.Controllers = append(s.Controllers, name)
			}
		}
	}
	if cs, ok := cgMap["cpuset"].(map[string]any); ok {
		s.CPUSetDelegated = truthy(cs["delegated"])
		s.CPUSetCPUs = str(cs["cpus"])
	}
	if ioMap, ok := cgMap["io"].(map[string]any); ok {
		s.IODelegated = truthy(ioMap["delegated"])
	}
	if hostLabel == "" || isLocalFleetTarget(hostLabel) {
		if cur, maxB, ok := readAgentsSliceMem(); ok {
			s.SliceMemCurrent = cur
			s.SliceMemMax = maxB
			s.SliceMemReadable = true
		}
	}
	return s
}

func (m *tuiModel) activePortBlocks() []TuiPortBlock {
	defHost := m.displayLocalHost()
	var out []TuiPortBlock
	if m.fleetEnabled {
		if m.snap.fleet != nil {
			out = append(out, m.snap.fleet.Ports...)
			if len(out) == 0 && m.fleetIncludesLocal() {
				out = append(out, extractStatusPorts(m.snap.status, defHost)...)
			}
		} else if m.fleetIncludesLocal() {
			out = append(out, extractStatusPorts(m.snap.status, defHost)...)
		}
	} else {
		out = extractStatusPorts(m.snap.status, defHost)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
		}
		return out[i].Base < out[j].Base
	})
	return out
}

func (m *tuiModel) activeDiskPools() []TuiDiskPool {
	defHost := m.displayLocalHost()
	var out []TuiDiskPool
	if m.fleetEnabled && m.snap.fleet != nil && (len(m.snap.fleet.DiskPools) > 0 || !m.fleetIncludesLocal()) {
		out = append(out, m.snap.fleet.DiskPools...)
	} else if !m.fleetEnabled || m.fleetIncludesLocal() {
		out = append(out, extractStatusDiskPools(m.snap.status, defHost)...)
	}
	return out
}

func (m *tuiModel) activeDiskMounts() []TuiDiskMount {
	defHost := m.displayLocalHost()
	if m.fleetEnabled && m.snap.fleet != nil && (len(m.snap.fleet.DiskMounts) > 0 || !m.fleetIncludesLocal()) {
		return m.snap.fleet.DiskMounts
	}
	return extractStatusDiskMounts(m.snap.status, defHost)
}

func (m *tuiModel) activeRegisteredAgents() []TuiRegisteredAgent {
	defHost := m.displayLocalHost()
	if m.fleetEnabled {
		if m.snap.fleet != nil && (len(m.snap.fleet.Agents) > 0 || !m.fleetIncludesLocal()) {
			return m.snap.fleet.Agents
		}
		if !m.fleetIncludesLocal() {
			return nil
		}
	}
	out := make([]TuiRegisteredAgent, len(m.snap.agents))
	for i, a := range m.snap.agents {
		if a.Host == "" {
			a.Host = defHost
		}
		out[i] = a
	}
	return out
}

// ---------------------------------------------------------------- Privacy Redaction Helpers

func (r *tuiPrivacyRedactor) redactPortBlock(p TuiPortBlock) TuiPortBlock {
	if p.Host != "" {
		p.Host = r.host(p.Host)
	}
	if p.Agent != "" {
		p.Agent = r.agentName(p.Agent)
	}
	if p.Cwd != "" {
		p.Cwd = r.path(p.Cwd)
	}
	if r.level >= 2 && p.Lease != "" {
		p.Lease = strings.ToUpper(r.alias("j", p.Lease))
	}
	return p
}

func (r *tuiPrivacyRedactor) redactDiskPool(dp TuiDiskPool) TuiDiskPool {
	if dp.Host != "" {
		dp.Host = r.host(dp.Host)
	}
	if dp.Path != "" {
		dp.Path = r.path(dp.Path)
	}
	if dp.Mount != "" {
		dp.Mount = r.path(dp.Mount)
	}
	if dp.Dataset != "" {
		dp.Dataset = r.alias("dataset", dp.Dataset)
	}
	if dp.Owner != "" {
		dp.Owner = r.agentName(dp.Owner)
	}
	dp.Slots = redactEach(dp.Slots, func(s TuiDiskSlot) TuiDiskSlot {
		if s.Name != "" {
			s.Name = r.alias("slot", s.Name)
		}
		if s.Path != "" {
			s.Path = r.path(s.Path)
		}
		if s.Agent != "" {
			s.Agent = r.agentName(s.Agent)
		}
		if r.level >= 2 && s.Lease != "" {
			s.Lease = strings.ToUpper(r.alias("j", s.Lease))
		}
		return s
	})
	return dp
}

func (r *tuiPrivacyRedactor) redactDiskMount(dm TuiDiskMount) TuiDiskMount {
	if dm.Host != "" {
		dm.Host = r.host(dm.Host)
	}
	if dm.Mount != "" {
		dm.Mount = r.path(dm.Mount)
	}
	if dm.Device != "" {
		dm.Device = r.alias("dev", dm.Device)
	}
	return dm
}

func (r *tuiPrivacyRedactor) redactRegisteredAgent(a TuiRegisteredAgent) TuiRegisteredAgent {
	if a.Host != "" {
		a.Host = r.host(a.Host)
	}
	if a.Name != "" {
		a.Name = r.agentName(a.Name)
	}
	if a.CLI != "" {
		a.CLI = r.agentName(a.CLI)
	}
	if a.Cwd != "" {
		a.Cwd = r.path(a.Cwd)
	}
	if a.Cgroup != "" {
		a.Cgroup = r.path(a.Cgroup)
	}
	return a
}

func (r *tuiPrivacyRedactor) redactSizingPeak(p TuiSizingPeak) TuiSizingPeak {
	if p.Label != "" {
		p.Label = r.alias("job", p.Label)
	}
	return p
}

func (r *tuiPrivacyRedactor) redactReportGroup(g TuiReportGroup, by string) TuiReportGroup {
	if g.Group != "" {
		switch by {
		case "as":
			g.Group = r.agentName(g.Group)
		case "repo":
			g.Group = r.repo(g.Group)
		default:
			g.Group = r.alias("job", g.Group)
		}
	}
	if r.level >= 2 {
		g.CostTotal = 0
		g.Currency = ""
	}
	return g
}

func (r *tuiPrivacyRedactor) redactStatusExtras(status map[string]any, st map[string]any) {
	if ports := tuiMapSlice(status, "ports"); len(ports) > 0 {
		cp := make([]any, len(ports))
		for i, p := range ports {
			pm := make(map[string]any, len(p))
			for k, v := range p {
				pm[k] = v
			}
			if h := str(pm["host"]); h != "" {
				pm["host"] = r.host(h)
			}
			if ag := str(pm["agent"]); ag != "" {
				pm["agent"] = r.agentName(ag)
			}
			if cwd := str(pm["cwd"]); cwd != "" {
				pm["cwd"] = r.path(cwd)
			}
			if r.level >= 2 {
				if id := str(pm["lease"]); id != "" {
					pm["lease"] = strings.ToUpper(r.alias("j", id))
				}
			}
			cp[i] = pm
		}
		st["ports"] = cp
	}
	if dp, ok := status["disk_pool"].(map[string]any); ok && len(dp) > 0 {
		dcp := make(map[string]any, len(dp))
		for k, v := range dp {
			dcp[k] = v
		}
		if h := str(dcp["host"]); h != "" {
			dcp["host"] = r.host(h)
		}
		if p := str(dcp["path"]); p != "" {
			dcp["path"] = r.path(p)
		}
		if mt := str(dcp["mount"]); mt != "" {
			dcp["mount"] = r.path(mt)
		}
		if ds := str(dcp["dataset"]); ds != "" {
			dcp["dataset"] = r.alias("dataset", ds)
		}
		if ow := str(dcp["owner"]); ow != "" {
			dcp["owner"] = r.agentName(ow)
		}
		if slots := tuiMapSlice(dp, "slots"); len(slots) > 0 {
			scp := make([]any, len(slots))
			for i, sl := range slots {
				sm := make(map[string]any, len(sl))
				for k, v := range sl {
					sm[k] = v
				}
				if nm := str(sm["name"]); nm != "" {
					sm["name"] = r.alias("slot", nm)
				}
				if sp := str(sm["path"]); sp != "" {
					sm["path"] = r.path(sp)
				}
				if ag := str(sm["agent"]); ag != "" {
					sm["agent"] = r.agentName(ag)
				}
				if r.level >= 2 {
					if lid := str(sm["lease"]); lid != "" {
						sm["lease"] = strings.ToUpper(r.alias("j", lid))
					}
				}
				scp[i] = sm
			}
			dcp["slots"] = scp
		}
		st["disk_pool"] = dcp
	}
	if disks, ok := status["disks"].(map[string]any); ok && len(disks) > 0 {
		dcp := make(map[string]any, len(disks))
		names := make([]string, 0, len(disks))
		for k := range disks {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			v := disks[k]
			if dm, ok := v.(map[string]any); ok {
				cp := make(map[string]any, len(dm))
				for dk, dv := range dm {
					cp[dk] = dv
				}
				if dev := str(cp["device"]); dev != "" {
					cp["device"] = r.alias("dev", dev)
				}
				if note := str(cp["note"]); note != "" {
					cp["note"] = r.scrubText(note)
				}
				v = cp
			}
			dcp[r.path(k)] = v
		}
		st["disks"] = dcp
	}
	if cg, ok := status["cgroups"].(map[string]any); ok && len(cg) > 0 {
		ccp := make(map[string]any, len(cg))
		for k, v := range cg {
			ccp[k] = v
		}
		if p := str(ccp["cgroup_path"]); p != "" {
			ccp["cgroup_path"] = r.path(p)
		}
		if mounts, ok := cg["mounts"].(map[string]any); ok && len(mounts) > 0 {
			mcp := make(map[string]any, len(mounts))
			mnames := make([]string, 0, len(mounts))
			for k := range mounts {
				mnames = append(mnames, k)
			}
			sort.Strings(mnames)
			for _, k := range mnames {
				v := mounts[k]
				if mm, ok := v.(map[string]any); ok {
					mc := make(map[string]any, len(mm))
					for mk, mv := range mm {
						mc[mk] = mv
					}
					if dev := str(mc["device"]); dev != "" {
						mc["device"] = r.alias("dev", dev)
					}
					v = mc
				}
				mcp[r.path(k)] = v
			}
			ccp["mounts"] = mcp
		}
		st["cgroups"] = ccp
	}
}

func (r *tuiPrivacyRedactor) redactWhyResult(w *TuiWhyResult) *TuiWhyResult {
	if w == nil || r == nil {
		return w
	}
	cp := *w
	if cp.Host != "" {
		cp.Host = r.host(cp.Host)
	}
	if cp.Agent != "" {
		cp.Agent = r.agentName(cp.Agent)
	}
	if cp.Label != "" {
		cp.Label = r.alias("job", cp.Label)
	}
	if r.level >= 2 && cp.ID != "" {
		cp.ID = strings.ToUpper(r.alias("j", cp.ID))
	}
	cp.Blocking = redactEach(cp.Blocking, func(s string) string {
		s = r.queueReason(s)
		if r.level >= 2 {
			s = redactLeaseIDTokens(s, r)
		}
		return s
	})
	cp.Suggestions = redactEach(cp.Suggestions, func(s string) string {
		s = r.scrubText(r.knownNames(s))
		if r.level >= 2 {
			s = redactLeaseIDTokens(s, r)
		}
		return s
	})
	cp.Rules = redactEach(cp.Rules, func(rl TuiWhyRule) TuiWhyRule {
		rl.Rule = r.scrubText(r.knownNames(rl.Rule))
		rl.Detail = r.queueReason(rl.Detail)
		if r.level >= 2 {
			rl.Detail = redactLeaseIDTokens(rl.Detail, r)
		}
		rl.Holders = redactEach(rl.Holders, func(h string) string {
			h = r.scrubText(r.knownNames(h))
			if r.level >= 2 {
				h = redactLeaseIDTokens(h, r)
			}
			return h
		})
		return rl
	})
	return &cp
}

func (r *tuiPrivacyRedactor) redactCheckResult(c *TuiCheckResult) *TuiCheckResult {
	if c == nil || r == nil {
		return c
	}
	cp := *c
	if cp.Host != "" {
		cp.Host = r.host(cp.Host)
	}
	cp.Reason = r.queueReason(cp.Reason)
	cp.Warning = r.scrubText(r.knownNames(cp.Warning))
	if r.level >= 2 {
		cp.Warning = redactLeaseIDTokens(cp.Warning, r)
	}
	cp.Blocking = redactEach(cp.Blocking, func(s string) string { return r.queueReason(s) })
	cp.Suggestions = redactEach(cp.Suggestions, func(s string) string {
		s = r.scrubText(r.knownNames(s))
		if r.level >= 2 {
			s = redactLeaseIDTokens(s, r)
		}
		return s
	})
	cp.Rules = redactEach(cp.Rules, func(rl TuiWhyRule) TuiWhyRule {
		rl.Rule = r.scrubText(r.knownNames(rl.Rule))
		rl.Detail = r.queueReason(rl.Detail)
		if r.level >= 2 {
			rl.Detail = redactLeaseIDTokens(rl.Detail, r)
		}
		rl.Holders = redactEach(rl.Holders, func(h string) string {
			h = r.scrubText(r.knownNames(h))
			if r.level >= 2 {
				h = redactLeaseIDTokens(h, r)
			}
			return h
		})
		return rl
	})
	return &cp
}

// ---------------------------------------------------------------- Rendering: 5:Jobs Parity Panels

func (m *tuiModel) renderCoordExtrasBlocks(width int, pal tuiPalette) []tuiVBlock {
	boxInner := width - 2
	compact := width < 80
	defHost := m.displayLocalHost()
	fleetTag := ""
	if m.fleetEnabled {
		fleetTag = " (fleet)"
	}
	var blocks []tuiVBlock

	// 1. Port Allocations (ports)
	ports := m.activePortBlocks()
	if len(ports) > 0 {
		var pRows []string
		if !compact {
			if m.fleetEnabled {
				pRows = append(pRows, fmt.Sprintf(" %s%-10s %-11s %4s %-7s %-12s %s%s",
					pal.bold, "HOST", "RANGE", "CNT", "MODE", "AGENT", "CWD", pal.reset))
			} else {
				pRows = append(pRows, fmt.Sprintf(" %s%-11s %4s %-7s %-12s %s%s",
					pal.bold, "RANGE", "CNT", "MODE", "AGENT", "CWD", pal.reset))
			}
		}
		now := m.frameNow().Unix()
		for _, p := range ports {
			rng := fmt.Sprintf("%d-%d", p.Base, p.Base+p.Count-1)
			mode := "sticky"
			if p.Lease != "" {
				mode = p.Lease
			}
			age := "-"
			if p.Since > 0 && now > int64(p.Since) {
				age = tuiFormatAge(now - int64(p.Since))
			}
			if compact {
				if m.fleetEnabled {
					pRows = append(pRows, fmt.Sprintf(" %s%-6s%s %-11s %s %s",
						pal.cyan, truncateRunes(firstNonEmpty(p.Host, defHost), 6), pal.reset,
						rng, mode, truncateRunes(firstNonEmpty(p.Agent, "-"), max(6, boxInner-22))))
				} else {
					pRows = append(pRows, fmt.Sprintf(" %-11s (%d) %-7s %s",
						rng, p.Count, truncateRunes(mode, 7), truncateRunes(firstNonEmpty(p.Agent, "-"), max(6, boxInner-26))))
				}
			} else if m.fleetEnabled {
				cwdW := max(8, boxInner-50)
				pRows = append(pRows, fmt.Sprintf(" %s%-10s%s %-11s %4d %-7s %-12s %s",
					pal.cyan, truncateRunes(firstNonEmpty(p.Host, defHost), 10), pal.reset,
					rng, p.Count, truncateRunes(mode, 7), truncateRunes(firstNonEmpty(p.Agent, "-"), 12),
					truncateRunes(firstNonEmpty(p.Cwd, age), cwdW)))
			} else {
				cwdW := max(10, boxInner-39)
				pRows = append(pRows, fmt.Sprintf(" %-11s %4d %-7s %-12s %s",
					rng, p.Count, truncateRunes(mode, 7), truncateRunes(firstNonEmpty(p.Agent, "-"), 12),
					truncateRunes(firstNonEmpty(p.Cwd, age), cwdW)))
			}
		}
		pRows = m.wrapDetailLines(pRows, boxInner, " ")
		blocks = append(blocks, tuiVBlock{
			kind:  "ports",
			title: "Port Allocations",
			tab:   tuiTabLeases,
			lines: tuiBox("Port Allocations"+fleetTag, fmt.Sprintf("%d block(s)", len(ports)), pRows, width, pal),
		})
	}

	// 2. Disk Pool Reservations (disk-pool) & Mounts
	pools := m.activeDiskPools()
	mounts := m.activeDiskMounts()
	if len(pools) > 0 || len(mounts) > 0 {
		var dRows []string
		heldSlots := 0
		totalSlots := 0
		for _, pool := range pools {
			headroom := ""
			if pool.FreeBytes > 0 {
				headroom = fmt.Sprintf(" free %s", humanBytesShort(float64(pool.FreeBytes)))
				if pool.ReservedBytes > 0 {
					headroom += fmt.Sprintf(" (res %s)", humanBytesShort(float64(pool.ReservedBytes)))
				}
			}
			hostPrefix := ""
			if m.fleetEnabled {
				hostPrefix = pal.cyan + truncateRunes(firstNonEmpty(pool.Host, defHost), 10) + pal.reset + " "
			}
			poolHeader := fmt.Sprintf(" %s%s[%s]%s %s%s",
				hostPrefix, pal.bold, firstNonEmpty(pool.FS, "pool"), pal.reset,
				truncateRunes(firstNonEmpty(firstNonEmpty(pool.Path, pool.Mount), "-"), max(8, boxInner-28)), headroom)
			dRows = append(dRows, poolHeader)
			for _, sl := range pool.Slots {
				totalSlots++
				stClr := pal.dim
				switch sl.State {
				case "held":
					heldSlots++
					stClr = pal.yellow
				case "kept":
					heldSlots++
					stClr = pal.cyan
				case "free":
					stClr = pal.green
				}
				if compact {
					dRows = append(dRows, fmt.Sprintf("  %-7s %5s %s%-5s%s %s",
						truncateRunes(sl.Name, 7), humanBytesShort(float64(sl.Size)),
						stClr, truncateRunes(sl.State, 5), pal.reset,
						truncateRunes(firstNonEmpty(firstNonEmpty(sl.Lease, sl.Agent), "-"), max(6, boxInner-24))))
				} else {
					dRows = append(dRows, fmt.Sprintf("  %-9s %6s %s%-8s%s %-8s %-12s %s",
						truncateRunes(sl.Name, 9), humanBytesShort(float64(sl.Size)),
						stClr, truncateRunes(sl.State, 8), pal.reset,
						truncateRunes(firstNonEmpty(sl.Lease, "-"), 8),
						truncateRunes(firstNonEmpty(sl.Agent, "-"), 12),
						truncateRunes(sl.Path, max(8, boxInner-50))))
				}
			}
		}
		for _, mt := range mounts {
			if mt.Reserved <= 0 && len(pools) > 0 {
				continue
			}
			hostPrefix := ""
			if m.fleetEnabled {
				hostPrefix = pal.cyan + truncateRunes(firstNonEmpty(mt.Host, defHost), 8) + pal.reset + " "
			}
			dRows = append(dRows, fmt.Sprintf(" %smount %-12s free %s  res %s",
				hostPrefix, truncateRunes(mt.Mount, 12),
				humanBytesShort(float64(mt.Free)), humanBytesShort(float64(mt.Reserved))))
		}
		dRows = m.wrapDetailLines(dRows, boxInner, " ")
		note := fmt.Sprintf("%d mount(s)", len(mounts))
		if totalSlots > 0 {
			note = fmt.Sprintf("%d/%d slots held", heldSlots, totalSlots)
		}
		blocks = append(blocks, tuiVBlock{
			kind:  "disk_pool",
			title: "Disk Pool & Mounts",
			tab:   tuiTabLeases,
			lines: tuiBox("Disk Pool & Mounts"+fleetTag, note, dRows, width, pal),
		})
	}

	// 3. Registered Agents & agents.slice (agents, agent --status)
	agentsPending := (!m.snap.loadedAgents && (!m.fleetEnabled || m.fleetIncludesLocal())) ||
		(m.fleetEnabled && !m.snap.loadedFleet)
	agents := m.activeRegisteredAgents()
	var cg *TuiCgroupSummary
	if !m.fleetEnabled || m.fleetIncludesLocal() {
		cg = extractStatusCgroupSummary(m.snap.status, defHost)
	}
	var aRows []string
	aNote := ""
	agentsErr := m.snap.agentsErr
	if m.fleetEnabled && m.snap.fleetErr != "" && agentsErr == "" {
		agentsErr = m.snap.fleetErr
	}
	if cg != nil {
		sliceInfo := "agents.slice"
		if cg.SliceMemReadable {
			capStr := "unlimited"
			if cg.SliceMemMax > 0 {
				capStr = humanBytesShort(float64(cg.SliceMemMax))
			}
			sliceInfo = fmt.Sprintf("agents.slice %s/%s", humanBytesShort(float64(cg.SliceMemCurrent)), capStr)
		}
		if len(cg.Controllers) > 0 {
			sliceInfo += " [" + strings.Join(cg.Controllers, ",") + "]"
		}
		aRows = append(aRows, " "+pal.cyan+sliceInfo+pal.reset)
	}
	if len(agents) == 0 {
		switch {
		case agentsPending && agentsErr == "":
			aNote = "loading..."
			aRows = append(aRows, " "+pal.yellow+"Loading registered agents & cgroup status..."+pal.reset)
		case agentsErr != "":
			aNote = "error"
			aRows = append(aRows, tuiWrapLine(" "+pal.red+"Error: "+agentsErr+pal.reset, boxInner, " ")...)
		default:
			aNote = "0 registered"
			aRows = append(aRows, " "+pal.dim+"No registered agent CLIs."+pal.reset)
		}
	} else {
		aNote = fmt.Sprintf("%d agent(s)", len(agents))
		if m.refreshingAgents || (m.fleetEnabled && !m.snap.loadedFleet) {
			aNote += " · refreshing..."
		}
		if agentsErr != "" {
			aRows = append(aRows, " "+pal.red+"Partial error: "+truncateRunes(agentsErr, max(12, boxInner-18))+pal.reset)
		}
		now := m.frameNow().Unix()
		if !compact {
			if m.fleetEnabled {
				aRows = append(aRows, fmt.Sprintf(" %s%-10s %-12s %-8s %6s %-9s %6s %s%s",
					pal.bold, "HOST", "AGENT", "CLI", "PID", "SLICE", "SEEN", "CWD", pal.reset))
			} else {
				aRows = append(aRows, fmt.Sprintf(" %s%-14s %-9s %6s %-10s %6s %s%s",
					pal.bold, "AGENT", "CLI", "PID", "SLICE", "SEEN", "CWD", pal.reset))
			}
		}
		for _, ag := range agents {
			sliceBadge := "-"
			sliceClr := pal.dim
			if ag.InSlice != nil {
				if *ag.InSlice {
					sliceBadge = "in-slice"
					sliceClr = pal.green
				} else {
					sliceBadge = "outside"
					sliceClr = pal.red
				}
			}
			pidStr := "-"
			if ag.PID > 0 {
				pidStr = strconv.Itoa(ag.PID)
			}
			seenStr := "-"
			if ag.LastSeen > 0 && now >= int64(ag.LastSeen) {
				seenStr = tuiFormatAge(now - int64(ag.LastSeen))
			}
			if compact {
				if m.fleetEnabled {
					aRows = append(aRows, fmt.Sprintf(" %s%-6s%s %-10s %s %s%s%s %s",
						pal.cyan, truncateRunes(firstNonEmpty(ag.Host, defHost), 6), pal.reset,
						truncateRunes(ag.Name, 10), truncateRunes(firstNonEmpty(ag.CLI, "-"), 6),
						sliceClr, sliceBadge, pal.reset, seenStr))
				} else {
					aRows = append(aRows, fmt.Sprintf(" %-12s %-7s %s%-8s%s %s",
						truncateRunes(ag.Name, 12), truncateRunes(firstNonEmpty(ag.CLI, "-"), 7),
						sliceClr, sliceBadge, pal.reset, seenStr))
				}
			} else if m.fleetEnabled {
				cwdW := max(8, boxInner-58)
				aRows = append(aRows, fmt.Sprintf(" %s%-10s%s %-12s %-8s %6s %s%-9s%s %6s %s",
					pal.cyan, truncateRunes(firstNonEmpty(ag.Host, defHost), 10), pal.reset,
					truncateRunes(ag.Name, 12), truncateRunes(firstNonEmpty(ag.CLI, "-"), 8),
					pidStr, sliceClr, truncateRunes(sliceBadge, 9), pal.reset,
					seenStr, truncateRunes(firstNonEmpty(ag.Cwd, "-"), cwdW)))
			} else {
				cwdW := max(10, boxInner-52)
				aRows = append(aRows, fmt.Sprintf(" %-14s %-9s %6s %s%-10s%s %6s %s",
					truncateRunes(ag.Name, 14), truncateRunes(firstNonEmpty(ag.CLI, "-"), 9),
					pidStr, sliceClr, truncateRunes(sliceBadge, 10), pal.reset,
					seenStr, truncateRunes(firstNonEmpty(ag.Cwd, "-"), cwdW)))
			}
		}
	}
	aRows = m.wrapDetailLines(aRows, boxInner, " ")
	blocks = append(blocks, tuiVBlock{
		kind:  "agents",
		title: "Registered Agents & agents.slice",
		tab:   tuiTabLeases,
		lines: tuiBox("Registered Agents & agents.slice"+fleetTag, aNote, aRows, width, pal),
	})

	return blocks
}

// ---------------------------------------------------------------- Interactive Controls & Overlays

func (m *tuiModel) selectedLiveOrQueuedLease() (map[string]any, string) {
	leases := m.activeLeases()
	waiting := m.activeQueue()
	idx := m.cursor[tuiTabLeases]
	if idx >= 0 && idx < len(leases) {
		return leases[idx], "HELD"
	}
	qIdx := idx - len(leases)
	if qIdx >= 0 && qIdx < len(waiting) {
		return waiting[qIdx], "WAIT"
	}
	if len(waiting) > 0 {
		return waiting[0], "WAIT"
	}
	if len(leases) > 0 {
		return leases[0], "HELD"
	}
	return nil, ""
}

func (m *tuiModel) openCoordWhy() {
	item, _ := m.selectedLiveOrQueuedLease()
	if item == nil {
		m.notice = "no active or queued lease to inspect"
		return
	}
	id := str(item["id"])
	host := str(item["host"])
	if m.fleetEnabled && host == "" {
		host = m.displayLocalHost()
	}
	m.coordWhy = tuiCoordWhyModal{
		open:    true,
		loading: true,
		host:    host,
		leaseID: id,
	}
	m.coordWhyNeedsFetch = true
	m.invalidateViewportBounds()
}

func (m *tuiModel) openCoordCheck() {
	host := ""
	if m.fleetEnabled {
		host = m.displayLocalHost()
	}
	m.coordCheck = tuiCoordCheckModal{
		open:  true,
		cores: "2",
		mem:   "4G",
		host:  host,
	}
	m.invalidateViewportBounds()
}

func (m *tuiModel) openCoordPeaks() {
	m.coordPeaks.open = true
	m.coordPeaks.scroll = 0
	if !m.snap.loadedPeaks && !m.refreshingPeaks {
		m.coordPeaksNeedsFetch = true
	}
	if !m.snap.loadedReport && !m.refreshingReport {
		m.coordReportNeedsFetch = true
	}
	m.invalidateViewportBounds()
}

func (m *tuiModel) openCoordRelease() {
	item, st := m.selectedLiveOrQueuedLease()
	if item == nil {
		m.notice = "no active or queued lease to release"
		return
	}
	m.coordConfirm = tuiCoordConfirmModal{
		open: true,
		action: tuiCoordConfirmAction{
			kind:   "release",
			host:   str(item["host"]),
			target: str(item["id"]),
			agent:  str(item["agent"]),
			label:  firstNonEmpty(str(item["label"]), st),
		},
	}
	m.invalidateViewportBounds()
}

func (m *tuiModel) openCoordDemote() {
	item, st := m.selectedLiveOrQueuedLease()
	if item == nil || st != "HELD" {
		m.notice = "select a running --exclusive lease to demote"
		return
	}
	if !truthy(item["exclusive"]) {
		m.notice = str(item["id"]) + " is not an --exclusive lease"
		return
	}
	m.coordConfirm = tuiCoordConfirmModal{
		open: true,
		action: tuiCoordConfirmAction{
			kind:     "demote",
			host:     str(item["host"]),
			target:   str(item["id"]),
			agent:    str(item["agent"]),
			label:    str(item["label"]),
			headroom: 2,
		},
	}
	m.invalidateViewportBounds()
}

func (m *tuiModel) openCoordUnlock() {
	locks := m.activeLocks()
	if len(locks) == 0 {
		m.notice = "no named locks held"
		return
	}
	if len(locks) == 1 {
		lk := locks[0]
		m.coordConfirm = tuiCoordConfirmModal{
			open: true,
			action: tuiCoordConfirmAction{
				kind:   "unlock",
				host:   str(lk["host"]),
				target: str(lk["name"]),
				agent:  str(lk["agent"]),
				reason: str(lk["reason"]),
			},
		}
	} else {
		m.coordConfirm = tuiCoordConfirmModal{
			open:     true,
			pickLock: true,
			locks:    locks,
		}
	}
	m.invalidateViewportBounds()
}

func (m *tuiModel) handleCoordModalKey(ev tuiKeyEvent) (requery, refresh, forceQuota bool) {
	if m.coordConfirm.open {
		return m.handleCoordConfirmKey(ev)
	}
	if m.coordWhy.open {
		return m.handleCoordWhyKey(ev)
	}
	if m.coordCheck.open {
		return m.handleCoordCheckKey(ev)
	}
	if m.coordPeaks.open {
		return m.handleCoordPeaksKey(ev)
	}
	return false, false, false
}

func (m *tuiModel) handleCoordConfirmKey(ev tuiKeyEvent) (bool, bool, bool) {
	if m.coordConfirm.pickLock {
		switch ev.kind {
		case keyEsc:
			m.coordConfirm = tuiCoordConfirmModal{}
			m.notice = "unlock cancelled"
		case keyUp:
			if m.coordConfirm.lockIdx > 0 {
				m.coordConfirm.lockIdx--
			}
		case keyDown:
			if m.coordConfirm.lockIdx < len(m.coordConfirm.locks)-1 {
				m.coordConfirm.lockIdx++
			}
		case keyEnter:
			lk := m.coordConfirm.locks[min(m.coordConfirm.lockIdx, len(m.coordConfirm.locks)-1)]
			m.coordConfirm.pickLock = false
			m.coordConfirm.action = tuiCoordConfirmAction{
				kind:   "unlock",
				host:   str(lk["host"]),
				target: str(lk["name"]),
				agent:  str(lk["agent"]),
				reason: str(lk["reason"]),
			}
		case keyChar:
			switch ev.ch {
			case 'j':
				if m.coordConfirm.lockIdx < len(m.coordConfirm.locks)-1 {
					m.coordConfirm.lockIdx++
				}
			case 'k':
				if m.coordConfirm.lockIdx > 0 {
					m.coordConfirm.lockIdx--
				}
			case 'n', 'N', 'q', 'Q':
				m.coordConfirm = tuiCoordConfirmModal{}
				m.notice = "unlock cancelled"
			}
		case keyMouse:
			if !ev.mouseRelease && ev.mouseBtn == 2 {
				m.coordConfirm = tuiCoordConfirmModal{}
				m.notice = "unlock cancelled"
			}
		}
		return false, false, false
	}

	execute := func() {
		act := m.coordConfirm.action
		sender := firstNonEmpty(m.senderAgent, defaultAgent())
		if err := tuiCoordActionFn(act.host, act.kind, act.target, sender, act.headroom); err != nil {
			m.coordConfirm.errMsg = err.Error()
			return
		}
		m.coordConfirm = tuiCoordConfirmModal{}
		if act.host != "" && !isLocalFleetTarget(act.host) {
			m.notice = fmt.Sprintf("%s %s@%s", act.kind, act.target, firstNonEmpty(shortFleetHost(act.host), act.host))
			m.inboxNeedsFleetRefresh = true
		} else {
			m.notice = fmt.Sprintf("%s %s", act.kind, act.target)
		}
		m.statusNeedsRefresh = true
		m.invalidateViewportBounds()
	}

	switch ev.kind {
	case keyEsc:
		m.coordConfirm = tuiCoordConfirmModal{}
		m.notice = "action cancelled"
	case keyEnter:
		execute()
	case keyChar:
		switch ev.ch {
		case 'y', 'Y':
			execute()
		case 'n', 'N', 'q', 'Q':
			m.coordConfirm = tuiCoordConfirmModal{}
			m.notice = "action cancelled"
		}
	case keyMouse:
		if !ev.mouseRelease && ev.mouseBtn == 2 {
			m.coordConfirm = tuiCoordConfirmModal{}
			m.notice = "action cancelled"
		}
	}
	return false, false, false
}

func (m *tuiModel) handleCoordWhyKey(ev tuiKeyEvent) (bool, bool, bool) {
	switch ev.kind {
	case keyEsc:
		m.coordWhy = tuiCoordWhyModal{}
		m.invalidateViewportBounds()
	case keyUp:
		m.coordWhy.scroll = max(0, m.coordWhy.scroll-1)
	case keyDown:
		m.coordWhy.scroll++
	case keyPgUp, keyCtrlU:
		m.coordWhy.scroll = max(0, m.coordWhy.scroll-max(4, m.layout.viewBodyH/2))
	case keyPgDn, keyCtrlD:
		m.coordWhy.scroll += max(4, m.layout.viewBodyH/2)
	case keyHome:
		m.coordWhy.scroll = 0
	case keyChar:
		switch ev.ch {
		case 'y', 'q', 'Q':
			m.coordWhy = tuiCoordWhyModal{}
			m.invalidateViewportBounds()
		case 'j':
			m.coordWhy.scroll++
		case 'k':
			m.coordWhy.scroll = max(0, m.coordWhy.scroll-1)
		case 'r':
			m.coordWhy.loading = true
			m.coordWhy.errMsg = ""
			m.coordWhyNeedsFetch = true
		}
	case keyMouse:
		if !ev.mouseRelease && ev.mouseBtn == 2 {
			m.coordWhy = tuiCoordWhyModal{}
			m.invalidateViewportBounds()
		}
	}
	return false, false, false
}

func (m *tuiModel) handleCoordCheckKey(ev tuiKeyEvent) (bool, bool, bool) {
	numFields := 5
	if m.fleetEnabled {
		numFields = 6
	}
	curText := func() *string {
		switch m.coordCheck.field {
		case 0:
			return &m.coordCheck.cores
		case 1:
			return &m.coordCheck.mem
		case 2:
			return &m.coordCheck.label
		case 3:
			return &m.coordCheck.locks
		case 5:
			return &m.coordCheck.host
		default:
			return nil
		}
	}
	submit := func() {
		cores, err := strconv.ParseFloat(strings.TrimSpace(m.coordCheck.cores), 64)
		if err != nil || cores <= 0 {
			m.coordCheck.errMsg = "invalid --cores (e.g. 2 or 1.5)"
			m.coordCheck.field = 0
			return
		}
		mem, err := parseCoordMemInput(m.coordCheck.mem)
		if err != nil || mem <= 0 {
			m.coordCheck.errMsg = "invalid --mem (e.g. 4G or 512M)"
			m.coordCheck.field = 1
			return
		}
		m.coordCheck.errMsg = ""
		m.coordCheck.loading = true
		m.coordCheckNeedsFetch = true
	}

	switch ev.kind {
	case keyEsc:
		m.coordCheck = tuiCoordCheckModal{}
		m.invalidateViewportBounds()
	case keyTab, keyDown:
		m.coordCheck.field = (m.coordCheck.field + 1) % numFields
	case keyBacktab, keyUp:
		m.coordCheck.field = (m.coordCheck.field + numFields - 1) % numFields
	case keyPgUp:
		m.coordCheck.scroll = max(0, m.coordCheck.scroll-4)
	case keyPgDn:
		m.coordCheck.scroll += 4
	case keyBackspace:
		if p := curText(); p != nil && len(*p) > 0 {
			r := []rune(*p)
			*p = string(r[:len(r)-1])
		}
		m.coordCheck.errMsg = ""
	case keyCtrlU:
		if p := curText(); p != nil {
			*p = ""
		}
		m.coordCheck.errMsg = ""
	case keyEnter:
		submit()
	case keyChar:
		if m.coordCheck.field == 4 && ev.ch == ' ' {
			m.coordCheck.exclusive = !m.coordCheck.exclusive
			return false, false, false
		}
		if ev.ch >= 32 {
			if p := curText(); p != nil && utf8.RuneCountInString(*p) < 64 {
				*p += string(ev.ch)
				m.coordCheck.errMsg = ""
			}
		}
	case keyMouse:
		if !ev.mouseRelease && ev.mouseBtn == 2 {
			m.coordCheck = tuiCoordCheckModal{}
			m.invalidateViewportBounds()
		}
	}
	return false, false, false
}

func (m *tuiModel) handleCoordPeaksKey(ev tuiKeyEvent) (bool, bool, bool) {
	switch ev.kind {
	case keyEsc:
		m.coordPeaks.open = false
		m.invalidateViewportBounds()
	case keyTab:
		m.coordPeaks.mode = (m.coordPeaks.mode + 1) % 2
		m.coordPeaks.scroll = 0
		if m.coordPeaks.mode == 1 && !m.snap.loadedReport && !m.refreshingReport {
			m.coordReportNeedsFetch = true
		}
	case keyUp:
		m.coordPeaks.scroll = max(0, m.coordPeaks.scroll-1)
	case keyDown:
		m.coordPeaks.scroll++
	case keyPgUp, keyCtrlU:
		m.coordPeaks.scroll = max(0, m.coordPeaks.scroll-max(4, m.layout.viewBodyH/2))
	case keyPgDn, keyCtrlD:
		m.coordPeaks.scroll += max(4, m.layout.viewBodyH/2)
	case keyHome:
		m.coordPeaks.scroll = 0
	case keyChar:
		switch ev.ch {
		case 'P', 'q', 'Q':
			m.coordPeaks.open = false
			m.invalidateViewportBounds()
		case 'b':
			if m.coordPeaks.mode == 1 {
				m.coordPeaks.byIdx = (m.coordPeaks.byIdx + 1) % len(tuiReportByChoices)
				m.coordPeaks.scroll = 0
				m.coordReportNeedsFetch = true
			}
		case 'j':
			m.coordPeaks.scroll++
		case 'k':
			m.coordPeaks.scroll = max(0, m.coordPeaks.scroll-1)
		case 'r':
			m.coordPeaksNeedsFetch = true
			m.coordReportNeedsFetch = true
		}
	case keyMouse:
		if !ev.mouseRelease && ev.mouseBtn == 2 {
			m.coordPeaks.open = false
			m.invalidateViewportBounds()
		}
	}
	return false, false, false
}

func parseCoordMemInput(raw string) (int64, error) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	if s == "" {
		return 0, errors.New("empty")
	}
	s = strings.TrimSuffix(s, "IB")
	s = strings.TrimSuffix(s, "B")
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "G"):
		mult = GiB
		s = strings.TrimSuffix(s, "G")
	case strings.HasSuffix(s, "M"):
		mult = MiB
		s = strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "K"):
		mult = 1024
		s = strings.TrimSuffix(s, "K")
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || v <= 0 {
		return 0, errors.New("invalid size")
	}
	return int64(v * float64(mult)), nil
}

func (m *tuiModel) hasActiveCoordModal() bool {
	return m.coordConfirm.open || m.coordWhy.open || m.coordCheck.open || m.coordPeaks.open
}

func (m *tuiModel) renderCoordModalBlocks(width, height int, pal tuiPalette, redactor *tuiPrivacyRedactor) []tuiVBlock {
	boxInner := width - 2
	r := redactor
	if r == nil && m.privacy > 0 {
		r = newTuiPrivacyRedactor(m.privacy)
	}
	redactStr := func(s string) string {
		if r == nil {
			return s
		}
		out := r.scrubText(r.knownNames(s))
		if m.privacy >= 2 {
			out = redactLeaseIDTokens(out, r)
			out = tuiMaskMoneyCompact(out)
		}
		return out
	}

	if m.coordConfirm.open {
		if m.coordConfirm.pickLock {
			var rows []string
			rows = append(rows, " "+pal.bold+"Select named lock to unlock:"+pal.reset)
			for i, lk := range m.coordConfirm.locks {
				nm := str(lk["name"])
				ag := str(lk["agent"])
				rs := str(lk["reason"])
				if r != nil {
					nm = r.alias("lock", nm)
					ag = r.agentName(ag)
					rs = redactStr(rs)
				}
				line := fmt.Sprintf(" %-14s holder=%-12s %s", nm, ag, rs)
				if i == m.coordConfirm.lockIdx {
					line = tuiSelectRow(line, true, pal)
				}
				rows = append(rows, line)
			}
			rows = m.wrapDetailLines(rows, boxInner, " ")
			return []tuiVBlock{{
				kind:  "coord_confirm",
				title: "Unlock Named Lock",
				lines: tuiBox("Unlock Named Lock", "j/k · Enter · Esc", rows, width, pal),
			}}
		}
		act := m.coordConfirm.action
		target := act.target
		agent := act.agent
		label := act.label
		reason := act.reason
		host := firstNonEmpty(shortFleetHost(act.host), act.host)
		if r != nil {
			switch act.kind {
			case "unlock":
				target = r.alias("lock", target)
			case "disk-pool-release":
				target = r.alias("slot", target)
			default:
				if m.privacy >= 2 {
					target = strings.ToUpper(r.alias("j", target))
				}
			}
			if agent != "" {
				agent = r.agentName(agent)
			}
			if label != "" {
				label = r.alias("job", label)
			}
			reason = redactStr(reason)
			if host != "" {
				host = r.host(host)
			}
		}
		var rows []string
		title := "Confirm Action"
		switch act.kind {
		case "release":
			title = "Confirm Release Lease"
			rows = append(rows, fmt.Sprintf(" Release lease %s%s%s (%s · %s)?", pal.bold, target, pal.reset, firstNonEmpty(agent, "-"), firstNonEmpty(label, "-")))
			rows = append(rows, " "+pal.yellow+"Force-releasing another agent's lease notifies the owner and cools locks."+pal.reset)
		case "unlock":
			title = "Confirm Unlock"
			rows = append(rows, fmt.Sprintf(" Force-unlock %s%s%s (holder %s: %s)?", pal.bold, target, pal.reset, firstNonEmpty(agent, "-"), firstNonEmpty(reason, "-")))
		case "demote":
			title = "Confirm Demote Exclusive Lease"
			rows = append(rows, fmt.Sprintf(" Demote %s%s%s (%s) to --headroom %.0f?", pal.bold, target, pal.reset, firstNonEmpty(label, "-"), act.headroom))
		case "disk-pool-release":
			title = "Confirm Release Disk Slot"
			rows = append(rows, fmt.Sprintf(" Release kept disk slot %s%s%s?", pal.bold, target, pal.reset))
		}
		if host != "" {
			rows = append(rows, " Host: "+pal.cyan+host+pal.reset)
		}
		if m.coordConfirm.errMsg != "" {
			rows = append(rows, " "+pal.red+"Error: "+redactStr(m.coordConfirm.errMsg)+pal.reset)
		}
		rows = append(rows, " "+pal.accent+"[y / Enter] Confirm"+pal.reset+"   "+pal.dim+"[n / Esc] Cancel"+pal.reset)
		rows = m.wrapDetailLines(rows, boxInner, " ")
		return []tuiVBlock{{
			kind:  "coord_confirm",
			title: title,
			lines: tuiBox(title, "y:confirm · n/Esc:cancel", rows, width, pal),
		}}
	}

	if m.coordWhy.open {
		lid := m.coordWhy.leaseID
		if r != nil && m.privacy >= 2 && lid != "" {
			lid = strings.ToUpper(r.alias("j", lid))
		}
		var rows []string
		note := "Esc/y: close"
		if m.coordWhy.loading {
			note = "loading..."
			rows = append(rows, " "+pal.yellow+"Loading queue diagnostics for "+lid+"..."+pal.reset)
		} else if m.coordWhy.errMsg != "" {
			note = "error"
			rows = append(rows, " "+pal.red+"Error: "+redactStr(m.coordWhy.errMsg)+pal.reset)
		} else if m.coordWhy.result != nil {
			res := m.coordWhy.result
			if r != nil {
				res = r.redactWhyResult(res)
			}
			rows = append(rows, fmt.Sprintf(" %s%s%s (%s)  agent=%s  label=%s  pos=%d  starts_now=%v",
				pal.bold, res.ID, pal.reset, res.State, firstNonEmpty(res.Agent, "-"), firstNonEmpty(res.Label, "-"), res.Position, res.StartsNow))
			if len(res.Blocking) > 0 {
				rows = append(rows, " "+pal.red+"Blocking:"+pal.reset+" "+strings.Join(res.Blocking, "; "))
			}
			for _, rl := range res.Rules {
				mark := pal.green + "✓" + pal.reset
				if !rl.OK {
					mark = pal.red + "✗" + pal.reset
				}
				rows = append(rows, fmt.Sprintf(" %s %-12s %s", mark, rl.Rule, rl.Detail))
				for _, h := range rl.Holders {
					rows = append(rows, "     holder: "+pal.dim+h+pal.reset)
				}
			}
			for _, sg := range res.Suggestions {
				rows = append(rows, " "+pal.cyan+"Tip:"+pal.reset+" "+sg)
			}
		}
		rows = m.wrapDetailLines(rows, boxInner, " ")
		if m.coordWhy.scroll >= len(rows) {
			m.coordWhy.scroll = max(0, len(rows)-1)
		}
		if m.coordWhy.scroll > 0 && m.coordWhy.scroll < len(rows) {
			rows = rows[m.coordWhy.scroll:]
		}
		return []tuiVBlock{{
			kind:  "coord_why",
			title: "Queue Diagnostics (why)",
			lines: tuiBox("Queue Diagnostics (why "+lid+")", note, rows, width, pal),
		}}
	}

	if m.coordCheck.open {
		var rows []string
		cur := "█"
		fieldLine := func(idx int, name, val string) string {
			pfx := "  "
			clr := pal.dim
			disp := val
			if m.coordCheck.field == idx {
				pfx = "▸ "
				clr = pal.accent
				disp += cur
			}
			return fmt.Sprintf(" %s%s%-10s%s %s", pfx, clr, name+":", pal.reset, disp)
		}
		exVal := "[ ] no (Space to toggle)"
		if m.coordCheck.exclusive {
			exVal = "[x] yes (Space to toggle)"
		}
		lblDisp := m.coordCheck.label
		lockDisp := m.coordCheck.locks
		hostDisp := m.coordCheck.host
		if r != nil {
			if lblDisp != "" {
				lblDisp = r.alias("job", lblDisp)
			}
			if lockDisp != "" {
				lockDisp = r.alias("lock", lockDisp)
			}
			if hostDisp != "" {
				hostDisp = r.host(hostDisp)
			}
		}
		rows = append(rows, fieldLine(0, "Cores", m.coordCheck.cores))
		rows = append(rows, fieldLine(1, "Mem", m.coordCheck.mem))
		rows = append(rows, fieldLine(2, "Label", lblDisp))
		rows = append(rows, fieldLine(3, "Locks", lockDisp))
		rows = append(rows, fieldLine(4, "Exclusive", exVal))
		if m.fleetEnabled {
			rows = append(rows, fieldLine(5, "Host", firstNonEmpty(hostDisp, m.displayLocalHost())))
		}
		if m.coordCheck.errMsg != "" {
			rows = append(rows, " "+pal.red+"Error: "+redactStr(m.coordCheck.errMsg)+pal.reset)
		} else if m.coordCheck.loading {
			rows = append(rows, " "+pal.yellow+"Checking admission..."+pal.reset)
		} else if m.coordCheck.result != nil {
			res := m.coordCheck.result
			if r != nil {
				res = r.redactCheckResult(res)
			}
			statusLine := pal.green + "✓ OK" + pal.reset
			if !res.OK {
				statusLine = pal.red + "✗ BLOCKED: " + res.Reason + pal.reset
			}
			rows = append(rows, " "+statusLine+fmt.Sprintf("  (queue=%d, free=%.1fc/%s)",
				res.Queue, res.FreeCores, humanBytesShort(float64(res.FreeMem))))
			for _, rl := range res.Rules {
				mark := pal.green + "✓" + pal.reset
				if !rl.OK {
					mark = pal.red + "✗" + pal.reset
				}
				rows = append(rows, fmt.Sprintf(" %s %-12s %s", mark, rl.Rule, rl.Detail))
			}
		}
		rows = m.wrapDetailLines(rows, boxInner, " ")
		return []tuiVBlock{{
			kind:  "coord_check",
			title: "Admission Check (check)",
			lines: tuiBox("Admission Check", "Tab:field · Enter:check · Esc:close", rows, width, pal),
		}}
	}

	// Peaks & Reports modal (coordPeaks.open)
	var rows []string
	var title, note string
	if m.coordPeaks.mode == 0 {
		title = "Learned Sizing Peaks (history --peaks)"
		if !m.snap.loadedPeaks && m.snap.peaksErr == "" {
			note = "loading..."
			rows = append(rows, " "+pal.yellow+"Loading learned sizing peaks..."+pal.reset)
		} else if m.snap.peaksErr != "" {
			note = "error"
			rows = append(rows, " "+pal.red+"Error: "+redactStr(m.snap.peaksErr)+pal.reset)
		} else if len(m.snap.peaks) == 0 {
			note = "0 labels"
			rows = append(rows, " "+pal.dim+"No learned sizing peaks recorded yet."+pal.reset)
		} else {
			note = fmt.Sprintf("%d label(s) · Tab:Report", len(m.snap.peaks))
			if m.refreshingPeaks {
				note += " · refreshing..."
			}
			if width < 80 {
				rows = append(rows, fmt.Sprintf(" %s%-12s %4s %6s %5s %s%s", pal.bold, "LABEL", "RUNS", "MPK", "SUGM", "SUGC", pal.reset))
				for _, pk := range m.snap.peaks {
					rows = append(rows, fmt.Sprintf(" %-12s %4d %6s %5s %.1fc",
						truncateRunes(pk.Label, 12), pk.Runs,
						humanBytesShort(float64(pk.MemPeakMax)), humanBytesShort(float64(pk.SuggestMem)), pk.SuggestCores))
				}
			} else {
				rows = append(rows, fmt.Sprintf(" %s%-22s %5s %4s %4s %8s %8s %7s %7s%s",
					pal.bold, "LABEL", "RUNS", "OK", "OOM", "MEM_PEAK", "SUG_MEM", "CPU_PK", "SUG_CPU", pal.reset))
				for _, pk := range m.snap.peaks {
					rows = append(rows, fmt.Sprintf(" %-22s %5d %4d %4d %8s %8s %6.1fc %6.1fc",
						truncateRunes(pk.Label, 22), pk.Runs, pk.OK, pk.OOMBumps,
						humanBytesShort(float64(pk.MemPeakMax)), humanBytesShort(float64(pk.SuggestMem)),
						pk.CoresPeakMax, pk.SuggestCores))
				}
			}
		}
	} else {
		by := tuiReportByChoices[m.coordPeaks.byIdx]
		title = fmt.Sprintf("Job Efficiency Report (%s · --by %s)", m.sinceLabel(), by)
		if !m.snap.loadedReport && m.snap.reportErr == "" {
			note = "loading..."
			rows = append(rows, " "+pal.yellow+"Loading job efficiency report..."+pal.reset)
		} else if m.snap.reportErr != "" {
			note = "error"
			rows = append(rows, " "+pal.red+"Error: "+redactStr(m.snap.reportErr)+pal.reset)
		} else if len(m.snap.reportGroups) == 0 {
			note = "0 groups · b:by · Tab:Peaks"
			rows = append(rows, " "+pal.dim+"No job efficiency records for this window."+pal.reset)
		} else {
			note = fmt.Sprintf("%d group(s) · b:by(%s) · Tab:Peaks", len(m.snap.reportGroups), by)
			if m.refreshingReport {
				note += " · refreshing..."
			}
			if width < 80 {
				rows = append(rows, fmt.Sprintf(" %s%-12s %4s %6s %5s%s", pal.bold, "GROUP", "JOBS", "P95M", "EFF", pal.reset))
				for _, g := range m.snap.reportGroups {
					rows = append(rows, fmt.Sprintf(" %-12s %4d %6s %4.0f%%",
						truncateRunes(g.Group, 12), g.Jobs, humanBytesShort(float64(g.MemPeakP95)), g.Efficiency))
				}
			} else {
				rows = append(rows, fmt.Sprintf(" %s%-20s %5s %7s %7s %6s %8s %5s %4s %4s%s",
					pal.bold, "GROUP", "JOBS", "WAIT_AV", "RUN_AV", "CPU_AV", "MEM_P95", "EFF%", "OOM", "FAIL", pal.reset))
				for _, g := range m.snap.reportGroups {
					rows = append(rows, fmt.Sprintf(" %-20s %5d %7s %7s %5.1fc %8s %4.0f%% %4d %4d",
						truncateRunes(g.Group, 20), g.Jobs,
						formatCompactDuration(int64(g.WaitAvgS)), formatCompactDuration(int64(g.RunAvgS)),
						g.CoresUsedAvg, humanBytesShort(float64(g.MemPeakP95)),
						g.Efficiency, g.OOMKills, g.Failed))
				}
			}
		}
	}
	rows = m.wrapDetailLines(rows, boxInner, " ")
	maxVis := max(4, height-3)
	if len(rows) > maxVis {
		if m.coordPeaks.scroll > len(rows)-maxVis {
			m.coordPeaks.scroll = len(rows) - maxVis
		}
		if m.coordPeaks.scroll < 0 {
			m.coordPeaks.scroll = 0
		}
		rows = rows[m.coordPeaks.scroll:min(len(rows), m.coordPeaks.scroll+maxVis)]
	} else {
		m.coordPeaks.scroll = 0
	}
	return []tuiVBlock{{
		kind:  "coord_peaks",
		title: title,
		lines: tuiBox(title, note, rows, width, pal),
	}}
}
