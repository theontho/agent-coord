package meter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	GiB = int64(1) << 30
	MiB = int64(1) << 20

	windows = runtime.GOOS == "windows"
	darwin  = runtime.GOOS == "darwin"
	linux   = runtime.GOOS == "linux"
)

var (
	goos                  = runtime.GOOS
	stdout      io.Writer = os.Stdout
	stderr      io.Writer = os.Stderr
	nowFn                 = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }
	HistoryKeep           = 4

	RuntimeDir  = runtimeDir()
	SocketPath  = filepath.Join(RuntimeDir, map[bool]string{true: "endpoint.json", false: "sock"}[windows])
	StateFile   = filepath.Join(stateDir(), "state.json")
	HistoryFile = filepath.Join(filepath.Dir(StateFile), "history.jsonl")
	ConfigFile  = configFile()
	activeTool  = ""

	monthPattern    = regexp.MustCompile(`^\d{4}-\d{2}$`)
	durationPattern = regexp.MustCompile(`^(\d+(?:\.\d+)?)([smhd]?)$`)
	bareKey         = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	tomlNumber      = regexp.MustCompile(`^[+-]?(\d[\d_]*)(\.\d[\d_]*)?([eE][+-]?\d+)?$`)
)

func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return home
}

func stateHome() string {
	if windows {
		if v := os.Getenv("LOCALAPPDATA"); v != "" {
			return v
		}
		return filepath.Join(homeDir(), "AppData", "Local")
	}
	return filepath.Join(homeDir(), ".local", "state")
}

func runtimeDir() string {
	if v := os.Getenv("AGENT_COORD_RUNTIME_DIR"); v != "" {
		return v
	}
	if v := os.Getenv("AGENT_COORD_STATE_DIR"); v != "" {
		return v
	}
	switch {
	case windows:
		return filepath.Join(stateHome(), "agent-coord")
	case darwin:
		return filepath.Join(homeDir(), ".agent-coord")
	}
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		base = "/run/user/" + strconv.Itoa(os.Getuid())
	}
	return filepath.Join(base, "agent-coord")
}

// stateDir returns agent-coord's state directory (for reading coordinator
// history.jsonl and jobs/*.jsonl). Meter-owned state uses meterStateDir().
func stateDir() string {
	if v := os.Getenv("AGENT_COORD_STATE_DIR"); v != "" {
		return v
	}
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		base = stateHome()
	}
	return filepath.Join(base, "agent-coord")
}

// meterStateDir returns the directory for agent-meter's own state files
// (usage.json, usage-rollup.json, prices_catalog.json, fleet-rollup-cache.json).
// Honors AGENT_METER_STATE_DIR without moving coordinator history/jobs paths.
func meterStateDir() string {
	if v := os.Getenv("AGENT_METER_STATE_DIR"); v != "" {
		return v
	}
	return filepath.Dir(StateFile)
}

func meterSocketPath() string {
	if v := os.Getenv("AGENT_METER_SOCK"); v != "" {
		return v
	}
	if v := os.Getenv("AGENT_METER_RUNTIME_DIR"); v != "" {
		return filepath.Join(v, "sock")
	}
	if darwin {
		return filepath.Join(homeDir(), ".agent-meter", "sock")
	}
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		base = filepath.Join(stateHome(), "agent-meter")
	}
	return filepath.Join(base, "agent-meter", "sock")
}

func quotaSocketPath() string {
	if v := os.Getenv("AGENT_QUOTA_SOCK"); v != "" {
		return v
	}
	if v := os.Getenv("AGENT_QUOTA_RUNTIME_DIR"); v != "" {
		return filepath.Join(v, "sock")
	}
	if darwin {
		return filepath.Join(homeDir(), ".agent-quota", "sock")
	}
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		base = filepath.Join(stateHome(), "agent-quota")
	}
	return filepath.Join(base, "agent-quota", "sock")
}

func configFileFor(tool string) string {
	var toolEnv, toolDir string
	switch tool {
	case "agent-meter":
		toolEnv, toolDir = "AGENT_METER_CONFIG", "agent-meter"
	case "agent-quota":
		toolEnv, toolDir = "AGENT_QUOTA_CONFIG", "agent-quota"
	case "agent-top":
		toolEnv, toolDir = "AGENT_TOP_CONFIG", "agent-top"
	}
	if toolEnv != "" {
		if v := os.Getenv(toolEnv); v != "" {
			return v
		}
	}
	if v := os.Getenv("AGENT_COORD_CONFIG"); v != "" {
		return v
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		if windows {
			if dir, err := os.UserConfigDir(); err == nil {
				base = dir
			}
		}
		if base == "" {
			base = filepath.Join(homeDir(), ".config")
		}
	}
	if toolDir != "" {
		p := filepath.Join(base, toolDir, "config.toml")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return filepath.Join(base, "agent-coord", "config.toml")
}

func configFile() string {
	return configFileFor(activeTool)
}

func expandUser(path string) string {
	if path == "~" {
		return homeDir()
	}
	if strings.HasPrefix(path, "~/") || (windows && strings.HasPrefix(path, `~\`)) {
		return filepath.Join(homeDir(), path[2:])
	}
	return path
}

func cwd() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	return dir
}

func defaultAgent() string {
	if v := os.Getenv("AGENT_COORD_AS"); v != "" {
		return v
	}
	if dir := cwd(); dir != "" {
		return filepath.Base(dir)
	}
	return "agent"
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, e := range env {
		if strings.HasPrefix(e, prefix) {
			out := append([]string{}, env...)
			out[i] = prefix + value
			return out
		}
	}
	return append(env, prefix+value)
}

func out(format string, args ...any) {
	fmt.Fprintf(stdout, format+"\n", args...)
}

func errln(format string, args ...any) {
	fmt.Fprintf(stderr, format+"\n", args...)
}

func localTime(seconds float64, layout string) string {
	sec, frac := math.Modf(seconds)
	return time.Unix(int64(sec), int64(frac*1e9)).Local().Format(layout)
}

func clamp(v, lo, hi float64) float64 { return math.Min(hi, math.Max(lo, v)) }

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.RoundToEven(v*p) / p
}

func g(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%.6g", v)
}

func human(size float64) string { return fmt.Sprintf("%.1fG", size/float64(GiB)) }

func humanBytesShort(b float64) string {
	switch {
	case b >= float64(GiB):
		return fmt.Sprintf("%.1fG", b/float64(GiB))
	case b >= float64(MiB):
		return fmt.Sprintf("%.0fM", b/float64(MiB))
	case b >= 1024:
		return fmt.Sprintf("%.0fK", b/1024)
	default:
		return fmt.Sprintf("%.0fB", b)
	}
}

func formatEnergyCost(cost float64, cur string) string {
	if cur == "" {
		cur = "$"
	}
	if cost >= 0.01 {
		return fmt.Sprintf("%s%.2f", cur, cost)
	}
	return fmt.Sprintf("%s%.4f", cur, cost)
}

func formatEnergyWhShort(wh float64) string {
	if wh >= 1000 {
		return fmt.Sprintf("%.2fkWh", wh/1000)
	}
	if wh >= 10 {
		return fmt.Sprintf("%.1fWh", wh)
	}
	return fmt.Sprintf("%.2fWh", wh)
}

func formatEnergyPowerLabel(wh float64) string {
	if wh >= 100 {
		return fmt.Sprintf("%.2f kWh", wh/1000.0)
	}
	if wh >= 10 {
		return fmt.Sprintf("%.1fWh", wh)
	}
	return fmt.Sprintf("%.2fWh", wh)
}

func padLeftRunes(s string, width int) string {
	n := utf8.RuneCountInString(s)
	if n >= width {
		return s
	}
	return strings.Repeat(" ", width-n) + s
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if n > 0 && len(r) > n {
		return string(r[:n])
	}
	return s
}

func contains[T comparable](list []T, item T) bool {
	for _, x := range list {
		if x == item {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

func fv(v any) float64 {
	f, _ := num(v)
	return f
}

func numOr(m map[string]any, key string, def float64) float64 {
	if f, ok := num(m[key]); ok {
		return f
	}
	return def
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return g(x)
	}
	return fmt.Sprint(v)
}

func has(m map[string]any, key string) bool {
	_, ok := m[key]
	return ok
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func marshalIndent(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return string(bytes.TrimRight(buf.Bytes(), "\n"))
}

func sshQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func parseDuration(text string) (float64, error) {
	m := durationPattern.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, fmt.Errorf("not a duration: %s (e.g. 30m, 2h, 7d)", text)
	}
	value, _ := strconv.ParseFloat(m[1], 64)
	return value * map[string]float64{"": 1, "s": 1, "m": 60, "h": 3600, "d": 86400}[m[2]], nil
}

// ---------------------------------------------------------------- Config & TOML subset

// ElasticConfig holds configuration read by agent-meter, agent-quota, and
// agent-top from config.toml (shared schema with agent-coord).
type ElasticConfig struct {
	BedsideDir  string
	PRCoordDirs []string
	Quota       QuotaConfig
	Fleet       FleetConfig
	Errors      []string
}

type configSetting struct {
	low, high float64
	openLow   bool
}

func DefaultElasticConfig() *ElasticConfig {
	return &ElasticConfig{
		Fleet: FleetConfig{IncludeLocal: true},
	}
}

func configNumber(v any, s configSetting) (float64, bool) {
	f, ok := v.(float64)
	if !ok || math.IsInf(f, 0) || math.IsNaN(f) || f > s.high || f < s.low || (s.openLow && f <= s.low) {
		return 0, false
	}
	return f, true
}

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
	if raw, ok := data["bedside_dir"]; ok {
		if s, ok := raw.(string); ok {
			config.BedsideDir = strings.TrimSpace(s)
		} else {
			config.Errors = append(config.Errors, fmt.Sprintf("%s: bedside_dir must be a directory path string; ignored", path))
		}
	}
	if raw, ok := data["pr_coord_dirs"]; ok {
		if list, ok := stringList(raw); ok {
			config.PRCoordDirs = list
		} else {
			config.Errors = append(config.Errors, fmt.Sprintf("%s: pr_coord_dirs must be a list of directory paths; ignored", path))
		}
	}
	if raw, ok := data["quota"]; ok {
		loadQuotaConfig(config, path, raw)
	}
	if raw, ok := data["fleet"]; ok {
		loadFleetConfig(config, path, raw)
	}
	return config
}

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
