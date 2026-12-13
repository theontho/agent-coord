package main

// Reconcile stopped certification jobs with GitHub's published status.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

func init() { registerCommand("reconcile", reconcileMain) }

// certProcess returns pid if it is a live pr-coord cert/cert-pr process
// for this project (or, with legacy, a cert.sh), or 0.
func certProcess(pid int, legacy bool) int {
	if pid < 2 {
		return 0
	}
	ps, err := runCapture(context.Background(), []string{"ps", "-p", strconv.Itoa(pid), "-o", "args="}, 10*time.Second)
	if err != nil || ps.Code != 0 {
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
		raw, err := landingGh(context.Background(), ghTimeout, "api", fmt.Sprintf("repos/%s/commits/%s/statuses", P.Repo, c.SHA))
		if err != nil {
			return err
		}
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
		if err := runChecked(context.Background(), CLI("cert-state", "--target", c.Target, "--sha", c.SHA, "--machine", c.Host, strconv.Itoa(c.PR), status),
			CmdOpts{Timeout: 90 * time.Second}); err != nil {
			return err
		}
	}
	return nil
}
