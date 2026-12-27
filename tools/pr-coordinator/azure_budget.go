package prcoord

// Advisory estimate for subscriptions with a fixed monthly Azure credit.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"slices"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func init() { registerCommand("azure-budget", azureBudgetMain) }

// azureBudgetCache is DATA/azure-budget.json.
type azureBudgetCache struct {
	Subscription     string   `json:"subscription"`
	MonthlyCreditUSD float64  `json:"monthly_credit_usd"`
	RemainingUSD     *float64 `json:"remaining_usd"`
	ResetDate        string   `json:"reset_date"`
	FetchedAt        string   `json:"fetched_at"`
}

// azureBudgetValue is the advisory (status "disabled", "missing", "stale",
// "unavailable" or "estimated", with the estimate's fields).
type azureBudgetValue struct {
	Status       string   `json:"status"`
	RemainingUSD *float64 `json:"remaining_usd,omitempty"`
	ResetDate    string   `json:"reset_date,omitempty"`
	DaysToReset  int      `json:"days_to_reset,omitempty"`
	FetchedAt    string   `json:"fetched_at,omitempty"`
	UseItScore   float64  `json:"use_it_score,omitempty"`
}

func azureBudgetPath(project *Project) string {
	return filepath.Join(project.Data, "azure-budget.json")
}

// azureBudgetRequest calls an Azure management endpoint (a POST when body
// is not nil) and returns its JSON (replaced in tests).
var azureBudgetRequest = func(ctx context.Context, subscription, endpoint string, body any) ([]byte, error) {
	args := []string{
		"az", "rest",
		"--url", fmt.Sprintf("https://management.azure.com/subscriptions/%s/providers/%s", subscription, endpoint),
		"--subscription", subscription, "--output", "json", "--only-show-errors",
	}
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		args = append(args, "--method", "post", "--body", string(raw))
	}
	r, err := runCapture(ctx, args, 30*time.Second)
	if err == nil {
		err = checkExit(r)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errAzureRequest, err)
	}
	return []byte(r.Stdout), nil
}

// errAzureRequest marks a failed az call.
var errAzureRequest = errors.New("Azure request failed")

func azureDate(s string) (time.Time, error) { return time.Parse(time.DateOnly, s) }

func utcDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// azureBudgetRefresh queries the current billing period's cost and caches
// the remaining credit.
func azureBudgetRefresh(ctx context.Context, project *Project, now time.Time) error {
	a := project.Cfg.AzureBudget
	if a.Subscription == "" {
		return errors.New("configure [azure_budget] before refreshing")
	}
	subscription, err := a.SubscriptionID()
	if err != nil {
		return err
	}
	raw, err := azureBudgetRequest(ctx, subscription, "Microsoft.Billing/billingPeriods?api-version=2018-03-01-preview&$top=2", nil)
	if err != nil {
		return err
	}
	var periods struct {
		Value []struct {
			Properties struct {
				Start string `json:"billingPeriodStartDate"`
				End   string `json:"billingPeriodEndDate"`
			} `json:"properties"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &periods); err != nil {
		return fmt.Errorf("billing periods: %w", err)
	}
	var start, end time.Time
	found := false
	today := utcDay(now)
	for _, p := range periods.Value {
		if start, err = azureDate(p.Properties.Start); err == nil {
			end, err = azureDate(p.Properties.End)
		}
		if err != nil {
			return fmt.Errorf("billing periods: %w", err)
		}
		if !start.After(today) && !today.After(end) {
			found = true
			break
		}
	}
	if !found {
		return errors.New("Azure did not report a billing period covering today")
	}
	query := map[string]any{
		"type": "ActualCost", "timeframe": "Custom",
		"timePeriod": map[string]string{"from": IsoFormat(start), "to": IsoFormat(now)},
		"dataset": map[string]any{
			"granularity": "None",
			"aggregation": map[string]any{"totalCost": map[string]string{"name": "PreTaxCost", "function": "Sum"}},
		},
	}
	if raw, err = azureBudgetRequest(ctx, subscription, "Microsoft.CostManagement/query?api-version=2023-03-01", query); err != nil {
		return err
	}
	var result struct {
		Properties struct {
			Columns []struct{ Name string } `json:"columns"`
			Rows    [][]json.RawMessage     `json:"rows"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("cost query: %w", err)
	}
	column := func(name string) int {
		return slices.IndexFunc(result.Properties.Columns, func(c struct{ Name string }) bool { return c.Name == name })
	}
	currencyAt, costAt := column("Currency"), column("PreTaxCost")
	rows := result.Properties.Rows
	var currency string
	var cost float64
	if currencyAt < 0 || costAt < 0 || len(rows) != 1 || max(currencyAt, costAt) >= len(rows[0]) ||
		json.Unmarshal(rows[0][currencyAt], &currency) != nil || currency != "USD" {
		return errors.New("Azure did not report one current-period USD cost total")
	}
	if json.Unmarshal(rows[0][costAt], &cost) != nil || math.IsInf(cost, 0) || math.IsNaN(cost) {
		return errors.New("Azure returned an invalid period cost")
	}
	// The billing period end is inclusive.
	remaining := roundTo(min(max(a.MonthlyCreditUSD-cost, 0), a.MonthlyCreditUSD), 2)
	return state.WriteJSON(azureBudgetPath(project), azureBudgetCache{
		Subscription: subscription, MonthlyCreditUSD: a.MonthlyCreditUSD, RemainingUSD: &remaining,
		ResetDate: end.AddDate(0, 0, 1).Format(time.DateOnly), FetchedAt: IsoFormat(now),
	})
}

// azureBudgetStatus is the advisory from the cached snapshot at now.
func azureBudgetStatus(project *Project, now time.Time) azureBudgetValue {
	val, _ := azureBudgetStatusWithExpiry(project, now)
	return val
}

func azureBudgetStatusWithExpiry(project *Project, now time.Time) (azureBudgetValue, time.Time) {
	if project == nil || project.Cfg == nil || project.Cfg.AzureBudget.Subscription == "" {
		return azureBudgetValue{Status: "disabled"}, time.Time{}
	}
	var s azureBudgetCache
	err := state.ReadJSON(azureBudgetPath(project), &s)
	return azureBudgetStatusFromCache(project, &s, err, now)
}

// azureBudgetStatusFromCache computes the advisory from an already-read
// azure-budget cache struct and returns any sub-day expiry boundary (after
// which now.After(validUntil) requires re-evaluation).
func azureBudgetStatusFromCache(project *Project, s *azureBudgetCache, readErr error, now time.Time) (azureBudgetValue, time.Time) {
	if project == nil || project.Cfg == nil {
		return azureBudgetValue{Status: "disabled"}, time.Time{}
	}
	a := project.Cfg.AzureBudget
	if a.Subscription == "" {
		return azureBudgetValue{Status: "disabled"}, time.Time{}
	}
	subscription, err := a.SubscriptionID()
	if err != nil {
		return azureBudgetValue{Status: "unavailable"}, time.Time{}
	}
	if readErr != nil {
		if errors.Is(readErr, fs.ErrNotExist) {
			return azureBudgetValue{Status: "missing"}, time.Time{}
		}
		return azureBudgetValue{Status: "unavailable"}, time.Time{}
	}
	if s == nil || s.Subscription != subscription || s.MonthlyCreditUSD != a.MonthlyCreditUSD {
		return azureBudgetValue{Status: "missing"}, time.Time{}
	}
	fetched, naive, ok := ParseISO(s.FetchedAt)
	reset, err := azureDate(s.ResetDate)
	if !ok || naive || err != nil {
		return azureBudgetValue{Status: "unavailable"}, time.Time{}
	}
	days := int(reset.Sub(utcDay(now)).Hours() / 24)
	if s.RemainingUSD == nil || *s.RemainingUSD < 0 || *s.RemainingUSD > a.MonthlyCreditUSD {
		return azureBudgetValue{Status: "missing"}, time.Time{}
	}
	age := now.Sub(fetched)
	if age < 0 {
		if days > 0 {
			return azureBudgetValue{Status: "stale"}, fetched.Add(-time.Nanosecond)
		}
		return azureBudgetValue{Status: "stale"}, time.Time{}
	}
	if age > 24*time.Hour || days <= 0 {
		return azureBudgetValue{Status: "stale"}, time.Time{}
	}
	return azureBudgetValue{
		Status: "estimated", RemainingUSD: s.RemainingUSD, ResetDate: s.ResetDate, DaysToReset: days,
		FetchedAt: s.FetchedAt, UseItScore: *s.RemainingUSD / float64(days) / a.ExpectedBurnUSDPerDay,
	}, fetched.Add(24 * time.Hour)
}

// summary is the advisory as one line.
func (v azureBudgetValue) summary() string {
	if v.Status != "estimated" {
		return "Azure credit estimate: " + v.Status
	}
	unit := "days"
	if v.DaysToReset == 1 {
		unit = "day"
	}
	return fmt.Sprintf("Azure: estimated $%s credit left, resets in %d %s (use-it score %s×)",
		groupedDecimal(*v.RemainingUSD, 2), v.DaysToReset, unit, FormatFloat(v.UseItScore, 2))
}

// azureBudgetSuggestion suggests using credit that would otherwise lapse.
func azureBudgetSuggestion(project *Project, now time.Time) string {
	if v := azureBudgetStatus(project, now); v.Status == "estimated" && v.UseItScore >= 1 {
		return v.summary() + " — consider approved short cloud work (prefer Spot; verify cleanup)."
	}
	return ""
}

func azureBudgetMain(args []string) int {
	cl := newCommandLine("azure-budget", "", "Advisory estimate for subscriptions with a fixed monthly Azure credit.")
	refresh := cl.Bool("refresh", false, "query Azure Billing and Cost Management for the configured subscription")
	asJSON := cl.Bool("json", false, "output the cached advisory as JSON")
	if _, err := cl.Parse(args); err != nil {
		return cl.Fail(err)
	}
	now := app.Clock.Now().UTC()
	if *refresh {
		ctx, stop := signalContext()
		defer stop()
		if err := azureBudgetRefresh(ctx, P, now); err != nil {
			if ctx.Err() != nil {
				return 130
			}
			if errors.Is(err, errAzureRequest) {
				fmt.Fprintln(app.Stderr, "azure-budget: Azure request failed; check az login, billing access and offer support; cache unchanged")
			} else {
				fmt.Fprintf(app.Stderr, "azure-budget: refresh failed; cache unchanged: %v\n", err)
			}
			return 1
		}
	}
	value := azureBudgetStatus(P, now)
	if *asJSON {
		raw, _ := json.Marshal(value)
		fmt.Fprintln(app.Stdout, string(raw))
	} else {
		fmt.Fprintln(app.Stdout, value.summary())
	}
	return 0
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("azure-budget.json")
