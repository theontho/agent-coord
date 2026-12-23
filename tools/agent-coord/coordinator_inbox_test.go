package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestCoordinatorInboxNonDestructivePeekAndCLI(t *testing.T) {
	f := newFixture(t)

	sessRep := f.c.Handle(map[string]any{"op": "session", "agent": "beta"})
	tokBeta := str(sessRep["session"])
	if tokBeta == "" {
		t.Fatalf("expected session token for beta, got %v", sessRep)
	}

	f.c.Handle(map[string]any{"op": "send", "agent": "alpha", "to": "beta", "text": "direct note for beta"})
	f.c.Handle(map[string]any{"op": "send", "agent": "alpha", "to": "all", "text": "broadcast to everyone"})

	peekRep := f.c.Handle(map[string]any{"op": "inbox", "peek": true, "everyone": true, "all": true})
	if peekRep["error"] != nil {
		t.Fatalf("peek failed: %v", peekRep["error"])
	}
	if f.c.State.Read["beta"] != 0 {
		t.Fatalf("peek MUST NOT advance beta Read cursor, got %d", f.c.State.Read["beta"])
	}
	msgs, _ := peekRep["messages"].([]*Message)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages from peek, got %d", len(msgs))
	}

	betaRep := f.c.Handle(map[string]any{"op": "inbox", "agent": "beta", "session": tokBeta})
	betaMsgs, _ := betaRep["messages"].([]*Message)
	if len(betaMsgs) != 2 {
		t.Fatalf("beta should still receive both unread messages after peek, got %d", len(betaMsgs))
	}

	// CLI `inbox --peek --everyone --all --json` must not consume unread messages.
	f.c.Handle(map[string]any{"op": "send", "agent": "gamma", "to": "beta", "text": "third unread msg"})
	savedCall := callFn
	savedStdout := stdout
	t.Cleanup(func() {
		callFn = savedCall
		stdout = savedStdout
	})
	callFn = func(req map[string]any, _ string, _ float64, _ bool) (map[string]any, error) {
		raw, err := json.Marshal(f.c.Handle(req))
		if err != nil {
			return nil, err
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		return out, nil
	}
	var buf bytes.Buffer
	stdout = &buf
	a, err := parseArgs([]string{"inbox", "--peek", "--everyone", "--all", "--json"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if err := cmdInbox(a); err != nil {
		t.Fatalf("cmdInbox: %v", err)
	}
	if !strings.Contains(buf.String(), "third unread msg") {
		t.Fatalf("CLI peek output missing third unread msg: %s", buf.String())
	}
	betaRep2 := f.c.Handle(map[string]any{"op": "inbox", "agent": "beta", "session": tokBeta})
	betaMsgs2, _ := betaRep2["messages"].([]*Message)
	if len(betaMsgs2) != 1 || betaMsgs2[0].Text != "third unread msg" {
		t.Fatalf("beta lost unread message after CLI peek: %v", betaMsgs2)
	}

	// Single-agent `inbox --peek` must NOT mutate c.State.Agents / agents.json.
	f.c.Handle(map[string]any{"op": "send", "agent": "alpha", "to": "ghost-observer", "text": "hello ghost"})
	rep := f.c.Handle(map[string]any{"op": "inbox", "agent": "ghost-observer", "cwd": "/tmp/ghost", "peek": true})
	if rep["error"] != nil {
		t.Fatalf("single-agent peek failed: %v", rep["error"])
	}
	if _, recorded := f.c.State.Agents["ghost-observer"]; recorded {
		t.Fatalf("single-agent inbox --peek MUST NOT record agent in c.State.Agents")
	}
	if f.c.State.Read["ghost-observer"] != 0 {
		t.Fatalf("single-agent inbox --peek MUST NOT advance Read cursor, got %d", f.c.State.Read["ghost-observer"])
	}
}

func TestCoordPowerCostSeparationFormatting(t *testing.T) {
	leaseTag := formatLeaseTelemetryTag(map[string]any{"watts": 42.0, "energy_wh": 3.32, "cost_usd": 0.0018, "currency": "$"})
	if !strings.Contains(leaseTag, "pwr $0.0018") {
		t.Fatalf("formatLeaseTelemetryTag missing 'pwr $0.0018': %q", leaseTag)
	}
	histParts := strings.Join(formatHistoryTelemetryParts(map[string]any{"watts_avg": 42.0, "energy_wh": 3.32, "cost_usd": 0.0018, "currency": "$"}), ", ")
	if !strings.Contains(histParts, "pwr $0.0018") {
		t.Fatalf("formatHistoryTelemetryParts missing 'pwr $0.0018': %q", histParts)
	}
	sumRows := summarizeJobs([]map[string]any{
		{"id": "L102", "lb": "go test", "as": "wt", "c": 4.0, "m": float64(4 * GiB), "r": 374.0, "w": 0.0, "ew": 3.32, "wa": 32.0, "cost": 0.0018, "cur": "$"},
	}, "label")
	if len(sumRows) != 1 || fv(sumRows[0]["cost_total"]) != 0.0018 || fv(sumRows[0]["power_cost_total"]) != 0.0018 {
		t.Fatalf("summarizeJobs must keep cost_total and populate power_cost_total: %+v", sumRows)
	}
}

func TestExtractCompanionInvocationPreservesLeadingGlobalAs(t *testing.T) {
	bin, args, ok := extractCompanionInvocation([]string{"--as", "observer", "tui", "--dump", "80x24"})
	if !ok || bin != "agent-top" || strings.Join(args, " ") != "--as observer --dump 80x24" {
		t.Fatalf("got (%q, %v, %v)", bin, args, ok)
	}
	bin, args, ok = extractCompanionInvocation([]string{"--as=bot", "usage", "--since", "7d"})
	if !ok || bin != "agent-meter" || strings.Join(args, " ") != "--as=bot usage --since 7d" {
		t.Fatalf("got (%q, %v, %v)", bin, args, ok)
	}
	if _, _, ok := extractCompanionInvocation([]string{"--as", "bot", "status"}); ok {
		t.Fatal("status must not delegate to a companion")
	}
}
