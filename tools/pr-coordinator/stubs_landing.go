package main

// Temporary stubs for the "landing" group: functions owned by the "cert"
// group (cert_policy, reconcile, remote) that drafts and train call. The
// integrator deletes this file when the real implementations land.

// ReviewState is cert_policy.ReviewState.
type ReviewState int

const (
	ReviewStateMissing ReviewState = iota + 1
	ReviewStateRequested
	ReviewStateInProgress
	ReviewStateBlocked
	ReviewStateSettled
	ReviewStateStartTimeout
)

// Settled is ReviewState.settled.
func (s ReviewState) Settled() bool {
	return s == ReviewStateSettled || s == ReviewStateStartTimeout
}

// remoteRtNotAdmitted is remote.RT_NOT_ADMITTED.
const remoteRtNotAdmitted = 75

func certPolicyReviewMarker(pr int) string {
	panic(RuntimeError("not ported: certPolicyReviewMarker"))
}

func certPolicyReviewStartSeconds() float64 {
	panic(RuntimeError("not ported: certPolicyReviewStartSeconds"))
}

func certPolicyReviewState(pr int, head string, row *Map) ReviewState {
	panic(RuntimeError("not ported: certPolicyReviewState"))
}

// certPolicyStatuses returns context -> state (latest first wins).
func certPolicyStatuses(head string) *Map {
	panic(RuntimeError("not ported: certPolicyStatuses"))
}

func certPolicyRouted() bool { panic(RuntimeError("not ported: certPolicyRouted")) }

// certPolicyPlanOutcome returns the plan's outcome, "" for None.
func certPolicyPlanOutcome(pr int, head, base string) string {
	panic(RuntimeError("not ported: certPolicyPlanOutcome"))
}

// reconcileCertPid returns the live certification pid, 0 for None.
func reconcileCertPid(row *Map, legacy bool) int {
	panic(RuntimeError("not ported: reconcileCertPid"))
}
