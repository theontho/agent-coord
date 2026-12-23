package meter

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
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
	q := newFleetQuery(since, a.UsageBy, "", a.Local)
	w := stdout
	sep := "{"
	section := func(key string, argv ...string) json.RawMessage {
		raw := captureJSON(argv)
		_, _ = w.Write([]byte(sep + strconv.Quote(key) + ":" + string(raw)))
		sep = ","
		return raw
	}
	usage := func(args ...string) []string {
		argv := append([]string{"usage"}, args...)
		if a.Local {
			argv = append(argv, "--local")
		}
		return argv
	}

	section("status", "status")
	section("inbox", "inbox", "--peek", "--everyone", "--all")
	section("alerts", "alerts", "--since", q.since)
	section("quotas", "quota", "--cached")
	section("credits", "credits", "--cached")
	hasRollup := string(section("rollup", usage("--rollup")...)) != "null"
	for _, u := range q.usageSections(hasRollup) {
		argv := strings.Fields(strings.ReplaceAll(u.args, "'", ""))
		if agent := strings.TrimSpace(a.FilterAgent); agent != "" && (!hasRollup || since < 86400) {
			argv = append(argv, "--agent", agent)
		}
		section(u.key, argv...)
	}
	section("jobs", "jobs", "--since", q.since, "--top", "40")
	section("linked", usage("--sessions", "--since", q.since, "--limit", "60")...)
	_, _ = w.Write([]byte("}\n"))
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
