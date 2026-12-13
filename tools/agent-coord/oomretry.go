package main

import (
	"fmt"
	"math"
	"time"
)

// run --oom-retry (#2): an unattended run killed for memory is run again,
// once by default, at a larger --mem, instead of staying dead until someone
// reads the failure. Opt-in, because the command must be safe to re-run.

// OOMRetryFactor is how much --mem grows for a retry at least (the learned
// estimate after the kill may ask for more). Nextflow's examples double,
// VPA bumps 1.2x; 1.5x sits between. AGENT_COORD_OOM_RETRY_FACTOR sets it
// for the client.
var OOMRetryFactor = math.Max(1.05, envFloat("AGENT_COORD_OOM_RETRY_FACTOR", 1.5))

// memoryKillReply adds to a release's reply, when the run it ended was
// killed for memory, what a retry needs: the label's learned estimate (now
// including the kill's bump) and the lease capacity it must fit.
func (c *Coordinator) memoryKillReply(x *Lease, ended map[string]any, out reply) {
	if ended == nil {
		return
	}
	if sample, ok := endedMemSample(ended); !ok || !sample.Bump {
		return
	}
	out["memory_kill"] = true
	if est, ok := c.memEstimate(x); ok {
		out["mem_estimate"] = int64(est.Value)
	}
	_, capMem := c.capacity()
	out["mem_capacity"] = capMem
}

// logRetry records a "retried" event for a request that retries an earlier
// lease killed for memory.
func (c *Coordinator) logRetry(x *Lease, req map[string]any) {
	if x.Attempt < 2 {
		return
	}
	e := map[string]any{"attempt": x.Attempt}
	if v := getStr(req, "retry_of", ""); v != "" {
		e["retry_of"] = v
	}
	if v, ok := num(req["mem_from"]); ok {
		e["mem_from"] = int64(v)
	}
	c.log("retried", x, e)
}

// runOutcome is what one attempt of run learned at its end.
type runOutcome struct {
	leaseID string
	why     string         // for --notify-on-fail; "" if it succeeded
	release map[string]any // the service's reply to the release
}

// retryMem is the --mem to retry at after attempt ended as outcome, or 0
// with the reason there is no retry.
func retryMem(a *Args, attempt int, outcome runOutcome) (int64, string) {
	if a.OOMRetry < attempt || !truthy(outcome.release["memory_kill"]) {
		return 0, ""
	}
	mem := a.mem()
	next := max(int64(math.Ceil(OOMRetryFactor*float64(mem))), int64(numOr(outcome.release, "mem_estimate", 0)))
	if capMem := int64(numOr(outcome.release, "mem_capacity", 0)); capMem > 0 && next > capMem {
		return 0, fmt.Sprintf("not retrying: --mem %s would be over the lease capacity (%s)",
			human(float64(next)), human(float64(capMem)))
	}
	return next, ""
}

// runWithRetry runs the command (runLeased) and, with --oom-retry, again at
// a larger --mem after a memory kill, up to --oom-retry times; never after
// other failures. --notify-on-fail hears of each retry and of the final
// failure.
func runWithRetry(a *Args, command []string) (int, error) {
	var prev runOutcome
	var memFrom int64
	for attempt := 1; ; attempt++ {
		outcome := runOutcome{}
		retry := map[string]any{}
		if attempt > 1 {
			retry = map[string]any{"attempt": attempt, "retry_of": prev.leaseID, "mem_from": memFrom}
		}
		code, err := runLeasedFn(a, command, retry, &outcome)
		if err != nil {
			return code, err
		}
		next, why := retryMem(a, attempt, outcome)
		if why != "" {
			errln("agent-coord: %s: %s", outcome.leaseID, why)
			outcome.why += "; " + why
		}
		if next == 0 {
			if outcome.why != "" && a.NotifyOnFail != "" {
				notifyFailure(a, outcome.leaseID, outcome.why)
			}
			return code, nil
		}
		text := fmt.Sprintf("RETRYING: %s (%s killed for memory at --mem %s) at --mem %s, attempt %d of %d, in %s",
			a.Label, outcome.leaseID, human(float64(a.mem())), human(float64(next)), attempt+1, a.OOMRetry+1, cwd())
		errln("agent-coord: %s", text)
		if a.NotifyOnFail != "" {
			if _, err := request(map[string]any{"op": "send", "agent": a.Agent, "cwd": cwd(), "to": a.NotifyOnFail,
				"text": text}); err != nil {
				errln("agent-coord: could not send the retry notice")
			}
		}
		if err := raiseUnitMemory(a, next); err != nil {
			errln("agent-coord: %s: not retrying: %v", outcome.leaseID, err)
			if a.NotifyOnFail != "" {
				notifyFailure(a, outcome.leaseID, outcome.why)
			}
			return code, nil
		}
		prev, memFrom = outcome, a.mem()
		a.Mem = &next
	}
}

// raiseUnitMemory raises a detached Linux run's service cap (the command
// runs in the unit's own cgroup there) before a retry at mem.
var raiseUnitMemory = func(a *Args, mem int64) error {
	if a.ManagedUnit == "" || goos != "linux" {
		return nil
	}
	return runCommand([]string{"systemctl", "--user", "set-property", "--runtime", a.ManagedUnit + ".service",
		fmt.Sprintf("MemoryMax=%d", mem)}, 20*time.Second)
}
