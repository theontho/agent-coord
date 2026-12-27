package meter

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FleetHostSpec describes one configured fleet host entry, including optional
// physical-machine grouping (for dual/multi-boot OS profiles) and manual
// disconnect state.
type FleetHostSpec struct {
	Name         string `json:"name"`
	Target       string `json:"target"`
	Machine      string `json:"machine,omitempty"`
	Disconnected bool   `json:"disconnected,omitempty"`
	Local        bool   `json:"local,omitempty"`
}

func (s FleetHostSpec) displayName() string {
	if s.Local {
		if strings.TrimSpace(s.Name) != "" && !strings.EqualFold(strings.TrimSpace(s.Name), "local") {
			return strings.TrimSpace(s.Name)
		}
		return LocalHostLabel()
	}
	return firstNonEmpty(strings.TrimSpace(s.Name), firstNonEmpty(shortFleetHost(s.Target), strings.TrimSpace(s.Target)))
}

func fleetHostDisplayName(h FleetHostSummary) string {
	return firstNonEmpty(strings.TrimSpace(h.Profile), firstNonEmpty(shortFleetHost(h.Host), strings.TrimSpace(h.Host)))
}

func fleetHostGroupKey(machine string) string {
	return strings.ToLower(strings.TrimSpace(machine))
}

func fleetTargetMatchesSpec(target string, spec FleetHostSpec) bool {
	if isLocalFleetTarget(target) && spec.Local {
		return true
	}
	nt := strings.ToLower(strings.TrimSpace(target))
	if nt == "" {
		return false
	}
	if strings.ToLower(strings.TrimSpace(spec.Target)) == nt {
		return true
	}
	if strings.TrimSpace(spec.Name) != "" && strings.ToLower(strings.TrimSpace(spec.Name)) == nt {
		return true
	}
	if !spec.Local && spec.Target != "" && fleetHostsMatch(target, spec.Target) {
		return true
	}
	if !spec.Local && spec.Name != "" && fleetHostsMatch(target, spec.Name) {
		return true
	}
	return false
}

// ---------------------------------------------------------------- active multi-boot sibling memory

var (
	fleetMachineMu     sync.RWMutex
	fleetActiveMachine = map[string]string{} // lower(machine) -> active target (or "local")
)

func rememberActiveMachineSibling(machine, target string) {
	mk := fleetHostGroupKey(machine)
	t := strings.TrimSpace(target)
	if mk == "" || t == "" {
		return
	}
	fleetMachineMu.Lock()
	fleetActiveMachine[mk] = t
	fleetMachineMu.Unlock()
}

func getActiveMachineSibling(machine string) string {
	mk := fleetHostGroupKey(machine)
	if mk == "" {
		return ""
	}
	fleetMachineMu.RLock()
	v := fleetActiveMachine[mk]
	fleetMachineMu.RUnlock()
	return v
}

func clearActiveMachineSibling(machine string) {
	mk := fleetHostGroupKey(machine)
	if mk == "" {
		return
	}
	fleetMachineMu.Lock()
	delete(fleetActiveMachine, mk)
	fleetMachineMu.Unlock()
}

func resetFleetMachineState() {
	fleetMachineMu.Lock()
	fleetActiveMachine = map[string]string{}
	fleetMachineMu.Unlock()
}

// ---------------------------------------------------------------- per-host offline exponential backoff

const (
	fleetOfflineBackoffBase   = 30 * time.Second
	fleetOfflineBackoffMax    = 5 * time.Minute
	fleetLongOfflineThreshold = 5 * time.Minute
)

type fleetOfflineBackoffEntry struct {
	failures    int
	firstFailed time.Time
	nextTry     time.Time
	lastErr     string
}

var (
	fleetBackoffMu    sync.RWMutex
	fleetBackoffState = map[string]fleetOfflineBackoffEntry{}
	fleetBackoffNowFn = time.Now
)

func fleetOfflineBackoffDelay(failures int) time.Duration {
	if failures <= 1 {
		return fleetOfflineBackoffBase
	}
	d := fleetOfflineBackoffBase
	for i := 1; i < failures && d < fleetOfflineBackoffMax; i++ {
		d *= 2
	}
	if d > fleetOfflineBackoffMax {
		d = fleetOfflineBackoffMax
	}
	return d
}

func recordFleetOfflineFailure(target, errMsg string) {
	key := strings.ToLower(strings.TrimSpace(target))
	if key == "" || isLocalFleetTarget(key) {
		return
	}
	now := fleetBackoffNowFn()
	fleetBackoffMu.Lock()
	cur := fleetBackoffState[key]
	if cur.firstFailed.IsZero() {
		cur.firstFailed = now
	}
	cur.failures++
	cur.nextTry = now.Add(fleetOfflineBackoffDelay(cur.failures))
	if strings.TrimSpace(errMsg) != "" {
		cur.lastErr = strings.TrimSpace(errMsg)
	} else if cur.lastErr == "" {
		cur.lastErr = "offline"
	}
	fleetBackoffState[key] = cur
	fleetBackoffMu.Unlock()
}

func clearFleetOfflineBackoff(target string) {
	key := strings.ToLower(strings.TrimSpace(target))
	if key == "" {
		return
	}
	fleetBackoffMu.Lock()
	delete(fleetBackoffState, key)
	fleetBackoffMu.Unlock()
}

func resetFleetOfflineBackoff() {
	fleetBackoffMu.Lock()
	fleetBackoffState = map[string]fleetOfflineBackoffEntry{}
	fleetBackoffMu.Unlock()
}

func checkFleetOfflineBackoff(target string) (skip bool, lastErr string) {
	key := strings.ToLower(strings.TrimSpace(target))
	if key == "" || isLocalFleetTarget(key) {
		return false, ""
	}
	now := fleetBackoffNowFn()
	fleetBackoffMu.RLock()
	e, ok := fleetBackoffState[key]
	fleetBackoffMu.RUnlock()
	if !ok || !now.Before(e.nextTry) {
		return false, ""
	}
	return true, firstNonEmpty(e.lastErr, "offline")
}

// isFleetLongOffline reports whether target has been continuously unreachable
// for at least fleetLongOfflineThreshold (5 minutes), so TUI Overview can fold
// sleeping laptops quietly into Standby/Off instead of showing red error banners.
func isFleetLongOffline(target string) bool {
	key := strings.ToLower(strings.TrimSpace(target))
	if key == "" || isLocalFleetTarget(key) {
		return false
	}
	now := fleetBackoffNowFn()
	fleetBackoffMu.RLock()
	e, ok := fleetBackoffState[key]
	fleetBackoffMu.RUnlock()
	return ok && !e.firstFailed.IsZero() && now.Sub(e.firstFailed) >= fleetLongOfflineThreshold
}

// ---------------------------------------------------------------- config discovery & ordering

// extractTOMLHostsKeyOrder returns [hosts] entry names in their exact source
// order (covering both `name = ...` under [hosts] and `[hosts.name]` headers).
func extractTOMLHostsKeyOrder(text string) []string {
	var order []string
	seen := map[string]bool{}
	add := func(name string) {
		if name == "" || name == "hosts" || name == "peers" || name == "list" || name == "include_local" {
			return
		}
		if !seen[name] {
			seen[name] = true
			order = append(order, name)
		}
	}
	section := ""
	lines := strings.Split(text, "\n")
	for _, raw := range lines {
		line := strings.TrimSpace(stripTOMLComment(strings.TrimSuffix(raw, "\r")))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && !strings.HasPrefix(line, "[[") && strings.HasSuffix(line, "]") {
			path, err := tomlKeys(line[1 : len(line)-1])
			if err != nil || len(path) == 0 {
				section = ""
				continue
			}
			section = strings.Join(path, ".")
			if len(path) == 2 && path[0] == "hosts" {
				add(path[1])
			}
			continue
		}
		if section == "hosts" {
			keyText, _, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			path, err := tomlKeys(keyText)
			if err == nil && len(path) >= 1 {
				add(path[0])
			}
		}
	}
	return order
}

func parseHostsTableSpecs(hostsTable map[string]any, rawText string) []FleetHostSpec {
	if len(hostsTable) == 0 {
		return nil
	}
	order := extractTOMLHostsKeyOrder(rawText)
	seen := map[string]bool{}
	for _, k := range order {
		seen[k] = true
	}
	for _, k := range sortedKeys(hostsTable) {
		if k == "hosts" || k == "peers" || k == "list" || k == "include_local" {
			continue
		}
		if !seen[k] {
			order = append(order, k)
		}
	}

	var specs []FleetHostSpec
	for _, name := range order {
		val, ok := hostsTable[name]
		if !ok {
			continue
		}
		switch x := val.(type) {
		case string:
			target := strings.TrimSpace(x)
			if target == "" {
				continue
			}
			local := isLocalFleetTarget(target) || isLocalFleetTarget(name)
			if local {
				target = "local"
			}
			specs = append(specs, FleetHostSpec{
				Name:   name,
				Target: target,
				Local:  local,
			})
		case map[string]any:
			if enabled, ok := x["enabled"].(bool); ok && !enabled {
				continue
			}
			target := name
			for _, tk := range []string{"ssh", "target", "host"} {
				if s, ok := x[tk].(string); ok && strings.TrimSpace(s) != "" {
					target = strings.TrimSpace(s)
					break
				}
			}
			machine := ""
			if m, ok := x["machine"].(string); ok {
				machine = strings.TrimSpace(m)
			}
			disconnected := false
			if d, ok := x["disconnected"].(bool); ok {
				disconnected = d
			}
			local := isLocalFleetTarget(target) || isLocalFleetTarget(name)
			if local {
				target = "local"
				disconnected = false
			}
			specs = append(specs, FleetHostSpec{
				Name:         name,
				Target:       target,
				Machine:      machine,
				Disconnected: disconnected,
				Local:        local,
			})
		}
	}
	return specs
}

func mergeFleetHostSpecs(baseTargets []string, metaSpecs []FleetHostSpec, ensureLocal bool) []FleetHostSpec {
	var out []FleetHostSpec

	// Phase 1: collect base targets, deduplicating ONLY exact normalized targets
	// (so distinct FQDNs sharing a short name, e.g. user@node.prod.example and
	// user@node.dev.example, are both preserved).
	hasLocal := false
	seenBase := map[string]bool{}
	for _, raw := range baseTargets {
		h := strings.TrimSpace(raw)
		if h == "" {
			continue
		}
		if isLocalFleetTarget(h) {
			if !hasLocal {
				hasLocal = true
				out = append(out, FleetHostSpec{Name: LocalHostLabel(), Target: "local", Local: true})
			}
			continue
		}
		key := strings.ToLower(h)
		if seenBase[key] {
			continue
		}
		seenBase[key] = true
		out = append(out, FleetHostSpec{Name: shortFleetHost(h), Target: h})
	}

	// Disambiguate display names when multiple base targets share a short name.
	shortCounts := map[string]int{}
	for _, s := range out {
		if !s.Local {
			shortCounts[strings.ToLower(s.Name)]++
		}
	}
	for i := range out {
		if !out[i].Local && shortCounts[strings.ToLower(out[i].Name)] > 1 {
			out[i].Name = out[i].Target
		}
	}

	// Phase 2: merge [hosts] metadata entries onto matching specs.
	// Prefer exact target match; only fall back to short-name/profile matching
	// when the alias is unambiguous and does not conflict with a different
	// explicit connection target.
	findMetaIdx := func(meta FleetHostSpec) int {
		if meta.Local {
			for i, cur := range out {
				if cur.Local {
					return i
				}
			}
			return -1
		}
		// 1. Exact target match.
		for i, cur := range out {
			if !cur.Local && strings.EqualFold(cur.Target, meta.Target) {
				return i
			}
		}
		// 2. Unambiguous alias match when meta has no distinct explicit ssh target
		// (e.g. [hosts.foo] disconnected = true) or targets a bare short name
		// matching exactly one base FQDN.
		metaHasExplicitFullTarget := meta.Target != "" && meta.Target != meta.Name &&
			(strings.ContainsAny(meta.Target, "@.") || isIPAddress(meta.Target))
		if !metaHasExplicitFullTarget {
			matched := -1
			for i, cur := range out {
				if cur.Local {
					continue
				}
				if (meta.Name != "" && strings.EqualFold(cur.Name, meta.Name)) ||
					(meta.Name != "" && fleetHostsMatch(meta.Name, cur.Target)) ||
					(meta.Target != "" && fleetHostsMatch(meta.Target, cur.Target)) {
					if matched >= 0 {
						return -1 // ambiguous alias across multiple hosts
					}
					matched = i
				}
			}
			return matched
		}
		// 3. Explicit [hosts] entry with full ssh target matching a bare short-name
		// entry in baseTargets (e.g. [fleet] hosts = ["minipc"] + [hosts] minipc = { ssh = "mac@minipc.ts.net" }).
		matched := -1
		for i, cur := range out {
			if cur.Local {
				continue
			}
			curIsBare := !strings.ContainsAny(cur.Target, "@.") && !isIPAddress(cur.Target)
			if curIsBare && (strings.EqualFold(cur.Target, meta.Name) || fleetHostsMatch(cur.Target, meta.Target)) {
				if matched >= 0 {
					return -1
				}
				matched = i
			}
		}
		return matched
	}

	for _, meta := range metaSpecs {
		if idx := findMetaIdx(meta); idx >= 0 {
			if meta.Name != "" {
				out[idx].Name = meta.Name
			}
			if !meta.Local && meta.Target != "" && meta.Target != meta.Name {
				out[idx].Target = meta.Target
			}
			if meta.Machine != "" {
				out[idx].Machine = meta.Machine
			}
			if meta.Disconnected && !out[idx].Local {
				out[idx].Disconnected = true
			}
		} else {
			if meta.Local {
				hasLocal = true
			}
			out = append(out, meta)
		}
	}

	if ensureLocal && !hasLocal {
		out = append([]FleetHostSpec{{Name: LocalHostLabel(), Target: "local", Local: true}}, out...)
	}
	return out
}

// DiscoverFleetHostSpecs resolves the deduplicated list of configured fleet
// hosts along with their multi-boot `machine` group and `disconnected` flags.
func DiscoverFleetHostSpecs(cfg *ElasticConfig, explicit string) []FleetHostSpec {
	cfgSpecs, includeLocal, _, _ := readFleetConfigFull(fleetConfigPath())

	if strings.TrimSpace(explicit) != "" {
		parts := strings.Split(explicit, ",")
		raw := normalizeFleetHostList(parts, false)
		return enrichExplicitSpecs(raw, cfgSpecs, false)
	}
	if envHosts := strings.TrimSpace(os.Getenv("AGENT_COORD_FLEET_HOSTS")); envHosts != "" {
		parts := strings.Split(envHosts, ",")
		raw := normalizeFleetHostList(parts, true)
		return enrichExplicitSpecs(raw, cfgSpecs, true)
	}
	if len(cfgSpecs) == 0 && cfg != nil && len(cfg.Fleet.Hosts) > 0 {
		return mergeFleetHostSpecs(cfg.Fleet.Hosts, nil, cfg.Fleet.IncludeLocal)
	}
	if len(cfgSpecs) == 0 {
		return []FleetHostSpec{{Name: LocalHostLabel(), Target: "local", Local: true}}
	}
	return cloneFleetHostSpecs(ensureLocalSpec(cfgSpecs, includeLocal))
}

func enrichExplicitSpecs(targets []string, cfgSpecs []FleetHostSpec, keepDisconnected bool) []FleetHostSpec {
	out := make([]FleetHostSpec, 0, len(targets))
	for _, t := range targets {
		local := isLocalFleetTarget(t)
		spec := FleetHostSpec{
			Name:   shortFleetHost(t),
			Target: t,
			Local:  local,
		}
		if local {
			spec.Name = LocalHostLabel()
			spec.Target = "local"
		}
		for _, cs := range cfgSpecs {
			if fleetTargetMatchesSpec(t, cs) {
				if cs.Name != "" {
					spec.Name = cs.Name
				}
				if !local && cs.Target != "" && strings.EqualFold(t, cs.Name) {
					spec.Target = cs.Target
				}
				if cs.Machine != "" {
					spec.Machine = cs.Machine
				}
				if keepDisconnected && !local {
					spec.Disconnected = cs.Disconnected
				}
				break
			}
		}
		out = append(out, spec)
	}
	return out
}

func ensureLocalSpec(specs []FleetHostSpec, includeLocal bool) []FleetHostSpec {
	if !includeLocal {
		return specs
	}
	for _, s := range specs {
		if s.Local {
			return specs
		}
	}
	return append([]FleetHostSpec{{Name: LocalHostLabel(), Target: "local", Local: true}}, specs...)
}

func cloneFleetHostSpecs(in []FleetHostSpec) []FleetHostSpec {
	if len(in) == 0 {
		return nil
	}
	out := make([]FleetHostSpec, len(in))
	copy(out, in)
	return out
}

// ---------------------------------------------------------------- lossless TOML persistence

func tomlFormatKey(key string) string {
	if bareKey.MatchString(key) {
		return key
	}
	return strconv.Quote(key)
}

func splitTOMLCodeAndComment(line string) (string, string) {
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
			return line[:i], line[i:]
		}
	}
	return line, ""
}

// updateInlineTableAttr edits an inline table string `{ ... }` in place to
// set or remove `attrName = valExpr`, preserving all other keys and order.
func updateInlineTableAttr(inline, attrName, valExpr string, present bool) (string, bool) {
	trimmed := strings.TrimSpace(inline)
	if !strings.HasPrefix(trimmed, "{") || !strings.HasSuffix(trimmed, "}") {
		return inline, false
	}
	inner := trimmed[1 : len(trimmed)-1]
	// Split top-level entries preserving exact substrings.
	var parts []string
	var quote rune
	escaped := false
	bracketDepth, braceDepth := 0, 0
	start := 0
	for i, r := range inner {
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
			parts = append(parts, strings.TrimSpace(inner[start:i]))
			start = i + 1
		}
	}
	if tail := strings.TrimSpace(inner[start:]); tail != "" {
		parts = append(parts, tail)
	}

	var kept []string
	found := false
	for _, p := range parts {
		if p == "" {
			continue
		}
		kText, _, ok := strings.Cut(p, "=")
		if ok {
			if keys, err := tomlKeys(kText); err == nil && len(keys) == 1 && keys[0] == attrName {
				found = true
				if present {
					kept = append(kept, attrName+" = "+valExpr)
				}
				continue
			}
		}
		kept = append(kept, p)
	}
	if present && !found {
		kept = append(kept, attrName+" = "+valExpr)
	}
	if len(kept) == 0 {
		return "{}", true
	}
	return "{ " + strings.Join(kept, ", ") + " }", true
}

// SaveFleetHostDisconnected persists a host's `disconnected` state to
// config.toml losslessly (preserving comments, blank lines, ordering, and other
// keys such as `machine = "..."`).
func SaveFleetHostDisconnected(path string, spec FleetHostSpec, disconnected bool) error {
	if spec.Local || isLocalFleetTarget(spec.Target) {
		return fmt.Errorf("cannot disconnect local host")
	}
	return saveFleetHostAttr(path, spec, "disconnected", "true", disconnected)
}

// SaveFleetHostMachine persists or clears a host's multi-boot `machine` group
// in config.toml losslessly (preserving comments, blank lines, ordering, and
// other keys such as `disconnected = true`). Pass empty machine to ungroup.
func SaveFleetHostMachine(path string, spec FleetHostSpec, machine string) error {
	m := strings.TrimSpace(machine)
	if m != "" {
		return saveFleetHostAttr(path, spec, "machine", strconv.Quote(m), true)
	}
	return saveFleetHostAttr(path, spec, "machine", "", false)
}

func saveFleetHostAttr(path string, spec FleetHostSpec, attrName, valExpr string, present bool) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("config path is empty")
	}

	var raw string
	if data, err := os.ReadFile(path); err == nil {
		raw = string(data)
	} else if !os.IsNotExist(err) {
		return err
	}

	crlf := strings.Contains(raw, "\r\n")
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := []string{}
	if norm != "" {
		lines = strings.Split(norm, "\n")
	}

	profileKey := strings.TrimSpace(spec.Name)
	if profileKey == "" && spec.Local {
		profileKey = LocalHostLabel()
	}
	if profileKey == "" {
		profileKey = shortFleetHost(spec.Target)
	}
	if profileKey == "" {
		profileKey = strings.TrimSpace(spec.Target)
	}

	// Track sections to find an existing [hosts] inline entry, [hosts.<name>]
	// subtable, legacy top-level `hosts = [...]` array, or insertion point inside [hosts].
	section := ""
	hostsSectionStart := -1
	hostsSectionEnd := -1
	subtableStart := -1
	subtableEnd := -1
	matchedInlineIdx := -1
	topLevelHostsArrayIdx := -1

	entryMatches := func(keyName, valStr string) bool {
		if strings.EqualFold(keyName, profileKey) {
			return true
		}
		if spec.Local && (strings.EqualFold(keyName, "local") || strings.EqualFold(keyName, LocalHostLabel())) {
			return true
		}
		v, err := tomlValue(strings.TrimSpace(valStr))
		if err != nil {
			return false
		}
		switch x := v.(type) {
		case string:
			return strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(spec.Target))
		case map[string]any:
			for _, tk := range []string{"ssh", "target", "host"} {
				if s, ok := x[tk].(string); ok && strings.EqualFold(strings.TrimSpace(s), strings.TrimSpace(spec.Target)) {
					return true
				}
			}
		}
		return false
	}

	for i, line := range lines {
		code, _ := splitTOMLCodeAndComment(line)
		trimmed := strings.TrimSpace(code)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && !strings.HasPrefix(trimmed, "[[") && strings.HasSuffix(trimmed, "]") {
			if section == "hosts" && hostsSectionEnd < 0 {
				hostsSectionEnd = i
			}
			if subtableStart >= 0 && subtableEnd < 0 {
				subtableEnd = i
			}
			keys, err := tomlKeys(trimmed[1 : len(trimmed)-1])
			if err != nil || len(keys) == 0 {
				section = ""
				continue
			}
			section = strings.Join(keys, ".")
			if len(keys) == 1 && keys[0] == "hosts" && hostsSectionStart < 0 {
				hostsSectionStart = i
			}
			if len(keys) == 2 && keys[0] == "hosts" && subtableStart < 0 {
				if strings.EqualFold(keys[1], profileKey) || strings.EqualFold(keys[1], spec.Target) {
					subtableStart = i
				}
			}
			continue
		}
		if section == "" && topLevelHostsArrayIdx < 0 {
			if kText, vText, ok := strings.Cut(trimmed, "="); ok {
				if keys, err := tomlKeys(kText); err == nil && len(keys) == 1 && keys[0] == "hosts" {
					if strings.HasPrefix(strings.TrimSpace(vText), "[") {
						topLevelHostsArrayIdx = i
					}
				}
			}
		}
		if section == "hosts" && matchedInlineIdx < 0 {
			kText, vText, ok := strings.Cut(trimmed, "=")
			if !ok {
				continue
			}
			keys, err := tomlKeys(kText)
			if err == nil && len(keys) == 1 && keys[0] != "hosts" && keys[0] != "peers" && keys[0] != "list" && keys[0] != "include_local" {
				if entryMatches(keys[0], vText) {
					matchedInlineIdx = i
				}
			}
		}
	}
	if section == "hosts" && hostsSectionEnd < 0 {
		hostsSectionEnd = len(lines)
	}
	if subtableStart >= 0 && subtableEnd < 0 {
		subtableEnd = len(lines)
	}

	updated := false
	switch {
	case matchedInlineIdx >= 0:
		code, comment := splitTOMLCodeAndComment(lines[matchedInlineIdx])
		kText, vText, _ := strings.Cut(code, "=")
		vTrim := strings.TrimSpace(vText)
		var newVal string
		if strings.HasPrefix(vTrim, "{") && strings.HasSuffix(vTrim, "}") {
			if nv, ok := updateInlineTableAttr(vTrim, attrName, valExpr, present); ok {
				newVal = nv
			}
		} else if s, err := tomlValue(vTrim); err == nil {
			if str, ok := s.(string); ok {
				if present {
					newVal = fmt.Sprintf("{ ssh = %s, %s = %s }", strconv.Quote(str), attrName, valExpr)
				} else {
					newVal = strconv.Quote(str)
				}
			}
		}
		if newVal != "" {
			trail := ""
			if comment != "" {
				trail = "  " + comment
			}
			lines[matchedInlineIdx] = strings.TrimRight(kText, " \t") + " = " + newVal + trail
			updated = true
		}

	case subtableStart >= 0:
		foundLine := -1
		for i := subtableStart + 1; i < subtableEnd; i++ {
			code, _ := splitTOMLCodeAndComment(lines[i])
			kText, _, ok := strings.Cut(strings.TrimSpace(code), "=")
			if !ok {
				continue
			}
			if keys, err := tomlKeys(kText); err == nil && len(keys) == 1 && keys[0] == attrName {
				foundLine = i
				break
			}
		}
		if foundLine >= 0 {
			if present {
				_, comment := splitTOMLCodeAndComment(lines[foundLine])
				trail := ""
				if comment != "" {
					trail = "  " + comment
				}
				lines[foundLine] = attrName + " = " + valExpr + trail
			} else {
				lines = append(lines[:foundLine], lines[foundLine+1:]...)
			}
			updated = true
		} else if present {
			insertAt := subtableEnd
			for insertAt > subtableStart+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
				insertAt--
			}
			lines = append(lines[:insertAt], append([]string{attrName + " = " + valExpr}, lines[insertAt:]...)...)
			updated = true
		} else {
			updated = true
		}

	default:
		if !present {
			// Nothing to add when clearing an attribute on a host with no [hosts] entry.
			updated = true
		} else {
			target := spec.Target
			if spec.Local {
				target = "local"
			}
			parts := []string{fmt.Sprintf("ssh = %s", strconv.Quote(target))}
			if attrName != "machine" && strings.TrimSpace(spec.Machine) != "" {
				parts = append(parts, fmt.Sprintf("machine = %s", strconv.Quote(strings.TrimSpace(spec.Machine))))
			}
			if attrName != "disconnected" && spec.Disconnected && !spec.Local {
				parts = append(parts, "disconnected = true")
			}
			parts = append(parts, attrName+" = "+valExpr)
			newLine := fmt.Sprintf("%s = { %s }", tomlFormatKey(profileKey), strings.Join(parts, ", "))
			if hostsSectionStart >= 0 {
				insertAt := hostsSectionEnd
				for insertAt > hostsSectionStart+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
					insertAt--
				}
				lines = append(lines[:insertAt], append([]string{newLine}, lines[insertAt:]...)...)
			} else if topLevelHostsArrayIdx >= 0 {
				// Legacy top-level `hosts = [...]` conflicts with a `[hosts]` table
				// header (`hosts is not a table`). Convert `hosts = [...]` cleanly into
				// `[hosts]` + `hosts = [...]` + the new inline entry (preserving all
				// existing array lines and any other top-level keys above it).
				arrEnd := topLevelHostsArrayIdx
				if _, vText, ok := strings.Cut(stripTOMLComment(lines[topLevelHostsArrayIdx]), "="); ok {
					var buf strings.Builder
					buf.WriteString(strings.TrimSpace(vText))
					for !tomlArrayClosed(buf.String()) && arrEnd+1 < len(lines) {
						arrEnd++
						buf.WriteByte(' ')
						buf.WriteString(strings.TrimSpace(stripTOMLComment(lines[arrEnd])))
					}
				}
				// Find where the top-level preamble ends (first [section] header).
				firstSection := len(lines)
				for i := arrEnd + 1; i < len(lines); i++ {
					t := strings.TrimSpace(stripTOMLComment(lines[i]))
					if strings.HasPrefix(t, "[") && !strings.HasPrefix(t, "[[") && strings.HasSuffix(t, "]") {
						firstSection = i
						break
					}
				}
				arrLines := append([]string(nil), lines[topLevelHostsArrayIdx:arrEnd+1]...)
				// Remove the top-level hosts = [...] lines from the preamble so other
				// top-level keys below it remain top-level, and append `[hosts]` at EOF.
				remaining := append([]string(nil), lines[:topLevelHostsArrayIdx]...)
				remaining = append(remaining, lines[arrEnd+1:firstSection]...)
				remaining = append(remaining, lines[firstSection:]...)
				for len(remaining) > 0 && strings.TrimSpace(remaining[len(remaining)-1]) == "" {
					remaining = remaining[:len(remaining)-1]
				}
				if len(remaining) > 0 {
					remaining = append(remaining, "")
				}
				remaining = append(remaining, "[hosts]")
				remaining = append(remaining, arrLines...)
				remaining = append(remaining, newLine, "")
				lines = remaining
			} else {
				// Trim trailing empty lines before appending [hosts].
				for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
					lines = lines[:len(lines)-1]
				}
				if len(lines) > 0 {
					lines = append(lines, "")
				}
				lines = append(lines, "[hosts]", newLine, "")
			}
			updated = true
		}
	}

	if !updated {
		return fmt.Errorf("could not update disconnected state for %s", profileKey)
	}

	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	// Validate the generated TOML before touching the user's config file.
	if _, err := parseTOML(out); err != nil {
		return fmt.Errorf("generated config failed TOML validation: %w", err)
	}
	if crlf {
		out = strings.ReplaceAll(out, "\n", "\r\n")
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.toml.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(out); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	resetFleetConfigHostsCache()
	return nil
}

// ---------------------------------------------------------------- multi-boot visual clustering

// fleetClusteredHost pairs a FleetHostSummary with multi-boot visual cluster
// metadata (matching bedside's contiguous tree grouping: ┌ / ├ / └).
type fleetClusteredHost struct {
	Summary    FleetHostSummary
	OrigIndex  int
	Connector  string // "", "┌", "├", "└"
	GroupSize  int    // >= 2 when part of a multi-boot cluster
	IsLead     bool   // true for the first row in a multi-boot cluster
	MachineTag string // non-empty machine name when GroupSize >= 2
}

func hostClusterSortRank(h FleetHostSummary) int {
	switch {
	case h.Local:
		return 0
	case h.Online:
		return 1
	case h.Standby:
		return 2
	case !h.Disconnected && !h.QuietOffline:
		return 3 // freshly offline
	case !h.Disconnected:
		return 4 // long-offline / sleeping
	default:
		return 5 // manually disconnected
	}
}

// clusterFleetHostSummaries keeps multi-boot siblings sharing a non-empty
// Machine (>= 2 entries) contiguous, anchored at the group's first appearance,
// sorted within each cluster (local -> online -> standby -> offline -> disc).
func clusterFleetHostSummaries(hosts []FleetHostSummary) []fleetClusteredHost {
	if len(hosts) == 0 {
		return nil
	}
	groupMembers := map[string][]int{}
	for i, h := range hosts {
		if mk := fleetHostGroupKey(h.Machine); mk != "" {
			groupMembers[mk] = append(groupMembers[mk], i)
		}
	}
	emitted := map[string]bool{}
	out := make([]fleetClusteredHost, 0, len(hosts))
	for i, h := range hosts {
		mk := fleetHostGroupKey(h.Machine)
		if mk == "" || len(groupMembers[mk]) < 2 {
			out = append(out, fleetClusteredHost{Summary: h, OrigIndex: i})
			continue
		}
		if emitted[mk] {
			continue
		}
		emitted[mk] = true
		idxs := append([]int(nil), groupMembers[mk]...)
		sort.SliceStable(idxs, func(a, b int) bool {
			return hostClusterSortRank(hosts[idxs[a]]) < hostClusterSortRank(hosts[idxs[b]])
		})
		n := len(idxs)
		for pos, idx := range idxs {
			conn := "├"
			if pos == 0 {
				conn = "┌"
			} else if pos == n-1 {
				conn = "└"
			}
			out = append(out, fleetClusteredHost{
				Summary:    hosts[idx],
				OrigIndex:  idx,
				Connector:  conn,
				GroupSize:  n,
				IsLead:     pos == 0,
				MachineTag: strings.TrimSpace(hosts[idx].Machine),
			})
		}
	}
	return out
}

// isIPv4Literal reports whether s is a strict dotted-quad IPv4 address matching
// net.ParseIP's IPv4 syntax (four 0..255 decimal octets without leading zeros),
// using zero heap allocations.
func isIPv4Literal(s string) bool {
	if len(s) < 7 || len(s) > 15 {
		return false
	}
	if s[0] < '0' || s[0] > '9' {
		return false
	}
	dots := 0
	i := 0
	for i < len(s) {
		if dots > 3 {
			return false
		}
		start := i
		val := 0
		for i < len(s) && s[i] != '.' {
			c := s[i]
			if c < '0' || c > '9' {
				return false
			}
			val = val*10 + int(c-'0')
			if val > 255 {
				return false
			}
			i++
		}
		digits := i - start
		if digits == 0 || (digits > 1 && s[start] == '0') {
			return false
		}
		if i < len(s) {
			dots++
			i++
			if i == len(s) {
				return false
			}
		}
	}
	return dots == 3
}

// isIPAddress reports whether host (stripped of user@) is a literal IP address.
func isIPAddress(host string) bool {
	h := strings.TrimSpace(host)
	if idx := strings.LastIndexByte(h, '@'); idx >= 0 && idx+1 < len(h) {
		h = h[idx+1:]
	}
	for len(h) > 0 && (h[0] == '[' || h[0] == ']') {
		h = h[1:]
	}
	for len(h) > 0 && (h[len(h)-1] == '[' || h[len(h)-1] == ']') {
		h = h[:len(h)-1]
	}
	if len(h) == 0 {
		return false
	}
	if strings.IndexByte(h, ':') >= 0 {
		return net.ParseIP(h) != nil
	}
	return isIPv4Literal(h)
}
