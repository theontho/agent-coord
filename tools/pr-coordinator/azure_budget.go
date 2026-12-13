package main

// Advisory estimate for subscriptions with a fixed monthly Azure credit.

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// azureBudgetSettings is the validated [azure_budget] table. Amounts keep
// their TOML type (int or float) so cached JSON is written as Python wrote it.
type azureBudgetSettings struct {
	Subscription string
	Grant, Burn  any
}

// azureBudgetUUID is str(UUID(value)).
func azureBudgetUUID(value any) (string, bool) {
	s, ok := value.(string)
	if !ok {
		return "", false
	}
	s = strings.ReplaceAll(strings.ReplaceAll(s, "urn:", ""), "uuid:", "")
	s = strings.ReplaceAll(strings.Trim(s, "{}"), "-", "")
	if len(s) != 32 {
		return "", false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return "", false
		}
	}
	h := strings.ToLower(s)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], true
}

// azureBudgetSettingsOf returns nil when the table has no subscription.
func azureBudgetSettingsOf(project *Project) *azureBudgetSettings {
	if v, ok := project.Settings.Lookup("azure_budget"); ok {
		if _, isMap := v.(*Map); !isMap {
			panic(ValueError("azure_budget must be a TOML table"))
		}
	}
	subscription := project.Get("azure_budget", "subscription", nil)
	if subscription == nil {
		return nil
	}
	sub, ok := azureBudgetUUID(subscription)
	if !ok {
		panic(ValueError("azure_budget.subscription must be an Azure subscription UUID"))
	}
	var amounts []any
	for _, key := range []string{"monthly_credit_usd", "expected_burn_usd_per_day"} {
		value := project.Get("azure_budget", key, nil)
		f, isNum := AsFloat(value)
		if _, isBool := value.(bool); isBool || !isNum || math.IsInf(f, 0) || math.IsNaN(f) || f < 0.01 {
			panic(ValueError(fmt.Sprintf("azure_budget.%s must be at least $0.01", key)))
		}
		amounts = append(amounts, value)
	}
	return &azureBudgetSettings{sub, amounts[0], amounts[1]}
}

// azureBudgetRequest is azure_request (patched by tests).
var azureBudgetRequest = azureBudgetRequestImpl

func azureBudgetRequestImpl(subscription, endpoint string, body *Map) *Map {
	args := []string{
		"az", "rest",
		"--url", fmt.Sprintf("https://management.azure.com/subscriptions/%s/providers/%s", subscription, endpoint),
		"--subscription", subscription,
		"--output", "json",
		"--only-show-errors",
	}
	if body != nil {
		args = append(args, "--method", "post", "--body", JSONCompact(body))
	}
	response := Run(args, RunOpts{Check: true, DevNull: true, Capture: true, Timeout: 30})
	result, err := JSONLoadsString(response.Stdout)
	if err != nil {
		panic(err)
	}
	m, ok := result.(*Map)
	if !ok {
		panic(ValueError("Azure did not return a JSON object"))
	}
	return m
}

// azureBudgetDate is date.fromisoformat.
func azureBudgetDate(value any) time.Time {
	s, ok := value.(string)
	if !ok {
		panic(TypeError("fromisoformat: argument must be str"))
	}
	for _, layout := range []string{"2006-01-02", "20060102"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	panic(ValueError("Invalid isoformat string: " + strconv.Quote(s)))
}

func azureBudgetDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// azNumLess is a < b for JSON numbers.
func azNumLess(a, b any) bool {
	fa, _ := AsFloat(a)
	fb, _ := AsFloat(b)
	return fa < fb
}

// azSub is a - b keeping int when both are ints.
func azSub(a, b any) any {
	if IsInt(a) && IsInt(b) {
		ia, _ := AsInt(a)
		ib, _ := AsInt(b)
		return ia - ib
	}
	fa, _ := AsFloat(a)
	fb, _ := AsFloat(b)
	return fa - fb
}

func azureBudgetRefresh(project *Project, config *azureBudgetSettings, now time.Time) {
	subscription, grant := config.Subscription, config.Grant
	periods := azureBudgetRequest(subscription, "Microsoft.Billing/billingPeriods?api-version=2018-03-01-preview&$top=2", nil)
	var start, end time.Time
	found := false
	today := azureBudgetDay(now)
	for _, item := range IdxList(periods, "value") {
		props := Idx(item, "properties")
		start = azureBudgetDate(Idx(props, "billingPeriodStartDate"))
		end = azureBudgetDate(Idx(props, "billingPeriodEndDate"))
		if !start.After(today) && !today.After(end) {
			found = true
			break
		}
	}
	if !found {
		panic(ValueError("Azure did not report a billing period covering today"))
	}
	result := IdxMap(azureBudgetRequest(subscription, "Microsoft.CostManagement/query?api-version=2023-03-01", NewMap(
		"type", "ActualCost",
		"timeframe", "Custom",
		"timePeriod", NewMap("from", IsoFormat(start), "to", IsoFormat(now)),
		"dataset", NewMap(
			"granularity", "None",
			"aggregation", NewMap("totalCost", NewMap("name", "PreTaxCost", "function", "Sum")),
		),
	)), "properties")
	var columns []any
	for _, column := range IdxList(result, "columns") {
		columns = append(columns, Idx(column, "name"))
	}
	index := func(name string) int {
		for i, c := range columns {
			if c == name {
				return i
			}
		}
		panic(ValueError(strconv.Quote(name) + " is not in list"))
	}
	rows := IdxList(result, "rows")
	if len(rows) != 1 || Idx(rows[0], index("Currency")) != "USD" {
		panic(ValueError("Azure did not report one current-period USD cost total"))
	}
	cost := Idx(rows[0], index("PreTaxCost"))
	if f, ok := AsFloat(cost); !IsNumber(cost) || !ok || math.IsInf(f, 0) || math.IsNaN(f) {
		panic(ValueError("Azure returned an invalid period cost"))
	}
	// The billing period end is inclusive.
	var remaining any = azSub(grant, cost)
	if !azNumLess(0, remaining) {
		remaining = 0
	}
	if !azNumLess(remaining, grant) {
		remaining = grant
	}
	if f, isFloat := remaining.(float64); isFloat {
		remaining = roundTo(f, 2)
	}
	snapshot := NewMap(
		"subscription", subscription,
		"monthly_credit_usd", grant,
		"remaining_usd", remaining,
		"reset_date", end.AddDate(0, 0, 1).Format("2006-01-02"),
		"fetched_at", IsoFormat(now),
	)
	Save(filepath.Join(project.Data, "azure-budget.json"), snapshot)
}

// azureBudgetNow is datetime.now(UTC) (patched by tests).
var azureBudgetNow = func() time.Time { return app.Clock.Now().UTC() }

// azureBudgetStatus is status(project, now=now); a zero now means the
// current time.
func azureBudgetStatus(project *Project, now time.Time) *Map {
	if now.IsZero() {
		now = azureBudgetNow()
	}
	var out *Map
	var remaining any
	var days int
	var snapshot *Map
	var burn any
	err := Try(func() {
		config := azureBudgetSettingsOf(project)
		if config == nil {
			out = NewMap("status", "disabled")
			return
		}
		burn = config.Burn
		loaded := Load(filepath.Join(project.Data, "azure-budget.json"), NewMap())
		s, ok := loaded.(*Map)
		if !ok {
			panic(&PyErr{Type: "AttributeError", Msg: "'" + typeName(loaded) + "' object has no attribute 'get'"})
		}
		snapshot = s
		if !JSONEqual(s.Get("subscription"), config.Subscription) || !JSONEqual(s.Get("monthly_credit_usd"), config.Grant) {
			out = NewMap("status", "missing")
			return
		}
		fetched, isStr := Idx(s, "fetched_at").(string)
		if !isStr {
			panic(TypeError("fromisoformat: argument must be str"))
		}
		t, naive, ok := ParseISO(fetched)
		if !ok {
			panic(ValueError("Invalid isoformat string: " + strconv.Quote(fetched)))
		}
		if naive {
			panic(TypeError("can't subtract offset-naive and offset-aware datetimes"))
		}
		age := now.Sub(t)
		days = int(azureBudgetDate(Idx(s, "reset_date")).Sub(azureBudgetDay(now)).Hours() / 24)
		remaining = Idx(s, "remaining_usd")
		if !IsNumber(remaining) || azNumLess(remaining, 0) || azNumLess(config.Grant, remaining) {
			out = NewMap("status", "missing")
			return
		}
		if age < 0 || age > 24*time.Hour || days <= 0 {
			out = NewMap("status", "stale")
		}
	}, "AttributeError", "KeyError", "TypeError", "ValueError")
	if err != nil {
		return NewMap("status", "unavailable")
	}
	if out != nil {
		return out
	}
	r, _ := AsFloat(remaining)
	b, _ := AsFloat(burn)
	return NewMap(
		"status", "estimated",
		"remaining_usd", remaining,
		"reset_date", snapshot.Get("reset_date"),
		"days_to_reset", days,
		"fetched_at", snapshot.Get("fetched_at"),
		"use_it_score", r/float64(days)/b,
	)
}

// azureBudgetMoney is f"{x:,.2f}".
func azureBudgetMoney(v any) string {
	f, _ := AsFloat(v)
	s := FormatFloat(f, 2)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	whole, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	out := b.String() + "." + frac
	if neg {
		out = "-" + out
	}
	return out
}

func azureBudgetSummary(value *Map) string {
	if Idx(value, "status") != "estimated" {
		return "Azure credit estimate: " + Str(Idx(value, "status"))
	}
	days := Idx(value, "days_to_reset")
	unit := "days"
	if JSONEqual(days, 1) {
		unit = "day"
	}
	score, _ := AsFloat(Idx(value, "use_it_score"))
	return fmt.Sprintf("Azure: estimated $%s credit left, resets in %s %s (use-it score %s×)",
		azureBudgetMoney(Idx(value, "remaining_usd")), Str(days), unit, FormatFloat(score, 2))
}

func azureBudgetSuggestion(project *Project, now time.Time) string {
	value := azureBudgetStatus(project, now)
	if value.Get("status") == "estimated" {
		if score, _ := AsFloat(value.Get("use_it_score")); score >= 1 {
			return azureBudgetSummary(value) + " — consider approved short cloud work (prefer Spot; verify cleanup)."
		}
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
	now := azureBudgetNow()
	if *refresh {
		var code int
		err := Try(func() {
			config := azureBudgetSettingsOf(P)
			if config == nil {
				panic(ValueError("configure [azure_budget] before refreshing"))
			}
			azureBudgetRefresh(P, config, now)
		}, "CalledProcessError", "TimeoutExpired", "OSError", "KeyError", "IndexError", "TypeError", "ValueError")
		if err != nil {
			if err.IsA("CalledProcessError") || err.IsA("TimeoutExpired") {
				fmt.Fprintln(app.Stderr, "azure-budget: Azure request failed; check az login, billing access and offer support; cache unchanged")
			} else {
				fmt.Fprintf(app.Stderr, "azure-budget: refresh failed; cache unchanged: %s\n", err.Msg)
			}
			code = 1
		}
		if code != 0 {
			return code
		}
	}
	value := azureBudgetStatus(P, now)
	if *asJSON {
		fmt.Fprintln(app.Stdout, JSONCompact(value))
	} else {
		fmt.Fprintln(app.Stdout, azureBudgetSummary(value))
	}
	return 0
}

func init() { registerCommand("azure-budget", azureBudgetMain) }

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("azure-budget.json")
