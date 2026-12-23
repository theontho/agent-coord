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
	findIdx := func(spec FleetHostSpec) int {
		for i, cur := range out {
			if spec.Local && cur.Local {
				return i
			}
			if !spec.Local && !cur.Local {
				if strings.EqualFold(cur.Target, spec.Target) {
					return i
				}
				if spec.Name != "" && cur.Name != "" && strings.EqualFold(cur.Name, spec.Name) {
					return i
				}
				if cur.Target != "" && spec.Target != "" && fleetHostsMatch(cur.Target, spec.Target) {
					return i
				}
				if spec.Name != "" && cur.Target != "" && fleetHostsMatch(spec.Name, cur.Target) {
					return i
				}
				if cur.Name != "" && spec.Target != "" && fleetHostsMatch(cur.Name, spec.Target) {
					return i
				}
			}
		}
		return -1
	}

	hasLocal := false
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
		spec := FleetHostSpec{Name: shortFleetHost(h), Target: h}
		if findIdx(spec) < 0 {
			out = append(out, spec)
		}
	}

	for _, meta := range metaSpecs {
		if idx := findIdx(meta); idx >= 0 {
			if meta.Name != "" {
				out[idx].Name = meta.Name
			}
			// Preserve explicit SSH target from [hosts] when it carries more detail
			// (e.g. user@host), otherwise keep the base target.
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

// updateInlineTableDisconnected edits an inline table string `{ ... }` in place
// to set or remove `disconnected = true`, preserving all other keys and order.
func updateInlineTableDisconnected(inline string, disconnected bool) (string, bool) {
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
			if keys, err := tomlKeys(kText); err == nil && len(keys) == 1 && keys[0] == "disconnected" {
				found = true
				if disconnected {
					kept = append(kept, "disconnected = true")
				}
				continue
			}
		}
		kept = append(kept, p)
	}
	if disconnected && !found {
		kept = append(kept, "disconnected = true")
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
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("config path is empty")
	}
	if spec.Local || isLocalFleetTarget(spec.Target) {
		return fmt.Errorf("cannot disconnect local host")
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
	if profileKey == "" {
		profileKey = shortFleetHost(spec.Target)
	}
	if profileKey == "" {
		profileKey = strings.TrimSpace(spec.Target)
	}

	// Track sections to find an existing [hosts] inline entry, [hosts.<name>]
	// subtable, or insertion point inside [hosts].
	section := ""
	hostsSectionStart := -1
	hostsSectionEnd := -1
	subtableStart := -1
	subtableEnd := -1
	matchedInlineIdx := -1

	entryMatches := func(keyName, valExpr string) bool {
		if strings.EqualFold(keyName, profileKey) {
			return true
		}
		v, err := tomlValue(strings.TrimSpace(valExpr))
		if err != nil {
			return false
		}
		switch x := v.(type) {
		case string:
			return fleetTargetMatchesSpec(x, spec)
		case map[string]any:
			for _, tk := range []string{"ssh", "target", "host"} {
				if s, ok := x[tk].(string); ok && fleetTargetMatchesSpec(s, spec) {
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
				if strings.EqualFold(keys[1], profileKey) || fleetTargetMatchesSpec(keys[1], spec) {
					subtableStart = i
				}
			}
			continue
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
			if nv, ok := updateInlineTableDisconnected(vTrim, disconnected); ok {
				newVal = nv
			}
		} else if s, err := tomlValue(vTrim); err == nil {
			if str, ok := s.(string); ok {
				if disconnected {
					newVal = fmt.Sprintf("{ ssh = %s, disconnected = true }", strconv.Quote(str))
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
			if keys, err := tomlKeys(kText); err == nil && len(keys) == 1 && keys[0] == "disconnected" {
				foundLine = i
				break
			}
		}
		if foundLine >= 0 {
			if disconnected {
				_, comment := splitTOMLCodeAndComment(lines[foundLine])
				trail := ""
				if comment != "" {
					trail = "  " + comment
				}
				lines[foundLine] = "disconnected = true" + trail
			} else {
				lines = append(lines[:foundLine], lines[foundLine+1:]...)
			}
			updated = true
		} else if disconnected {
			insertAt := subtableEnd
			for insertAt > subtableStart+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
				insertAt--
			}
			lines = append(lines[:insertAt], append([]string{"disconnected = true"}, lines[insertAt:]...)...)
			updated = true
		} else {
			updated = true
		}

	default:
		if !disconnected {
			// Nothing to add when reconnecting a host that has no [hosts] entry.
			updated = true
		} else {
			parts := []string{fmt.Sprintf("ssh = %s", strconv.Quote(spec.Target))}
			if strings.TrimSpace(spec.Machine) != "" {
				parts = append(parts, fmt.Sprintf("machine = %s", strconv.Quote(strings.TrimSpace(spec.Machine))))
			}
			parts = append(parts, "disconnected = true")
			newLine := fmt.Sprintf("%s = { %s }", tomlFormatKey(profileKey), strings.Join(parts, ", "))
			if hostsSectionStart >= 0 {
				insertAt := hostsSectionEnd
				for insertAt > hostsSectionStart+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
					insertAt--
				}
				lines = append(lines[:insertAt], append([]string{newLine}, lines[insertAt:]...)...)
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
	case !h.Disconnected:
		return 3 // unexpectedly offline
	default:
		return 4 // manually disconnected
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

// isIPAddress reports whether host (stripped of user@) is a literal IP address.
func isIPAddress(host string) bool {
	h := strings.TrimSpace(host)
	if idx := strings.LastIndex(h, "@"); idx >= 0 && idx+1 < len(h) {
		h = h[idx+1:]
	}
	h = strings.Trim(h, "[]")
	return net.ParseIP(h) != nil
}
