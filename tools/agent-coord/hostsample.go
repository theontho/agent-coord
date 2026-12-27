package main

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"
)

// Host samples: once a minute, what the whole machine was doing next to what
// leases used, in host.jsonl beside the history (rotated like it; its own
// file, so that samples do not push job events out of the history). They
// answer what the job records cannot: whether cores were free while requests
// waited, and who used the rest. "history --host" prints them; nothing is
// learned from them.

// HostSampleEvery is the seconds between two samples.
const HostSampleEvery = 60.0

// hostMark is what the last sample measured rates from.
type hostMark struct {
	mono   float64
	slices map[string]float64 // slice -> CPU seconds so far
}

func (c *Coordinator) hostFile() string {
	return filepath.Join(filepath.Dir(c.historyFile), "host.jsonl")
}

// hostSampleDue reports whether sampleHost will record a host sample at mono.
func (c *Coordinator) hostSampleDue(mono float64) bool {
	if c.memoryOnly {
		return false
	}
	last := c.hostMark
	return last == nil || mono-last.mono >= HostSampleEvery || mono < last.mono
}

// sampleHost appends a host sample when one is due (caller holds c.mu).
// slices are the CPU seconds agents.slice and leases.slice have used (Linux).
func (c *Coordinator) sampleHost(mono float64, sample Sample, slices map[string]float64) {
	if !c.hostSampleDue(mono) {
		return
	}
	last := c.hostMark
	c.hostMark = &hostMark{mono, slices}
	if last == nil {
		return // rates need two readings
	}
	nested := c.nesting()
	leased, claimed := 0.0, 0.0
	for _, x := range c.State.Leases {
		claimed += c.cpuClaim(x)
		if _, inner := nested[x.ID]; !inner {
			leased += c.peakOwn[x.ID]
		}
	}
	cores, _ := c.capacity()
	e := map[string]any{"time": round(c.now(), 1), "event": "host", "cores": cores, "busy": round(c.busy, 2),
		"leased": round(math.Min(leased, c.busy), 2), "claimed": round(claimed, 2),
		"available": sample.Available, "leases": len(c.State.Leases), "queue": len(c.State.Queue)}
	if len(c.State.Queue) > 0 {
		kinds := map[string]int{}
		for _, x := range c.State.Queue {
			kinds[waitKind(x.ReasonKind)]++
		}
		e["waiting"] = kinds
	}
	for name, now := range slices {
		if before, ok := last.slices[name]; ok && now >= before {
			e[strings.TrimSuffix(name, ".slice")+"_slice"] = round((now-before)/(mono-last.mono), 2)
		}
	}
	if p := sample.Pressure; p != nil {
		for key, psi := range map[string]*PSI{"cpu_psi": p.CPU, "mem_psi": p.Memory, "io_psi": p.IO} {
			if psi != nil {
				e[key] = []float64{psi.Some60, psi.Full60}
			}
		}
	}
	if line, err := json.Marshal(e); err == nil {
		if err := appendRotated(c.hostFile(), line); err != nil {
			c.stderr("agent-coord: host samples: %v", err)
		}
	}
}

// printHostSamples is "history --host".
func printHostSamples(a *Args, since float64) error {
	path := filepath.Join(filepath.Dir(HistoryFile), "host.jsonl")
	if !a.JSON {
		out("%-14s %6s %7s %8s %7s %7s %7s %6s %6s  %s", "TIME", "BUSY", "LEASED", "AGENTS", "CLAIMED", "LEASES",
			"QUEUED", "CPU%", "MEM%", "IO%")
	}
	shown := 0
	eachHistory(since, path, func(e map[string]any) {
		shown++
		if a.JSON {
			data, _ := marshal(e)
			out("%s", data)
			return
		}
		psi := func(key string) string {
			if v, ok := e[key].([]any); ok && len(v) > 0 {
				return fmt.Sprintf("%.0f", fv(v[0]))
			}
			return "-"
		}
		agents := "-"
		if v, ok := num(e["agents_slice"]); ok {
			agents = fmt.Sprintf("%.1f", v)
		}
		out("%-14s %6.1f %7.1f %8s %7.1f %7d %7d %6s %6s  %s", localTime(fv(e["time"]), "01-02 15:04"), fv(e["busy"]),
			fv(e["leased"]), agents, fv(e["claimed"]), int(fv(e["leases"])), int(fv(e["queue"])),
			psi("cpu_psi"), psi("mem_psi"), psi("io_psi"))
	})
	if shown == 0 && !a.JSON {
		out("no host samples since %s", time.Unix(int64(since), 0).Local().Format("01-02 15:04"))
	}
	return nil
}
