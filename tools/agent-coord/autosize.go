package main

import (
	"fmt"
	"math"
)

// Sizes are optional on run, hold and check: the "size" op picks them for a
// label from what its runs used, else from its project's runs, else a small
// default. The client then asks for them like sizes given by hand.
//
// The picked --mem is a loose cap (AutoMemSlack times the estimate) with the
// estimate itself as --peak, so admission counts what the label needs while
// an unusually big run is not killed for it. The picked --cores doubles after
// a run that used all it had: a cap hides how much more it would have used.

const (
	AutoCores    = 2.0
	AutoMem      = 4 * GiB
	AutoMemMin   = GiB
	AutoMemSlack = 2.0
)

func (c *Coordinator) opSize(req map[string]any, agent string) reply {
	x := &Lease{Agent: agent, Label: getStr(req, "label", ""), Repo: getStr(req, "repo", ""),
		Project: getStr(req, "project", ""), Client: ClientVersion}
	capCores, capMem := c.capacity()

	cores, coresFrom := math.Min(AutoCores, capCores), "default"
	if samples, from := c.coresHistory(x); len(samples) > 0 {
		cores, coresFrom = autoCores(samples), from
	}
	out := reply{"cores": clamp(math.Ceil(cores), 1, math.Max(1, math.Floor(capCores))), "cores_from": coresFrom}

	mem, memFrom := min(AutoMem, capMem/2), "default"
	samples, from := c.memHistory(x)
	if est, ok := estimateSize(samples, PeakSizingMargin); ok {
		// Give AutoMemSlack headroom over the peak (+ margin) without stacking
		// it on top of estimateSize's (1 + 1/n) small-sample factor.
		mem, memFrom = max(int64(AutoMemSlack*est.Peak*(1+PeakSizingMargin)), int64(est.Value), AutoMemMin), from
		out["peak"] = min(int64(est.Value/(1+PeakSizingMargin)), capMem)
	}
	mem = min(mem, capMem)
	out["mem"], out["mem_from"] = mem, memFrom
	return out
}

// autoCores is the --cores for a label whose runs used samples.
func autoCores(samples []sizeSample) float64 {
	if est, ok := cpuEstimate(samples, CPULearnRuns); ok {
		for _, s := range lastN(samples, CPUCapHold) {
			if s.Cap {
				return math.Max(est, 2*s.V)
			}
		}
		return est
	}
	top, capped := 0.0, false
	for _, s := range samples {
		top, capped = math.Max(top, s.V), capped || s.Cap
	}
	if capped {
		return 2 * top
	}
	return math.Max(AutoCores, top) // too few runs to go below the default
}

// autoSize asks the service for the sizes a did not give.
func autoSize(a *Args) error {
	if !a.AutoCores && !a.AutoMem {
		return nil
	}
	r, err := request(map[string]any{"op": "size", "agent": a.Agent, "label": a.Label, "repo": nilIfEmpty(a.Repo),
		"project": nilIfEmpty(a.Project)})
	if err != nil {
		return fail("%v\nagent-coord: could not choose sizes (a service from before this version cannot: restart it); give --cores and --mem", err)
	}
	var said string
	from := map[string]string{"label": "its earlier runs", "similar": "runs of similar labels",
		"project": "this project's runs", "default": "the default, nothing is known yet"}
	if a.AutoCores {
		cores := fv(r["cores"])
		if cores <= 0 {
			return fail("agent-coord: the service chose no --cores; give --cores and --mem")
		}
		a.Cores = &cores
		said = fmt.Sprintf("--cores %s (from %s)", g(cores), from[str(r["cores_from"])])
	}
	if a.AutoMem {
		mem := int64(fv(r["mem"]))
		if mem <= 0 {
			return fail("agent-coord: the service chose no --mem; give --cores and --mem")
		}
		if a.Peak != nil {
			mem = max(mem, *a.Peak)
		} else if peak := int64(fv(r["peak"])); peak > 0 {
			peak = min(peak, mem)
			a.Peak = &peak
		}
		if a.Tmpfs != nil {
			mem += *a.Tmpfs
		}
		a.Mem = &mem
		if said != "" {
			said += ", "
		}
		said += fmt.Sprintf("--mem %s (from %s)", human(float64(mem)), from[str(r["mem_from"])])
	}
	if !a.JSON {
		errln("agent-coord: %s: using %s", a.Label, said)
	}
	return nil
}
