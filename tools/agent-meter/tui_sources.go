package meter

import "math"

// What the tabs show (m.snap) is computed here from two sources: this
// machine's data (the local* fields) and the last fleet snapshot. Everything
// that changes a source, or switches between local and fleet mode, stores its
// data and calls projectSources or the project function for that kind of data.

// showsLocal reports whether this machine's data belongs in the current view.
func (m *tuiModel) showsLocal() bool {
	return !m.fleetEnabled || m.fleetIncludesLocal()
}

// activeFleet is the fleet snapshot the current view is built from, or nil.
func (m *tuiModel) activeFleet() *FleetSnapshot {
	if !m.fleetEnabled {
		return nil
	}
	return m.snap.fleet
}

func (m *tuiModel) projectSources() {
	m.projectLinked()
	m.projectJobs()
	m.projectInbox()
	m.projectQuotas()
	m.projectOrgCredits()
}

// fleetWindowLabel names the window a snapshot's sessions and jobs cover. A
// window widened from rollups keeps the sessions of the one it came from.
func (m *tuiModel) fleetWindowLabel(fs *FleetSnapshot) string {
	secs := fs.Linked.SinceSec
	if secs <= 0 {
		secs = fs.SinceSec
	}
	if secs <= 0 {
		return m.sinceLabel()
	}
	for _, w := range tuiWindows {
		if math.Round(w.secs) == math.Round(secs) {
			return w.label
		}
	}
	return formatFleetDurationArg(secs)
}

func hasLinked(r LinkedUsageReport) bool {
	return len(r.Sessions) > 0 || len(r.PRs) > 0
}

func (m *tuiModel) projectLinked() {
	fs, incLocal := m.activeFleet(), m.showsLocal()
	m.snap.linkedFleet = fs != nil
	if fs != nil {
		// The snapshot was filtered for the agent selected when it was fetched.
		linked := fs.Linked
		if fs.AgentFilter != m.filterAgent() && hasLinked(fs.allLinked) {
			linked = MergeFleetLinkedReports([]LinkedUsageReport{fs.allLinked}, fs.Linked.SinceSec, m.filterAgent())
		}
		if hasLinked(linked) || hasLinked(fs.allLinked) || !incLocal {
			m.snap.linked = linked
			m.snap.loadedLinked = true
			m.snap.linkedSince = m.fleetWindowLabel(fs)
			m.snap.linkedAgent = fs.AgentFilter
			if hasLinked(fs.allLinked) {
				m.snap.linkedAgent = m.filterAgent()
			}
			return
		}
	}
	if !incLocal {
		m.snap.linked = LinkedUsageReport{}
		return
	}
	m.snap.linked = m.localLinked
	m.snap.loadedLinked = m.localLoadedLinked
	if m.localLinkedSince != "" {
		m.snap.linkedSince = m.localLinkedSince
	}
	m.snap.linkedAgent = m.localLinkedAgent
}

func (m *tuiModel) projectJobs() {
	fs, incLocal := m.activeFleet(), m.showsLocal()
	m.snap.jobsFleet = fs != nil
	if fs != nil && (len(fs.RecentJobs) > 0 || !incLocal) {
		m.snap.recentJobs, m.snap.jobsPower = fs.RecentJobs, fs.JobsPower
		m.snap.loadedJobs = true
		m.snap.jobsSince = m.fleetWindowLabel(fs)
		return
	}
	if !incLocal {
		m.snap.recentJobs, m.snap.jobsPower = nil, nil
		return
	}
	m.snap.recentJobs, m.snap.jobsPower = m.localRecentJobs, m.localJobsPower
	m.snap.loadedJobs = m.localLoadedJobs
	if m.localJobsSince != "" {
		m.snap.jobsSince = m.localJobsSince
	}
}

// projectInbox takes this machine's messages and alerts from the local source
// once loaded, so a message just sent shows without waiting for the next poll.
func (m *tuiModel) projectInbox() {
	fs, incLocal := m.activeFleet(), m.showsLocal()
	m.snap.inboxFleet, m.snap.alertsFleet = fs != nil, fs != nil
	if fs == nil {
		m.snap.inboxMessages, m.snap.alerts = nil, nil
		m.snap.loadedInbox, m.snap.loadedAlerts = false, false
		if incLocal {
			m.snap.inboxMessages = append([]TuiInboxMessage(nil), m.localInbox...)
			m.snap.alerts = append([]TuiAlertItem(nil), m.localAlerts...)
			m.snap.loadedInbox, m.snap.loadedAlerts = m.localLoadedInbox, m.localLoadedAlerts
		}
		return
	}
	m.snap.loadedInbox, m.snap.loadedAlerts = true, true
	m.snap.inboxMessages, m.snap.alerts = fs.InboxMessages, fs.Alerts
	localHost := firstNonEmpty(shortFleetHost(m.snap.host), shortFleetHost(LocalHostLabel()))
	if incLocal && m.localLoadedInbox {
		var remote []TuiInboxMessage
		for _, im := range fs.InboxMessages {
			if !fleetHostsMatch(im.Host, localHost) {
				remote = append(remote, im)
			}
		}
		m.snap.inboxMessages = MergeFleetInboxMessages([][]TuiInboxMessage{m.localInbox, remote}, 200)
	}
	if incLocal && m.localLoadedAlerts {
		var remote []TuiAlertItem
		for _, al := range fs.Alerts {
			if !fleetHostsMatch(al.Host, localHost) {
				remote = append(remote, al)
			}
		}
		m.snap.alerts = MergeFleetAlerts([][]TuiAlertItem{m.localAlerts, remote}, 200)
	}
}

// projectQuotas uses the snapshot's copy of this machine's quotas only until
// the local ones are loaded.
func (m *tuiModel) projectQuotas() {
	fs, incLocal := m.activeFleet(), m.showsLocal()
	if fs != nil && (len(fs.Quotas) > 0 || !incLocal) {
		var local []AccountQuota
		if incLocal {
			local = m.localQuotas
		}
		merged, newest := tuiMergeFleetAndLocalQuotas(fs.Quotas, local, m.snap.host, !incLocal || !m.localLoadedQuotas)
		m.snap.quotas = merged
		m.snap.loadedQuotas = true
		m.snap.quotasFromCache = false
		if newest > 0 {
			m.snap.quotaAt = newest
		} else if incLocal && m.localQuotaAt > 0 {
			m.snap.quotaAt = m.localQuotaAt
		}
		return
	}
	if !incLocal {
		m.snap.quotas, m.snap.loadedQuotas = nil, false
		return
	}
	m.snap.quotas = append([]AccountQuota(nil), m.localQuotas...)
	m.snap.loadedQuotas = m.localLoadedQuotas
	if m.localQuotaAt > 0 {
		m.snap.quotaAt = m.localQuotaAt
	}
}

func (m *tuiModel) projectOrgCredits() {
	fs, incLocal := m.activeFleet(), m.showsLocal()
	hasFleet := fs != nil && fs.OrgCredits != nil && len(fs.OrgCredits.Accounts) > 0
	switch {
	case hasFleet:
		m.snap.orgCredits = tuiMergeFleetAndLocalOrgCredits(fs.OrgCredits, m.localOrgCredits, m.snap.host, incLocal)
		m.snap.loadedOrgCredits = true
		m.snap.orgCreditsFromCache = false
	case incLocal:
		m.snap.orgCredits = m.localOrgCredits
		m.snap.loadedOrgCredits = m.localLoadedOrgCredits
	default:
		m.snap.orgCredits = nil
		m.snap.loadedOrgCredits = fs != nil
	}
}

// projectErrors replaces the per-tab errors with those of the sources now in
// use. A failed refresh sets its own, which stay until the next good one.
func (m *tuiModel) projectErrors() {
	incLocal := m.showsLocal()
	fleetErr := ""
	if fs := m.activeFleet(); fs != nil {
		var allOffline bool
		allOffline, m.snap.fleetErr = summarizeFleetErrors(fs)
		if allOffline {
			fleetErr = m.snap.fleetErr
		}
	}
	m.snap.usageErr, m.snap.linkedErr, m.snap.jobsErr = fleetErr, fleetErr, fleetErr
	m.snap.quotaErr, m.snap.orgCreditsErr = "", m.localOrgCreditsErr
	if !incLocal {
		m.snap.quotaErr, m.snap.orgCreditsErr = fleetErr, fleetErr
	}
	m.projectInboxErrors(fleetErr)
}

// projectInboxErrors shows a local error in fleet mode only when there is
// nothing else to show.
func (m *tuiModel) projectInboxErrors(fleetErr string) {
	m.snap.inboxErr, m.snap.alertsErr = fleetErr, fleetErr
	if fleetErr != "" || !m.showsLocal() {
		return
	}
	if m.activeFleet() == nil || len(m.snap.inboxMessages) == 0 {
		m.snap.inboxErr = m.localInboxErr
	}
	if m.activeFleet() == nil || len(m.snap.alerts) == 0 {
		m.snap.alertsErr = m.localAlertsErr
	}
}
