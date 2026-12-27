package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// Requests arrive as decoded JSON objects (numbers are float64). These
// helpers read their fields with defaults.

// badRequest is raised (panicked) by request accessors when a required field
// is missing or has the wrong type; Handle turns it into an error reply.
type badRequest struct{ msg string }

func (b badRequest) Error() string { return "bad request: " + b.msg }

func num(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// isInt reports whether v is an integral number (not a bool).
func isInt(v any) bool {
	f, ok := num(v)
	if _, isBool := v.(bool); isBool {
		return false
	}
	return ok && f == math.Trunc(f) && !math.IsInf(f, 0)
}

// isNumber reports whether v is a number (not a bool).
func isNumber(v any) bool {
	_, ok := num(v)
	return ok
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	if f, ok := num(v); ok {
		return f != 0
	}
	return true
}

// valueText is a request value as text: strings as they are, None, True
// and False, whole floats with ".0" (2.0), other numbers as the shortest
// form, anything else as JSON. Replies and logs depend on this exact text.
func valueText(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e16 {
			return strconv.FormatFloat(x, 'f', 1, 64)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case int, int64, int32:
		return fmt.Sprint(x)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func getStr(req map[string]any, key, def string) string {
	v, ok := req[key]
	if !ok {
		return def
	}
	return valueText(v)
}

func getFloat(req map[string]any, key string, def float64) float64 {
	v, ok := req[key]
	if !ok {
		return def
	}
	f, ok := num(v)
	if !ok {
		if s, isStr := v.(string); isStr {
			if p, err := strconv.ParseFloat(s, 64); err == nil {
				return p
			}
		}
		panic(badRequest{fmt.Sprintf("%s must be a number", key)})
	}
	return f
}

func mustFloat(req map[string]any, key string) float64 {
	if _, ok := req[key]; !ok {
		panic(badRequest{fmt.Sprintf("'%s'", key)})
	}
	return getFloat(req, key, 0)
}

// strList is [str(n) for n in v or []].
func strList(v any) []string {
	out := []string{}
	switch x := v.(type) {
	case []any:
		for _, n := range x {
			out = append(out, valueText(n))
		}
	case []string:
		out = append(out, x...)
	}
	return out
}

func sizeMap(v any) map[string]int64 {
	out := map[string]int64{}
	switch x := v.(type) {
	case map[string]any:
		for k, n := range x {
			f, ok := num(n)
			if !ok {
				panic(badRequest{"disk sizes must be numbers"})
			}
			out[k] = int64(f)
		}
	case map[string]int64:
		for k, n := range x {
			out[k] = n
		}
	}
	return out
}

// toMap turns a struct into its JSON object form.
func toMap(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

func stringsToAny(s []string) []any {
	if len(s) == 0 {
		return []any{}
	}
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

// agentSeenToMap converts AgentSeen directly to its JSON-compatible map form
// without a json.Marshal/json.Unmarshal round-trip.
func agentSeenToMap(name string, a *AgentSeen) map[string]any {
	if a == nil {
		return map[string]any{"name": name}
	}
	m := make(map[string]any, 5)
	m["name"] = name
	m["last_seen"] = a.LastSeen
	if a.Cwd != "" {
		m["cwd"] = a.Cwd
	}
	if a.PID != 0 {
		m["pid"] = float64(a.PID)
	}
	if a.CLI != "" {
		m["cli"] = a.CLI
	}
	return m
}

// leaseToMap converts Lease directly to its JSON-compatible map form without
// a json.Marshal/json.Unmarshal round-trip, matching toMap(x) field names,
// omitempty rules, and decoded JSON value types.
func leaseToMap(x *Lease) map[string]any {
	if x == nil {
		return map[string]any{}
	}
	m := make(map[string]any, 28)
	m["id"] = x.ID
	m["agent"] = x.Agent
	m["pid"] = float64(x.PID)
	m["cores"] = x.Cores
	m["mem"] = float64(x.Mem)
	m["label"] = x.Label
	m["exclusive"] = x.Exclusive
	m["asked"] = x.Asked
	m["cwd"] = x.Cwd
	if x.Locks == nil {
		m["locks"] = nil
	} else {
		m["locks"] = stringsToAny(x.Locks)
	}
	m["expect"] = x.Expect
	m["expect_source"] = x.ExpectSource
	if x.Disk == nil {
		m["disk"] = nil
	} else if len(x.Disk) == 0 {
		m["disk"] = map[string]any{}
	} else {
		d := make(map[string]any, len(x.Disk))
		for k, v := range x.Disk {
			d[k] = float64(v)
		}
		m["disk"] = d
	}
	if x.DiskSlotSize != 0 {
		m["disk_slot_size"] = float64(x.DiskSlotSize)
	}
	if x.DiskSlotReq != "" {
		m["disk_slot_req"] = x.DiskSlotReq
	}
	if x.DiskSlotKeep {
		m["disk_slot_keep"] = true
	}
	if x.DiskSlot != "" {
		m["disk_slot"] = x.DiskSlot
	}
	if x.DiskSlotPath != "" {
		m["disk_slot_path"] = x.DiskSlotPath
	}
	if x.ExclusiveMemory {
		m["exclusive_memory"] = true
	}
	if len(x.ExclusiveLocks) > 0 {
		m["exclusive_locks"] = stringsToAny(x.ExclusiveLocks)
	}
	if x.IO {
		m["io"] = true
	}
	if x.Reserve {
		m["reserve"] = true
	}
	if x.FromReservation != "" {
		m["from_reservation"] = x.FromReservation
	}
	if x.Peak != 0 {
		m["peak"] = float64(x.Peak)
	}
	if x.Repo != "" {
		m["repo"] = x.Repo
	}
	if x.PrivateTmp {
		m["private_tmp"] = true
	}
	if x.Priority != "" {
		m["priority"] = x.Priority
	}
	if x.Headroom != 0 {
		m["headroom"] = x.Headroom
	}
	if x.Pidfile != "" {
		m["pidfile"] = x.Pidfile
	}
	if x.Unit != "" {
		m["unit"] = x.Unit
	}
	if x.RunUnit != "" {
		m["run_unit"] = x.RunUnit
	}
	if x.Granted != nil {
		m["granted"] = *x.Granted
	}
	if x.Running {
		m["running"] = true
	}
	if x.MissingSince != nil {
		m["missing_since"] = *x.MissingSince
	}
	if x.Tmp != "" {
		m["tmp"] = x.Tmp
	}
	if len(x.PhaseLocks) > 0 {
		pl := make(map[string]any, len(x.PhaseLocks))
		for k, v := range x.PhaseLocks {
			pl[k] = v
		}
		m["phase_locks"] = pl
	}
	if len(x.ExclusiveUsage) > 0 {
		eu := make(map[string]any, len(x.ExclusiveUsage))
		for k, u := range x.ExclusiveUsage {
			if u == nil {
				eu[k] = nil
				continue
			}
			um := map[string]any{"since": u.Since, "observed": u.Observed, "active": u.Active}
			if u.SampleAt != nil {
				um["sample_at"] = *u.SampleAt
			}
			if u.IdleSince != nil {
				um["idle_since"] = *u.IdleSince
			}
			if u.Busy != nil {
				um["busy"] = *u.Busy
			}
			eu[k] = um
		}
		m["exclusive_usage"] = eu
	}
	if len(x.ExclusiveWarnings) > 0 {
		ew := make(map[string]any, len(x.ExclusiveWarnings))
		for k, v := range x.ExclusiveWarnings {
			ew[k] = v
		}
		m["exclusive_warnings"] = ew
	}
	if x.ExclusiveOverrunTold {
		m["exclusive_overrun_told"] = true
	}
	if x.OverrunTold != "" {
		m["overrun_told"] = x.OverrunTold
	}
	if x.OverrunReason != "" {
		m["overrun_reason"] = x.OverrunReason
	}
	if x.BackfillReason != "" {
		m["backfill_reason"] = x.BackfillReason
	}
	if x.BackfillHead != "" {
		m["backfill_head"] = x.BackfillHead
	}
	if x.ShortPass {
		m["short_pass"] = true
	}
	if x.Shared {
		m["shared"] = true
	}
	if x.Reason != "" {
		m["reason"] = x.Reason
	}
	if x.ReasonKind != "" {
		m["reason_kind"] = x.ReasonKind
	}
	if x.HeadSince != nil {
		m["head_since"] = *x.HeadSince
	}
	if x.ProjectedStart != nil {
		m["projected_start"] = *x.ProjectedStart
	}
	if len(x.ProjectedEnding) > 0 {
		m["projected_ending"] = stringsToAny(x.ProjectedEnding)
	}
	if x.Corrections != 0 {
		m["corrections"] = float64(x.Corrections)
	}
	if x.Nudged {
		m["nudged"] = true
	}
	if x.StuckTold {
		m["stuck_told"] = true
	}
	if x.SizeTold {
		m["size_told"] = true
	}
	if x.Attempt != 0 {
		m["attempt"] = float64(x.Attempt)
	}
	if x.BlockTold {
		m["block_told"] = true
	}
	if x.Demoted != "" {
		m["demoted"] = x.Demoted
	}
	if x.IOHint {
		m["io_hint"] = true
	}
	if len(x.WaitKinds) > 0 {
		wk := make(map[string]any, len(x.WaitKinds))
		for k, v := range x.WaitKinds {
			wk[k] = v
		}
		m["wait_kinds"] = wk
	}
	if x.WaitKindAt != nil {
		m["wait_kind_at"] = []any{x.WaitKindAt.Kind, x.WaitKindAt.At}
	}
	if x.Project != "" {
		m["project"] = x.Project
	}
	if x.Client != 0 {
		m["client"] = float64(x.Client)
	}
	if x.MinCores != 0 {
		m["min_cores"] = x.MinCores
	}
	if x.MaxCores != 0 {
		m["max_cores"] = x.MaxCores
	}
	if x.Elastic {
		m["elastic"] = true
	}
	if x.Scope != "" {
		m["scope"] = x.Scope
	}
	if x.ScopeReady {
		m["scope_ready"] = true
	}
	if x.Slice != "" {
		m["slice"] = x.Slice
	}
	if x.CPUWeight != "" {
		m["cpu_weight"] = x.CPUWeight
	}
	if x.AllowedCPUs != "" {
		m["allowed_cpus"] = x.AllowedCPUs
	}
	if x.SharedCPUs {
		m["shared_cpus"] = true
	}
	if x.ResizedAt != nil {
		m["resized_at"] = *x.ResizedAt
	}
	if x.ResizeKind != "" {
		m["resize_kind"] = x.ResizeKind
	}
	if x.ResizeNote != "" {
		m["resize_note"] = x.ResizeNote
	}
	if x.ResizeFailures != 0 {
		m["resize_failures"] = float64(x.ResizeFailures)
	}
	if x.ResizeRetryAt != 0 {
		m["resize_retry_at"] = x.ResizeRetryAt
	}
	if x.ShrinkTold != "" {
		m["shrink_told"] = x.ShrinkTold
	}
	if x.UnfairTold {
		m["unfair_told"] = true
	}
	if x.PIDStart != "" {
		m["pid_start"] = x.PIDStart
	}
	if len(x.LockGens) > 0 {
		lg := make(map[string]any, len(x.LockGens))
		for k, v := range x.LockGens {
			lg[k] = float64(v)
		}
		m["lock_gens"] = lg
	}
	if x.JobPID != 0 {
		m["job_pid"] = float64(x.JobPID)
	}
	if x.JobStart != "" {
		m["job_start"] = x.JobStart
	}
	if x.Orphaned != nil {
		m["orphaned"] = *x.Orphaned
	}
	if x.Frozen != nil {
		m["frozen"] = *x.Frozen
	}
	if x.FrozenFor != "" {
		m["frozen_for"] = x.FrozenFor
	}
	if x.FrozenHow != "" {
		m["frozen_how"] = x.FrozenHow
	}
	if len(x.FrozenPIDs) > 0 {
		fp := make(map[string]any, len(x.FrozenPIDs))
		for k, v := range x.FrozenPIDs {
			fp[strconv.Itoa(k)] = v
		}
		m["frozen_pids"] = fp
	}
	return m
}
