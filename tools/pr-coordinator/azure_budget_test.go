package main

// Azure budget tests from test_coordinator.py (ProjectCLI).

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const readAzureConfig = `
[azure_budget]
subscription = "00000000-0000-0000-0000-000000000001"
monthly_credit_usd = 150
expected_burn_usd_per_day = 10
`

func TestAzureBudgetAdvisesFromCurrentCreditWithoutNetwork(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig(readAzureConfig)
	project := readIdleProject(c, nil)
	os.MkdirAll(c.Data, 0o755)
	fixture := filepath.Join(toolDir(), "fixtures", "azure-budget")
	periods := c.ReadJSON(filepath.Join(fixture, "billing-periods.json")).(*Map)
	cost := c.ReadJSON(filepath.Join(fixture, "cost-query.json")).(*Map)
	now := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)
	responses := []*Map{periods, cost}
	Patch(t, &azureBudgetRequest, func(subscription, endpoint string, body *Map) *Map {
		r := responses[0]
		responses = responses[1:]
		return r
	})
	config := azureBudgetSettingsOf(project)
	if config == nil {
		t.Fatal("no azure settings")
	}
	azureBudgetRefresh(project, config, now)
	value := azureBudgetStatus(project, now)
	if r, _ := AsFloat(value.Get("remaining_usd")); math.Abs(r-95.88) > 1e-7 {
		t.Fatal(JSONCompact(value))
	}
	if value.Get("reset_date") != "2026-12-06" {
		t.Fatal(JSONCompact(value))
	}
	if s, _ := AsFloat(value.Get("use_it_score")); math.Abs(s-95.88/90) > 1e-7 {
		t.Fatal(JSONCompact(value))
	}
	observedAt := float64(now.Unix())
	state := NewMap(
		"hosts_observed_at", observedAt,
		"hosts", NewMap("worker", NewMap("reachable", true)),
		"host_idle", NewMap("worker", NewMap("since", observedAt-3600, "id", "test")),
	)
	Patch(t, &azureBudgetRequest, func(subscription, endpoint string, body *Map) *Map {
		panic(&PyErr{Type: "AssertionError", Msg: "not offline"})
	})
	message := eventsIdleHosts(state, project, observedAt)[0].Message
	if !strings.Contains(message, "$95.88") || !strings.Contains(message, "prefer Spot") {
		t.Fatal(message)
	}
	func() {
		old := P
		P = project
		defer func() { P = old }()
		Patch(t, &azureBudgetNow, func() time.Time { return now })
		if page := dashboardPage(); !strings.Contains(page, "estimated $95.88 credit left") {
			t.Fatal("dashboard lacks the Azure estimate")
		}
	}()
	if azureBudgetSuggestion(project, now.Add(48*time.Hour)) != "" {
		t.Fatal("suggestion after the snapshot went stale")
	}
	if azureBudgetSuggestion(project, now.Add(-24*time.Hour)) != "" {
		t.Fatal("suggestion before the snapshot was fetched")
	}
}

func TestAzureBudgetFailedRefreshKeepsCacheAndDefaultIsOffline(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig(readAzureConfig)
	os.MkdirAll(c.Data, 0o755)
	now := time.Now().UTC()
	cache := c.DataPath("azure-budget.json")
	original := JSONCompact(NewMap(
		"subscription", "00000000-0000-0000-0000-000000000001",
		"monthly_credit_usd", 150,
		"remaining_usd", 100,
		"reset_date", now.AddDate(0, 0, 4).Format("2006-01-02"),
		"fetched_at", IsoFormat(now),
	))
	c.WriteFile(cache, original)
	marker := filepath.Join(c.Root, "azure-called")
	c.WriteExecutable(filepath.Join(c.Root, "az"), "#!/bin/sh\ntouch azure-called\nexit 1\n")
	c.SetEnv("PATH", c.Root+string(os.PathListSeparator)+c.Getenv("PATH"))
	value := Must(c.Command("azure-budget", "--json").Stdout).(*Map)
	if !PyEqual(value.Get("remaining_usd"), 100) {
		t.Fatal(JSONCompact(value))
	}
	if Exists(marker) {
		t.Fatal("az was called without --refresh")
	}
	failed := c.Try("azure-budget", "--refresh")
	if failed.Code != 1 {
		t.Fatalf("%+v", failed)
	}
	if !Exists(marker) {
		t.Fatal("az was not called")
	}
	if c.ReadFile(cache) != original {
		t.Fatal("cache changed")
	}
}
