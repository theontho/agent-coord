package main

import (
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ElasticConfig holds the elastic-lease settings: DefaultElasticConfig
// overlaid with ConfigFile. Every value is checked; a bad one keeps its
// default and is listed in Errors (shown by status, logged once per load).
type ElasticConfig struct {
	// Weight of a project not named under [projects.NAME].
	DefaultWeight float64
	// Least time between two changes of one lease's size (preemption excepted).
	ResizeInterval float64
	// Seconds after a lease starts before idle shrink or growth may resize it (default Warmup).
	ResizeWarmup float64
	// An elastic lease using under IdleFraction of its grant for IdleAfter
	// seconds is offered down to max(MIN, ceil(peak use / IdleTargetUse)).
	IdleFraction  float64
	IdleAfter     float64
	IdleTargetUse float64
	// It grows (toward MAX) while using at least GrowDemand of its grant,
	// nothing waits for cores, and GrowMargin cores stay free beyond its
	// project's share.
	GrowDemand float64
	GrowMargin float64
	// CPUWeight of leases.slice, the parent of every lease's scope (Linux);
	// agent CLIs in agents.slice have 100.
	LeaseCPUWeight float64
	// ShareCPU (0 or 1): weights instead of quotas for leases without
	// guaranteed cores (sharing.go). MemoryHigh: the fraction of --mem at
	// which a lease's scope is throttled and reclaimed (0 or 1: never).
	ShareCPU   float64
	ShortPass  float64 // 0 or 1: short jobs may pass a waiting head (sharing.go)
	MemoryHigh float64
	// Zero (unset) selects a RAM-based reserve for --exclusive-memory only.
	ExclusiveMemoryReserveMiB float64
	// AgentsMemoryLow is the fraction of physical RAM protected for
	// agents.slice via MemoryLow (Linux; default 0.20, capped at 0.50 so
	// protection stays well under RAM; 0 disables).
	AgentsMemoryLow float64
	// LeaseIOWeight is leases.slice's IOWeight when the io controller is
	// delegated (Linux; default 20; agent CLIs keep 100).
	LeaseIOWeight float64
	// AgentsIOLatencyMS is agents.slice's IODeviceLatencyTargetSec target in
	// milliseconds when io is delegated (Linux; default 50; 0 disables).
	AgentsIOLatencyMS float64

	// Scheduling (schedule.go). BackfillShortestFirst (0 or 1): try backfill
	// candidates shortest predicted run first (SJBF) instead of in line order.
	// ReservationDepth: backfill may delay none of the first this many
	// waiting requests' projected starts (1: the head only, EASY).
	// BackfillWindow: projections and expected starts look this many seconds
	// ahead at most. BackfillResolution: projected times are rounded up to
	// this many seconds (0: exact).
	BackfillShortestFirst float64
	ReservationDepth      float64
	BackfillWindow        float64
	BackfillResolution    float64
	// UsageHalfLife: past CPU use counts half after this many seconds
	// (fair-share factor, fairshare.go).
	UsageHalfLife float64

	// Host pressure (pressure.go) and agents' penalty tiers (penalty.go).
	Pressure PressureConfig
	Penalty  PenaltyConfig

	Projects    map[string]float64 // [projects.NAME] weight
	Ports       PortConfig         // [ports] (ports.go); zero: the defaults
	DiskPool    string             // disk_pool: optional path to pre-provisioned quota'd disk pool (diskpool.go)
	BedsideDir  string             // bedside_dir: optional override for bedside jobs/ dataset
	PRCoordDirs []string           // pr_coord_dirs: accepted for shared config.toml compatibility

	// Named resources (locks.go): seconds a lock stays cooling after its
	// holder died, its TTL lapsed or it was forced, and per-name settings.
	LockDelay float64
	Resources map[string]*ResourceConfig // [resources.NAME]

	Errors []string
}

// ResourceConfig is one [resources.NAME] table.
type ResourceConfig struct {
	LockDelay *float64 // lock_delay: overrides the global lock_delay
	Count     int      // count: how many may hold it at once (0: 1)
	Labels    []string // labels: run labels starting with one of these take a slot
}

// MaxResourceCount bounds [resources.NAME] count.
const MaxResourceCount = 1000

func DefaultElasticConfig() *ElasticConfig {
	return &ElasticConfig{DefaultWeight: 1, ResizeInterval: 60, ResizeWarmup: Warmup, IdleFraction: 0.5, IdleAfter: 120,
		IdleTargetUse: 0.7, GrowDemand: 0.75, GrowMargin: 1, LeaseCPUWeight: 20, AgentsMemoryLow: 0.20, MemoryHigh: 0.9,
		LeaseIOWeight: DefaultLeaseIOWeight, AgentsIOLatencyMS: DefaultAgentsIOLatencyMS,
		Projects: map[string]float64{}, LockDelay: DefaultLockDelay, Resources: map[string]*ResourceConfig{},
		ReservationDepth: 1, BackfillWindow: 86400, UsageHalfLife: 7200,
		Pressure: DefaultPressureConfig(), Penalty: DefaultPenaltyConfig()}
}

// configSetting is one setting's allowed range (low exclusive when openLow).
type configSetting struct {
	low, high float64
	openLow   bool
	field     func(*ElasticConfig) *float64
}

// booleanSettings also take true and false (as 1 and 0).
var booleanSettings = map[string]bool{"backfill_shortest_first": true}

var configSettings = map[string]configSetting{
	"exclusive_memory_reserve_mib": {512, 4096, false, func(c *ElasticConfig) *float64 { return &c.ExclusiveMemoryReserveMiB }},
	"default_weight":               {0, 1000, true, func(c *ElasticConfig) *float64 { return &c.DefaultWeight }},
	"resize_interval":              {0, 3600, false, func(c *ElasticConfig) *float64 { return &c.ResizeInterval }},
	"resize_warmup":                {0, 3600, false, func(c *ElasticConfig) *float64 { return &c.ResizeWarmup }},
	"idle_fraction":                {0, 1, false, func(c *ElasticConfig) *float64 { return &c.IdleFraction }},
	"idle_after":                   {0, 86400, false, func(c *ElasticConfig) *float64 { return &c.IdleAfter }},
	"idle_target_use":              {0, 1, true, func(c *ElasticConfig) *float64 { return &c.IdleTargetUse }},
	"grow_demand":                  {0, 1, true, func(c *ElasticConfig) *float64 { return &c.GrowDemand }},
	"grow_margin":                  {0, 64, false, func(c *ElasticConfig) *float64 { return &c.GrowMargin }},
	"lock_delay":                   {0, MaxLockDelay, false, func(c *ElasticConfig) *float64 { return &c.LockDelay }},
}

// scheduleSettings are the line's settings (schedule.go), read like the others.
var scheduleSettings = map[string]configSetting{
	"backfill_shortest_first": {0, 1, false, func(c *ElasticConfig) *float64 { return &c.BackfillShortestFirst }},
	"reservation_depth":       {1, 64, false, func(c *ElasticConfig) *float64 { return &c.ReservationDepth }},
	"backfill_window":         {600, 7 * 86400, false, func(c *ElasticConfig) *float64 { return &c.BackfillWindow }},
	"backfill_resolution":     {0, 3600, false, func(c *ElasticConfig) *float64 { return &c.BackfillResolution }},
	"usage_half_life":         {60, 30 * 86400, false, func(c *ElasticConfig) *float64 { return &c.UsageHalfLife }},
}

func init() {
	for key, setting := range scheduleSettings {
		configSettings[key] = setting
	}
}

func configNumber(v any, s configSetting) (float64, bool) {
	f, ok := v.(float64)
	if !ok || math.IsInf(f, 0) || math.IsNaN(f) || f > s.high || f < s.low || (s.openLow && f <= s.low) {
		return 0, false
	}
	return f, true
}

func configRepr(v any) string {
	switch x := v.(type) {
	case string:
		return quoteText(x)
	case float64:
		return g(x)
	case bool:
		return valueText(x)
	case map[string]any:
		return "a table"
	case []any:
		return "a list"
	}
	return fmt.Sprint(v)
}

// loadConfig is DefaultElasticConfig overlaid with the file at path, if
// any. Never fails: a bad file or value keeps the defaults.
func loadConfig(path string) *ElasticConfig {
	config := DefaultElasticConfig()
	if path == "" {
		return config
	}
	text, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return config
	}
	var data map[string]any
	if err == nil {
		data, err = parseTOML(string(text))
	}
	if err != nil {
		config.Errors = append(config.Errors, fmt.Sprintf("%s: %v; using defaults", path, err))
		return config
	}
	for _, key := range sortedKeys(data) {
		value := data[key]
		if key == "projects" || key == "ports" || key == "resources" || key == "quota" || key == "org" || key == "fleet" || key == "hosts" || key == "fleet_hosts" {
			continue
		}
		if key == "disk_pool" {
			if s, ok := value.(string); ok {
				config.DiskPool = strings.TrimSpace(s)
			} else {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: disk_pool must be a directory path string; ignored", path))
			}
			continue
		}
		if key == "bedside_dir" {
			if s, ok := value.(string); ok {
				config.BedsideDir = strings.TrimSpace(s)
			} else {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: bedside_dir must be a directory path string; ignored", path))
			}
			continue
		}
		if key == "pr_coord_dirs" {
			if list, ok := stringList(value); ok {
				config.PRCoordDirs = list
			} else {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: pr_coord_dirs must be a list of directory paths; ignored", path))
			}
			continue
		}
		setting, known := configSettings[key]
		if !known {
			config.Errors = append(config.Errors, fmt.Sprintf("%s: unknown setting %s", path, key))
			continue
		}
		if b, isBool := value.(bool); isBool && booleanSettings[key] {
			value = map[bool]float64{true: 1, false: 0}[b]
		}
		number, ok := configNumber(value, setting)
		if !ok {
			bound := "at least"
			if setting.openLow {
				bound = "above"
			}
			def := *setting.field(DefaultElasticConfig())
			config.Errors = append(config.Errors, fmt.Sprintf("%s: %s = %s is not a number %s %s and at most %s; using %s",
				path, key, configRepr(value), bound, g(setting.low), g(setting.high), g(def)))
			continue
		}
		*setting.field(config) = number
	}
	if raw, ok := data["projects"]; ok {
		projects, isTable := raw.(map[string]any)
		if !isTable {
			config.Errors = append(config.Errors, fmt.Sprintf("%s: projects must be a table ([projects.NAME]); ignored", path))
		}
		for _, name := range sortedKeys(projects) {
			entry, _ := projects[name].(map[string]any)
			weight, ok := configNumber(entry["weight"], configSetting{low: 0, high: 1000, openLow: true})
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf(
					"%s: projects.%s needs weight = a number above 0 and at most 1000; ignored", path, name))
				continue
			}
			config.Projects[name] = weight
		}
	}
	if raw, ok := data["ports"]; ok {
		loadPortsConfig(config, path, raw)
	}
	loadResources(config, path, data["resources"])
	return config
}

// loadResources reads the [resources.NAME] tables.
func loadResources(config *ElasticConfig, path string, raw any) {
	if raw == nil {
		return
	}
	resources, isTable := raw.(map[string]any)
	if !isTable {
		config.Errors = append(config.Errors, fmt.Sprintf("%s: resources must be a table ([resources.NAME]); ignored", path))
		return
	}
	for _, name := range sortedKeys(resources) {
		entry, ok := resources[name].(map[string]any)
		if !ok {
			config.Errors = append(config.Errors, fmt.Sprintf("%s: resources.%s must be a table; ignored", path, name))
			continue
		}
		r := &ResourceConfig{}
		for _, key := range sortedKeys(entry) {
			switch key {
			case "lock_delay":
				v, ok := configNumber(entry[key], configSetting{low: 0, high: MaxLockDelay})
				if !ok {
					config.Errors = append(config.Errors, fmt.Sprintf("%s: resources.%s.lock_delay = %s is not a "+
						"number of seconds from 0 to %s; using lock_delay", path, name, configRepr(entry[key]), g(MaxLockDelay)))
					continue
				}
				r.LockDelay = &v
			case "count":
				v, ok := configNumber(entry[key], configSetting{low: 1, high: MaxResourceCount})
				if !ok || v != math.Trunc(v) {
					config.Errors = append(config.Errors, fmt.Sprintf("%s: resources.%s.count = %s is not a "+
						"whole number from 1 to %d; using 1", path, name, configRepr(entry[key]), MaxResourceCount))
					continue
				}
				r.Count = int(v)
			case "labels":
				labels, ok := stringList(entry[key])
				if !ok {
					config.Errors = append(config.Errors, fmt.Sprintf("%s: resources.%s.labels must be a list of "+
						"non-empty strings (label prefixes); ignored", path, name))
					continue
				}
				r.Labels = labels
			default:
				config.Errors = append(config.Errors, fmt.Sprintf("%s: unknown setting resources.%s.%s", path, name, key))
			}
		}
		config.Resources[name] = r
	}
}

// stringList is v as a list of non-empty strings.
func stringList(v any) ([]string, bool) {
	items, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := []string{}
	for _, item := range items {
		s, ok := item.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// reloadConfig re-reads the configuration when its file changed (or
// appeared or went away), and logs what was wrong with it, once per load.
func (c *Coordinator) reloadConfig() {
	if c.configFile == "" {
		return
	}
	var mtime time.Time
	if st, err := os.Stat(c.configFile); err == nil {
		mtime = st.ModTime()
	}
	if c.configLoaded && mtime.Equal(c.configMtime) {
		return
	}
	c.configLoaded, c.configMtime = true, mtime
	c.config = loadConfig(c.configFile)
	for _, e := range c.config.Errors {
		c.stderr("agent-coord: config %s", e)
	}
}

// parseTOML reads the subset of TOML the configuration uses: comments,
// [table] and [dotted.table] headers, and key = value lines whose value is a
// number, a boolean, a string or an array (single-line or multi-line) of
// those. Anything else is an error.
func parseTOML(text string) (map[string]any, error) {
	root := map[string]any{}
	current := root
	defined := map[string]bool{}
	lines := strings.Split(text, "\n")
	for n := 0; n < len(lines); n++ {
		line := strings.TrimSpace(stripTOMLComment(strings.TrimSuffix(lines[n], "\r")))
		if line == "" {
			continue
		}
		bad := func(what string) error { return fmt.Errorf("line %d: %s", n+1, what) }
		for _, r := range line {
			if r < 0x20 && r != '\t' || r == 0x7f {
				return nil, bad("control character")
			}
		}
		if strings.HasPrefix(line, "[") {
			if strings.HasPrefix(line, "[[") || !strings.HasSuffix(line, "]") {
				return nil, bad("invalid table header")
			}
			path, err := tomlKeys(line[1 : len(line)-1])
			if err != nil {
				return nil, bad(err.Error())
			}
			name := strings.Join(path, "\x00")
			if defined[name] {
				return nil, bad("table defined twice")
			}
			defined[name] = true
			table, err := tomlTable(root, path)
			if err != nil {
				return nil, bad(err.Error())
			}
			current = table
			continue
		}
		keyText, valueText, ok := strings.Cut(line, "=")
		if !ok {
			return nil, bad("expected key = value")
		}
		path, err := tomlKeys(keyText)
		if err != nil {
			return nil, bad(err.Error())
		}
		valueText = strings.TrimSpace(valueText)
		if strings.HasPrefix(valueText, "[") {
			depth, closed, unterminated := tomlArrayScan(valueText, 0)
			if !closed {
				if unterminated {
					return nil, bad("unterminated string")
				}
				startLine := n + 1
				var buf strings.Builder
				buf.WriteString(valueText)
				for n+1 < len(lines) {
					n++
					cont := strings.TrimSpace(stripTOMLComment(strings.TrimSuffix(lines[n], "\r")))
					if cont == "" {
						continue
					}
					for _, r := range cont {
						if r < 0x20 && r != '\t' || r == 0x7f {
							return nil, fmt.Errorf("line %d: control character", n+1)
						}
					}
					var lineClosed bool
					depth, lineClosed, unterminated = tomlArrayScan(cont, depth)
					if unterminated {
						return nil, fmt.Errorf("line %d: unterminated string", n+1)
					}
					buf.WriteByte(' ')
					buf.WriteString(cont)
					if lineClosed {
						closed = true
						break
					}
				}
				if !closed {
					return nil, fmt.Errorf("line %d: unterminated array", startLine)
				}
				valueText = buf.String()
			}
		}
		value, err := tomlValue(valueText)
		if err != nil {
			return nil, bad(err.Error())
		}
		table, err := tomlTable(current, path[:len(path)-1])
		if err != nil {
			return nil, bad(err.Error())
		}
		key := path[len(path)-1]
		if _, dup := table[key]; dup {
			return nil, bad("duplicate key " + key)
		}
		table[key] = value
	}
	return root, nil
}

// tomlArrayScan advances bracket nesting depth across a single line s (outside
// quoted strings). closed is true if depth reaches 0 at any ']' in s;
// unterminated is true if s ends inside a quoted string.
func tomlArrayScan(s string, depth int) (int, bool, bool) {
	var quote rune
	escaped := false
	closed := false
	for _, r := range s {
		switch {
		case escaped:
			escaped = false
		case quote == '"' && r == '\\':
			escaped = true
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '"' || r == '\''):
			quote = r
		case quote == 0 && r == '[':
			depth++
		case quote == 0 && r == ']':
			depth--
			if depth == 0 && !closed {
				closed = true
			}
		}
	}
	return depth, closed, quote != 0
}

func stripTOMLComment(line string) string {
	var quote rune
	escaped := false
	for i, r := range line {
		switch {
		case escaped:
			escaped = false
		case quote == '"' && r == '\\':
			escaped = true
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '"' || r == '\''):
			quote = r
		case quote == 0 && r == '#':
			return line[:i]
		}
	}
	return line
}

func hasUnterminatedTOMLString(line string) bool {
	var quote rune
	escaped := false
	for _, r := range line {
		switch {
		case escaped:
			escaped = false
		case quote == '"' && r == '\\':
			escaped = true
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '"' || r == '\''):
			quote = r
		}
	}
	return quote != 0
}

var bareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func tomlKeys(text string) ([]string, error) {
	var rawParts []string
	var quote rune
	escaped := false
	start := 0
	for i, r := range text {
		switch {
		case escaped:
			escaped = false
		case quote == '"' && r == '\\':
			escaped = true
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '"' || r == '\''):
			quote = r
		case quote == 0 && r == '.':
			rawParts = append(rawParts, text[start:i])
			start = i + 1
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quoted key %q", text)
	}
	rawParts = append(rawParts, text[start:])

	var keys []string
	for _, part := range rawParts {
		part = strings.TrimSpace(part)
		switch {
		case len(part) >= 2 && part[0] == '"' && part[len(part)-1] == '"':
			s, err := strconv.Unquote(part)
			if err != nil {
				return nil, fmt.Errorf("invalid key %q", part)
			}
			part = s
		case len(part) >= 2 && part[0] == '\'' && part[len(part)-1] == '\'':
			part = part[1 : len(part)-1]
		case !bareKey.MatchString(part):
			return nil, fmt.Errorf("invalid key %q", part)
		}
		keys = append(keys, part)
	}
	return keys, nil
}

func tomlTable(root map[string]any, path []string) (map[string]any, error) {
	table := root
	for _, key := range path {
		next, ok := table[key]
		if !ok {
			created := map[string]any{}
			table[key] = created
			table = created
			continue
		}
		if table, ok = next.(map[string]any); !ok {
			return nil, fmt.Errorf("%s is not a table", key)
		}
	}
	return table, nil
}

var tomlNumber = regexp.MustCompile(`^[+-]?(\d[\d_]*)(\.\d[\d_]*)?([eE][+-]?\d+)?$`)

func tomlValue(text string) (any, error) {
	switch {
	case len(text) >= 2 && text[0] == '[' && text[len(text)-1] == ']':
		return tomlArray(text[1 : len(text)-1])
	case len(text) >= 2 && text[0] == '{' && text[len(text)-1] == '}':
		return tomlInlineTable(text[1 : len(text)-1])
	case text == "true":
		return true, nil
	case text == "false":
		return false, nil
	case len(text) >= 2 && text[0] == '\'' && text[len(text)-1] == '\'':
		return text[1 : len(text)-1], nil
	case len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"':
		s, err := strconv.Unquote(text)
		if err != nil {
			return nil, fmt.Errorf("invalid string %s", text)
		}
		return s, nil
	case tomlNumber.MatchString(text):
		f, err := strconv.ParseFloat(strings.ReplaceAll(text, "_", ""), 64)
		if err != nil {
			return nil, fmt.Errorf("invalid number %s", text)
		}
		return f, nil
	}
	return nil, fmt.Errorf("invalid value %q", text)
}

func tomlInlineTable(text string) (map[string]any, error) {
	out := map[string]any{}
	if strings.TrimSpace(text) == "" {
		return out, nil
	}
	var quote rune
	escaped := false
	bracketDepth := 0
	braceDepth := 0
	start := 0
	add := func(part string, last bool) error {
		part = strings.TrimSpace(part)
		if part == "" {
			if last {
				return nil
			}
			return fmt.Errorf("empty inline table entry")
		}
		eqIdx := -1
		var q rune
		esc := false
		for i, r := range part {
			switch {
			case esc:
				esc = false
			case q == '"' && r == '\\':
				esc = true
			case q != 0 && r == q:
				q = 0
			case q == 0 && (r == '"' || r == '\''):
				q = r
			case q == 0 && r == '=':
				eqIdx = i
			}
			if eqIdx >= 0 {
				break
			}
		}
		if eqIdx < 0 {
			return fmt.Errorf("expected key = value in inline table")
		}
		path, err := tomlKeys(part[:eqIdx])
		if err != nil {
			return err
		}
		val, err := tomlValue(strings.TrimSpace(part[eqIdx+1:]))
		if err != nil {
			return err
		}
		tbl, err := tomlTable(out, path[:len(path)-1])
		if err != nil {
			return err
		}
		key := path[len(path)-1]
		if _, dup := tbl[key]; dup {
			return fmt.Errorf("duplicate key %s", key)
		}
		tbl[key] = val
		return nil
	}
	for i, r := range text {
		switch {
		case escaped:
			escaped = false
		case quote == '"' && r == '\\':
			escaped = true
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '"' || r == '\''):
			quote = r
		case quote == 0 && r == '[':
			bracketDepth++
		case quote == 0 && r == ']':
			bracketDepth--
		case quote == 0 && r == '{':
			braceDepth++
		case quote == 0 && r == '}':
			braceDepth--
		case quote == 0 && bracketDepth == 0 && braceDepth == 0 && r == ',':
			if err := add(text[start:i], false); err != nil {
				return nil, err
			}
			start = i + 1
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated string in inline table")
	}
	if bracketDepth != 0 || braceDepth != 0 {
		return nil, fmt.Errorf("unbalanced brackets in inline table")
	}
	if err := add(text[start:], true); err != nil {
		return nil, err
	}
	return out, nil
}

// tomlArray reads a one-line array's items (numbers, booleans, strings, inline
// tables; a trailing comma is allowed).
func tomlArray(text string) (any, error) {
	items := []any{}
	var quote rune
	braceDepth := 0
	start := 0
	add := func(part string, last bool) error {
		part = strings.TrimSpace(part)
		if part == "" {
			if last {
				return nil
			}
			return fmt.Errorf("empty array item")
		}
		if part[0] == '[' {
			return fmt.Errorf("nested arrays are not supported")
		}
		v, err := tomlValue(part)
		if err != nil {
			return err
		}
		items = append(items, v)
		return nil
	}
	escaped := false
	for i, r := range text {
		switch {
		case escaped:
			escaped = false
		case quote == '"' && r == '\\':
			escaped = true
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '"' || r == '\''):
			quote = r
		case quote == 0 && r == '{':
			braceDepth++
		case quote == 0 && r == '}':
			braceDepth--
		case quote == 0 && braceDepth == 0 && r == ',':
			if err := add(text[start:i], false); err != nil {
				return nil, err
			}
			start = i + 1
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated string in array")
	}
	if braceDepth != 0 {
		return nil, fmt.Errorf("unterminated inline table in array")
	}
	if err := add(text[start:], true); err != nil {
		return nil, err
	}
	return items, nil
}
