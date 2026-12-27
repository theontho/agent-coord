package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// check --hosts asks several machines (over ssh; "local" is this one)
// whether a job of the given size could start now, and ranks them: those
// that could first, then those expected to start it soonest, then by free
// cores (#22, #5).

const hostCheckTimeout = 20 * time.Second

type hostCheck struct {
	Host     string  `json:"host"`
	OK       bool    `json:"ok"`
	Reason   string  `json:"reason,omitempty"`
	Error    string  `json:"error,omitempty"`
	Cores    float64 `json:"free_cores"`
	Mem      int64   `json:"free_mem"`
	Queue    int     `json:"queue"`
	Warning  string  `json:"warning,omitempty"`
	answered bool

	// Seconds until it is expected to start there (an estimate; nil when
	// unknown or from an older agent-coord).
	ExpectedIn *float64 `json:"expected_in,omitempty"`
}

func sshQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// checkArgv is the check command line for another host.
func checkArgv(a *Args) []string {
	argv := []string{"agent-coord"}
	if a.Agent != "" {
		argv = append(argv, "--as="+a.Agent)
	}
	argv = append(argv, "check", "--json")
	if !a.AutoCores {
		argv = append(argv, "--cores="+floatArg(a.cores()))
	}
	if !a.AutoMem {
		argv = append(argv, fmt.Sprintf("--mem=%d", a.mem()))
	}
	for _, f := range []struct {
		on   bool
		name string
	}{{a.IO, "--io"}, {a.Exclusive, "--exclusive"}, {a.ExclusiveMemory, "--exclusive-memory"}} {
		if f.on {
			argv = append(argv, f.name)
		}
	}
	if a.Headroom != 0 {
		argv = append(argv, "--headroom="+floatArg(a.Headroom))
	}
	if a.Label != "" {
		argv = append(argv, "--label="+a.Label)
	}
	if a.Expect != nil {
		argv = append(argv, fmt.Sprintf("--expect=%fs", *a.Expect))
	}
	if a.Priority != "" {
		argv = append(argv, "--priority="+a.Priority)
	}
	if a.Peak != nil {
		argv = append(argv, fmt.Sprintf("--peak=%d", *a.Peak))
	}
	for _, name := range a.Lock {
		argv = append(argv, "--lock="+name)
	}
	for _, name := range a.ExclusiveLock {
		argv = append(argv, "--exclusive-lock="+name)
	}
	for _, d := range a.Disk {
		argv = append(argv, fmt.Sprintf("--disk=%s:%d", d.path, d.size))
	}
	return argv
}

func (h *hostCheck) fill(reply map[string]any) {
	h.answered = true
	h.OK = truthy(reply["ok"])
	if truthy(reply["reason"]) {
		h.Reason = str(reply["reason"])
	}
	if truthy(reply["warning"]) {
		h.Warning = str(reply["warning"])
	}
	if free, ok := reply["free"].(map[string]any); ok {
		h.Cores = fv(free["cores"])
		h.Mem = int64(fv(free["mem"]))
	}
	h.Queue = int(fv(reply["queue"]))
	if in, ok := num(reply["expected_in"]); ok && reply["expected_in"] != nil {
		h.ExpectedIn = &in
	}
}

func checkHost(a *Args, host string) *hostCheck {
	h := &hostCheck{Host: host}
	if host == "local" {
		sized := *a
		err := autoSize(&sized)
		var reply map[string]any
		if err == nil {
			reply, err = checkReply(&sized, checkRequest(&sized))
		}
		if err != nil {
			h.Error = err.Error()
		} else {
			h.fill(reply)
		}
		return h
	}
	quoted := []string{}
	for _, arg := range checkArgv(a) {
		quoted = append(quoted, sshQuote(arg))
	}
	// Non-interactive shells often lack ~/.local/bin on PATH.
	remote := `PATH="$HOME/.local/bin:$PATH" ` + strings.Join(quoted, " ")
	output, err := commandOutput([]string{
		"ssh",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=5",
		"-o", "ServerAliveInterval=3",
		"-o", "ServerAliveCountMax=2",
		"--", host, remote,
	}, hostCheckTimeout)
	// check exits 1 when the job could not start: the JSON still says why.
	var reply map[string]any
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "{") && json.Unmarshal([]byte(line), &reply) == nil {
			h.fill(reply)
			return h
		}
	}
	if err != nil {
		h.Error = strings.TrimSpace(err.Error())
	} else {
		h.Error = "no answer (is agent-coord current there?)"
	}
	return h
}

func checkHosts(a *Args) (int, error) {
	hosts := []string{}
	for _, h := range strings.Split(a.Hosts, ",") {
		if h = strings.TrimSpace(h); h != "" && !contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	for _, h := range hosts {
		if strings.HasPrefix(h, "-") {
			return 0, fail("agent-coord check: bad host name %s", quoteText(h))
		}
	}
	results := make([]*hostCheck, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = checkHost(a, host)
		}()
	}
	wg.Wait()
	sort.SliceStable(results, func(i, j int) bool {
		x, y := results[i], results[j]
		if x.OK != y.OK {
			return x.OK
		}
		if x.answered != y.answered {
			return x.answered
		}
		if (x.ExpectedIn != nil) != (y.ExpectedIn != nil) {
			return x.ExpectedIn != nil
		}
		if x.ExpectedIn != nil && *x.ExpectedIn != *y.ExpectedIn {
			return *x.ExpectedIn < *y.ExpectedIn
		}
		return x.Cores > y.Cores
	})
	if a.JSON {
		data, _ := marshal(results)
		out("%s", data)
	} else {
		out("%-24s %-7s %10s %9s %5s  %s", "HOST", "START", "FREE_CORES", "FREE_MEM", "QUEUE", "WHY NOT")
		for _, h := range results {
			start, why := "no", h.Reason
			switch {
			case h.OK:
				start, why = "yes", ""
			case h.ExpectedIn != nil:
				start = approxDuration(*h.ExpectedIn)
			case !h.answered:
				start, why = "?", h.Error
			}
			if !h.answered {
				out("%-24s %-7s %10s %9s %5s  %s", h.Host, start, "-", "-", "-", why)
				continue
			}
			out("%-24s %-7s %10.1f %9s %5d  %s", h.Host, start, h.Cores, human(float64(h.Mem)), h.Queue, why)
		}
	}
	if len(results) > 0 && results[0].OK {
		return 0, nil
	}
	return 1, nil
}
