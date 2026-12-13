package main

// Reconcile stopped certification jobs with GitHub's published status.

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

func init() { registerCommand("reconcile", reconcileMain) }

// reconcilePidValue is int(row.get("pid", 0)); ok is false on ValueError.
func reconcilePidValue(v any) (int, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case int:
		return x, true
	case float64:
		if math.IsNaN(x) {
			return 0, false
		}
		if math.IsInf(x, 0) {
			panic(&PyErr{Type: "OverflowError", Msg: "cannot convert float infinity to integer"})
		}
		return int(x), true
	case string:
		var n int
		if e := Try(func() { n = parseInt(x) }, "ValueError"); e != nil {
			return 0, false
		}
		return n, true
	}
	panic(TypeError("int() argument must be a string, a bytes-like object or a real number, not '" + typeName(v) + "'"))
}

// reconcileCertPid returns the pid of a live certification process
// recorded in row (another area's *Map record), or 0.
func reconcileCertPid(row *Map, legacy bool) int {
	pid, ok := reconcilePidValue(row.GetOr("pid", 0))
	if !ok {
		return 0
	}
	return certProcess(pid, legacy)
}

// certProcess returns pid if it is a live pr-coord cert/cert-pr process
// for this project (or, with legacy, a cert.sh), or 0.
func certProcess(pid int, legacy bool) int {
	if pid < 2 {
		return 0
	}
	ps := Run([]string{"ps", "-p", strconv.Itoa(pid), "-o", "args="}, RunOpts{Capture: true, Timeout: 10})
	if ps.Code != 0 {
		return 0
	}
	out := ps.Stdout
	if strings.Contains(out, "pr-coord") &&
		(strings.Contains(out, " cert ") || strings.Contains(out, " cert-pr ")) &&
		(strings.Contains(out, P.ConfigFile) || strings.Contains(out, "--project "+P.Name+" ")) {
		return pid
	}
	if legacy && strings.Contains(out, "cert.sh ") {
		return pid
	}
	return 0
}

// certStatus is a GitHub commit status.
type certStatus struct {
	Context string `json:"context"`
	State   string `json:"state"`
}

func reconcileMain(args []string) int { return fail(reconcile()) }

// reconcile records the published verdict of certification jobs whose
// process is gone.
func reconcile() error {
	s, err := loadState()
	if err != nil {
		return err
	}
	for _, c := range s.Certs {
		if c.Status != "queued" && c.Status != "running" || c.SHA == "" {
			continue
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(c.PID.String())); err == nil && certProcess(pid, true) != 0 {
			continue
		}
		layer, ok := P.Cfg.Certification.Layers[c.Target]
		if !ok {
			layer = c.Target
		}
		if layer == "platform" {
			layer = P.HostSpec(c.Host).Platform
		}
		var statuses []certStatus
		raw := landingGh(RunOpts{Capture: true, Timeout: 90}, "api", fmt.Sprintf("repos/%s/commits/%s/statuses", P.Repo, c.SHA))
		if raw.Code != 0 {
			return fmt.Errorf("gh api: %s", cmp.Or(strings.TrimSpace(raw.Stderr), "gh api failed"))
		}
		if err := json.Unmarshal([]byte(raw.Stdout), &statuses); err != nil {
			return fmt.Errorf("commit statuses of %s: %w", c.SHA, err)
		}
		verdict := ""
		if i := slices.IndexFunc(statuses, func(r certStatus) bool { return r.Context == P.Cfg.Certification.StatusPrefix+layer }); i >= 0 {
			verdict = statuses[i].State
		}
		status := map[string]string{"success": "pass", "failure": "fail"}[verdict]
		if status == "" {
			status = "error"
		}
		Run(CLI("cert-state", "--target", c.Target, "--sha", c.SHA, "--machine", c.Host, strconv.Itoa(c.PR), status),
			RunOpts{Check: true, Timeout: 90})
	}
	return nil
}
