package meter

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// cmdFleetExport prints everything another machine's fleet view shows about
// this one as a single JSON object. Each member is what the subcommand it
// comes from prints with --json, or null if that failed, and is written as
// soon as it is there: the reader uses what arrived before its timeout.
func cmdFleetExport(a *Args) error {
	since := 7 * 86400.0
	if a.Since != nil {
		since = *a.Since
	}
	nowF := nowFn()
	now := int64(nowF)
	cfg := loadConfigCached(ConfigFile)
	q := newFleetQuery(since, a.UsageBy, a.FilterAgent, a.Local)

	w := stdout
	var writeMu sync.Mutex
	first := true
	writeRaw := func(key string, raw []byte) {
		if len(raw) == 0 {
			raw = []byte("null")
		}
		var buf bytes.Buffer
		buf.Grow(len(key) + len(raw) + 4)
		writeMu.Lock()
		if first {
			buf.WriteByte('{')
			first = false
		} else {
			buf.WriteByte(',')
		}
		buf.WriteString(strconv.Quote(key))
		buf.WriteByte(':')
		buf.Write(raw)
		_, _ = w.Write(buf.Bytes())
		writeMu.Unlock()
	}
	writeVal := func(key string, v any) {
		raw, err := marshal(v)
		if err != nil {
			writeRaw(key, nil)
			return
		}
		writeRaw(key, raw)
	}

	var wg sync.WaitGroup

	// 1. Local coord status & inbox (fast IPC, fail-fast retry=0).
	wg.Add(1)
	go func() {
		defer restoreTerminalOnPanic()
		defer wg.Done()
		if st, err := callFn(map[string]any{"op": "status"}, "", 0, false); err == nil && st != nil && st["error"] == nil {
			writeVal("status", st)
		} else {
			writeRaw("status", nil)
		}
		if inb, err := callFn(map[string]any{
			"op": "inbox", "agent": a.Agent, "peek": true, "everyone": true, "all": true,
		}, "", 0, false); err == nil && inb != nil && inb["error"] == nil {
			writeVal("inbox", inb)
		} else {
			writeRaw("inbox", nil)
		}
	}()

	// 2. Single-pass history.jsonl* scan for both alerts and coord jobs.
	wg.Add(1)
	go func() {
		defer restoreTerminalOnPanic()
		defer wg.Done()
		cutoff := nowF - since
		alertEvents, jobEvents := scanHistoryAlertsAndJobs(cutoff, "")
		if alertEvents == nil {
			alertEvents = []map[string]any{}
		}
		writeVal("alerts", alertEvents)

		records := loadCoordJobRecordsFromEvents(cutoff, jobEvents)
		writeVal("jobs", buildCoordJobsPayload(since, 40, records))
	}()

	// 3. Cached quotas + cached provider status.
	wg.Add(1)
	go func() {
		defer restoreTerminalOnPanic()
		defer wg.Done()
		rep := collectQuotasWithLimits(cfg, "", false, true, nil, now)
		rep.Accounts = cfg.Quota.Filter(rep.Accounts)
		if statusRep := LoadProviderStatusCache(""); len(statusRep.Statuses) > 0 {
			rep.ProviderStatus = statusRep.Statuses
		}
		writeVal("quotas", rep)
	}()

	// 4. Cached org credits.
	wg.Add(1)
	go func() {
		defer restoreTerminalOnPanic()
		defer wg.Done()
		rep := CollectOrgCredits(OrgCreditOptions{
			ConfigPath: ConfigFile,
			PeriodDays: DefaultOrgCreditsDays,
			CachedOnly: true,
		}, now)
		writeVal("credits", rep)
	}()

	// 5. Usage sections (rollup, usage, optional repos, linked) sharing ONE UsageTracker.
	wg.Add(1)
	go func() {
		defer restoreTerminalOnPanic()
		defer wg.Done()

		agentFilter := strings.TrimSpace(a.FilterAgent)
		needShortWindow := since > 0 && since < 86400

		var tr *UsageTracker
		ensureTracker := func() *UsageTracker {
			if tr == nil {
				tr = newUsageTracker(UsageOptions{AllowNetPriceRefresh: true})
				tr.Scan(now)
			}
			return tr
		}

		// Try running meter daemon for rollup/usage first unless --local is set.
		servedFromDaemon := false
		if !a.Local {
			if r, err := callFn(map[string]any{"op": "usage", "rollup": true}, "", 0, false); err == nil && r != nil && r["error"] == nil {
				writeVal("rollup", r)
				servedFromDaemon = true
				uReq := map[string]any{"op": "usage", "since": 86400.0, "by": "agent", "live": true}
				if needShortWindow {
					uReq["since"] = since
					uReq["by"] = q.by
					if agentFilter != "" {
						uReq["filter_agent"] = agentFilter
					}
				}
				if ur, uerr := callFn(uReq, "", 0, false); uerr == nil && ur != nil && ur["error"] == nil {
					writeVal("usage", ur)
				} else {
					t := ensureTracker()
					if needShortWindow {
						writeVal("usage", t.Query(since, q.by, agentFilter, true, now))
					} else {
						writeVal("usage", t.Query(86400, "agent", "", true, now))
					}
				}
				if needShortWindow {
					rReq := map[string]any{"op": "usage", "since": since, "by": "repo", "live": false}
					if agentFilter != "" {
						rReq["filter_agent"] = agentFilter
					}
					if rr, rerr := callFn(rReq, "", 0, false); rerr == nil && rr != nil && rr["error"] == nil {
						writeVal("repos", rr)
					} else {
						writeVal("repos", ensureTracker().Query(since, "repo", agentFilter, false, now))
					}
				}
			}
		}

		if !servedFromDaemon {
			t := ensureTracker()
			writeVal("rollup", t.Rollup(LocalHostLabel(), now))
			if needShortWindow {
				writeVal("usage", t.Query(since, q.by, agentFilter, true, now))
				writeVal("repos", t.Query(since, "repo", agentFilter, false, now))
			} else {
				writeVal("usage", t.Query(86400, "agent", "", true, now))
			}
		}

		// Linked sessions (limit 60) reusing the same UsageTracker.
		t := ensureTracker()
		jobsDir := filepath.Join(filepath.Dir(StateFile), "jobs")
		linked := t.BuildLinkedReport(since, "", jobsDir, cfg.PRCoordDirs, now)
		if len(linked.Sessions) > 60 {
			linked.Sessions = linked.Sessions[:60]
		}
		writeVal("linked", linked)
	}()

	wg.Wait()
	writeMu.Lock()
	if first {
		_, _ = w.Write([]byte("{}\n"))
	} else {
		_, _ = w.Write([]byte("}\n"))
	}
	writeMu.Unlock()
	return nil
}

// captureJSON runs a subcommand with --json in this process and returns what
// it printed. Alerts come one to a line and become an array.
func captureJSON(argv []string) json.RawMessage {
	null := json.RawMessage("null")
	a, err := parseArgs(append(argv, "--json"))
	if err != nil {
		return null
	}
	var buf bytes.Buffer
	old := stdout
	stdout = &buf
	err = dispatch(a)
	stdout = old
	if err != nil {
		return null
	}
	raw := buf.Bytes()
	if argv[0] == "alerts" {
		raw = append(append([]byte{'['}, bytes.Join(bytes.Split(bytes.TrimSpace(raw), []byte{'\n'}), []byte{','})...), ']')
	}
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil {
		return null
	}
	return compact.Bytes()
}
