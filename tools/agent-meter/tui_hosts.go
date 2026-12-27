package meter

import (
	"fmt"
	"os"
	"strings"
)

// tuiHostRow represents one clustered visual row in the Hosts Settings overlay.
type tuiHostRow struct {
	Spec       FleetHostSpec
	Summary    *FleetHostSummary
	Connector  string // "", "┌", "├", "└"
	GroupSize  int
	IsLead     bool
	MachineTag string
}

type tuiFleetHostSpecsCacheKey struct {
	cfgPath   string
	exists    bool
	size      int64
	mtimeNano int64
	hostsSpec string
	numPeers  int
	firstPeer string
	lastPeer  string
}

type tuiFleetHostSpecsCache struct {
	ok    bool
	key   tuiFleetHostSpecsCacheKey
	specs []FleetHostSpec
}

func (m *tuiModel) currentFleetHostSpecs() []FleetHostSpec {
	cfgPath := ConfigFile
	key := tuiFleetHostSpecsCacheKey{
		cfgPath:   cfgPath,
		hostsSpec: m.hostsSpec,
		numPeers:  len(m.fleetPeers),
	}
	if len(m.fleetPeers) > 0 {
		key.firstPeer = m.fleetPeers[0]
		key.lastPeer = m.fleetPeers[len(m.fleetPeers)-1]
	}
	if cfgPath != "" {
		if fi, err := os.Stat(cfgPath); err == nil {
			key.exists = true
			key.size = fi.Size()
			key.mtimeNano = fi.ModTime().UnixNano()
		}
	}
	if m.hostSpecsCache.ok && m.hostSpecsCache.key == key {
		return m.hostSpecsCache.specs
	}
	cfg := loadConfig(cfgPath)
	specs := DiscoverFleetHostSpecs(cfg, m.hostsSpec)
	if len(specs) == 0 && len(m.fleetPeers) > 0 {
		specs = mergeFleetHostSpecs(m.fleetPeers, nil, false)
	}
	m.hostSpecsCache = tuiFleetHostSpecsCache{
		ok:    true,
		key:   key,
		specs: specs,
	}
	return specs
}

func (m *tuiModel) buildHostOverlayRows() []tuiHostRow {
	return m.buildHostOverlayRowsWith(m.snap.fleet)
}

func (m *tuiModel) buildHostOverlayRowsWith(fleetSnap *FleetSnapshot) []tuiHostRow {
	specs := m.currentFleetHostSpecs()
	if len(specs) == 0 {
		return nil
	}

	var fleetHosts []FleetHostSummary
	if fleetSnap != nil {
		fleetHosts = fleetSnap.Hosts
	}

	// Index fleetHosts by target, profile, and normalized short host in O(N)
	// so matching against specs is O(N) instead of O(N^2) on large fleets.
	localIdx := -1
	var byTarget, byProfile, byShort map[string]int
	if len(fleetHosts) > 0 {
		byTarget = make(map[string]int, len(fleetHosts))
		byProfile = make(map[string]int, len(fleetHosts))
		byShort = make(map[string]int, len(fleetHosts))
		for j := range fleetHosts {
			fh := &fleetHosts[j]
			if fh.Local {
				if localIdx < 0 {
					localIdx = j
				}
				continue
			}
			if fh.Target != "" {
				k := strings.ToLower(fh.Target)
				if _, exists := byTarget[k]; !exists {
					byTarget[k] = j
				}
			}
			if fh.Profile != "" {
				k := strings.ToLower(fh.Profile)
				if _, exists := byProfile[k]; !exists {
					byProfile[k] = j
				}
			}
			if sh := strings.ToLower(shortFleetHost(fh.Host)); sh != "" {
				if _, exists := byShort[sh]; !exists {
					byShort[sh] = j
				}
			}
		}
	}

	// Pair each spec with its latest FleetHostSummary (if loaded).
	summaries := make([]FleetHostSummary, len(specs))
	matched := make([]bool, len(specs))
	for i, sp := range specs {
		base := FleetHostSummary{
			Host:         sp.Target,
			Profile:      sp.Name,
			Target:       sp.Target,
			Machine:      sp.Machine,
			Disconnected: sp.Disconnected,
			Local:        sp.Local,
		}
		if sp.Local {
			base.Host = LocalHostLabel()
			base.Online = true
			if localIdx >= 0 {
				base = fleetHosts[localIdx]
				matched[i] = true
			}
		} else if len(fleetHosts) > 0 {
			best := -1
			if sp.Target != "" {
				if j, ok := byTarget[strings.ToLower(sp.Target)]; ok {
					best = j
				}
			}
			if sp.Name != "" {
				if j, ok := byProfile[strings.ToLower(sp.Name)]; ok && (best < 0 || j < best) {
					best = j
				}
			}
			if sh := strings.ToLower(shortFleetHost(sp.Target)); sh != "" {
				if j, ok := byShort[sh]; ok && (best < 0 || j < best) {
					best = j
				}
			}
			if best >= 0 {
				base = fleetHosts[best]
				matched[i] = true
			} else {
				// Fallback for unusual host aliases (e.g. IP vs short name).
				for j := range fleetHosts {
					fh := &fleetHosts[j]
					if !fh.Local && fleetHostsMatch(fh.Host, sp.Target) {
						base = *fh
						matched[i] = true
						break
					}
				}
			}
		}
		// Always reflect the latest saved config metadata on top of cached snapshot.
		base.Profile = firstNonEmpty(sp.Name, base.Profile)
		base.Target = firstNonEmpty(sp.Target, base.Target)
		base.Machine = firstNonEmpty(sp.Machine, base.Machine)
		base.Disconnected = sp.Disconnected
		if sp.Disconnected {
			base.Online = false
			base.Standby = false
		}
		summaries[i] = base
	}

	clustered := clusterFleetHostSummaries(summaries)
	rows := make([]tuiHostRow, len(clustered))
	for i, ch := range clustered {
		orig := ch.OrigIndex
		var sumPtr *FleetHostSummary
		if matched[orig] || specs[orig].Local || specs[orig].Disconnected {
			cp := ch.Summary
			sumPtr = &cp
		}
		rows[i] = tuiHostRow{
			Spec:       specs[orig],
			Summary:    sumPtr,
			Connector:  ch.Connector,
			GroupSize:  ch.GroupSize,
			IsLead:     ch.IsLead,
			MachineTag: ch.MachineTag,
		}
	}
	return rows
}

func (m *tuiModel) openHostsOverlay() {
	m.showHosts = true
	m.hostsScroll = 0
	rows := m.buildHostOverlayRows()
	if m.hostsCursor >= len(rows) {
		m.hostsCursor = max(0, len(rows)-1)
	}
	// Default cursor to the first remote host if currently on local (index 0).
	if m.hostsCursor == 0 && len(rows) > 1 && rows[0].Spec.Local {
		m.hostsCursor = 1
	}
	m.invalidateViewportBounds()
}

func (m *tuiModel) closeHostsOverlay() {
	m.showHosts = false
	m.hostsScroll = 0
	m.invalidateViewportBounds()
}

func (m *tuiModel) toggleSelectedHostDisconnected(mode string) (refresh bool) {
	rows := m.buildHostOverlayRows()
	if len(rows) == 0 {
		m.notice = "no fleet hosts configured"
		return false
	}
	if m.hostsCursor < 0 {
		m.hostsCursor = 0
	}
	if m.hostsCursor >= len(rows) {
		m.hostsCursor = len(rows) - 1
	}
	row := rows[m.hostsCursor]
	if row.Spec.Local {
		m.notice = "cannot disconnect local host"
		return false
	}
	if strings.TrimSpace(m.hostsSpec) != "" {
		m.notice = "--hosts override active; run without --hosts to change saved disconnect state"
		return false
	}

	wantDisc := !row.Spec.Disconnected
	switch mode {
	case "disconnect":
		if row.Spec.Disconnected {
			m.notice = row.Spec.displayName() + " is already disconnected"
			return false
		}
		wantDisc = true
	case "reconnect":
		if !row.Spec.Disconnected {
			m.notice = row.Spec.displayName() + " is already connected"
			return false
		}
		wantDisc = false
	}

	cfgPath := fleetConfigPath()
	if err := SaveFleetHostDisconnected(cfgPath, row.Spec, wantDisc); err != nil {
		m.notice = "save failed: " + err.Error()
		return false
	}

	// Instant multi-boot failover: if the user disconnects the currently active
	// OS of a multi-boot machine (or reconnects a sibling), clear remembered
	// active sibling state so non-disconnected siblings wake immediately.
	if row.Spec.Machine != "" {
		clearActiveMachineSibling(row.Spec.Machine)
	}
	clearFleetOfflineBackoff(row.Spec.Target)
	if m.fleetCache != nil {
		m.fleetCache.Invalidate()
	}

	// Refresh cached peer list & keep selection following the toggled host.
	m.hostSpecsCache.ok = false
	newSpecs := m.currentFleetHostSpecs()
	newPeers := make([]string, 0, len(newSpecs))
	for _, s := range newSpecs {
		newPeers = append(newPeers, s.Target)
	}
	m.fleetPeers = newPeers
	m.cachedFleetPeers = append([]string(nil), newPeers...)
	m.cachedHasRemoteFleet = HasRemoteFleetHosts(newPeers)

	afterRows := m.buildHostOverlayRows()
	for i, ar := range afterRows {
		if fleetTargetMatchesSpec(row.Spec.Target, ar.Spec) ||
			(row.Spec.Name != "" && strings.EqualFold(row.Spec.Name, ar.Spec.Name)) {
			m.hostsCursor = i
			break
		}
	}

	lbl := row.Spec.displayName()
	if wantDisc {
		m.notice = fmt.Sprintf("disconnected %s (saved)", lbl)
	} else {
		m.notice = fmt.Sprintf("reconnected %s (saved)", lbl)
	}
	m.bumpSnapGen()
	return true
}

func (m *tuiModel) handleHostsKey(ev tuiKeyEvent) (requery bool, refresh bool, forceQuota bool) {
	rows := m.buildHostOverlayRows()
	clamp := func() {
		if len(rows) == 0 {
			m.hostsCursor = 0
			return
		}
		if m.hostsCursor < 0 {
			m.hostsCursor = 0
		}
		if m.hostsCursor >= len(rows) {
			m.hostsCursor = len(rows) - 1
		}
	}
	clamp()

	switch ev.kind {
	case keyEsc:
		m.closeHostsOverlay()
	case keyUp:
		m.hostsCursor--
		clamp()
		m.autoReveal = true
	case keyDown:
		m.hostsCursor++
		clamp()
		m.autoReveal = true
	case keyHome:
		m.hostsCursor = 0
		m.hostsScroll = 0
		m.autoReveal = true
	case keyEnd:
		if len(rows) > 0 {
			m.hostsCursor = len(rows) - 1
		}
		m.autoReveal = true
	case keyPgUp, keyCtrlU:
		m.hostsCursor -= max(4, m.layout.viewBodyH/2)
		clamp()
		m.autoReveal = true
	case keyPgDn, keyCtrlD:
		m.hostsCursor += max(4, m.layout.viewBodyH/2)
		clamp()
		m.autoReveal = true
	case keyEnter:
		if m.toggleSelectedHostDisconnected("toggle") {
			return false, true, false
		}
	case keyMouse:
		if ev.mouseRelease {
			return false, false, false
		}
		if dir, isWheel := tuiMouseWheelDir(ev.mouseBtn); isWheel {
			if dir != 0 {
				m.hostsCursor += dir
				clamp()
				m.autoReveal = true
			}
			return false, false, false
		}
		if tuiIsPureMouseMotion(ev) {
			return false, false, false
		}
		switch ev.mouseBtn & 3 {
		case 2: // right click closes overlay
			m.closeHostsOverlay()
		case 0: // left click selects or toggles row
			if idx, ok := m.layout.hitListRow(m.tab, ev.mouseRow); ok && idx >= 0 && idx < len(rows) {
				if idx == m.hostsCursor {
					if m.toggleSelectedHostDisconnected("toggle") {
						return false, true, false
					}
					return false, false, false
				}
				m.hostsCursor = idx
				m.autoReveal = true
			}
		}
	case keyChar:
		switch ev.ch {
		case 'q', 'Q', 'H', 'S':
			m.closeHostsOverlay()
		case 'j':
			m.hostsCursor++
			clamp()
			m.autoReveal = true
		case 'k':
			m.hostsCursor--
			clamp()
			m.autoReveal = true
		case 'g':
			m.hostsCursor = 0
			m.hostsScroll = 0
			m.autoReveal = true
		case 'G':
			if len(rows) > 0 {
				m.hostsCursor = len(rows) - 1
			}
			m.autoReveal = true
		case ' ':
			if m.toggleSelectedHostDisconnected("toggle") {
				return false, true, false
			}
		case 'd', 'D':
			if m.toggleSelectedHostDisconnected("disconnect") {
				return false, true, false
			}
		case 'c', 'C':
			if m.toggleSelectedHostDisconnected("reconnect") {
				return false, true, false
			}
		case 'r':
			resetFleetMachineState()
			resetFleetOfflineBackoff()
			if m.fleetCache != nil {
				m.fleetCache.Invalidate()
			}
			m.notice = "retrying fleet hosts..."
			return false, true, false
		}
	}
	return false, false, false
}

func (m *tuiModel) renderHostsBlocks(width, height int, pal tuiPalette, origFleet *FleetSnapshot) []tuiVBlock {
	innerW := width - 2
	// Always build & cluster rows from the unredacted live snapshot so row
	// ordering and status match handleHostsKey 1:1 even when privacy >= 1.
	rows := m.buildHostOverlayRowsWith(origFleet)
	if len(rows) == 0 {
		box := tuiBox("Fleet Hosts Settings", "Esc close", []string{
			" " + pal.dim + "No fleet hosts configured. Add [hosts] entries in config.toml." + pal.reset,
		}, width, pal)
		return []tuiVBlock{{kind: "hosts", title: "Fleet Hosts Settings", lines: box}}
	}
	explicitOverride := strings.TrimSpace(m.hostsSpec) != ""

	var redactor *tuiPrivacyRedactor
	if m.privacy > 0 {
		redactor = newTuiPrivacyRedactor(m.privacy)
		for _, r := range rows {
			redactor.host(r.Spec.displayName())
			redactor.host(r.Spec.Target)
			if r.Summary != nil && r.Summary.StandbyFor != "" {
				redactor.host(r.Summary.StandbyFor)
			}
		}
	}

	// Column widths adapt cleanly down to narrow terminals.
	actionW := 13
	showLat := innerW >= 96
	latW := 0
	if showLat {
		latW = 7
	}
	statusW := 24
	if innerW < 76 {
		statusW = 16
	}
	showTarget := innerW >= 84
	targetW := 0
	if showTarget {
		targetW = min(28, max(16, (innerW-actionW-statusW-latW-9)/2))
	}
	extraGaps := 6
	if showLat {
		extraGaps += 1
	}
	hostW := max(14, innerW-actionW-statusW-targetW-latW-extraGaps)

	var hdr string
	switch {
	case showTarget && showLat:
		hdr = fmt.Sprintf("  %-*s %-*s %-*s %*s %*s",
			hostW, "Host", targetW, "Target", statusW, "Status", latW, "Latency", actionW, "Action")
	case showTarget:
		hdr = fmt.Sprintf("  %-*s %-*s %-*s %*s",
			hostW, "Host", targetW, "Target", statusW, "Status", actionW, "Action")
	default:
		hdr = fmt.Sprintf("  %-*s %-*s %*s",
			hostW, "Host", statusW, "Status", actionW, "Action")
	}

	bodyLines := make([]string, 0, len(rows)+2)
	bodyLines = append(bodyLines, pal.bold+tuiFit(hdr, innerW)+pal.reset)

	selIdx := m.hostsCursor
	if selIdx < 0 {
		selIdx = 0
	}
	if selIdx >= len(rows) {
		selIdx = len(rows) - 1
	}

	for i, r := range rows {
		name := r.Spec.displayName()
		target := r.Spec.Target
		if r.Spec.Local {
			target = "local"
		}
		if redactor != nil {
			name = redactor.host(name)
			if !r.Spec.Local {
				target = redactor.host(target)
			}
		}

		label := name
		if r.Connector != "" {
			label = r.Connector + " " + label
		}
		if r.IsLead && r.GroupSize >= 2 {
			tag := r.MachineTag
			if m.privacy > 0 || tag == "" {
				tag = "multi-boot"
			}
			label += fmt.Sprintf(" [%s · %d OS]", tag, r.GroupSize)
		}

		statusTxt := "loading…"
		statusClr := pal.yellow
		actionTxt := "[Disconnect]"
		actionClr := pal.dim
		switch {
		case r.Spec.Local:
			statusTxt = "online"
			statusClr = pal.green
			actionTxt = "(local)"
			actionClr = pal.dim
		case r.Spec.Disconnected:
			statusTxt = "disconnected"
			statusClr = pal.yellow
			actionTxt = "[Reconnect]"
			actionClr = pal.cyan
		case r.Summary != nil && r.Summary.Online:
			statusTxt = "online"
			statusClr = pal.green
		case r.Summary != nil && r.Summary.Standby:
			sib := r.Summary.StandbyFor
			if redactor != nil && sib != "" {
				sib = redactor.host(sib)
			}
			if sib != "" {
				statusTxt = "standby (" + sib + ")"
			} else {
				statusTxt = "standby"
			}
			statusClr = pal.cyan
		case r.Summary != nil && !r.Summary.Online && r.Summary.QuietOffline:
			statusTxt = "offline (quiet)"
			statusClr = pal.yellow
		case r.Summary != nil && !r.Summary.Online:
			statusTxt = "offline"
			statusClr = pal.red
		}
		if explicitOverride && !r.Spec.Local {
			actionTxt = "(--hosts)"
			actionClr = pal.dim
		}

		prefix := "  "
		if i == selIdx {
			prefix = "▸ "
		}

		latTxt := "-"
		if r.Summary != nil && r.Summary.Online && r.Summary.LatencyMS > 0 {
			latTxt = fmt.Sprintf("%dms", r.Summary.LatencyMS)
		}

		var line string
		switch {
		case showTarget && showLat:
			line = fmt.Sprintf("%s%-*s %-*s %s%-*s%s %s%*s%s %s%*s%s",
				prefix,
				hostW, truncateRunes(label, hostW),
				targetW, truncateRunes(target, targetW),
				statusClr, statusW, truncateRunes(statusTxt, statusW), pal.reset,
				pal.dim, latW, latTxt, pal.reset,
				actionClr, actionW, actionTxt, pal.reset)
		case showTarget:
			line = fmt.Sprintf("%s%-*s %-*s %s%-*s%s %s%*s%s",
				prefix,
				hostW, truncateRunes(label, hostW),
				targetW, truncateRunes(target, targetW),
				statusClr, statusW, truncateRunes(statusTxt, statusW), pal.reset,
				actionClr, actionW, actionTxt, pal.reset)
		default:
			line = fmt.Sprintf("%s%-*s %s%-*s%s %s%*s%s",
				prefix,
				hostW, truncateRunes(label, hostW),
				statusClr, statusW, truncateRunes(statusTxt, statusW), pal.reset,
				actionClr, actionW, actionTxt, pal.reset)
		}
		if i == selIdx {
			line = pal.sel + tuiFit(stripANSI(line), innerW) + pal.reset
		}
		bodyLines = append(bodyLines, line)
	}

	if explicitOverride {
		bodyLines = append(bodyLines, " "+pal.yellow+"Note: --hosts override active; remove --hosts to edit saved disconnect state."+pal.reset)
	} else if m.privacy == 0 {
		cfgHint := " " + pal.dim + "Config: " + truncateRunes(fleetConfigPath(), max(12, innerW-10)) + pal.reset
		bodyLines = append(bodyLines, cfgHint)
	}

	note := "Enter/d/c toggle · r retry · Esc close"
	if width < 64 {
		note = "Enter toggle · Esc"
	}
	box := tuiBox("Fleet Hosts Settings", note, bodyLines, width, pal)
	return []tuiVBlock{{
		kind:         "hosts",
		title:        "Fleet Hosts Settings",
		tab:          m.tab,
		lines:        box,
		hasList:      true,
		listRowOff:   2, // box top border (0) + header row (1)
		listStartIdx: 0,
		listCount:    len(rows),
		listTotal:    len(rows),
	}}
}

// buildFleetStandbyStripLines formats the quiet bedside-style strip for
// multi-boot standby siblings, long-offline sleeping hosts, and manually
// disconnected hosts under Fleet:.
func (m *tuiModel) buildFleetStandbyStripLines(innerW int, pal tuiPalette) []string {
	if !m.fleetEnabled || m.snap.fleet == nil || len(m.snap.fleet.Hosts) == 0 {
		return nil
	}
	var standby, quietOff, disc []FleetHostSummary
	for _, h := range m.snap.fleet.Hosts {
		switch {
		case h.Disconnected:
			disc = append(disc, h)
		case h.Standby:
			standby = append(standby, h)
		case !h.Online && h.QuietOffline:
			quietOff = append(quietOff, h)
		}
	}
	if len(standby) == 0 && len(quietOff) == 0 && len(disc) == 0 {
		return nil
	}

	if !m.showOfflineHosts {
		// Group standby siblings that share the same StandbyFor active host
		// just like bedside: "arch, fed (ubu on) · mac-m1-pro (offline) · rpi4-hermes (disc)".
		var parts []string
		byActive := map[string][]string{}
		var activeOrder []string
		for _, h := range standby {
			key := h.StandbyFor
			if _, seen := byActive[key]; !seen {
				activeOrder = append(activeOrder, key)
			}
			byActive[key] = append(byActive[key], fleetHostDisplayName(h))
		}
		for _, act := range activeOrder {
			names := strings.Join(byActive[act], ", ")
			if act != "" {
				parts = append(parts, fmt.Sprintf("%s (%s on)", names, act))
			} else {
				parts = append(parts, fmt.Sprintf("%s (standby)", names))
			}
		}
		if len(quietOff) > 0 {
			qNames := make([]string, len(quietOff))
			for i, h := range quietOff {
				qNames[i] = fleetHostDisplayName(h)
			}
			parts = append(parts, fmt.Sprintf("%s (offline)", strings.Join(qNames, ", ")))
		}
		for _, h := range disc {
			parts = append(parts, fmt.Sprintf("%s (disc)", fleetHostDisplayName(h)))
		}
		hint := "  [o expand · H hosts]"
		if innerW < 58 {
			hint = " [o · H]"
		}
		label := "Standby/Off: "
		body := strings.Join(parts, " · ")
		avail := max(10, innerW-len(label)-len(hint)-1)
		return []string{
			" " + pal.dim + label + truncateRunes(body, avail) + hint + pal.reset,
		}
	}

	// Expanded view (`o` toggled on): show clustered standby, quiet-offline & disconnected entries.
	clustered := clusterFleetHostSummaries(m.snap.fleet.Hosts)
	lines := []string{
		" " + pal.dim + "Standby / Disconnected hosts (o hide · H hosts settings):" + pal.reset,
	}
	for _, ch := range clustered {
		h := ch.Summary
		if !h.Standby && !h.Disconnected && !(!h.Online && h.QuietOffline) {
			continue
		}
		lbl := fleetHostDisplayName(h)
		if ch.Connector != "" {
			lbl = ch.Connector + " " + lbl
		}
		if h.Machine != "" && m.privacy == 0 {
			lbl += " [" + h.Machine + "]"
		} else if h.Machine != "" && m.privacy > 0 {
			lbl += " [multi-boot]"
		}
		var detail string
		switch {
		case h.Disconnected:
			detail = pal.yellow + "disconnected" + pal.reset
		case h.Standby && h.StandbyFor != "":
			detail = pal.cyan + "standby (" + h.StandbyFor + " online)" + pal.reset
		case h.Standby:
			detail = pal.cyan + "standby" + pal.reset
		default:
			detail = pal.dim + "offline (quiet · r to retry)" + pal.reset
		}
		lines = append(lines, "   "+pal.dim+truncateRunes(lbl, max(12, innerW-30))+pal.reset+"  "+detail)
	}
	return lines
}

// ---------------------------------------------------------------- CLI: agent-top hosts

func cmdHosts(a *Args, positional []string) error {
	cfgPath := fleetConfigPath()
	cfg := loadConfig(ConfigFile)
	specs := DiscoverFleetHostSpecs(cfg, a.Hosts)

	if len(positional) >= 1 {
		sub := strings.ToLower(strings.TrimSpace(positional[0]))
		findHost := func(query string) (*FleetHostSpec, error) {
			for i := range specs {
				if strings.EqualFold(specs[i].Name, query) ||
					strings.EqualFold(specs[i].Target, query) ||
					(specs[i].Local && strings.EqualFold(specs[i].displayName(), query)) ||
					fleetTargetMatchesSpec(query, specs[i]) {
					cp := specs[i]
					return &cp, nil
				}
			}
			return nil, fmt.Errorf("host %q not found in configured fleet hosts (%s)", query, cfgPath)
		}
		switch sub {
		case "disconnect", "reconnect":
			if len(positional) < 2 || strings.TrimSpace(positional[1]) == "" {
				return fmt.Errorf("usage: agent-top hosts %s <host>", sub)
			}
			matched, err := findHost(strings.TrimSpace(positional[1]))
			if err != nil {
				return err
			}
			wantDisc := sub == "disconnect"
			if matched.Local {
				return fmt.Errorf("cannot %s local host %q", sub, matched.displayName())
			}
			if err := SaveFleetHostDisconnected(cfgPath, *matched, wantDisc); err != nil {
				return err
			}
			if matched.Machine != "" {
				clearActiveMachineSibling(matched.Machine)
			}
			clearFleetOfflineBackoff(matched.Target)
			if wantDisc {
				out("disconnected %s (%s) in %s", matched.displayName(), matched.Target, cfgPath)
			} else {
				out("reconnected %s (%s) in %s", matched.displayName(), matched.Target, cfgPath)
			}
			return nil
		case "group":
			if len(positional) < 3 || strings.TrimSpace(positional[1]) == "" || strings.TrimSpace(positional[2]) == "" {
				return fmt.Errorf("usage: agent-top hosts group <host> <machine>")
			}
			matched, err := findHost(strings.TrimSpace(positional[1]))
			if err != nil {
				return err
			}
			machine := strings.TrimSpace(positional[2])
			if err := SaveFleetHostMachine(cfgPath, *matched, machine); err != nil {
				return err
			}
			if matched.Machine != "" {
				clearActiveMachineSibling(matched.Machine)
			}
			clearActiveMachineSibling(machine)
			out("grouped %s into machine %q in %s", matched.displayName(), machine, cfgPath)
			return nil
		case "ungroup":
			if len(positional) < 2 || strings.TrimSpace(positional[1]) == "" {
				return fmt.Errorf("usage: agent-top hosts ungroup <host>")
			}
			matched, err := findHost(strings.TrimSpace(positional[1]))
			if err != nil {
				return err
			}
			if err := SaveFleetHostMachine(cfgPath, *matched, ""); err != nil {
				return err
			}
			if matched.Machine != "" {
				clearActiveMachineSibling(matched.Machine)
			}
			out("ungrouped %s in %s", matched.displayName(), cfgPath)
			return nil
		default:
			return fmt.Errorf("unknown hosts subcommand %q (expected disconnect, reconnect, group, or ungroup)", sub)
		}
	}

	if a.JSON {
		out("%s", marshalIndent(map[string]any{
			"config": cfgPath,
			"hosts":  specs,
		}))
		return nil
	}

	// Build summary slice purely for visual clustering in config order.
	sums := make([]FleetHostSummary, len(specs))
	for i, s := range specs {
		sums[i] = FleetHostSummary{
			Host:         s.Target,
			Profile:      s.Name,
			Target:       s.Target,
			Machine:      s.Machine,
			Disconnected: s.Disconnected,
			Local:        s.Local,
			Online:       s.Local,
		}
	}
	clustered := clusterFleetHostSummaries(sums)

	fmt.Fprintf(stdout, "%-28s %-14s %-13s %s\n", "HOST", "MACHINE", "STATE", "TARGET")
	for _, ch := range clustered {
		s := specs[ch.OrigIndex]
		name := s.displayName()
		if ch.Connector != "" {
			name = ch.Connector + " " + name
		}
		if s.Local {
			name += " *"
		}
		mach := s.Machine
		if mach == "" {
			mach = "-"
		}
		state := "enabled"
		if s.Local {
			state = "local"
		} else if s.Disconnected {
			state = "disconnected"
		}
		fmt.Fprintf(stdout, "%-28s %-14s %-13s %s\n",
			truncateRunes(name, 28), truncateRunes(mach, 14), state, s.Target)
	}
	fmt.Fprintf(stdout, "config: %s\n", cfgPath)
	return nil
}
