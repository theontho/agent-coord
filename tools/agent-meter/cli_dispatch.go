package meter

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// Args holds parsed CLI options for agent-meter, agent-quota, and agent-top.
type Args struct {
	Action string
	Agent  string

	// usage / meter
	Since          *float64
	UsageBy        string
	FilterAgent    string
	Hosts          string
	Limit          int
	Live           bool
	Local          bool
	Sessions       bool
	Storage        bool
	Rollup         bool
	RefreshPrices  bool
	Bedside        bool
	BedsideDir     string
	BedsideCompare bool
	JSON           bool

	// quota / credits
	Provider     string
	Name         string
	Refresh      bool
	Cached       bool
	IngestClaude bool
	History      bool
	Events       bool
	Days         float64
	DaysSet      bool

	// TUI / top
	Tab      string
	Privacy  int
	NoMouse  bool
	Interval *float64
	Dump     string
	DumpANSI string
	Keys     string
	NoColor  bool
	Top      int

	// coord delegation / inbox / alerts (used by fleet-export)
	Peek     bool
	Everyone bool
	All      bool
	Active   bool

	// daemon
	Socket string

	// positional args (e.g. hosts disconnect <host>)
	Positional []string
}

type option struct {
	name string
	flag bool
	set  func(*Args, string) error
}

func flagOpt(name string, dst func(*Args) *bool) option {
	return option{name: name, flag: true, set: func(a *Args, _ string) error { *dst(a) = true; return nil }}
}

func strOpt(name string, dst func(*Args) *string) option {
	return option{name: name, set: func(a *Args, v string) error { *dst(a) = v; return nil }}
}

func ptrOpt[T any](name string, parse func(string) (T, error), dst func(*Args) **T) option {
	return option{name: name, set: func(a *Args, v string) error {
		x, err := parse(v)
		if err != nil {
			return err
		}
		*dst(a) = &x
		return nil
	}}
}

func valueOpt[T any](name string, parse func(string) (T, error), dst func(*Args) *T) option {
	return option{name: name, set: func(a *Args, v string) error {
		x, err := parse(v)
		if err != nil {
			return err
		}
		*dst(a) = x
		return nil
	}}
}

func choiceOpt(name string, choices []string, dst func(*Args) *string) option {
	return option{name: name, set: func(a *Args, v string) error {
		if !contains(choices, v) {
			return fmt.Errorf("argument %s: invalid choice: %q (choose from %s)", name, v, strings.Join(choices, ", "))
		}
		*dst(a) = v
		return nil
	}}
}

func parseIntArg(text string) (int, error) {
	n, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("invalid int value: %q", text)
	}
	return n, nil
}

func parseFloatArg(text string) (float64, error) {
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("invalid number: %q", text)
	}
	return f, nil
}

func optionsFor(action string) []option {
	opts := []option{strOpt("--as", func(a *Args) *string { return &a.Agent })}
	switch action {
	case "usage", "sessions", "storage", "limits", "export", "pricing":
		opts = append(opts,
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			choiceOpt("--by", []string{"agent", "provider", "model", "repo", "day", "pr"}, func(a *Args) *string { return &a.UsageBy }),
			strOpt("--agent", func(a *Args) *string { return &a.FilterAgent }),
			strOpt("--hosts", func(a *Args) *string { return &a.Hosts }),
			valueOpt("--limit", parseIntArg, func(a *Args) *int { return &a.Limit }),
			flagOpt("--live", func(a *Args) *bool { return &a.Live }),
			flagOpt("--local", func(a *Args) *bool { return &a.Local }),
			flagOpt("--sessions", func(a *Args) *bool { return &a.Sessions }),
			flagOpt("--storage", func(a *Args) *bool { return &a.Storage }),
			flagOpt("--rollup", func(a *Args) *bool { return &a.Rollup }),
			flagOpt("--refresh-prices", func(a *Args) *bool { return &a.RefreshPrices }),
			flagOpt("--refresh", func(a *Args) *bool { return &a.RefreshPrices }),
			flagOpt("--bedside", func(a *Args) *bool { return &a.Bedside }),
			strOpt("--bedside-dir", func(a *Args) *string { return &a.BedsideDir }),
			flagOpt("--bedside-compare", func(a *Args) *bool { return &a.BedsideCompare }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "fleet":
		opts = append(opts,
			strOpt("--hosts", func(a *Args) *string { return &a.Hosts }),
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			choiceOpt("--by", []string{"agent", "provider", "model", "repo", "day", "host"}, func(a *Args) *string { return &a.UsageBy }),
			strOpt("--agent", func(a *Args) *string { return &a.FilterAgent }),
			flagOpt("--local", func(a *Args) *bool { return &a.Local }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "hosts":
		opts = append(opts,
			strOpt("--hosts", func(a *Args) *string { return &a.Hosts }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "fleet-export":
		opts = append(opts,
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			choiceOpt("--by", []string{"agent", "provider", "model", "repo", "day"}, func(a *Args) *string { return &a.UsageBy }),
			strOpt("--agent", func(a *Args) *string { return &a.FilterAgent }),
			flagOpt("--local", func(a *Args) *bool { return &a.Local }))
	case "quota", "providers":
		opts = append(opts,
			strOpt("--provider", func(a *Args) *string { return &a.Provider }),
			strOpt("--account", func(a *Args) *string { return &a.Name }),
			flagOpt("--refresh", func(a *Args) *bool { return &a.Refresh }),
			flagOpt("--cached", func(a *Args) *bool { return &a.Cached }),
			flagOpt("--ingest-claude", func(a *Args) *bool { return &a.IngestClaude }),
			flagOpt("--history", func(a *Args) *bool { return &a.History }),
			flagOpt("--events", func(a *Args) *bool { return &a.Events }),
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "credits":
		opts = append(opts,
			strOpt("--provider", func(a *Args) *string { return &a.Provider }),
			option{name: "--days", set: func(a *Args, v string) error {
				x, err := parseFloatArg(v)
				if err != nil {
					return err
				}
				a.Days = x
				a.DaysSet = true
				return nil
			}},
			flagOpt("--refresh", func(a *Args) *bool { return &a.Refresh }),
			flagOpt("--cached", func(a *Args) *bool { return &a.Cached }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "tui", "top":
		opts = append(opts,
			choiceOpt("--tab", []string{"overview", "usage", "quotas", "sessions", "leases", "jobs", "inbox", "messages", "1", "2", "3", "4", "5", "6"}, func(a *Args) *string { return &a.Tab }),
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			choiceOpt("--by", []string{"agent", "provider", "model", "repo", "day", "host", "pr"}, func(a *Args) *string { return &a.UsageBy }),
			strOpt("--agent", func(a *Args) *string { return &a.FilterAgent }),
			strOpt("--hosts", func(a *Args) *string { return &a.Hosts }),
			strOpt("--bedside-dir", func(a *Args) *string { return &a.BedsideDir }),
			flagOpt("--bedside-compare", func(a *Args) *bool { return &a.BedsideCompare }),
			flagOpt("--local", func(a *Args) *bool { return &a.Local }),
			option{name: "--privacy", set: func(a *Args, v string) error {
				n, err := parseIntArg(v)
				if err != nil || n < 0 || n > 2 {
					return fmt.Errorf("argument --privacy: invalid choice: %q (choose from 0, 1, 2)", v)
				}
				a.Privacy = n
				return nil
			}},
			flagOpt("--no-mouse", func(a *Args) *bool { return &a.NoMouse }),
			flagOpt("--refresh", func(a *Args) *bool { return &a.Refresh }),
			ptrOpt("--interval", parseDuration, func(a *Args) **float64 { return &a.Interval }),
			strOpt("--dump", func(a *Args) *string { return &a.Dump }),
			strOpt("--dump-ansi", func(a *Args) *string { return &a.DumpANSI }),
			strOpt("--keys", func(a *Args) *string { return &a.Keys }),
			flagOpt("--no-color", func(a *Args) *bool { return &a.NoColor }))
	case "status", "inbox", "alerts", "jobs":
		opts = append(opts,
			ptrOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			valueOpt("--top", parseIntArg, func(a *Args) *int { return &a.Top }),
			flagOpt("--peek", func(a *Args) *bool { return &a.Peek }),
			flagOpt("--everyone", func(a *Args) *bool { return &a.Everyone }),
			flagOpt("--all", func(a *Args) *bool { return &a.All }),
			flagOpt("--active", func(a *Args) *bool { return &a.Active }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "serve", "daemon":
		opts = append(opts,
			strOpt("--socket", func(a *Args) *string { return &a.Socket }),
			ptrOpt("--interval", parseDuration, func(a *Args) **float64 { return &a.Interval }),
			flagOpt("--refresh", func(a *Args) *bool { return &a.Refresh }))
	}
	return opts
}

var allActions = []string{
	"usage", "sessions", "storage", "limits", "export", "pricing",
	"quota", "credits", "providers",
	"fleet", "fleet-export", "hosts", "tui", "top",
	"status", "inbox", "alerts", "jobs",
	"serve", "daemon",
}

func parseArgs(argv []string) (*Args, error) {
	a := &Args{}
	var rest []string
	for i := 0; i < len(argv); i++ {
		tok := argv[i]
		if a.Action == "" && contains(allActions, tok) {
			a.Action = tok
			continue
		}
		if a.Action == "" && (tok == "--as" || strings.HasPrefix(tok, "--as=")) {
			if tok == "--as" && i+1 < len(argv) {
				i++
				a.Agent = argv[i]
			} else if v, ok := strings.CutPrefix(tok, "--as="); ok {
				a.Agent = v
			}
			continue
		}
		rest = append(rest, tok)
	}
	if a.Action == "" {
		return nil, fail("unknown or missing subcommand")
	}
	opts := optionsFor(a.Action)
	byName := map[string]option{}
	for _, o := range opts {
		byName[o.name] = o
	}
	for i := 0; i < len(rest); i++ {
		tok := rest[i]
		if a.Action == "hosts" && !strings.HasPrefix(tok, "-") {
			a.Positional = append(a.Positional, tok)
			continue
		}
		name, val, hasEq := strings.Cut(tok, "=")
		o, ok := byName[name]
		if !ok {
			return nil, fail("unrecognized argument: %s", tok)
		}
		if o.flag {
			if hasEq {
				return nil, fail("option %s takes no value", name)
			}
			if err := o.set(a, ""); err != nil {
				return nil, err
			}
			continue
		}
		if !hasEq {
			if i+1 >= len(rest) {
				return nil, fail("argument %s: expected one argument", name)
			}
			i++
			val = rest[i]
		}
		if err := o.set(a, val); err != nil {
			return nil, err
		}
	}
	if a.Agent == "" {
		a.Agent = defaultAgent()
	}
	return a, nil
}

func dispatch(a *Args) error {
	switch a.Action {
	case "usage":
		return cmdUsage(a)
	case "sessions":
		a.Sessions = true
		return cmdUsage(a)
	case "storage":
		a.Storage = true
		return cmdUsage(a)
	case "limits":
		if !a.Local && !a.RefreshPrices {
			sock := meterSocketPath()
			useDefault := reflect.ValueOf(callFn).Pointer() == reflect.ValueOf(callCoord).Pointer()
			canCall := !useDefault
			if useDefault && !windows {
				if _, err := os.Stat(sock); err == nil {
					canCall = true
				}
			}
			if canCall {
				if r, err := callFn(map[string]any{"op": "limits"}, sock, 0, false); err == nil && r != nil && r["error"] == nil {
					svc := str(r["service"])
					ver := str(r["version"])
					if (svc == "" || svc == "agent-meter") && (ver == "" || ver == versionString()) {
						if rawLimits, ok := r["limits"]; ok && rawLimits != nil {
							if raw, err := json.Marshal(rawLimits); err == nil {
								var limits map[string]LocalLimit
								if json.Unmarshal(raw, &limits) == nil {
									if limits == nil {
										limits = map[string]LocalLimit{}
									}
									out("%s", marshalIndent(limits))
									return nil
								}
							}
						}
					}
				}
			}
		}
		tr := newUsageTracker(UsageOptions{})
		tr.Scan(int64(nowFn()))
		out("%s", marshalIndent(tr.LocalLimits()))
		return nil
	case "export":
		a.Rollup = true
		a.JSON = true
		return cmdUsage(a)
	case "pricing":
		a.RefreshPrices = true
		return cmdUsage(a)
	case "quota":
		return cmdQuota(a)
	case "credits":
		return cmdCredits(a)
	case "providers":
		now := int64(nowFn())
		var rep ProviderStatusReport
		if a.Cached {
			rep = LoadProviderStatusCache("")
		} else {
			rep = CollectProviderStatus("", nil, a.Refresh, now)
		}
		out("%s", marshalIndent(rep))
		return nil
	case "fleet":
		return cmdFleet(a)
	case "hosts":
		return cmdHosts(a, a.Positional)
	case "fleet-export":
		return cmdFleetExport(a)
	case "tui", "top":
		return cmdTUI(a)
	case "status":
		r, err := callFn(map[string]any{"op": "status"}, "", 0, false)
		if err != nil {
			return err
		}
		out("%s", marshalIndent(r))
		return nil
	case "inbox":
		r, err := callFn(map[string]any{
			"op": "inbox", "agent": a.Agent, "peek": a.Peek, "everyone": a.Everyone, "all": a.All,
		}, "", 0, false)
		if err != nil {
			return err
		}
		out("%s", marshalIndent(r))
		return nil
	case "alerts":
		since := 24 * 3600.0
		if a.Since != nil {
			since = *a.Since
		}
		events := []map[string]any{}
		appendAlert := func(e map[string]any) {
			if e["event"] == "alert" || e["event"] == "alert-cleared" {
				events = append(events, e)
			}
		}
		if isDefaultReadHistoryFn() {
			eachHistoryFiltered(nowFn()-since, "", [][]byte{[]byte(`"alert`)}, appendAlert)
		} else {
			for _, e := range readHistoryFn(nowFn()-since, "") {
				appendAlert(e)
			}
		}
		for _, e := range events {
			if raw, err := marshal(e); err == nil {
				out("%s", string(raw))
			}
		}
		return nil
	case "jobs":
		sinceSec := 30 * 86400.0
		if a.Since != nil {
			sinceSec = *a.Since
		}
		records := loadCoordJobRecords(nowFn() - sinceSec)
		sort.SliceStable(records, func(i, j int) bool {
			return numOr(records[i], "t", 0) > numOr(records[j], "t", 0)
		})
		shown := records
		if a.Top > 0 && len(shown) > a.Top {
			shown = shown[:a.Top]
		}
		if shown == nil {
			shown = []map[string]any{}
		}
		windowWh := 0.0
		windowCostByCur := map[string]float64{}
		for _, r := range records {
			if v, ok := num(r["ew"]); ok && v > 0 {
				windowWh += v
			}
			pc := fv(r["power_cost_usd"])
			if pc <= 0 {
				pc = fv(r["cost"])
			}
			if pc > 0 {
				cur := firstNonEmpty(strings.TrimSpace(str(r["cur"])), "$")
				windowCostByCur[cur] += pc
			}
		}
		payload := map[string]any{
			"since_seconds":     sinceSec,
			"jobs":              shown,
			"window_jobs_total": len(records),
		}
		if windowWh > 0 {
			payload["window_energy_wh"] = round(windowWh, 3)
		}
		if len(windowCostByCur) > 0 {
			rounded := make(map[string]float64, len(windowCostByCur))
			for cur, v := range windowCostByCur {
				rounded[cur] = round(v, 4)
			}
			payload["window_power_cost_by_currency"] = rounded
		}
		out("%s", marshalIndent(payload))
		return nil
	default:
		return fail("unsupported command: %s", a.Action)
	}
}

// run is the internal multi-command dispatcher used by tests.
func run(argv []string) int {
	if len(argv) > 0 && (argv[0] == "--version" || argv[0] == "-V" || argv[0] == "version") {
		out("%s", versionString())
		return 0
	}
	a, err := parseArgs(argv)
	if err != nil {
		errln("%v", err)
		return 1
	}
	if err := dispatch(a); err != nil {
		if e, ok := err.(*exitError); ok {
			if e.msg != "" {
				errln("%s", e.msg)
			}
			return e.code
		}
		errln("%v", err)
		return 1
	}
	return 0
}

// ---------------------------------------------------------------- Public CLI entrypoints

const meterHelpText = `agent-meter - local coding-agent token, cost, session, and storage meter

USAGE
  agent-meter [usage] [--since D] [--by agent|provider|model|repo|day|pr]
                      [--agent KIND] [--limit N] [--rollup] [--refresh-prices]
                      [--bedside] [--bedside-dir DIR] [--bedside-compare]
                      [--hosts H1,H2,local] [--local] [--json]
      Summarize token usage and estimated USD cost from local session logs
      (agy, claude, codex, copilot, cursor, dsh, gemini, grok, opencode, pi).
  agent-meter sessions [--live] [--agent KIND] [--json]
      List active and recently active coding-agent sessions.
  agent-meter storage [--json]
      Measure local disk footprint of coding-agent session logs.
  agent-meter limits [--json]
      Print locally observed provider rate-limit snapshots (Codex/Copilot).
  agent-meter export [--since D] [--by ...] [--agent KIND] [--local]
      Emit compact JSON usage rollup for fleet aggregators.
  agent-meter serve [--socket PATH] [--interval D]
      Run background incremental log scanner and read-only Unix socket API.
  agent-meter --version | --help
`

const quotaHelpText = `agent-quota - multi-provider coding-agent quota, org credits, and status tracker

USAGE
  agent-quota [quota] [--provider LIST] [--account NAME] [--refresh] [--cached]
                      [--history] [--events] [--since D] [--ingest-claude] [--json]
      Remaining account quotas, reset times, pace/runway, and provider status
      across agy, claude, codex, grok, copilot, opencode-go, gemini, cursor,
      and openrouter (cached 5 min by default).
  agent-quota credits [--provider LIST] [--days N] [--refresh] [--cached] [--json]
      Organization / API spend and extra credit tracking (Copilot AI Credits,
      Anthropic/Claude, OpenAI/Codex, Google Cloud/Gemini).
  agent-quota providers [--refresh] [--cached] [--json]
      Operational status of coding-agent providers.
  agent-quota serve [--socket PATH] [--interval D] [--refresh]
      Run quota history recorder and read-only Unix socket API (with --refresh
      to keep cached quotas warm every 15m / --interval).
  agent-quota --version | --help
`

const topHelpText = `agent-top - interactive cockpit TUI and multi-host fleet aggregator

USAGE
  agent-top [--tab overview|usage|quotas|sessions|jobs|inbox] [--since D]
            [--by agent|provider|model|repo|day|host|pr] [--agent KIND]
            [--hosts H1,H2,local] [--privacy 0|1|2] [--no-mouse] [--refresh]
            [--interval D] [--dump WxH | --dump-ansi WxH] [--keys STR] [--no-color]
      Interactive terminal UI composing bedside, agent-coord, agent-meter, and
      agent-quota across this host and SSH peers.
  agent-top fleet [--hosts H1,H2,local] [--since D] [--by agent|provider|model|repo|day|host]
                  [--agent KIND] [--local] [--json]
      Aggregate token usage, daily history, live sessions, and quotas across SSH peers.
  agent-top hosts [disconnect <host> | reconnect <host> | group <host> <machine> | ungroup <host>] [--json]
      List configured fleet hosts, toggle persistent disconnect state, or assign
      multi-boot machine groups in config.toml.
  agent-top fleet-export [--since D] [--by ...] [--agent KIND] [--local]
      Emit single-shot fleet snapshot JSON for remote SSH callers.
  agent-top --version | --help
`

func hasHelpOrVersion(argv []string) (help bool, version bool) {
	for _, tok := range argv {
		if tok == "--" {
			break
		}
		if tok == "-h" || tok == "--help" {
			return true, false
		}
		if tok == "-V" || tok == "--version" {
			return false, true
		}
	}
	return false, false
}

func versionStringFor(prog string) string {
	s := versionString()
	if rest, ok := strings.CutPrefix(s, "agent-coord "); ok {
		return prog + " " + rest
	}
	return prog + " " + s
}

// multicallToolName resolves the logical command name from argv[0] for
// multicall symlink/copy installs (agent-meter, agent-quota, agent-top).
func multicallToolName(prog string) string {
	base := strings.TrimSpace(prog)
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	base = strings.TrimSuffix(strings.ToLower(base), ".exe")
	switch base {
	case "agent-quota":
		return "agent-quota"
	case "agent-top":
		return "agent-top"
	default:
		return "agent-meter"
	}
}

// RunByProgName dispatches to RunMeter, RunQuota, or RunTop based on argv[0],
// letting a single multicall binary serve all three commands via symlinks.
func RunByProgName(prog string, argv []string) int {
	switch multicallToolName(prog) {
	case "agent-quota":
		return RunQuota(argv)
	case "agent-top":
		return RunTop(argv)
	default:
		return RunMeter(argv)
	}
}

// RunMeter is the entrypoint for the `agent-meter` binary.
func RunMeter(argv []string) int {
	activeTool = "agent-meter"
	ConfigFile = configFile()
	defaultFleetConfigFile = ConfigFile
	if help, ver := hasHelpOrVersion(argv); help {
		fmt.Fprint(stdout, meterHelpText)
		return 0
	} else if ver {
		out("%s", versionStringFor("agent-meter"))
		return 0
	}
	if len(argv) == 0 || strings.HasPrefix(argv[0], "-") {
		argv = append([]string{"usage"}, argv...)
	}
	if argv[0] == "serve" || argv[0] == "daemon" {
		a, err := parseArgs(argv)
		if err != nil {
			errln("agent-meter: %v", err)
			return 1
		}
		if err := serveMeter(a); err != nil {
			errln("agent-meter: %v", err)
			return 1
		}
		return 0
	}
	return run(argv)
}

// RunQuota is the entrypoint for the `agent-quota` binary.
func RunQuota(argv []string) int {
	activeTool = "agent-quota"
	ConfigFile = configFile()
	defaultFleetConfigFile = ConfigFile
	if help, ver := hasHelpOrVersion(argv); help {
		fmt.Fprint(stdout, quotaHelpText)
		return 0
	} else if ver {
		out("%s", versionStringFor("agent-quota"))
		return 0
	}
	if len(argv) == 0 || strings.HasPrefix(argv[0], "-") {
		argv = append([]string{"quota"}, argv...)
	}
	if argv[0] == "status" {
		argv[0] = "quota"
	}
	if argv[0] == "serve" || argv[0] == "daemon" {
		a, err := parseArgs(argv)
		if err != nil {
			errln("agent-quota: %v", err)
			return 1
		}
		if err := serveQuota(a); err != nil {
			errln("agent-quota: %v", err)
			return 1
		}
		return 0
	}
	return run(argv)
}

// RunTop is the entrypoint for the `agent-top` binary.
func RunTop(argv []string) int {
	activeTool = "agent-top"
	ConfigFile = configFile()
	defaultFleetConfigFile = ConfigFile
	if help, ver := hasHelpOrVersion(argv); help {
		fmt.Fprint(stdout, topHelpText)
		return 0
	} else if ver {
		out("%s", versionStringFor("agent-top"))
		return 0
	}
	if len(argv) == 0 || strings.HasPrefix(argv[0], "-") {
		if len(argv) == 0 && !tuiIsTTY(os.Stdout) {
			fmt.Fprint(stdout, topHelpText)
			return 0
		}
		argv = append([]string{"tui"}, argv...)
	}
	return run(argv)
}
