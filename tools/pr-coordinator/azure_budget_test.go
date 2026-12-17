package prcoord

// Azure budget tests from test_coordinator.py (ProjectCLI).

import (
	"context"
	"encoding/json"
	"fmt"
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
	now := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)
	responses := []string{"billing-periods.json", "cost-query.json"}
	Patch(t, &azureBudgetRequest, func(_ context.Context, subscription, endpoint string, body any) ([]byte, error) {
		name := responses[0]
		responses = responses[1:]
		return os.ReadFile(filepath.Join(fixture, name))
	})
	if err := azureBudgetRefresh(context.Background(), project, now); err != nil {
		t.Fatal(err)
	}
	value := azureBudgetStatus(project, now)
	if value.Status != "estimated" || math.Abs(*value.RemainingUSD-95.88) > 1e-7 || value.ResetDate != "2026-12-06" ||
		math.Abs(value.UseItScore-95.88/90) > 1e-7 {
		t.Fatalf("%+v", value)
	}
	observedAt := float64(now.Unix())
	state := parseState(t, fmt.Sprintf(`{"hosts_observed_at": %v, "hosts": {"worker": {"reachable": true}},
		"host_idle": {"worker": {"since": %v, "id": "test"}}}`, observedAt, observedAt-3600))
	Patch(t, &azureBudgetRequest, func(context.Context, string, string, any) ([]byte, error) {
		t.Fatal("not offline")
		return nil, nil
	})
	message := eventsIdleHosts(state, project, observedAt)[0].Message
	if !strings.Contains(message, "$95.88") || !strings.Contains(message, "prefer Spot") {
		t.Fatal(message)
	}
	func() {
		old := P
		P = project
		defer func() { P = old }()
		a := *app
		a.Clock = NewFakeClock(now)
		Patch(t, &app, &a)
		if page, err := dashboardMainPage(); err != nil || !strings.Contains(page, "estimated $95.88 credit left") {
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
	now := c.Clock.Now().UTC()
	cache := c.DataPath("azure-budget.json")
	remaining := 100.0
	raw, _ := json.Marshal(azureBudgetCache{
		Subscription: "00000000-0000-0000-0000-000000000001", MonthlyCreditUSD: 150, RemainingUSD: &remaining,
		ResetDate: now.AddDate(0, 0, 4).Format(time.DateOnly), FetchedAt: IsoFormat(now),
	})
	original := string(raw)
	c.WriteFile(cache, original)
	c.Handle("az", Reply("", 1))
	azCalled := func() bool { return len(c.Runner.CallsTo("az")) > 0 }
	var value azureBudgetValue
	if err := json.Unmarshal([]byte(c.Command("azure-budget", "--json").Stdout), &value); err != nil || value.Status != "estimated" || *value.RemainingUSD != 100 {
		t.Fatalf("%+v %v", value, err)
	}
	if azCalled() {
		t.Fatal("az was called without --refresh")
	}
	failed := c.Invoke("azure-budget", "--refresh")
	if failed.Code != 1 {
		t.Fatalf("%+v", failed)
	}
	if !azCalled() {
		t.Fatal("az was not called")
	}
	if c.ReadFile(cache) != original {
		t.Fatal("cache changed")
	}
}
