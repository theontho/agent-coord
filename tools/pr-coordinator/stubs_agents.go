package main

import (
	"regexp"
	"time"
)

// Temporary stubs for functions of modules other groups are porting; the
// integrator replaces each with the real implementation.

// remote.record(*args)
func remoteRecord(args ...string) { panic(RuntimeError("not ported")) }

// remote.remote(host, argv, *, cwd=None, **run_kwargs); cwd travels in o.Cwd.
func remoteRemote(host string, argv []string, o RunOpts) *Proc { panic(RuntimeError("not ported")) }

// azure_budget.status(project, *, now=None)
func azureBudgetStatus(project *Project, now *time.Time) *Map { panic(RuntimeError("not ported")) }

// azure_budget.summary(value)
func azureBudgetSummary(value *Map) string { panic(RuntimeError("not ported")) }

// efficiency_report.dashboard_page(data)
func efficiencyReportDashboardPage(data string) string { panic(RuntimeError("not ported")) }

// lifecycle_page.page()
func lifecyclePagePage() string { panic(RuntimeError("not ported")) }

// tests_page.page()
func testsPagePage() string { panic(RuntimeError("not ported")) }

// lifecycle_model.REVIEW_ESCALATION
const lifecycleModelReviewEscalation = 3

// lifecycle_model.stamp(value): epoch seconds of an optional timestamp, or
// nil when unset; ValueError for an invalid one.
func lifecycleModelStamp(value any) any { panic(RuntimeError("not ported")) }

// events.JOURNAL and events.DEFAULT_CONSUMER
const (
	eventsJournal         = "events_journal.json"
	eventsDefaultConsumer = "supervisor"
)

// events.empty_journal()
func eventsEmptyJournal() *Map {
	return NewMap("events", []any{}, "consumers", NewMap(), "legacy_seen", []any{})
}

// lifecycle_model.review_rounds(events, reviewer_pattern)
func lifecycleModelReviewRounds(events []any, reviewerPattern *regexp.Regexp) int {
	panic(RuntimeError("not ported"))
}

// lifecycle_model.weekly_reviews(rows, now)
func lifecycleModelWeeklyReviews(rows []any, now int) *Map { panic(RuntimeError("not ported")) }
