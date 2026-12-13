package main

// Reconcile stopped certification jobs with GitHub's published status.

import (
	"fmt"
	"math"
	"path/filepath"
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

// reconcileCertPid returns the pid of a live pr-coord cert/cert-pr process
// for this project recorded in row, or 0 (None).
func reconcileCertPid(row *Map, legacy bool) int {
	pid, ok := reconcilePidValue(row.GetOr("pid", 0))
	if !ok || pid < 2 {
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

func reconcileMain(args []string) int {
	for _, c := range asList(LoadMap(filepath.Join(P.Data, "state.json")).GetOr("certs", []any{})) {
		row, _ := c.(*Map)
		st := row.Get("status")
		if (st != "queued" && st != "running") || reconcileCertPid(row, true) != 0 {
			continue
		}
		sha := row.Get("sha")
		if !Truthy(sha) {
			continue
		}
		target := Idx(row, "target")
		var layer any = target
		if l, ok := P.Cfg.Certification.Layers[Str(target)]; ok {
			layer = l
		}
		if layer == "platform" {
			layer = nil
			if host, ok := row.Get("host").(string); ok {
				if platform := P.HostSpec(host).Platform; platform != "" {
					layer = platform
				}
			}
		}
		statuses := landingJSONGh("api", fmt.Sprintf("repos/%s/commits/%s/statuses", P.Repo, Str(sha)))
		verdict := any("")
		for _, r := range asList(statuses) {
			if Idx(r, "context") == P.Cfg.Certification.StatusPrefix+Str(layer) {
				verdict = Idx(r, "state")
				break
			}
		}
		status := "error"
		switch verdict {
		case "success":
			status = "pass"
		case "failure":
			status = "fail"
		}
		machine := row.Get("host")
		if !Truthy(machine) {
			machine = ""
		}
		Run(CLI("cert-state", "--target", Str(target), "--sha", Str(sha), "--machine", Str(machine), Str(Idx(row, "pr")), status),
			RunOpts{Check: true, Timeout: 90})
	}
	return 0
}
