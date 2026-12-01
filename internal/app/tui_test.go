package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

func TestPercentileFloatInterpolatesAndClamps(t *testing.T) {
	values := []float64{0, 10, 20}
	for _, test := range []struct {
		name string
		p    float64
		want float64
	}{
		{name: "below range", p: -1, want: 0},
		{name: "first quartile", p: .25, want: 5},
		{name: "third quartile", p: .75, want: 15},
		{name: "above range", p: 2, want: 20},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := percentileFloat(values, test.p); got != test.want {
				t.Fatalf("percentileFloat(%v) = %v, want %v", test.p, got, test.want)
			}
		})
	}
	if got := percentileFloat(nil, .5); got != 0 {
		t.Fatalf("empty percentileFloat = %v, want 0", got)
	}
}

func TestRobustBoundsUsesInterpolatedP10AndP90(t *testing.T) {
	values := map[string]float64{
		"a": 0,
		"b": 10,
		"c": 20,
		"d": 30,
		"e": 40,
	}
	low, high := robustBounds(values)
	if low != 4 || high != 36 {
		t.Fatalf("robustBounds = (%v, %v), want (4, 36)", low, high)
	}
}

func TestDisplayContrastScorePreservesBoundsAndOrder(t *testing.T) {
	inputs := []float64{0, .01, .25, .64, 1}
	previous := -1.0
	for _, input := range inputs {
		got := displayContrastScore(input)
		if got < 0 || got > 1 {
			t.Fatalf("displayContrastScore(%v) = %v, outside [0,1]", input, got)
		}
		if got <= previous {
			t.Fatalf("displayContrastScore is not strictly ordered at %v: %v <= %v", input, got, previous)
		}
		previous = got
	}
	if got := displayContrastScore(-1); got != 0 {
		t.Fatalf("negative contrast score = %v, want 0", got)
	}
	if got := displayContrastScore(2); got != 1 {
		t.Fatalf("oversized contrast score = %v, want 1", got)
	}
}

func TestComputeScoresSevenProviderPriceDistribution(t *testing.T) {
	providers := []string{"cheapest", "cluster-1", "cluster-2", "cluster-3", "cluster-4", "cluster-5", "outlier"}
	prices := []float64{1, 2, 2.1, 2.2, 2.3, 2.4, 100}
	endpoints := make(map[string]endpointMeta, len(providers))
	for i, provider := range providers {
		endpoints[provider] = endpointMeta{
			Tag:     provider,
			Pricing: endpointPricing{Prompt: decimal(prices[i])},
		}
	}

	scores := computeScores(providers, endpoints, nil, newPredictionRate(float64(predictionWorkloadSteps[defaultPredictionWorkloadStep])))
	if got := scores["cheapest"].prompt; got != 1 {
		t.Fatalf("cheapest score = %v, want endpoint 1", got)
	}
	if got := scores["outlier"].prompt; got != 0 {
		t.Fatalf("outlier score = %v, want endpoint 0", got)
	}
	for _, provider := range providers[1 : len(providers)-1] {
		if got := scores[provider].prompt; got <= 0 {
			t.Fatalf("clustered provider %q has worst score %v", provider, got)
		}
	}
}

// The $Mon column is scored like the price columns: the cheapest provider's
// projected month reads green, the priciest red, and a provider whose catalog
// entry cannot price the workload stays unscored rather than free.
func TestComputeScoresMonthGradientFollowsMonthlyBill(t *testing.T) {
	providers := []string{"cheap", "pricey", "unpriced"}
	endpoints := map[string]endpointMeta{
		"cheap":    {Tag: "cheap", Pricing: endpointPricing{Prompt: decimal(1), Completion: decimal(2)}},
		"pricey":   {Tag: "pricey", Pricing: endpointPricing{Prompt: decimal(4), Completion: decimal(8)}},
		"unpriced": {Tag: "unpriced", Pricing: endpointPricing{Prompt: decimal(1)}},
	}
	rate := newPredictionRate(float64(predictionWorkloadSteps[defaultPredictionWorkloadStep]))
	scores := computeScores(providers, endpoints, nil, rate)
	if got := scores["cheap"].month; got != 1 {
		t.Fatalf("cheapest monthly bill scored %v, want 1", got)
	}
	if got := scores["pricey"].month; got != 0 {
		t.Fatalf("priciest monthly bill scored %v, want 0", got)
	}
	if got := scores["unpriced"].month; got != noScore {
		t.Fatalf("a provider missing an output price scored %v, want noScore", got)
	}
}

// Catalog performance and this proxy's own traffic are separate populations, so
// the mTp and mLat gradients must be scaled against measured values only.
// Pooling the two used to leave every mTp above the catalog range clamped green
// and every mLat below it clamped green as well.
func TestComputeScoresScalesMeasuredColumnsAgainstMeasuredValues(t *testing.T) {
	providers := []string{"a", "b", "c", "d", "e"}
	endpoints := make(map[string]endpointMeta, len(providers))
	measured := make(map[string]measuredMetrics, len(providers))
	for i, provider := range providers {
		endpoints[provider] = endpointMeta{
			Tag:        provider,
			Throughput: 100 + 10*float64(i),
			Latency:    500 + 100*float64(i),
		}
		// Measured throughput sits above every catalog value and measured
		// latency below every catalog value: the case that flattened both
		// gradients when the bounds were shared.
		measured[provider] = measuredMetrics{
			throughput: 300 + 100*float64(i),
			latency:    100 + 100*float64(i),
		}
	}
	scores := computeScores(providers, endpoints, measured, newPredictionRate(float64(predictionWorkloadSteps[defaultPredictionWorkloadStep])))
	if got := scores["e"].measThroughput; got != 1 {
		t.Fatalf("fastest measured throughput scored %v, want 1", got)
	}
	if got := scores["a"].measThroughput; got != 0 {
		t.Fatalf("slowest measured throughput scored %v, want 0", got)
	}
	if got := scores["a"].measLatency; got != 1 {
		t.Fatalf("lowest measured latency scored %v, want 1", got)
	}
	if got := scores["e"].measLatency; got != 0 {
		t.Fatalf("highest measured latency scored %v, want 0", got)
	}
}

// A fresh 't' result replaces the rolling client P50 in the mTp and mLat cells,
// and the colour must describe the number printed in the cell rather than the
// older sample the table no longer shows.
func TestProviderTableScoresTheMeasuredValueItDisplays(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	defer lipgloss.SetColorProfile(previous)
	const model = "author/model"
	now := time.Now()
	providers := []string{"a", "b", "c", "d", "tested"}
	stats := newStats()
	for i, provider := range providers {
		stats.record(requestRecord{
			Time:             now,
			Model:            model,
			Provider:         provider,
			Status:           200,
			TTFT:             time.Duration(200+100*i) * time.Millisecond,
			Duration:         time.Second,
			CompletionTokens: 100 + 20*i,
		})
	}
	routing := newRoutingState(map[string]providerConfig{model: {Order: providers, UpdatedAt: now}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.model = model
	dashboard.testResults[testResultKey(model, "tested")] = providerTestMsg{
		model: model, provider: "tested", tps: 900, ttft: 50 * time.Millisecond,
		runs: providerTestRounds, testedAt: now,
	}

	data := dashboard.providerTableData(stats.snapshot())
	if got := data.measured["tested"]; got.throughput != 900 || got.latency != 50 {
		t.Fatalf("displayed measurement = %+v, want the fresh test result", got)
	}
	scores := data.scores["tested"]
	if got := scores.measThroughput; got != 1 {
		t.Fatalf("tested throughput scored %v, want 1 against the displayed values", got)
	}
	if got := scores.measLatency; got != 1 {
		t.Fatalf("tested latency scored %v, want 1 against the displayed values", got)
	}
	table := dashboard.renderProviderTableData(data, 160, 100)
	for _, want := range []string{
		lipgloss.NewStyle().Foreground(gradientColor(displayContrastScore(scores.measThroughput))).Render("900"),
		lipgloss.NewStyle().Foreground(gradientColor(displayContrastScore(scores.measLatency))).Render("50"),
	} {
		if !strings.Contains(table, want) {
			t.Fatalf("mTp/mL at cell is not coloured for the value it shows (%q):\n%s", want, table)
		}
	}
}

func TestDisplayMonthSpendPrefersPolledKeySpend(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	snap := statsSnapshot{
		DailyCosts:  map[string]float64{"2026-08-29": 1.9},
		CreditSpend: .7,
		CreditMonth: "2026-08",
	}
	if got := displayMonthSpend(snap, now); got != .7 {
		t.Fatalf("polled key spend = %v, want .7", got)
	}
	snap.CreditSpend = 2.1
	if got := displayMonthSpend(snap, now); got != 2.1 {
		t.Fatalf("polled key spend = %v, want 2.1", got)
	}
	snap.CreditMonth = "2026-07"
	if got := displayMonthSpend(snap, now); got != 1.9 {
		t.Fatalf("stale credit spend = %v, want local spend 1.9", got)
	}
	snap.CreditMonth = "2026-08"
	snap.CreditSpend = 0
	// A poll answers with this month even when the key has spent nothing since
	// the billing reset; that zero is the cap's own figure, not a missing poll.
	if got := displayMonthSpend(snap, now); got != 0 {
		t.Fatalf("polled zero spend = %v, want the polled 0", got)
	}
	// With no poll for this month the proxy's own accounting is the fallback.
	snap.CreditMonth = ""
	if got := displayMonthSpend(snap, now); got != 1.9 {
		t.Fatalf("unpolled key = %v, want local spend 1.9", got)
	}
}

func TestRenderExpensesOmitsLastTurnAndRecentTitle(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	snap := statsSnapshot{DailyCosts: map[string]float64{"2026-08-29": 1.9}}
	got := renderExpenses(snap, now, 40, 100)
	for _, label := range []string{"Last turn", "Recent", "Today", "This month", "Last month"} {
		if strings.Contains(got, label) {
			t.Fatalf("expenses panel still contains %q:\n%s", label, got)
		}
	}
	if strings.Contains(got, "Expenses\n\n\n") {
		t.Fatalf("extra blank line after expenses header:\n%s", got)
	}
}

func TestRenderHistoryPerDayUsesLocalCosts(t *testing.T) {
	now := time.Date(2026, time.March, 31, 12, 0, 0, 0, time.UTC)
	snap := statsSnapshot{
		DailyCosts:  map[string]float64{"2026-03-31": 3, "2026-02-28": 7},
		CreditSpend: 92.8,
		CreditMonth: "2026-03",
	}
	got := renderHistoryPerDay(snap, now, 60)
	if !strings.Contains(got, "This m $3") {
		t.Fatalf("history used account-wide credit spend:\n%s", got)
	}
	if !strings.Contains(got, "Last m $7") {
		t.Fatalf("last month spend crossed month boundary:\n%s", got)
	}
}

func TestRenderHistoryPerDayShowsRecentPersistedDays(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	snap := statsSnapshot{
		DailyCosts: map[string]float64{
			"2026-08-29": 1.9,
			"2026-08-30": 23.0,
			"2026-07-15": 5.0,
		},
		DailyTokens: map[string]int64{
			"2026-08-29": 250_000,
			"2026-08-30": 1_250_000,
			"2026-07-15": 500_000,
		},
	}
	got := renderHistoryPerDay(snap, now, 60)
	for _, want := range []string{
		"History",
		"Month  Cost   Tokens Med/day Med tok",
		"This m $25    2m     $13     1m",
		"Last m $5     0m     $5      0m",
		"Aug 30 $23.00 1m",
		"Jul 15 $5.00  0m",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "History per day") {
		t.Fatalf("history title was not renamed:\n%s", got)
	}
}

// Token counts stay in millions until a thousand of them would be printed, at
// which point billions read better than "1478m", and are always rounded to a
// whole number of the chosen unit.
func TestFormatDailyTokensSwitchesToBillions(t *testing.T) {
	for _, test := range []struct {
		tokens int64
		want   string
	}{
		{0, ""},
		{250_000, "0m"},
		{999_000_000, "999m"},
		{999_994_999, "1b"},
		{1_478_160_000, "1b"},
	} {
		if got := formatDailyTokens(test.tokens); got != test.want {
			t.Fatalf("formatDailyTokens(%d) = %q, want %q", test.tokens, got, test.want)
		}
	}
}

func TestRenderHistoryPerDayCapsAtSevenDays(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	days := make(map[string]float64)
	for i := 0; i < 10; i++ {
		day := now.AddDate(0, 0, -i).Format(time.DateOnly)
		days[day] = float64(i)
	}
	snap := statsSnapshot{DailyCosts: days}
	got := renderHistoryPerDay(snap, now, 60)
	// Seven day rows plus the populated current-month summary, which now carries
	// two figures (the month total and its median day); the missing previous month
	// stays blank and the 8th-oldest day must be absent.
	if strings.Count(got, "$") != 2+7 {
		t.Fatalf("expected 7 day rows, got:\n%s", got)
	}
	for _, want := range []string{
		now.Format("Jan 02"),
		now.AddDate(0, 0, -6).Format("Jan 02"),
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing day %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, now.AddDate(0, 0, -7).Format("Jan 02")) {
		t.Fatalf("8th-oldest day should be capped away:\n%s", got)
	}
}

func TestRenderExpensesOmitsDailyHistory(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	snap := statsSnapshot{DailyCosts: map[string]float64{"2026-08-29": 1.9}}
	got := renderExpenses(snap, now, 40, 100)
	if strings.Contains(got, "Aug 29") {
		t.Fatalf("expenses panel still contains daily history:\n%s", got)
	}
}

func TestRenderExpensesIncludesRecentSpendTable(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	snap := statsSnapshot{
		Records: []requestRecord{
			{Time: now, Model: "moonshotai/kimi-k3", Provider: "fireworks", Cost: 1.1000},
			{Time: now.Add(-5 * time.Minute), Model: "openai/gpt-4o", Provider: "openai", Cost: 1.0500},
			{Time: now.Add(-2 * time.Minute), Model: "aggregate/model", Provider: "many-small", Cost: 0.6000},
			{Time: now.Add(-3 * time.Minute), Model: "aggregate/model", Provider: "many-small", Cost: 0.6000},
			{Time: now.Add(-3 * time.Minute), Model: "cheap/model", Provider: "low-spend", Cost: 0.9999},
			{Time: now.Add(-4 * time.Minute), Model: "dust/model", Provider: "dust-provider", Cost: 0.0040},
			{Time: now.Add(-61 * time.Minute), Model: "moonshotai/kimi-k3", Provider: "fireworks", Cost: 0.9000},
		},
	}
	got := renderExpenses(snap, now, 60, 100)
	if !strings.Contains(got, "Spend windows") || !strings.Contains(got, "8h") {
		t.Fatalf("spend-window title missing:\n%s", got)
	}
	if strings.Contains(got, "Showing 60m spend ≥ $1") {
		t.Fatalf("recent spend filter notice still visible:\n%s", got)
	}
	if strings.Contains(got, "\nBudget") {
		t.Fatalf("separate Budget row is still visible:\n%s", got)
	}
	if strings.Contains(got, "Recent") {
		t.Fatalf("recent section still has a title:\n%s", got)
	}
	if !strings.Contains(got, "moonshotai/kimi-k3") {
		t.Fatalf("missing model line:\n%s", got)
	}
	if !strings.Contains(got, "fireworks") {
		t.Fatalf("missing provider line:\n%s", got)
	}
	if !strings.Contains(got, "openai/gpt-4o") {
		t.Fatalf("missing second model line:\n%s", got)
	}
	if !strings.Contains(got, "$1.1000") {
		t.Fatalf("missing latest spend:\n%s", got)
	}
	if !strings.Contains(got, "$1.0500") {
		t.Fatalf("missing older spend:\n%s", got)
	}
	if !strings.Contains(got, "$2.0000") {
		t.Fatalf("8-hour spend is missing:\n%s", got)
	}
	if strings.Contains(got, "$0.9000") {
		t.Fatalf("older-than-60m cost leaked into table:\n%s", got)
	}
	if !strings.Contains(got, "cheap/model") || !strings.Contains(got, "$0.9999") {
		t.Fatalf("spend above the one-cent floor was filtered out:\n%s", got)
	}
	if strings.Contains(got, "dust/model") || strings.Contains(got, "dust-provider") {
		t.Fatalf("sub-one-cent spend row was not filtered:\n%s", got)
	}
	if !strings.Contains(got, "aggregate/model") || !strings.Contains(got, "many-small") || !strings.Contains(got, "$1.2000") {
		t.Fatalf("aggregated spend above the floor was filtered out:\n%s", got)
	}
	moonshot := strings.Index(got, "moonshotai/kimi-k3")
	aggregate := strings.Index(got, "aggregate/model")
	openai := strings.Index(got, "openai/gpt-4o")
	if !(moonshot < aggregate && aggregate < openai) {
		t.Fatalf("rows are not ordered by 8h spend descending:\n%s", got)
	}
}

func TestRenderExpensesCapsHeightKeepingRecentModels(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	var records []requestRecord
	for i := 0; i < 10; i++ {
		records = append(records, requestRecord{
			Time:     now.Add(-time.Duration(i) * time.Minute),
			Model:    fmt.Sprintf("model-%d", i),
			Provider: "p",
			Cost:     1.01,
		})
	}
	got := renderExpenses(statsSnapshot{Records: records}, now, 60, 8)
	if lipgloss.Height(got) != 8 {
		t.Fatalf("expenses height = %d, want 8:\n%s", lipgloss.Height(got), got)
	}
	if !strings.Contains(got, "Used") || strings.Contains(got, "$0") {
		t.Fatalf("missing budget should stay blank:\n%s", got)
	}
	if !strings.Contains(got, "model-0") {
		t.Fatalf("newest model dropped:\n%s", got)
	}
	if strings.Contains(got, "model-9") {
		t.Fatalf("oldest model should be capped away:\n%s", got)
	}
}

func TestRenderRecentExpensesUsesWindowBufferForEightHours(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	recent := requestRecord{Time: now, Model: "author/model", Provider: "provider", Cost: 1}
	older := requestRecord{Time: now.Add(-2 * time.Hour), Model: "author/model", Provider: "provider", Cost: 2}
	snap := statsSnapshot{
		Records:       []requestRecord{recent},
		WindowRecords: []requestRecord{older, recent},
	}
	got := renderRecentExpenses(snap, 80, now, 100)
	if !strings.Contains(got, "$3.0000") {
		t.Fatalf("8h spend did not use the rolling-window buffer:\n%s", got)
	}
}

func TestRenderRecentExpensesKeepsSpendIdleForAnHour(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	var records []requestRecord
	for i := 0; i < 4; i++ {
		records = append(records, requestRecord{
			Time:     now.Add(-time.Duration(2+i) * time.Hour),
			Model:    "idle/model",
			Provider: "provider",
			Cost:     1,
			Status:   200,
		})
	}
	got := renderRecentExpenses(statsSnapshot{WindowRecords: records}, 80, now, 100)
	if !strings.Contains(got, "idle/model") || !strings.Contains(got, "$4.0000") {
		t.Fatalf("spend older than 60m but inside 8h was filtered out:\n%s", got)
	}
}

func TestCachedExpensesRerendersWhenTheSnapshotChanges(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	stats := newStats()
	stats.now = func() time.Time { return now }
	routing := newRoutingState(nil, time.Hour)
	routing.now = func() time.Time { return now }
	dashboard := newDashboard(config{}, stats, routing)

	stats.record(requestRecord{Time: now, Model: "author/model", Provider: "provider", Status: 200, Cost: 1})
	dashboard.syncModel()
	before := dashboard.cachedExpenses(dashboard.currentSnap(), now, 60, 20)
	if !strings.Contains(before, "$1.0000") {
		t.Fatalf("first snapshot spend missing:\n%s", before)
	}
	stats.record(requestRecord{Time: now, Model: "author/model", Provider: "provider", Status: 200, Cost: 2})
	dashboard.syncModel()
	after := dashboard.cachedExpenses(dashboard.currentSnap(), now, 60, 20)
	if !strings.Contains(after, "$3.0000") {
		t.Fatalf("cached spend survived a new snapshot:\n%s", after)
	}
}

func TestCachedExpensesRerendersOnResize(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	stats := newStats()
	stats.now = func() time.Time { return now }
	routing := newRoutingState(nil, time.Hour)
	routing.now = func() time.Time { return now }
	dashboard := newDashboard(config{}, stats, routing)
	stats.record(requestRecord{Time: now, Model: "author/model", Provider: "provider", Status: 200, Cost: 1})
	dashboard.syncModel()

	narrow := dashboard.cachedExpenses(dashboard.currentSnap(), now, 40, 20)
	wide := dashboard.cachedExpenses(dashboard.currentSnap(), now, 90, 20)
	if narrow == wide {
		t.Fatalf("panel rendered for one width was reused for another:\n%s", wide)
	}
}

func TestExpireTestResultsChecksResultsInsertedAfterTheScan(t *testing.T) {
	now := time.Now()
	stats := newStats()
	stats.now = func() time.Time { return now }
	routing := newRoutingState(nil, time.Hour)
	routing.now = func() time.Time { return now }
	dashboard := newDashboard(config{}, stats, routing)
	stats.record(requestRecord{Time: now.Add(-2 * time.Minute), Model: "author/model", Provider: "recorded", Status: 200})
	insertResult := func(provider string, testedAt time.Time) {
		next, _ := dashboard.Update(providerTestMsg{
			model: "author/model", provider: provider, tps: 10, testedAt: testedAt,
		})
		dashboard = next.(dashboardModel)
	}
	// One scan runs with a result already cached, which is what arms the gate.
	insertResult("probe", now)
	dashboard.syncModel()

	// This probe finished before the recorded request but reports afterwards,
	// so no new snapshot arrives to trigger another scan.
	insertResult("recorded", now.Add(-3*time.Minute))
	dashboard.syncModel()
	if _, ok := dashboard.testResultFor("author/model", "recorded"); ok {
		t.Fatalf("probe result superseded by an earlier record survived the scan")
	}
}

func TestLogRefreshShowsRecordsArrivedSinceTheLastRender(t *testing.T) {
	stats := newStats()
	routing := newRoutingState(nil, time.Hour)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.width, dashboard.height = 120, 40
	dashboard.syncModel()
	dashboard.refreshLog()
	if strings.Contains(dashboard.viewport.View(), "author/model") {
		t.Fatalf("empty log already shows a model:\n%s", dashboard.viewport.View())
	}
	stats.record(requestRecord{Time: time.Now(), Model: "author/model", Provider: "provider", Status: 200, PromptTokens: 12})
	dashboard.syncModel()
	dashboard.refreshLog()
	if !strings.Contains(dashboard.viewport.View(), "author/model") {
		t.Fatalf("record arrived after the previous render never reached the log:\n%s", dashboard.viewport.View())
	}
}

func TestSortSpendGroupsUsesLongestToShortestPriority(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	records := []requestRecord{
		{Time: now.Add(-2 * time.Hour), Model: "model", Provider: "eight-hour", Cost: 9},
		{Time: now.Add(-2 * time.Hour), Model: "model", Provider: "sixty-minute", Cost: 5},
		{Time: now.Add(-30 * time.Minute), Model: "model", Provider: "sixty-minute", Cost: 3},
		{Time: now.Add(-2 * time.Hour), Model: "model", Provider: "ten-minute", Cost: 5},
		{Time: now.Add(-5 * time.Minute), Model: "model", Provider: "ten-minute", Cost: 3},
		{Time: now.Add(-2 * time.Hour), Model: "model", Provider: "one-minute", Cost: 5},
		{Time: now.Add(-5 * time.Minute), Model: "model", Provider: "one-minute", Cost: 2},
		{Time: now, Model: "model", Provider: "one-minute", Cost: 1},
	}
	groups := groupByModelProvider(records)
	sortSpendGroups(groups, now, []time.Duration{8 * time.Hour, time.Hour, 10 * time.Minute, time.Minute})

	want := []string{"eight-hour", "one-minute", "ten-minute", "sixty-minute"}
	if len(groups) != 1 || len(groups[0].providers) != len(want) {
		t.Fatalf("unexpected grouped providers: %#v", groups)
	}
	for i, provider := range groups[0].providers {
		if provider.provider != want[i] {
			t.Fatalf("provider order[%d] = %q, want %q", i, provider.provider, want[i])
		}
	}
}

func TestRenderUsageBarAlternatesQuarterColors(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	defer lipgloss.SetColorProfile(previous)

	for _, width := range []int{20, 40} {
		got := renderUsageBar(0.3, width)
		if lipgloss.Width(got) != width {
			t.Fatalf("usage bar width = %d, want %d: %q", lipgloss.Width(got), width, got)
		}
		quarter := strings.Repeat("░", width/4)
		want := usageQuarterStyle.Render(quarter) + quarter + usageQuarterStyle.Render(quarter) + quarter
		if got != want {
			t.Fatalf("usage bar quarters = %q, want %q", got, want)
		}
	}

	if got := renderUsageBar(0.3, 10); lipgloss.Width(got) != 10 {
		t.Fatalf("narrow usage bar width = %d, want 10: %q", lipgloss.Width(got), got)
	}

	got := renderUsageBar(35, 40)
	if !strings.HasPrefix(got, strings.Repeat("█", 14)) {
		t.Fatalf("usage fill should render at full brightness above quarter shading: %q", got)
	}
}

func TestRenderExpensesCombinesUsageSpendAndBudget(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	snap := statsSnapshot{Budget: 1000, CreditSpend: 3, CreditMonth: "2026-08"}
	got := renderExpenses(snap, now, 40, 8)
	if !strings.Contains(got, "Used $3 / $1000 ") {
		t.Fatalf("combined usage row is missing:\n%s", got)
	}
	if strings.Contains(got, "0.3%") {
		t.Fatalf("numeric usage is still visible:\n%s", got)
	}
	if strings.Contains(got, "\nBudget") {
		t.Fatalf("separate Budget row is still visible:\n%s", got)
	}
	lines := strings.Split(ansi.Strip(got), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "Used ") && (i+1 >= len(lines) || lines[i+1] != "") {
			t.Fatalf("usage row is not followed by a blank line:\n%s", got)
		}
	}
}

func TestRenderHistoryLeavesMissingMonthsBlank(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	got := renderHistoryPerDay(statsSnapshot{}, now, 60)
	if strings.Contains(got, "$0.0000") {
		t.Fatalf("missing month cost rendered as zero:\n%s", got)
	}
}

// The $Mon column and the history month totals show whole dollars, rounding the
// cents up so a spend meant to be planned against is never understated.
func TestFormatWholeDollarsRoundsCentsUp(t *testing.T) {
	for cost, want := range map[float64]string{
		0:     "",
		-1:    "",
		0.4:   "$1",
		76.02: "$77",
		73.04: "$74",
		83.85: "$84",
		190:   "$190",
	} {
		if got := formatWholeDollars(cost); got != want {
			t.Errorf("formatWholeDollars(%v) = %q, want %q", cost, got, want)
		}
	}
}

func TestGroupByModelProviderOrdersByRecency(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	records := []requestRecord{
		{Time: now.Add(-5 * time.Minute), Model: "a/b", Provider: "p2"},
		{Time: now, Model: "a/b", Provider: "p1"},
		{Time: now.Add(-2 * time.Minute), Model: "c/d", Provider: "p3"},
	}
	groups := groupByModelProvider(records)
	if len(groups) != 2 {
		t.Fatalf("groups = %d, want 2", len(groups))
	}
	if groups[0].model != "a/b" || groups[1].model != "c/d" {
		t.Fatalf("model order = %q, %q", groups[0].model, groups[1].model)
	}
	if len(groups[0].providers) != 2 || groups[0].providers[0].provider != "p1" || groups[0].providers[1].provider != "p2" {
		t.Fatalf("provider order = %#v", groups[0].providers)
	}
}

func TestRenderRecentExpensesGroupsProvidersByModel(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	snap := statsSnapshot{
		Records: []requestRecord{
			{Time: now, Model: "moonshotai/kimi-k3", Provider: "fireworks", Cost: 1.1000},
			{Time: now.Add(-2 * time.Minute), Model: "moonshotai/kimi-k3", Provider: "together", Cost: 1.2000},
			{Time: now.Add(-5 * time.Minute), Model: "openai/gpt-4o", Provider: "openai", Cost: 1.0500},
		},
	}
	got := renderRecentExpenses(snap, 80, now, 100)

	// The model name should appear exactly once even though two providers were used.
	modelCount := strings.Count(got, "moonshotai/kimi-k3")
	if modelCount != 1 {
		t.Fatalf("model name appears %d times, want 1:\n%s", modelCount, got)
	}

	// Both providers should be listed under the shared model.
	if !strings.Contains(got, "fireworks") {
		t.Fatalf("missing fireworks provider:\n%s", got)
	}
	if !strings.Contains(got, "together") {
		t.Fatalf("missing together provider:\n%s", got)
	}

	// Providers should be indented under the model.
	lines := strings.Split(got, "\n")
	var modelIndex int
	for i, line := range lines {
		if strings.TrimSpace(line) == "moonshotai/kimi-k3" {
			modelIndex = i
			break
		}
	}
	if modelIndex == 0 {
		t.Fatal("model line not found")
	}
	if !strings.HasPrefix(lines[modelIndex+1], "  together") {
		t.Fatalf("together provider not indented under model:\n%s", got)
	}
	if !strings.HasPrefix(lines[modelIndex+2], "  fireworks") {
		t.Fatalf("fireworks provider not indented under model:\n%s", got)
	}

	// Providers should be ordered by spend, longest window first.
	if strings.Index(got, "together") > strings.Index(got, "fireworks") {
		t.Fatalf("providers not ordered by spend:\n%s", got)
	}
}

func TestOverlayWatermarkRightAlignsToCorner(t *testing.T) {
	line := strings.Repeat("x", 10)
	content := strings.Join([]string{line, line, line, line, line, line, line}, "\n")
	got := overlayWatermark(content, 80)
	lines := strings.Split(got, "\n")
	if len(lines) != 7 {
		t.Fatalf("line count = %d, want 7", len(lines))
	}
	// Logo sits one row above the bottom (bottom margin), right-aligned.
	if lines[0] != line {
		t.Fatalf("top row was modified:\n%q", lines[0])
	}
	if lines[6] != line {
		t.Fatalf("bottom margin row was modified:\n%q", lines[6])
	}
	for i, logoRow := range watermarkArt {
		plain := ansi.Strip(lines[1+i])
		if !strings.HasSuffix(plain, padRight(logoRow, watermarkWidth())) {
			t.Fatalf("row %d does not end with the watermark row:\n%q", i, plain)
		}
	}
}

func TestOverlayWatermarkSkipsShortContent(t *testing.T) {
	content := "a\nb"
	if got := overlayWatermark(content, 80); got != content {
		t.Fatalf("short content was modified:\n%q", got)
	}
}

func TestOverlayWatermarkTextPassesOver(t *testing.T) {
	line := strings.Repeat("x", 70)
	content := strings.Join([]string{line, line, line, line, line, line, line}, "\n")
	got := overlayWatermark(content, 80)
	plain := ansi.Strip(strings.Split(got, "\n")[1])
	want := strings.Repeat("x", 70) + watermarkArt[0][10:]
	if plain != want {
		t.Fatalf("log text did not draw over the watermark:\n got %q\nwant %q", plain, want)
	}
}

func TestOverlayWatermarkKeepsAnsiStyling(t *testing.T) {
	styled := "\x1b[38;5;203m" + strings.Repeat("x", 70) + "\x1b[0m"
	content := strings.Join([]string{styled, styled, styled, styled, styled, styled, styled}, "\n")
	got := overlayWatermark(content, 80)
	for _, line := range strings.Split(got, "\n") {
		if !strings.Contains(line, "\x1b[") {
			t.Fatalf("ANSI escape codes were lost:\n%q", line)
		}
		if !strings.HasPrefix(ansi.Strip(line), strings.Repeat("x", 70)) {
			t.Fatalf("log text was not preserved over the watermark:\n%q", line)
		}
	}
}

// The Guard column has to survive the real layout at the narrowest width the
// wide table is drawn: the outcome, the surface and the score all have to fit,
// or a block and a failed check become indistinguishable again.
func TestRenderLogGuardColumnFitsAtMinimumWidth(t *testing.T) {
	base := requestRecord{
		Time:     time.Date(2026, time.November, 23, 18, 19, 26, 0, time.UTC),
		Model:    "deepseek/deepseek-v4.1-flash-1017",
		Provider: "coreweave/fp8",
		Status:   http.StatusBadGateway,
		Err:      true,
	}
	checked := base
	checked.GuardBlocked, checked.GuardPhase = true, "output"
	checked.GuardRail, checked.GuardLabel = "hf classifier check output", "MALICIOUS 0.973"
	cases := []struct {
		name   string
		record requestRecord
		want   string
	}{
		{"blocked", checked, "blk out:hf .97"},
		{"tool result rule", func() requestRecord {
			record := base
			record.GuardBlocked, record.GuardPhase = true, "tool_result"
			record.GuardRail = "regex check tool result"
			return record
		}(), "blk tool:result"},
		{"observed", func() requestRecord {
			record := base
			record.Status, record.Err = http.StatusOK, false
			record.GuardObserved, record.GuardPhase = true, "input"
			record.GuardRail = "injection detection"
			return record
		}(), "obs in:inject"},
		{"unavailable", func() requestRecord {
			record := base
			record.GuardBlocked, record.GuardUnavailable = false, true
			record.GuardPhase, record.GuardRail = "output", guardRailUnavailable
			record.GuardLabel = ""
			return record
		}(), "n/a out"},
		{"skipped", func() requestRecord {
			record := base
			record.Status, record.Err = http.StatusOK, false
			record.GuardUnavailable, record.GuardSkipped = false, true
			record.GuardPhase, record.GuardRail = "output", guardRailSkipped
			record.GuardLabel = ""
			return record
		}(), "skip out"},
	}
	header := ansi.Strip(renderLogTableHeader(logTableMinWidth))
	if !strings.Contains(header, "Guard") {
		t.Fatalf("the log header lost the Guard column:\n%s", header)
	}
	for _, test := range cases {
		row := ansi.Strip(renderLogRows([]requestRecord{test.record}, logTableMinWidth))
		if !strings.Contains(row, test.want) {
			t.Fatalf("%s row = %q, want %q", test.name, row, test.want)
		}
		// Nothing in a guard cell may be cut: a truncated rail would read as a
		// different rail.
		if width := lipgloss.Width(logGuardCell(test.record)); width > logTableGuardWidth {
			t.Fatalf("%s cell is %d cells wide, want at most %d", test.name, width, logTableGuardWidth)
		}
	}
}

func TestRenderLogTableAlignsColumnsAndTruncatesCells(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	record := requestRecord{
		Time: now, Model: "very/long/model/name/with/a/long/suffix", Provider: "provider", Status: 200,
		Duration: 1250 * time.Millisecond, TTFT: 420 * time.Millisecond, PromptTokens: 1200, CachedTokens: 600, CompletionTokens: 3456,
		Cost: 0.0123,
	}
	width := logTableMinWidth
	header := ansi.Strip(renderLogTableHeader(width))
	row := ansi.Strip(renderLogRows([]requestRecord{record}, width))
	if lipgloss.Width(header) != lipgloss.Width(row) {
		t.Fatalf("header width = %d, row width = %d:\nheader %q\nrow %q", lipgloss.Width(header), lipgloss.Width(row), header, row)
	}
	if !strings.Contains(row, "very/lon") || !strings.Contains(row, "…") {
		t.Fatalf("long model was not truncated:\n%s", row)
	}
	if !strings.Contains(row, "420") {
		t.Fatalf("latency (time to first token) was not rendered as milliseconds:\n%s", row)
	}
	for _, want := range []string{"Duration", "Chk", "Mod", "In", "Uncached", "Out", "Think%", "Tp", "Lat", "CR", "CW", "C%", "Reason"} {
		if !strings.Contains(header, want) {
			t.Fatalf("missing table header %q:\n%s", want, header)
		}
	}
	// Every label has to fit its column, or the header renders an ellipsis.
	if strings.Contains(header, "…") {
		t.Fatalf("table header was truncated:\n%s", header)
	}
}

func TestRenderLogTableFitsRequestedWidth(t *testing.T) {
	record := requestRecord{Time: time.Date(2026, time.September, 21, 16, 22, 17, 0, time.UTC), Model: "model", Provider: "provider", Status: 200}
	// Past the width at which the model and provider columns hit their caps the
	// table is narrower than the pane, but it must never be wider than it.
	for width := logTableMinWidth; width <= 260; width++ {
		if got := lipgloss.Width(renderLogRows([]requestRecord{record}, width)); got > width {
			t.Fatalf("row width at %d = %d, overflows the pane", width, got)
		}
		if got := lipgloss.Width(renderLogTableHeader(width)); got > width {
			t.Fatalf("header width at %d = %d, overflows the pane", width, got)
		}
	}
	// At the threshold both variable columns are still growing, so the table has
	// to fill the pane exactly.
	if got := lipgloss.Width(renderLogRows([]requestRecord{record}, logTableMinWidth)); got != logTableMinWidth {
		t.Fatalf("row width at the threshold = %d, want %d", got, logTableMinWidth)
	}
}

// A request that answered normally must render as it did before the loop mark
// existed: no mark anywhere, and every column exactly where it was.
func TestRenderLogRowsMarkLoopsWithoutMovingColumns(t *testing.T) {
	// Wide enough that the model and provider columns are past their minimums
	// and can hold the identifiers whole; the mark's placement is what this
	// checks, not truncation.
	const width = 220
	base := requestRecord{
		Time:     time.Date(2026, time.October, 18, 12, 0, 0, 0, time.UTC),
		Model:    "moonshotai/kimi-k3",
		Provider: "fireworks",
		Status:   200,
		Duration: 1250 * time.Millisecond,
		Cost:     0.0123,
	}
	row := func(record requestRecord) string {
		t.Helper()
		return ansi.Strip(renderLogRows([]requestRecord{record}, width))
	}
	normal := row(base)
	if strings.Contains(normal, loopMarkDetected) {
		t.Fatalf("a normal request rendered a loop mark:\n%s", normal)
	}
	if !strings.Contains(normal, "moonshotai/kimi-k3") || !strings.Contains(normal, "fireworks") {
		t.Fatalf("a normal request lost its identifiers:\n%s", normal)
	}

	for _, variant := range []struct {
		name string
		// mark is the whole loop cell, so a marker that merely shares a glyph
		// with another state cannot pass for it.
		mark   string
		record requestRecord
	}{
		{"detected", loopMarkDetected, func() requestRecord {
			looped := base
			looped.Loop, looped.LoopPeriod, looped.LoopRepeat = true, 12, 40
			return looped
		}()},
		{"aborted", loopMarkAborted, func() requestRecord {
			looped := base
			looped.Loop, looped.LoopAborted, looped.LoopPeriod, looped.LoopRepeat = true, true, 12, 40
			return looped
		}()},
		{"recovered", loopMarkRecovered, func() requestRecord {
			looped := base
			looped.Loop, looped.LoopRecovered, looped.LoopPeriod, looped.LoopRepeat = true, true, 12, 40
			return looped
		}()},
	} {
		t.Run(variant.name, func(t *testing.T) {
			marked := row(variant.record)
			if got := logLoopMarker(variant.record); got != variant.mark {
				t.Fatalf("logLoopMarker = %q, want %q", got, variant.mark)
			}
			if !strings.Contains(marked, variant.mark) {
				t.Fatalf("looped row is missing the %q mark:\n%s", variant.mark, marked)
			}
			// The mark lives inside the Model cell, so the row keeps its width and
			// every column after it keeps its place.
			if got, want := lipgloss.Width(marked), lipgloss.Width(normal); got != want {
				t.Fatalf("looped row width = %d, want the unmarked row's %d:\n%s", got, want, marked)
			}
			// Columns are compared in cells, not bytes: the mark itself is one cell
			// but three bytes, which no cell offset should notice.
			column := func(row, cell string) int {
				index := strings.Index(row, cell)
				if index < 0 {
					t.Fatalf("row is missing %q:\n%s", cell, row)
				}
				return ansi.StringWidth(row[:index])
			}
			for _, cell := range []string{"fireworks", "$0.0123"} {
				if got, want := column(marked, cell), column(normal, cell); got != want {
					t.Fatalf("column %q starts at %d in the looped row, want %d:\n%s\n%s", cell, got, want, marked, normal)
				}
			}
		})
	}

	// Nothing is held back on a row that did not loop: a model name that fills
	// its whole column still renders in full, and only a looped row gives cells
	// up to the mark.
	modelWidth := logTableColumns(width)[logTableModelColumn]
	full := strings.Repeat("m", modelWidth)
	filled := base
	filled.Model = full
	if got := row(filled); !strings.Contains(got, full) {
		t.Fatalf("a normal row truncated the model that fills its column:\n%s", got)
	}
	filled.Loop = true
	if got := row(filled); strings.Contains(got, full) || !strings.Contains(got, loopMarkDetected) {
		t.Fatalf("a looped row kept a full-width model or lost its mark:\n%s", got)
	}
}

// The mark has to survive the layouts that have less room for it: the narrow
// fallback and every width the wide table can be drawn at.
func TestRenderLogRowsKeepLoopedRowsInsideThePane(t *testing.T) {
	record := requestRecord{
		Time:        time.Date(2026, time.October, 18, 12, 0, 0, 0, time.UTC),
		Model:       "a/very/long/model/name/that/fills/its/column",
		Provider:    "provider-name-that-is-long",
		Status:      200,
		Loop:        true,
		LoopAborted: true,
		LoopPeriod:  4,
		LoopRepeat:  99,
	}
	for width := logTableMinWidth; width <= 260; width++ {
		row := ansi.Strip(renderLogRows([]requestRecord{record}, width))
		if got := lipgloss.Width(row); got > width {
			t.Fatalf("looped row at %d = %d, overflows the pane:\n%s", width, got, row)
		}
		if !strings.Contains(row, loopMarkAborted) {
			t.Fatalf("looped row at %d lost its mark:\n%s", width, row)
		}
	}
	compact := ansi.Strip(renderLogRows([]requestRecord{record}, 40))
	if !strings.Contains(compact, loopMarkAborted) {
		t.Fatalf("compact layout lost the loop mark:\n%s", compact)
	}
}

// The mark says a response repeated; its suffix says what orr did about it. A
// recovered loop reports as recovered even when it was also cut, because the
// spliced continuation is what the client ended up with.
func TestLogLoopMarker(t *testing.T) {
	for _, test := range []struct {
		name   string
		record requestRecord
		want   string
	}{
		{"normal", requestRecord{Status: 200}, ""},
		{"detected", requestRecord{Loop: true, LoopPeriod: 6, LoopRepeat: 3}, loopMarkDetected},
		{"aborted", requestRecord{Loop: true, LoopAborted: true}, loopMarkAborted},
		{"recovered", requestRecord{Loop: true, LoopRecovered: true}, loopMarkRecovered},
		{"recovered and cut", requestRecord{Loop: true, LoopAborted: true, LoopRecovered: true}, loopMarkRecovered},
	} {
		if got := logLoopMarker(test.record); got != test.want {
			t.Fatalf("%s marker = %q, want %q", test.name, got, test.want)
		}
	}
}

func TestRenderLogTableNarrowFallbackAndErrorStyling(t *testing.T) {
	record := requestRecord{Time: time.Now(), Model: "model", Provider: "provider", Status: 500, Err: true}
	got := renderLogTableHeader(40) + "\n" + renderLogRows([]requestRecord{record}, 40)
	plain := ansi.Strip(got)
	if !strings.Contains(plain, "Time  Guard  Code  Duration  Cost") || !strings.Contains(plain, "Model / Provider") {
		t.Fatalf("narrow table did not use the compact layout:\n%s", plain)
	}
	if !strings.Contains(plain, "model / provider") || !strings.Contains(plain, "500") {
		t.Fatalf("narrow fallback omitted fields:\n%s", plain)
	}
	if errorStyle.Render("x") == "x" {
		t.Skip("lipgloss color profile disables ANSI styling")
	}
	if !strings.Contains(got, "\x1b[") {
		t.Fatalf("error row is not styled:\n%q", got)
	}
}

func TestRenderLogTableRowShadesAlternatingColumns(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	defer lipgloss.SetColorProfile(previous)

	_, shaded := logCellStyles(nil)
	got := renderLogTableRow([]string{"a", "b", "c", "d"}, []int{2, 2, 2, 2}, nil)
	if want := "a  b  c  d "; ansi.Strip(got) != want {
		t.Fatalf("visible text = %q, want %q", ansi.Strip(got), want)
	}
	// The shading starts on the leading column and then alternates down the row.
	if !strings.HasPrefix(got, shaded.Render("a ")) {
		t.Fatalf("first column is not shaded:\n%q", got)
	}
	for _, cell := range []string{"b ", "d "} {
		if strings.Contains(got, shaded.Render(cell)) {
			t.Fatalf("column %q is shaded, want it plain:\n%q", cell, got)
		}
	}
	if !strings.Contains(got, shaded.Render("c ")) {
		t.Fatalf("column %q is not shaded:\n%q", "c ", got)
	}
}

func TestPadCenter(t *testing.T) {
	for _, tc := range []struct {
		value string
		width int
		want  string
	}{
		{"2.8s", 9, "  2.8s   "},
		{"73", 9, "   73    "},
		{"Uncached", 9, "Uncached "},
		{"abc", 3, "abc"},
		{"abcd", 3, "abcd"},
	} {
		if got := padCenter(tc.value, tc.width); got != tc.want {
			t.Fatalf("padCenter(%q, %d) = %q, want %q", tc.value, tc.width, got, tc.want)
		}
	}
}

func TestRenderLogTableRowCentersMetricColumns(t *testing.T) {
	// Text columns keep their left alignment; Duration and everything after it
	// are centered in their column.
	want := "t" + strings.Repeat(" ", 3+1) + // right-padded to 4, then the separator
		"m p r c" + strings.Repeat(" ", 1+2) + // separator, then 2 cells of centering
		"2.8s" + strings.Repeat(" ", 3+1+3) + // 3 trailing, separator, 3 leading
		"73" + strings.Repeat(" ", 4)
	if got := ansi.Strip(renderLogTableRow(
		[]string{"t", "m", "p", "r", "c", "2.8s", "73"},
		[]int{4, 1, 1, 1, 1, 9, 9},
		nil,
	)); got != want {
		t.Fatalf("visible text = %q, want %q", got, want)
	}
}

func TestRenderLogTableShadesHeaderAndFailedRows(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	defer lipgloss.SetColorProfile(previous)

	widths := logTableColumns(logTableMinWidth)
	headerPlain, headerShaded := logCellStyles(dimStyle.GetForeground())
	header := renderLogTableHeader(logTableMinWidth)
	if want := headerShaded.Render(padRight("Time", widths[0])); !strings.HasPrefix(header, want) {
		t.Fatalf("header first column is not shaded:\n%q", header)
	}
	if want := headerPlain.Render(padRight("Model", widths[1])); !strings.Contains(header, want) {
		t.Fatalf("header second column is shaded, want it plain:\n%q", header)
	}

	// Same record either way, so any difference between the two rows is styling.
	ok := requestRecord{Time: time.Now(), Model: "model", Provider: "provider", Status: 200}
	failed := ok
	failed.Err = true
	errorRow := renderLogRows([]requestRecord{failed}, logTableMinWidth)
	okRow := renderLogRows([]requestRecord{ok}, logTableMinWidth)
	if ansi.Strip(errorRow) != ansi.Strip(okRow) {
		t.Fatalf("styling changed visible text:\n%q\n%q", errorRow, okRow)
	}
	if n := strings.Count(errorRow, "38;5;203"); n != len(widths) {
		t.Fatalf("red cell count = %d, want one per column:\n%q", n, errorRow)
	}
	// Half the columns are shaded; termenv folds the row's foreground and the
	// stripe background into a single escape, so match on the color alone.
	stripe := fmt.Sprintf("48;5;%s", logStripeColor)
	if n := strings.Count(errorRow, stripe); n != (len(widths)+1)/2 {
		t.Fatalf("shaded column count = %d, want %d:\n%q", n, len(widths)/2, errorRow)
	}
	if strings.Contains(okRow, "38;5;203") {
		t.Fatalf("successful row is styled as an error:\n%q", okRow)
	}
}

func TestLogCellFormatsPlainTokensAndSecondsDuration(t *testing.T) {
	if got := logTokenValue(36000); got != "36 000" {
		t.Fatalf("logTokenValue = %q, want 36 000", got)
	}
	if got := logTokenValue(0); got != "" {
		t.Fatalf("logTokenValue(0) = %q, want blank", got)
	}
	record := requestRecord{CachedTokens: 36000, CacheWriteTokens: 5000}
	if got := logCacheReadText(record); got != "36 000" {
		t.Fatalf("logCacheReadText = %q, want 36 000", got)
	}
	if got := logCacheWriteText(record); got != "5 000" {
		t.Fatalf("logCacheWriteText = %q, want 5 000", got)
	}
	if got := logDurationText(2427 * time.Millisecond); got != "2.4s" {
		t.Fatalf("logDurationText = %q, want 2.4s", got)
	}
	if got := logDurationText(0); got != "" {
		t.Fatalf("logDurationText(0) = %q, want blank", got)
	}
	if got := logLatencyText(requestRecord{TTFT: 420 * time.Millisecond}); got != "420" {
		t.Fatalf("logLatencyText = %q, want 420", got)
	}
	if got := logLatencyText(requestRecord{}); got != "" {
		t.Fatalf("logLatencyText(0) = %q, want blank", got)
	}
}

func TestLogUncachedText(t *testing.T) {
	if got := logUncachedText(requestRecord{PromptTokens: 1200, CachedTokens: 600}); got != "600" {
		t.Fatalf("logUncachedText = %q, want 600", got)
	}
	if got := logUncachedText(requestRecord{PromptTokens: 1200}); got != "1 200" {
		t.Fatalf("logUncachedText without cache = %q, want 1 200", got)
	}
	if got := logUncachedText(requestRecord{PromptTokens: 600, CachedTokens: 600}); got != "" {
		t.Fatalf("fully cached input should render as blank, got %q", got)
	}
	if got := logUncachedText(requestRecord{}); got != "" {
		t.Fatalf("no tokens should render as blank, got %q", got)
	}
}

func TestGroupDigits(t *testing.T) {
	cases := map[int]string{
		0: "0", 7: "7", 999: "999", 1000: "1 000", 1243: "1 243",
		12345: "12 345", 6591173: "6 591 173", 1000000: "1 000 000",
		-1234: "-1 234",
	}
	for value, want := range cases {
		if got := groupDigits(value); got != want {
			t.Fatalf("groupDigits(%d) = %q, want %q", value, got, want)
		}
	}
}

func TestLogThroughputText(t *testing.T) {
	record := requestRecord{Duration: 2 * time.Second, TTFT: 250 * time.Millisecond, CompletionTokens: 1750}
	// 1750 tokens over the 1.75s generation window = 1000 tok/s.
	if got := logThroughputText(record); got != "1 000" {
		t.Fatalf("logThroughputText = %q, want 1 000", got)
	}
	if got := logThroughputText(requestRecord{}); got != "0" {
		t.Fatalf("logThroughputText with no generation = %q, want 0", got)
	}
}

func TestLogReasoningText(t *testing.T) {
	if got := logReasoningText(requestRecord{ReasoningEffort: "xhigh"}); got != "xhigh" {
		t.Fatalf("logReasoningText = %q, want xhigh", got)
	}
	if got := logReasoningText(requestRecord{}); got != "" {
		t.Fatalf("no reasoning effort should render as blank, got %q", got)
	}
}

func TestLogThinkPercentText(t *testing.T) {
	if got := logThinkPercentText(requestRecord{}); got != "" {
		t.Fatalf("no reasoning tokens should render as blank, got %q", got)
	}
	if got := logThinkPercentText(requestRecord{CompletionTokens: 500, ReasoningTokens: 250}); got != "50%" {
		t.Fatalf("logThinkPercentText = %q, want 50%%", got)
	}
	// Some providers report reasoning tokens outside the completion count;
	// the share must never exceed 100%.
	if got := logThinkPercentText(requestRecord{CompletionTokens: 100, ReasoningTokens: 300}); got != "100%" {
		t.Fatalf("logThinkPercentText = %q, want 100%%", got)
	}
}

func TestDashboardLogKeepsHeaderFixedAndWatermark(t *testing.T) {
	stats := newStats()
	now := time.Now()
	for i := 0; i < 20; i++ {
		stats.record(requestRecord{Time: now.Add(time.Duration(i) * time.Second), Model: "model", Provider: "provider", Status: 200})
	}
	routing := newRoutingState(nil, time.Hour)
	dashboard := newDashboard(config{}, stats, routing)
	updated, _ := dashboard.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	result := updated.(dashboardModel)
	view := result.View()
	plain := ansi.Strip(view)
	if !strings.Contains(plain, "Duration") {
		t.Fatalf("dashboard log header missing:\n%s", view)
	}
	if !strings.Contains(plain, "____") {
		t.Fatalf("dashboard log watermark missing:\n%s", view)
	}
	updated, _ = result.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	result = updated.(dashboardModel)
	if result.autoScroll {
		t.Fatal("PgUp re-enabled auto-scroll")
	}
	if !strings.Contains(ansi.Strip(result.View()), "Duration") {
		t.Fatalf("log header scrolled away after PgUp:\n%s", result.View())
	}
}

func TestDashboardShowsReleaseUpdateInLogTitle(t *testing.T) {
	dashboard := newDashboard(config{}, newStats(), newRoutingState(nil, time.Hour))
	updated, _ := dashboard.Update(releaseUpdateResultMsg{version: "v0.3.0"})
	updated, _ = updated.(dashboardModel).Update(tea.WindowSizeMsg{Width: 190, Height: 60})
	result := updated.(dashboardModel)

	if got := ansi.Strip(result.View()); !strings.Contains(got, "• v0.3.0 available run orr upgrade") {
		t.Fatalf("dashboard log title missing release notice:\n%s", result.View())
	}
}

func TestDashboardLogSpinnerTracksInFlightRequests(t *testing.T) {
	stats := newStats()
	dashboard := newDashboard(config{}, stats, newRoutingState(nil, time.Hour))
	dashboard.width, dashboard.height = 120, 40
	dashboard.currentSnap() // Cache the idle snapshot before request activity.

	stats.beginRequest()
	updated, _ := dashboard.Update(tickMsg(time.Now()))
	dashboard = updated.(dashboardModel)
	if dashboard.currentSnap().InFlight != 1 || !strings.Contains(ansi.Strip(dashboard.View()), "Log \\") {
		t.Fatal("Log spinner did not start for an in-flight request")
	}

	stats.endRequest()
	updated, _ = dashboard.Update(tickMsg(time.Now()))
	dashboard = updated.(dashboardModel)
	if dashboard.currentSnap().InFlight != 0 || !strings.Contains(ansi.Strip(dashboard.View()), "Log ─") {
		t.Fatal("Log spinner did not stop after the request")
	}
}

func TestDashboardStartsReleaseCheckOnInit(t *testing.T) {
	dashboard := newDashboard(config{}, newStats(), newRoutingState(nil, time.Hour))
	dashboard.checkRelease = func() (string, error) { return "v0.3.0", nil }

	batch, ok := dashboard.Init()().(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatalf("dashboard Init message = %#v, want render ticker and release check", batch)
	}
	message, ok := batch[1]().(releaseUpdateResultMsg)
	if !ok || message.version != "v0.3.0" || message.err != nil {
		t.Fatalf("initial release check result = %#v, want update available", message)
	}
}

func TestDashboardRunsReleaseCheckAfterTimer(t *testing.T) {
	dashboard := newDashboard(config{}, newStats(), newRoutingState(nil, time.Hour))
	called := false
	dashboard.checkRelease = func() (string, error) {
		called = true
		return "v0.3.0", nil
	}

	updated, command := dashboard.Update(releaseUpdateTickMsg{})
	if command == nil {
		t.Fatal("release timer did not start an update check")
	}
	message := command()
	if !called {
		t.Fatal("release timer command did not call the update checker")
	}
	updated, next := updated.(dashboardModel).Update(message)
	result := updated.(dashboardModel)
	if result.releaseUpdate != "v0.3.0" {
		t.Fatal("successful release check did not mark the update available")
	}
	if next == nil {
		t.Fatal("successful release check did not schedule the next hourly check")
	}
}

func TestDashboardKeepsReleaseNoticeWhenCheckFails(t *testing.T) {
	dashboard := newDashboard(config{}, newStats(), newRoutingState(nil, time.Hour))
	dashboard.releaseUpdate = "v0.3.0"
	updated, next := dashboard.Update(releaseUpdateResultMsg{err: context.DeadlineExceeded})
	result := updated.(dashboardModel)
	if result.releaseUpdate != "v0.3.0" {
		t.Fatal("a failed release check cleared the existing update notice")
	}
	if next == nil {
		t.Fatal("failed release check did not schedule a retry")
	}
}

func TestDashboardViewFitsTerminalHeight(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	stats := newStats()
	now := time.Now()
	stats.record(requestRecord{
		Time: now, Model: model, Provider: "fireworks", Cost: 0.1,
		PromptTokens: 100, CachedTokens: 50,
	})
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fireworks"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	updated, _ := dashboard.Update(tea.WindowSizeMsg{Width: 190, Height: 60})
	view := updated.(dashboardModel).View()
	if got := lipgloss.Height(view); got > 60 {
		t.Fatalf("view overflows terminal height 60, got %d:\n%s", got, view)
	}
	for _, title := range []string{"Expenses", "Routing", "Log", "Stopwatch"} {
		if !strings.Contains(view, title) {
			t.Fatalf("missing %q panel title:\n%s", title, view)
		}
	}
	if strings.Contains(view, "Performance") {
		t.Fatalf("dashboard still renders the Performance panel:\n%s", view)
	}
}

func TestDashboardViewFitsTerminalBoundsAcrossWidths(t *testing.T) {
	const model = "deepseek/deepseek-v4-flash-0731"
	now := time.Now()
	stats := newStats()
	stats.record(requestRecord{
		Time: now, Model: model, Provider: "streamlake/fp8", Status: 200,
		Duration: 1500 * time.Millisecond, TTFT: 500 * time.Millisecond,
		PromptTokens: 10_000, CompletionTokens: 200,
	})
	providers := []string{
		"reka/fp4", "streamlake/fp8", "relace/fp4", "coreweave/fp8",
		"inceptron/fp4", "wafer/fast", "siliconflow/fp8", "atlas-cloud/fp4",
	}
	routing := newRoutingState(map[string]providerConfig{
		model: {Order: providers, UpdatedAt: now},
	}, time.Hour)
	routing.setCurrentModel(model)
	for _, provider := range providers {
		routing.endpointCache[model] = append(routing.endpointCache[model], endpointMeta{
			Tag: provider, Throughput: 120, Latency: 1250,
			Pricing: endpointPricing{Prompt: 0.00000011, Completion: 0.00000066, InputCacheRead: 0.000000007},
		})
	}

	for _, width := range []int{120, 190, 240, 320} {
		dashboard := newDashboard(config{}, stats, routing)
		updated, _ := dashboard.Update(tea.WindowSizeMsg{Width: width, Height: 60})
		view := updated.(dashboardModel).View()
		if got := lipgloss.Width(view); got != width {
			t.Fatalf("dashboard width = %d at terminal width %d, want an exact fit:\n%s", got, width, view)
		}
		if got := lipgloss.Height(view); got > 60 {
			t.Fatalf("dashboard height = %d at terminal width %d, want <= 60:\n%s", got, width, view)
		}
	}
}

// TestDashboardViewFitsNarrowTerminalWithHistory guards the History panel
// against wrapping: its lines are clipped to the half-width, so the panel
// must render at the height expensesHeights computed even on narrow
// terminals with a full 7-day history.
func TestDashboardViewFitsNarrowTerminalWithHistory(t *testing.T) {
	stats := newStats()
	now := time.Now()
	for i := 0; i < 7; i++ {
		day := now.AddDate(0, 0, -i).Format(time.DateOnly)
		stats.record(requestRecord{
			Time: now.AddDate(0, 0, -i), Model: "m", Provider: "p",
			Cost: 1234.5678, PromptTokens: 1000, CompletionTokens: 500,
		})
		stats.dailyCosts[day] = 1234.5678
		stats.dailyTokens[day] = 1_200_000
	}
	routing := newRoutingState(map[string]providerConfig{}, time.Hour)
	for _, width := range []int{190, 120} {
		dashboard := newDashboard(config{}, stats, routing)
		updated, _ := dashboard.Update(tea.WindowSizeMsg{Width: width, Height: 60})
		view := updated.(dashboardModel).View()
		if got := lipgloss.Height(view); got > 60 {
			t.Fatalf("view overflows terminal height 60 at width %d, got %d:\n%s", width, got, view)
		}
	}
}

func TestDashboardSplitsHistoryAndStopwatchHalfWidth(t *testing.T) {
	stats := newStats()
	routing := newRoutingState(nil, time.Hour)
	dashboard := newDashboard(config{}, stats, routing)
	updated, _ := dashboard.Update(tea.WindowSizeMsg{Width: 190, Height: 60})
	result := updated.(dashboardModel)
	view := result.View()
	plain := ansi.Strip(view)
	if !strings.Contains(plain, "History") || !strings.Contains(plain, "Stopwatch") {
		t.Fatalf("left column missing History or Stopwatch:\n%s", view)
	}
	// The Log pane is back to full width: its hint no longer mentions the
	// stopwatch key.
	if strings.Contains(plain, "s stopwatch") {
		t.Fatalf("Log hint still mentions stopwatch:\n%s", view)
	}
	// The Stopwatch title must sit in the right half of the History panel:
	// the panel is split 50/50, so it starts after the History half.
	columnWidth := 190/3 - 2
	historyHalfWidth := (columnWidth - 2) / 2
	for _, line := range strings.Split(plain, "\n") {
		if idx := strings.Index(line, "Stopwatch"); idx >= 0 {
			if idx < historyHalfWidth+2 {
				t.Fatalf("Stopwatch starts at column %d, want right half (>= %d):\n%s", idx, historyHalfWidth+2, line)
			}
			return
		}
	}
	t.Fatal("Stopwatch title not found in any line")
}

func TestEnterPinsSelectedProviderAndPersistsIt(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	stats := newStats()
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fireworks", "together"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	dashboard.selection = 1
	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyEnter})
	result := updated.(dashboardModel)
	if got := result.routing.pinnedProvider(model); got != "together" {
		t.Fatalf("pinned provider = %q", got)
	}
	if saved, _ := result.routing.modelConfig(model); saved.ManualPin != "together" {
		t.Fatalf("persisted provider = %q", saved.ManualPin)
	}
	if _, exists := result.stats.providerPinsSnapshot()[model]; exists {
		t.Fatal("manual pin was also persisted in stats")
	}
	updated, _ = result.Update(tea.KeyMsg{Type: tea.KeyEnter})
	result = updated.(dashboardModel)
	if provider, manual := result.routing.pinInfo(model); provider != "fireworks" || manual {
		t.Fatalf("pin after clearing manual override = %q manual=%v, want automatic fireworks", provider, manual)
	}
	if saved, _ := result.routing.modelConfig(model); saved.ManualPin != "" {
		t.Fatalf("cleared provider pin remained in providers config: %q", saved.ManualPin)
	}
	if persisted := result.stats.providerPinsSnapshot()[model]; persisted.Provider != "fireworks" {
		t.Fatalf("automatic fallback pin was not persisted: %#v", persisted)
	}
	if result.selection != 0 {
		t.Fatalf("selection = %d after clearing pin, want default index 0", result.selection)
	}
}

func TestClearingManualPinRestoresAndDisplaysAutomaticPin(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	stats := newStats()
	stats.setAutoPin(model, "automatic")
	routing := newRoutingState(map[string]providerConfig{model: {
		Order: []string{"automatic", "manual"},
	}}, time.Hour)
	routing.setCurrentModel(model)
	routing.autoPin(model, "automatic")
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	// Override the measured automatic winner with a manual selection.
	dashboard.selection = 1
	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyEnter})
	result := updated.(dashboardModel)
	if provider, manual := routing.pinInfo(model); provider != "manual" || !manual {
		t.Fatalf("manual override = %q manual=%v", provider, manual)
	}
	if persisted := stats.providerPinsSnapshot()[model]; persisted.Provider != "automatic" {
		t.Fatalf("automatic pin was discarded under manual override: %#v", persisted)
	}

	// Toggling the manual pin off must reveal that automatic winner in both
	// routing behavior and the rendered Pin line.
	updated, _ = result.Update(tea.KeyMsg{Type: tea.KeyEnter})
	result = updated.(dashboardModel)
	if provider, manual := routing.pinInfo(model); provider != "automatic" || manual {
		t.Fatalf("restored pin = %q manual=%v, want automatic", provider, manual)
	}
	view := ansi.Strip(result.renderRouting(stats.snapshot(), 80, 20))
	if !strings.Contains(view, "Pin    automatic (auto") {
		t.Fatalf("restored automatic pin is not visible:\n%s", view)
	}
	body, _, _, _, _, _, _, err := prepareRequest(strings.NewReader(`{"model":"moonshotai/kimi-k3"}`), routing, "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	var forwarded map[string]any
	if err := json.Unmarshal(body, &forwarded); err != nil {
		t.Fatal(err)
	}
	provider := forwarded["provider"].(map[string]any)
	if only := provider["only"].([]any); len(only) != 1 || only[0] != "automatic" || provider["allow_fallbacks"] != false {
		t.Fatalf("routing after clearing manual pin = %#v", provider)
	}
}

func TestClearingManualPinRecoversFreshMeasuredWinner(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	measuredAt := time.Now().Add(-5 * time.Minute)
	stats := newStats()
	stats.mu.Lock()
	stats.addBenchmarkSampleLocked(model, "automatic", benchmarkSample{
		Time: measuredAt, TPS: 100, TTFTms: 200,
	})
	stats.mu.Unlock()
	routing := newRoutingState(map[string]providerConfig{model: {
		Order:     []string{"automatic", "manual"},
		ManualPin: "manual",
	}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyEnter})
	result := updated.(dashboardModel)
	if provider, manual := routing.pinInfo(model); provider != "automatic" || manual {
		t.Fatalf("recovered pin = %q manual=%v, want automatic", provider, manual)
	}
	persisted := stats.providerPinsSnapshot()[model]
	if persisted.Provider != "automatic" || !persisted.PinnedAt.Equal(measuredAt) {
		t.Fatalf("recovered persisted pin = %#v", persisted)
	}
	view := ansi.Strip(result.renderRouting(stats.snapshot(), 80, 20))
	if !strings.Contains(view, "Pin    automatic (auto") {
		t.Fatalf("recovered automatic pin is not visible:\n%s", view)
	}
}

func TestClearingManualPinCreatesAndDisplaysRankedHeadAutoPin(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	stats := newStats()
	routing := newRoutingState(map[string]providerConfig{model: {
		Order:     []string{"automatic", "manual"},
		ManualPin: "manual",
	}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	dashboard.selection = 1

	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyEnter})
	result := updated.(dashboardModel)
	if provider, manual := routing.pinInfo(model); provider != "automatic" || manual {
		t.Fatalf("pin after clearing manual override = %q manual=%v, want automatic ranked head", provider, manual)
	}
	if persisted := stats.providerPinsSnapshot()[model]; persisted.Provider != "automatic" {
		t.Fatalf("ranked-head automatic pin was not persisted: %#v", persisted)
	}
	view := ansi.Strip(result.renderRouting(stats.snapshot(), 80, 20))
	if !strings.Contains(view, "Pin    automatic (auto") {
		t.Fatalf("ranked-head automatic pin is not visible:\n%s", view)
	}
	body, _, _, _, _, _, _, err := prepareRequest(strings.NewReader(`{"model":"moonshotai/kimi-k3"}`), routing, "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	var forwarded map[string]any
	if err := json.Unmarshal(body, &forwarded); err != nil {
		t.Fatal(err)
	}
	route := forwarded["provider"].(map[string]any)
	if only := route["only"].([]any); len(only) != 1 || only[0] != "automatic" || route["allow_fallbacks"] != false {
		t.Fatalf("routing after clearing manual override = %#v", route)
	}
}

func TestClearingManualPinRejectsExpiredBlockedAutoPin(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	now := time.Date(2026, time.September, 3, 12, 0, 0, 0, time.Local)
	stats := newStats()
	stats.setAutoPinAt(model, "stale", now.Add(-2*time.Hour))
	routing := newRoutingState(map[string]providerConfig{model: {
		Order:     []string{"stale", "clean", "manual"},
		ManualPin: "manual",
		Blocked: []blockedProvider{{
			Provider: "stale", Reason: "guardrail", DetectedAt: now,
		}},
	}}, time.Hour)
	routing.now = func() time.Time { return now }
	stats.now = routing.now
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyEnter})
	result := updated.(dashboardModel)
	if provider, manual := routing.pinInfo(model); provider != "clean" || manual {
		t.Fatalf("pin after clearing manual = %q manual=%v, want clean automatic", provider, manual)
	}
	if persisted := stats.providerPinsSnapshot()[model]; persisted.Provider != "clean" || !persisted.PinnedAt.Equal(now) {
		t.Fatalf("replacement automatic pin = %#v, want clean at controlled time", persisted)
	}
	if result.selection != 0 {
		t.Fatalf("selection = %d, want clean ranked head", result.selection)
	}
}

func TestClearingOnlyManualPinReturnsToDiscoveryMode(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	stats := newStats()
	routing := newRoutingState(map[string]providerConfig{model: {
		ManualPin: "manual",
	}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	if providers := dashboard.providers(); len(providers) != 1 || providers[0] != "manual" {
		t.Fatalf("providers before clear = %v", providers)
	}

	_, _ = dashboard.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if provider, manual := routing.pinInfo(model); provider != "" || manual {
		t.Fatalf("pin after clear = %q manual=%v, want discovery mode", provider, manual)
	}
	cfg, _ := routing.modelConfig(model)
	if cfg.ManualPin != "" || hasRouting(cfg) {
		t.Fatalf("config after clear = %+v, want empty routing awaiting discovery", cfg)
	}

	body, _, _, _, _, _, _, err := prepareRequest(strings.NewReader(
		`{"model":"moonshotai/kimi-k3","provider":{"only":["client-choice"]}}`,
	), routing, "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	var forwarded map[string]any
	if err := json.Unmarshal(body, &forwarded); err != nil {
		t.Fatal(err)
	}
	provider := forwarded["provider"].(map[string]any)
	if only := provider["only"].([]any); len(only) != 1 || only[0] != "client-choice" {
		t.Fatalf("first discovery-mode routing = %#v, want client routing preserved", provider)
	}
}

func TestEnterOnAutomaticPinClearsItExplicitly(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	stats := newStats()
	stats.setAutoPin(model, "automatic")
	routing := newRoutingState(map[string]providerConfig{model: {
		Order: []string{"automatic", "fallback"},
	}}, time.Hour)
	routing.setCurrentModel(model)
	routing.autoPin(model, "automatic")
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyEnter})
	result := updated.(dashboardModel)
	if provider, _ := routing.pinInfo(model); provider != "" {
		t.Fatalf("automatic pin remained after explicit clear: %q", provider)
	}
	if _, ok := stats.providerPinsSnapshot()[model]; ok {
		t.Fatal("cleared automatic pin remained persisted")
	}
	view := ansi.Strip(result.renderRouting(stats.snapshot(), 80, 20))
	if !strings.Contains(view, "Pin    \n") {
		t.Fatalf("cleared automatic pin is still visible:\n%s", view)
	}
}

func TestKeyRRequestsProviderRefresh(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fireworks"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()

	var refreshed string
	dashboard.refresh = func(model string) { refreshed = model }
	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if got := updated.(dashboardModel).model; got != model {
		t.Fatalf("dashboard model = %q, want %q", got, model)
	}
	if refreshed != model {
		t.Fatalf("r key refreshed model %q, want %q", refreshed, model)
	}
}

func TestKeyTTestsSelectedProviderAndShowsResult(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fireworks", "together"}}}, time.Hour)
	routing.setCurrentModel(model)
	stats := newStats()
	// A measured record for the tested provider so the result gets a color score.
	stats.record(requestRecord{
		Time: time.Now(), Model: model, Provider: "together", Status: 200,
		TTFT: 100 * time.Millisecond, Duration: 500 * time.Millisecond, CompletionTokens: 50,
	})
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	dashboard.selection = 1 // together

	var testedModel, testedProvider string
	dashboard.testProvider = func(model, provider string) (providerTestSample, error) {
		testedModel, testedProvider = model, provider
		return pingSample(120, 800*time.Millisecond), nil
	}
	updated, cmd := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	result := updated.(dashboardModel)
	if !result.testing[testResultKey(model, "together")] {
		t.Fatal("t key did not start a provider test")
	}
	if cmd == nil {
		t.Fatal("t key returned no command")
	}
	// While testing, the spinner shows next to the provider name.
	testing := ansi.Strip(result.renderRouting(result.stats.snapshot(), 60, 20))
	if !strings.Contains(testing, "together "+spinnerFrames[0]) {
		t.Fatalf("spinner missing next to provider while testing:\n%s", testing)
	}
	msg := cmd()
	updated, _ = result.Update(msg)
	result = updated.(dashboardModel)
	if result.testing[testResultKey(model, "together")] {
		t.Fatal("test still running after result")
	}
	if testedModel != model || testedProvider != "together" {
		t.Fatalf("tested %q/%q, want %q/%q", testedModel, testedProvider, model, "together")
	}
	if result.testResults[testResultKey(model, "together")].tps != 120 || result.testResults[testResultKey(model, "together")].latency != 800*time.Millisecond || result.testResults[testResultKey(model, "together")].runs != providerTestRounds {
		t.Fatalf("test result = %#v", result.testResults[testResultKey(model, "together")])
	}
	view := ansi.Strip(result.renderRouting(result.stats.snapshot(), 60, 20))
	if strings.Contains(view, "Test    ") {
		t.Fatalf("routing view still has a Test line:\n%s", view)
	}
	// The averaged result lands in the provider table's measured columns.
	if !strings.Contains(view, "120") || !strings.Contains(view, "800") {
		t.Fatalf("routing view missing test result in table:\n%s", view)
	}
	if strings.Contains(view, "~120") || strings.Contains(view, "~800") {
		t.Fatalf("test result still has a ~ prefix:\n%s", view)
	}
	// The result is color-coded against the measured metric scores.
	if errorStyle.Render("x") != "x" {
		var found bool
		for _, line := range strings.Split(result.renderRouting(result.stats.snapshot(), 60, 20), "\n") {
			if strings.Contains(line, "mTp") && strings.Contains(line, "120") {
				found = true
				if !strings.Contains(line, "\x1b[") {
					t.Fatalf("test result cell is not color-coded:\n%q", line)
				}
			}
		}
		if !found {
			t.Fatal("test result row not found")
		}
	}
}

func TestKeyTShowsTestError(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fireworks"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	dashboard.testProvider = func(model, provider string) (providerTestSample, error) {
		return providerTestSample{}, fmt.Errorf("boom")
	}
	updated, cmd := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	result := updated.(dashboardModel)
	updated, _ = result.Update(cmd())
	result = updated.(dashboardModel)
	if result.testing[testResultKey(model, "fireworks")] {
		t.Fatal("test still running after error")
	}
	if result.testResults[testResultKey(model, "fireworks")].err == nil {
		t.Fatal("test error not recorded")
	}
	view := ansi.Strip(result.renderRouting(result.stats.snapshot(), 60, 16))
	if !strings.Contains(view, "fireworks ✗") {
		t.Fatalf("routing view missing test error marker:\n%s", view)
	}
	if strings.Contains(view, "boom") {
		t.Fatalf("routing view leaks the error message:\n%s", view)
	}
}

func TestKeyTWithoutSelectionIsNoOp(t *testing.T) {
	dashboard := newDashboard(config{}, newStats(), newRoutingState(nil, time.Hour))
	updated, cmd := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	result := updated.(dashboardModel)
	if cmd != nil {
		t.Fatal("t key returned a command without a selection")
	}
	if len(result.testing) != 0 || len(result.testResults) != 0 {
		t.Fatalf("t key without selection changed test state: testing=%v results=%v", result.testing, result.testResults)
	}
}

func TestKeyTAllowsConcurrentTestsOnOtherProviders(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fireworks", "together"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	dashboard.testProvider = func(model, provider string) (providerTestSample, error) {
		return pingSample(100, time.Second), nil
	}
	// Start a test on the first provider, then move and start another while it runs.
	updated, cmd1 := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	result := updated.(dashboardModel)
	updated, _ = result.Update(tea.KeyMsg{Type: tea.KeyDown})
	result = updated.(dashboardModel)
	updated, cmd2 := result.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	result = updated.(dashboardModel)
	if !result.testing[testResultKey(model, "fireworks")] || !result.testing[testResultKey(model, "together")] {
		t.Fatalf("expected both providers in flight, got %v", result.testing)
	}
	if cmd1 == nil || cmd2 == nil {
		t.Fatal("expected commands for both tests")
	}
	// Both results arrive independently.
	updated, _ = result.Update(cmd1())
	result = updated.(dashboardModel)
	updated, _ = result.Update(cmd2())
	result = updated.(dashboardModel)
	if len(result.testing) != 0 {
		t.Fatalf("tests still in flight: %v", result.testing)
	}
	if result.testResults[testResultKey(model, "fireworks")].tps != 100 || result.testResults[testResultKey(model, "together")].tps != 100 {
		t.Fatalf("results missing: %#v", result.testResults)
	}
}

func TestKeyAStartsTestsForAllProviders(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fireworks", "together"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	tested := make(map[string]bool)
	dashboard.testProvider = func(model, provider string) (providerTestSample, error) {
		tested[provider] = true
		return pingSample(90, 900*time.Millisecond), nil
	}
	updated, cmd := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	result := updated.(dashboardModel)
	if cmd == nil {
		t.Fatal("a key returned no command")
	}
	if !result.testing[testResultKey(model, "fireworks")] || !result.testing[testResultKey(model, "together")] {
		t.Fatalf("a key did not start all providers, got %v", result.testing)
	}
	// Batch wraps the per-provider commands; the runtime executes each one.
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("a key returned %T, want tea.BatchMsg", msg)
	}
	for _, sub := range batch {
		if sub == nil {
			continue
		}
		if m := sub(); m != nil {
			updated, _ = result.Update(m)
			result = updated.(dashboardModel)
		}
	}
	if len(tested) != 2 {
		t.Fatalf("testProvider called for %d providers, want 2", len(tested))
	}
	if len(result.testing) != 0 {
		t.Fatalf("tests still in flight: %v", result.testing)
	}
	if result.testResults[testResultKey(model, "fireworks")].tps != 90 || result.testResults[testResultKey(model, "together")].tps != 90 {
		t.Fatalf("results missing: %#v", result.testResults)
	}
}

func TestKeyASkipsBlockedProvidersWhenSomeAreRoutable(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"blocked", "fast"}}}, time.Hour)
	routing.setCurrentModel(model)
	if _, err := routing.markBlocked(model, "blocked", "guardrail"); err != nil {
		t.Fatal(err)
	}
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	tested := make(map[string]bool)
	dashboard.testProvider = func(_, provider string) (providerTestSample, error) {
		tested[provider] = true
		return pingSample(100, 100*time.Millisecond), nil
	}
	updated, cmd := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	result := updated.(dashboardModel)
	if cmd == nil {
		t.Fatal("a key returned no command")
	}
	if result.testing[testResultKey(model, "blocked")] {
		t.Fatal("a blocked provider was marked for testing")
	}
	if !result.testing[testResultKey(model, "fast")] {
		t.Fatal("the routable provider was not marked for testing")
	}
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, sub := range batch {
			if sub == nil {
				continue
			}
			if msg := sub(); msg != nil {
				updated, _ = result.Update(msg)
				result = updated.(dashboardModel)
			}
		}
	}
	if tested["blocked"] {
		t.Fatal("a blocked provider was tested")
	}
	if !tested["fast"] {
		t.Fatal("the routable provider was not tested")
	}
}

func TestKeyAShowsEachProviderResultAsItFinishes(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"slow", "fast"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	dashboard.testProvider = func(_, provider string) (providerTestSample, error) {
		if provider == "fast" {
			return pingSample(200, 200*time.Millisecond), nil
		}
		return pingSample(20, time.Second), nil
	}
	updated, cmd := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	result := updated.(dashboardModel)
	batch, ok := cmd().(tea.BatchMsg)
	if !ok {
		t.Fatalf("a key did not return per-provider commands")
	}
	var fast tea.Msg
	for _, sub := range batch {
		if sub == nil {
			continue
		}
		if msg := sub(); msg != nil {
			if testMsg, ok := msg.(providerTestMsg); ok && testMsg.provider == "fast" {
				fast = msg
			}
		}
	}
	if fast == nil {
		t.Fatal("no result for the fast provider")
	}
	updated, _ = result.Update(fast)
	result = updated.(dashboardModel)
	// The provider that finished first is displayed at once...
	if got := result.measuredDisplayMetrics("fast", measuredMetrics{}); got.throughput != 200 {
		t.Fatalf("fast mTp = %v, want 200 before the slow result arrives", got.throughput)
	}
	// ...while one still in flight has neither a result nor a cleared mark.
	if !result.testing[testResultKey(model, "slow")] {
		t.Fatal("slow provider was cleared before its result arrived")
	}
	if _, ok := result.testResults[testResultKey(model, "slow")]; ok {
		t.Fatal("slow provider has a result before it finished")
	}
}

func TestKeyASortsProvidersAndSelectsBestAutoProvider(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"slow", "fast"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	dashboard.testProvider = func(model, provider string) (providerTestSample, error) {
		if provider == "fast" {
			return pingSample(200, 200*time.Millisecond), nil
		}
		return pingSample(20, time.Second), nil
	}

	updated, cmd := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	result := updated.(dashboardModel)
	batch := cmd().(tea.BatchMsg)
	for _, sub := range batch {
		if msg := sub(); msg != nil {
			updated, _ = result.Update(msg)
			result = updated.(dashboardModel)
		}
	}
	cfg, _ := routing.modelConfig(model)
	if want := []string{"fast", "slow"}; !slices.Equal(cfg.Order, want) {
		t.Fatalf("order after a = %v, want %v", cfg.Order, want)
	}
	if provider, manual := routing.pinInfo(model); provider != "fast" || manual {
		t.Fatalf("pin after a = %q manual=%v, want fast auto", provider, manual)
	}
	if persisted := result.stats.providerPinsSnapshot()[model]; persisted.Provider != "fast" || persisted.PinnedAt.IsZero() {
		t.Fatalf("a did not persist fast auto pin: %#v", persisted)
	}
	if result.selection != 0 {
		t.Fatalf("selection after a = %d, want best provider at 0", result.selection)
	}
	body, _, _, _, _, _, _, err := prepareRequest(strings.NewReader(`{"model":"moonshotai/kimi-k3"}`), routing, "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	var forwarded map[string]any
	if err := json.Unmarshal(body, &forwarded); err != nil {
		t.Fatal(err)
	}
	provider := forwarded["provider"].(map[string]any)
	if only := provider["only"].([]any); len(only) != 1 || only[0] != "fast" || provider["allow_fallbacks"] != false {
		t.Fatalf("routing after a = %#v, want strict fast pin", provider)
	}
}

func TestFailedProviderBatchKeepsVisibleAutomaticFallback(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	stats := newStats()
	routing := newRoutingState(map[string]providerConfig{model: {
		Order: []string{"first", "second"},
	}}, time.Hour)
	routing.setCurrentModel(model)
	routing.autoPin(model, "first")
	stats.setAutoPin(model, "first")
	stats.record(requestRecord{
		Time: time.Now(), Model: model, Provider: "first",
		Status: http.StatusBadGateway, Err: true,
	})
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	updated, _ := dashboard.Update(providerTestBatchMsg{
		model: model,
		results: []providerTestResult{
			{provider: "first", err: context.DeadlineExceeded},
			{provider: "second", err: context.DeadlineExceeded},
		},
		testedAt: time.Now(),
		revision: routing.modelRevision(model),
	})
	result := updated.(dashboardModel)
	if provider, manual := routing.pinInfo(model); provider != "second" || manual {
		t.Fatalf("pin after failed batch = %q manual=%v, want automatic second", provider, manual)
	}
	if persisted := stats.providerPinsSnapshot()[model]; persisted.Provider != "second" {
		t.Fatalf("failed batch did not persist automatic fallback: %#v", persisted)
	}
	view := ansi.Strip(result.renderRouting(stats.snapshot(), 80, 20))
	if !strings.Contains(view, "Pin    second (auto") {
		t.Fatalf("automatic fallback is not visible after failed batch:\n%s", view)
	}
}

func TestKeyAReordersButCannotReplaceManualPin(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {
		Order:     []string{"manual", "fast"},
		ManualPin: "manual",
	}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	dashboard.testAllProviders = func(string, []string) []providerTestResult {
		return []providerTestResult{
			{provider: "manual", tps: 20, latency: time.Second},
			{provider: "fast", tps: 200, latency: 100 * time.Millisecond},
		}
	}

	updated, cmd := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	result := updated.(dashboardModel)
	updated, _ = result.Update(cmd())
	result = updated.(dashboardModel)
	if provider, manual := routing.pinInfo(model); provider != "manual" || !manual {
		t.Fatalf("pin after a = %q manual=%v, want unchanged manual pin", provider, manual)
	}
	if persisted := result.stats.providerPinsSnapshot()[model]; persisted.Provider != "fast" || persisted.PinnedAt.IsZero() {
		t.Fatalf("measured auto winner was not retained under manual override: %#v", persisted)
	}
	cfg, _ := routing.modelConfig(model)
	if want := []string{"fast", "manual"}; !slices.Equal(cfg.Order, want) {
		t.Fatalf("order after a = %v, want %v", cfg.Order, want)
	}
	body, _, _, _, _, _, _, err := prepareRequest(strings.NewReader(`{"model":"moonshotai/kimi-k3"}`), routing, "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	var forwarded map[string]any
	if err := json.Unmarshal(body, &forwarded); err != nil {
		t.Fatal(err)
	}
	provider := forwarded["provider"].(map[string]any)
	if only := provider["only"].([]any); len(only) != 1 || only[0] != "manual" || provider["allow_fallbacks"] != false {
		t.Fatalf("routing after a = %#v, want strict manual pin", provider)
	}
}

func TestKeyAUsesBoundedBatchRunnerAndClearsCanceledProviders(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"slow", "fast", "canceled"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	dashboard.testAllProviders = func(gotModel string, providers []string) []providerTestResult {
		if gotModel != model || !slices.Equal(providers, []string{"slow", "fast", "canceled"}) {
			t.Fatalf("batch input = %q %v", gotModel, providers)
		}
		return []providerTestResult{
			{provider: "slow", tps: 20, latency: time.Second},
			{provider: "fast", tps: 200, latency: 200 * time.Millisecond},
		}
	}

	updated, cmd := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	result := updated.(dashboardModel)
	if cmd == nil || len(result.testing) != 3 {
		t.Fatalf("bounded a did not mark all providers: cmd=%v testing=%v", cmd != nil, result.testing)
	}
	updated, _ = result.Update(cmd())
	result = updated.(dashboardModel)
	if len(result.testing) != 0 {
		t.Fatalf("canceled providers still marked testing: %v", result.testing)
	}
	cfg, _ := routing.modelConfig(model)
	if cfg.Order[0] != "fast" {
		t.Fatalf("bounded a winner = %q, want fast", cfg.Order[0])
	}
}

func TestTestResultsScopedToModel(t *testing.T) {
	const modelA = "moonshotai/kimi-k3"
	const modelB = "moonshotai/kimi-k4"
	routing := newRoutingState(map[string]providerConfig{
		modelA: {Order: []string{"fireworks"}},
		modelB: {Order: []string{"fireworks"}},
	}, time.Hour)
	routing.setCurrentModel(modelA)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	dashboard.testProvider = func(model, provider string) (providerTestSample, error) {
		return pingSample(100, time.Second), nil
	}
	// Run a test under model A.
	updated, cmd := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	result := updated.(dashboardModel)
	updated, _ = result.Update(cmd())
	result = updated.(dashboardModel)
	if _, ok := result.testResultFor(modelA, "fireworks"); !ok {
		t.Fatal("test result missing under model A")
	}
	// Switch to model B: the result must not leak into its table.
	routing.setCurrentModel(modelB)
	result.syncModel()
	view := ansi.Strip(result.renderRouting(result.stats.snapshot(), 60, 14))
	if strings.Contains(view, "100") {
		t.Fatalf("model A test result leaked into model B's table:\n%s", view)
	}
	if _, ok := result.testResultFor(modelB, "fireworks"); ok {
		t.Fatal("test result reported for model B")
	}
}

func TestExpireTestResultsClearsAfterLiveRequest(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	stats := newStats()
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fireworks"}}}, time.Hour)
	dashboard := newDashboard(config{}, stats, routing)

	// Simulate a `t` test result that landed at t0.
	pingResult := providerTestMsg{
		model: model, provider: "fireworks",
		tps: 100, latency: 200 * time.Millisecond,
		testedAt: time.Now(),
	}
	dashboard.testResults[testResultKey(model, "fireworks")] = pingResult

	// Tick once with no live request: the test result must stick so the
	// panel shows the explicit ping-pong value.
	dashboard.syncModel()
	if _, ok := dashboard.testResultFor(model, "fireworks"); !ok {
		t.Fatal("test result dropped before any live request")
	}

	// A real proxied request for the same provider arrives after the test.
	stats.record(requestRecord{
		Time: time.Now().Add(time.Second), Model: model, Provider: "fireworks",
		Status: 200, Duration: time.Second, CompletionTokens: 80,
	})
	dashboard.syncModel()
	if _, ok := dashboard.testResultFor(model, "fireworks"); ok {
		t.Fatal("test result not cleared after live request superseded it")
	}
}

func TestExpireTestResultsScopeIsPerProvider(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	stats := newStats()
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fireworks", "together"}}}, time.Hour)
	dashboard := newDashboard(config{}, stats, routing)

	pingedAt := time.Now()
	dashboard.testResults[testResultKey(model, "fireworks")] = providerTestMsg{model: model, provider: "fireworks", tps: 100, testedAt: pingedAt}
	dashboard.testResults[testResultKey(model, "together")] = providerTestMsg{model: model, provider: "together", tps: 90, testedAt: pingedAt}

	// Only fireworks sees a new live request; together's pin must stay.
	stats.record(requestRecord{
		Time: time.Now().Add(time.Second), Model: model, Provider: "fireworks",
		Status: 200, Duration: time.Second, CompletionTokens: 80,
	})
	dashboard.syncModel()

	if _, ok := dashboard.testResultFor(model, "fireworks"); ok {
		t.Fatal("fireworks result not cleared")
	}
	if _, ok := dashboard.testResultFor(model, "together"); !ok {
		t.Fatal("together result dropped despite no live request")
	}
}

func TestRoutingViewDistinguishesDefaultFromPin(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fireworks"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	unpinned := dashboard.renderRouting(dashboard.stats.snapshot(), 40, 15)
	if !strings.Contains(unpinned, "Pin    \n") || strings.Contains(unpinned, "◆") {
		t.Fatalf("default routing appears pinned:\n%s", unpinned)
	}
	routing.pin(model, "fireworks")
	pinned := dashboard.renderRouting(dashboard.stats.snapshot(), 40, 15)
	if !strings.Contains(pinned, "Pin    fireworks (manual)") || !strings.Contains(pinned, "◆") {
		t.Fatalf("manual pin is not visible:\n%s", pinned)
	}
	routing.unpin(model)
	routing.autoPin(model, "fireworks")
	auto := dashboard.renderRouting(dashboard.stats.snapshot(), 40, 15)
	if !strings.Contains(auto, "Pin    fireworks (auto") || !strings.Contains(auto, "◈") {
		t.Fatalf("auto pin is not visible:\n%s", auto)
	}
}

func TestRoutingPaneProjectsSelectedProviderSpend(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fast", "cheap"}}}, time.Hour)
	routing.setCurrentModel(model)
	routing.endpointCache[model] = []endpointMeta{
		{Tag: "fast", Pricing: endpointPricing{Prompt: 0.000001, Completion: 0.000004, InputCacheRead: 0.0000002}},
		{Tag: "cheap", Pricing: endpointPricing{Prompt: 0.0000005, Completion: 0.000003, InputCacheRead: 0.0000001}},
	}
	stats := newStats()
	now := time.Now()
	stats.record(requestRecord{
		Time: now.Add(-time.Minute), Model: model, Provider: "fast", Status: 200,
		PromptTokens: 2000, CachedTokens: 1000, CompletionTokens: 1000,
	})
	// The whole 100M reference day is this model's: 12.5M tokens per active hour,
	// split evenly across uncached input, cache reads, and output.
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	header := func(width int) string {
		t.Helper()
		for _, line := range strings.Split(ansi.Strip(dashboard.renderRouting(stats.snapshot(), width, 24)), "\n") {
			if strings.Contains(line, "Prediction") {
				return line
			}
		}
		return ""
	}
	dashboard.selection = 0
	if got, want := header(190), "Prediction (p) 100m/d 2b/m  1h $3.42  8h $27.33  20d $547"; got != want {
		t.Fatalf("routing pane projection = %q, want %q", got, want)
	}
	lines := strings.Split(ansi.Strip(dashboard.renderRouting(stats.snapshot(), 190, 24)), "\n")
	for i, line := range lines {
		if strings.Contains(line, "Order ") && strings.Contains(line, "Prediction") {
			t.Fatalf("prediction shares the pin's line:\n%s", line)
		}
		if strings.Contains(line, "Prediction") && i > 0 && !strings.Contains(lines[i-1], "Degradation") {
			t.Fatalf("prediction does not follow the degradation line:\n%s\n%s", lines[i-1], line)
		}
	}
	dashboard.selection = 1
	if got, want := header(190), "Prediction (p) 100m/d 2b/m  1h $1.79  8h $14.29  20d $286"; got != want {
		t.Fatalf("projection after moving the selection = %q, want %q", got, want)
	}
	// A burst of traffic with a different token mix must not move the figure: the
	// workload is fixed, so only the provider's prices can.
	for i := 0; i < 20; i++ {
		stats.record(requestRecord{
			Time: now.Add(-time.Duration(i) * time.Second), Model: model, Provider: "cheap", Status: 200,
			PromptTokens: 60_000, CachedTokens: 120_000, CompletionTokens: 300,
		})
	}
	if got, want := header(190), "Prediction (p) 100m/d 2b/m  1h $1.79  8h $14.29  20d $286"; got != want {
		t.Fatalf("projection drifted with traffic: %q, want %q", got, want)
	}
	if got := header(30); got != "" {
		t.Fatalf("narrow pane kept a projection there is no room for:\n%s", got)
	}

	// A provider the account cannot route to publishes prices that are not on
	// offer, so it gets no projection at all.
	blocked := newRoutingState(map[string]providerConfig{model: {
		Order:   []string{"fast", "cheap"},
		Blocked: []blockedProvider{{Provider: "cheap", Reason: "guardrail", DetectedAt: now}},
	}}, time.Hour)
	blocked.setCurrentModel(model)
	blocked.endpointCache[model] = routing.endpointCache[model]
	dashboard = newDashboard(config{}, stats, blocked)
	dashboard.syncModel()
	dashboard.selection = 1
	if got := header(190); got != "" {
		t.Fatalf("routing header projected spend at a blocked provider:\n%s", got)
	}
}

// A freshly started proxy has no traffic to take the split from, so the
// projection comes from the reference request rather than waiting for the first
// request to land.
func TestRoutingPanePredictsBeforeAnyTraffic(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fast"}}}, time.Hour)
	routing.setCurrentModel(model)
	routing.endpointCache[model] = []endpointMeta{
		{Tag: "fast", Pricing: endpointPricing{Prompt: 0.000001, Completion: 0.000004, InputCacheRead: 0.0000002}},
	}
	stats := newStats()
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	// 12.5M tokens per active hour, split 2/21 uncached, 18/21 cached, and 1/21
	// output by the reference request.
	view := ansi.Strip(dashboard.renderRouting(stats.snapshot(), 190, 24))
	if want := "Prediction (p) 100m/d 2b/m  1h $3.42  8h $27.33  20d $547"; !strings.Contains(view, want) {
		t.Fatalf("routing pane has no cold-start projection %q:\n%s", want, view)
	}
}

// 'p' walks the day the projection prices from 50m to 1000m tokens, then wraps.
// The label and the prices move together; the choice is a view setting, but it
// is mirrored into stats so a restart keeps it.
func TestPredictionKeyCyclesWorkload(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fast"}}}, time.Hour)
	routing.setCurrentModel(model)
	routing.endpointCache[model] = []endpointMeta{
		{Tag: "fast", Pricing: endpointPricing{Prompt: 0.000001, Completion: 0.000004, InputCacheRead: 0.0000002}},
	}
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()

	line := func() string {
		t.Helper()
		view := ansi.Strip(dashboard.renderRouting(dashboard.stats.snapshot(), 190, 24))
		for _, candidate := range strings.Split(view, "\n") {
			if strings.Contains(candidate, "Prediction") {
				return candidate
			}
		}
		return ""
	}
	if got, want := line(), "Prediction (p) 100m/d 2b/m  1h $3.42  8h $27.33  20d $547"; got != want {
		t.Fatalf("initial projection = %q, want %q", got, want)
	}
	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("p")})
	dashboard = updated.(dashboardModel)
	if got, want := line(), "Prediction (p) 300m/d 6b/m  1h $10.25  8h $81.99  20d $1640"; got != want {
		t.Fatalf("projection after one press = %q, want %q", got, want)
	}
	// The last stop is 1000m, and one more press wraps back to the default.
	for range predictionWorkloadSteps[2 : len(predictionWorkloadSteps)-1] {
		updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("p")})
		dashboard = updated.(dashboardModel)
	}
	if got, want := line(), "Prediction (p) 1b/d 20b/m  1h $34.16  8h $273  20d $5466"; got != want {
		t.Fatalf("projection at the last stop = %q, want %q", got, want)
	}
	updated, _ = dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("p")})
	dashboard = updated.(dashboardModel)
	if got, want := line(), "Prediction (p) 50m/d 1b/m  1h $1.71  8h $13.66  20d $273"; got != want {
		t.Fatalf("projection after wrapping = %q, want %q", got, want)
	}
}

func TestRoutingViewCombinesSelectionAndProviderMetrics(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fast", "cheap"}}}, time.Hour)
	routing.setCurrentModel(model)
	routing.endpointCache[model] = []endpointMeta{
		{
			Tag:          "fast",
			Pricing:      endpointPricing{Prompt: 0.000001, Completion: 0.000004, InputCacheRead: 0.0000002},
			Throughput:   120,
			Latency:      350,
			Quantization: "fp8",
		},
		{
			Tag:          "cheap",
			Pricing:      endpointPricing{Prompt: 0.0000005, Completion: 0.000003, InputCacheRead: 0.0000001},
			Throughput:   80,
			Latency:      500,
			Quantization: "int4",
		},
	}
	stats := newStats()
	now := time.Now()
	stats.record(requestRecord{
		Time:             now.Add(-5 * time.Minute),
		Model:            model,
		Provider:         "fast",
		Status:           200,
		TTFT:             250 * time.Millisecond,
		Duration:         1250 * time.Millisecond,
		PromptTokens:     200,
		CachedTokens:     100,
		CompletionTokens: 100, // 100 tokens in 1s = 100 tok/s
	})
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	dashboard.selection = 1
	routing.pin(model, "cheap")

	got := dashboard.renderRouting(dashboard.stats.snapshot(), 170, 20)
	for _, want := range []string{"Routing", "Provider", "Tp", "Lat", "mTp", "mLat", "mApi", "mTool", "◆ cheap", "100", "250"} {
		if !strings.Contains(got, want) {
			t.Fatalf("combined routing table missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"Qtz", "fp8", "int4"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("combined routing table unexpectedly contains %q:\n%s", unwanted, got)
		}
	}
	if strings.Contains(got, "Pricing") {
		t.Fatalf("routing still renders a separate Pricing section:\n%s", got)
	}

	var header string
	for _, line := range strings.Split(ansi.Strip(got), "\n") {
		if strings.HasPrefix(line, "Provider") {
			header = line
			break
		}
	}
	if want := padRight("Provider", reservedLabelWidth) + " "; !strings.HasPrefix(header, want) {
		t.Fatalf("routing provider column is not reserved like Recent:\n got %q\nwant prefix %q", header, want)
	}

	medium := ansi.Strip(dashboard.renderRouting(dashboard.stats.snapshot(), 68, 32))
	if !strings.Contains(medium, "Provider metrics") {
		t.Fatalf("68-cell routing view did not use the compact layout:\n%s", medium)
	}
	for _, want := range []string{"Provider", "Cache", "Tp", "mTp", "Lat", "mLat", "mApi", "mTool"} {
		if !strings.Contains(medium, want) {
			t.Fatalf("68-cell routing table is missing %q:\n%s", want, medium)
		}
	}

	narrow := dashboard.renderRouting(dashboard.stats.snapshot(), 36, 32)
	for _, want := range []string{"mTp", "mLat", "Tp", "Lat", "mApi", "mTool", "100", "250"} {
		if !strings.Contains(ansi.Strip(narrow), want) {
			t.Fatalf("narrow routing view missing %q:\n%s", want, narrow)
		}
	}
}

func TestProviderTableOrderKeyCyclesColumns(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fast", "cheap"}}}, time.Hour)
	routing.setCurrentModel(model)
	stats := newStats()
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	header := func() string {
		t.Helper()
		for _, line := range strings.Split(ansi.Strip(dashboard.renderRouting(stats.snapshot(), 170, 20)), "\n") {
			if strings.Contains(line, "Order ") {
				return line
			}
		}
		return ""
	}
	if got := header(); !strings.Contains(got, "Order Default (o)") {
		t.Fatalf("routing header does not name the routing order:\n%s", got)
	}
	want := []providerSortColumn{
		providerSortMonth,
		providerSortInput, providerSortOutput, providerSortCache, providerSortThroughput,
		providerSortMeasuredThroughput, providerSortLatency, providerSortMeasuredLatency,
		providerSortGPQA, providerSortFuzz, providerSortToolError, providerSortJSONError,
		providerSortAPIError, providerSortMeasuredToolError, providerSortRoute,
	}
	for _, column := range want {
		updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("o")})
		dashboard = updated.(dashboardModel)
		if dashboard.providerSort != column {
			t.Fatalf("after o: sort = %d, want %d", dashboard.providerSort, column)
		}
		if got := header(); !strings.Contains(got, "Order "+column.label()+" (o)") {
			t.Fatalf("routing header does not name %q:\n%s", column.label(), got)
		}
	}
}

func TestProviderTableOrderSortsRowsWithoutTouchingRouting(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fast", "cheap"}}}, time.Hour)
	routing.setCurrentModel(model)
	routing.endpointCache[model] = []endpointMeta{
		{
			Tag:        "fast",
			Pricing:    endpointPricing{Prompt: 0.000002, Completion: 0.000008, InputCacheRead: 0.0000004},
			Throughput: 120,
			Latency:    300,
		},
		{
			Tag:        "cheap",
			Pricing:    endpointPricing{Prompt: 0.0000005, Completion: 0.000002, InputCacheRead: 0.0000001},
			Throughput: 60,
			Latency:    500,
		},
	}
	stats := newStats()
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	press := func(key string) {
		t.Helper()
		updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)})
		dashboard = updated.(dashboardModel)
	}
	// wide renders the full metric table; compact renders one block per provider.
	firstRow := func(width int) string {
		t.Helper()
		plain := ansi.Strip(dashboard.renderRouting(stats.snapshot(), width, 40))
		fast, cheap := strings.Index(plain, "fast"), strings.Index(plain, "cheap")
		switch {
		case fast < 0 || cheap < 0:
			t.Fatalf("routing table lost a provider at width %d:\n%s", width, plain)
			return ""
		case fast < cheap:
			return "fast"
		default:
			return "cheap"
		}
	}
	check := func(column providerSortColumn, want string) {
		t.Helper()
		if dashboard.providerSort != column {
			t.Fatalf("sort = %d, want %d", dashboard.providerSort, column)
		}
		for _, width := range []int{170, 84} {
			if got := firstRow(width); got != want {
				t.Fatalf("%s order at width %d starts with %q, want %q:\n%s",
					column.label(), width, got, want, ansi.Strip(dashboard.renderRouting(stats.snapshot(), width, 20)))
			}
		}
		displayed := dashboard.providers()
		if len(displayed) != 2 || displayed[0] != want {
			t.Fatalf("%s order navigates %v, want %q first", column.label(), displayed, want)
		}
	}

	check(providerSortRoute, "fast")
	press("o") // $Mon: the cheaper monthly bill leads.
	check(providerSortMonth, "cheap")
	press("o") // In: the cheaper prompt price leads.
	check(providerSortInput, "cheap")
	press("o") // Out
	check(providerSortOutput, "cheap")
	press("o") // Cache
	check(providerSortCache, "cheap")
	press("o") // Tp: the higher catalog throughput leads.
	check(providerSortThroughput, "fast")
	press("o") // mTp: nothing measured yet, so the routing order still decides.
	check(providerSortMeasuredThroughput, "fast")
	press("o") // Lat: the lower catalog latency leads.
	check(providerSortLatency, "fast")

	if order := routing.providers(model, nil); len(order) != 2 || order[0] != "fast" {
		t.Fatalf("display ordering rewrote the routing order: %v", order)
	}
	if pinned, _ := routing.pinInfo(model); pinned != "" {
		t.Fatalf("display ordering pinned %q", pinned)
	}
}

func TestProviderTableOrderKeepsSelectionOnProvider(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fast", "cheap"}}}, time.Hour)
	routing.setCurrentModel(model)
	routing.endpointCache[model] = []endpointMeta{
		{Tag: "fast", Pricing: endpointPricing{Prompt: 0.000002, Completion: 0.000008}, Throughput: 120, Latency: 300},
		{Tag: "cheap", Pricing: endpointPricing{Prompt: 0.0000005, Completion: 0.000002}, Throughput: 60, Latency: 500},
	}
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	dashboard.selection = 0

	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("o")})
	dashboard = updated.(dashboardModel)
	if dashboard.selection != 1 {
		t.Fatalf("selection = %d after reordering, want the row now holding fast", dashboard.selection)
	}
	// The selection-bound keys follow the displayed rows: Enter pins the row
	// under the cursor, not the routing order's index.
	updated, _ = dashboard.Update(tea.KeyMsg{Type: tea.KeyEnter})
	dashboard = updated.(dashboardModel)
	if pinned, manual := routing.pinInfo(model); pinned != "fast" || !manual {
		t.Fatalf("Enter pinned %q (manual=%v), want fast", pinned, manual)
	}
}

func TestProviderTableHighlightsSortedColumnName(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	defer lipgloss.SetColorProfile(previous)

	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fast", "cheap"}}}, time.Hour)
	routing.setCurrentModel(model)
	routing.endpointCache[model] = []endpointMeta{
		{Tag: "fast", Pricing: endpointPricing{Prompt: 0.000002, Completion: 0.000008}, Throughput: 120, Latency: 300},
		{Tag: "cheap", Pricing: endpointPricing{Prompt: 0.0000005, Completion: 0.000002}, Throughput: 60, Latency: 500},
	}
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()

	// The wide layout heads the table once, so the mark sits on the header cell.
	tableHeader := func() string {
		t.Helper()
		for _, line := range strings.Split(dashboard.renderRouting(dashboard.stats.snapshot(), 170, 40), "\n") {
			if strings.HasPrefix(ansi.Strip(line), "Provider") {
				return line
			}
		}
		t.Fatal("wide provider table header not found")
		return ""
	}
	// styledCell returns the text style wraps on line, or "" when the line holds
	// no span in that style.
	styledCell := func(line string, style lipgloss.Style) string {
		prefix, suffix := stylePrefixSuffix(style)
		start := strings.Index(line, prefix)
		if start < 0 {
			return ""
		}
		rest := line[start+len(prefix):]
		end := strings.Index(rest, suffix)
		if end < 0 {
			return ""
		}
		return strings.TrimSpace(rest[:end])
	}
	if line := tableHeader(); styledCell(line, keyHintStyle) != "" {
		t.Fatalf("unsorted table marks %q:\n%q", styledCell(line, keyHintStyle), ansi.Strip(line))
	} else if got := styledCell(line, dimStyle); got != "Provider" {
		t.Fatalf("header label is %q, want the dim Provider:\n%q", got, ansi.Strip(line))
	}

	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("o")})
	dashboard = updated.(dashboardModel)
	line := tableHeader()
	if got := styledCell(line, keyHintStyle); got != "$Mon" {
		t.Fatalf("sorted column name is %q, want $Mon:\n%q", got, ansi.Strip(line))
	}

	// The compact layout has no single header row, so each metric line heads
	// itself and marks its own label.
	marked, dimmed := false, false
	for _, line := range strings.Split(dashboard.renderRouting(dashboard.stats.snapshot(), 68, 40), "\n") {
		switch {
		case strings.Contains(ansi.Strip(line), "Cache ") && styledCell(line, keyHintStyle) == "$Mon":
			marked = true
		case strings.Contains(ansi.Strip(line), "Cache ") && styledCell(line, dimStyle) == "$Mon":
			dimmed = true
		}
	}
	if !marked {
		t.Fatal("compact layout does not highlight the sorted column")
	}
	if dimmed {
		t.Fatal("compact layout dims the sorted column's label")
	}
}

func TestKeyHintsUsePanelBorderColor(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	defer lipgloss.SetColorProfile(previous)

	if got, want := keyHintStyle.GetForeground(), panelStyle.GetBorderTopForeground(); got != want {
		t.Fatalf("key hint foreground = %v, want the panel border colour %v", got, want)
	}

	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fast"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	view := dashboard.renderRouting(dashboard.stats.snapshot(), 120, 24)
	prefix, _ := stylePrefixSuffix(keyHintStyle)
	for _, hint := range []string{"  (←/→)", "  (d)", " (o)"} {
		if !strings.Contains(ansi.Strip(view), hint) {
			t.Fatalf("routing pane lost the %q hint:\n%s", hint, ansi.Strip(view))
		}
		if !strings.Contains(view, prefix+hint) {
			t.Fatalf("routing pane does not colour %q like the panel border", hint)
		}
	}

	// The hint lines that spell out the keys carry the same colour, but only on
	// the key and its own parentheses; the explanation stays dim.
	dashboard.width, dashboard.height = 120, 40
	dashboard.resize()
	whole := dashboard.View()
	for _, hint := range []struct{ plain, styled, description string }{
		{"(↑/↓) select", "(↑/↓)", "select"},
		{"(PgUp/PgDn) scroll • (q) quit", "(PgUp/PgDn)", "scroll"},
		{"(s) start/stop", "(s)", "start/stop"},
	} {
		if !strings.Contains(ansi.Strip(whole), hint.plain) {
			t.Fatalf("dashboard lost the %q hint:\n%s", hint.plain, ansi.Strip(whole))
		}
		if !strings.Contains(whole, prefix+hint.styled) {
			t.Fatalf("dashboard does not colour %q like the panel border", hint.styled)
		}
		if strings.Contains(whole, prefix+hint.description) {
			t.Fatalf("dashboard paints the %q description with the key", hint.description)
		}
	}
}

func TestRoutingHeaderKeepsOrderIndicatorInsidePane(t *testing.T) {
	const model, otherModel = "deepseek/deepseek-v4.1-flash", "moonshotai/kimi-k3"
	stats := newStats()
	stats.record(requestRecord{Time: time.Now(), Model: model, Provider: "cheap"})
	stats.record(requestRecord{Time: time.Now().Add(-time.Minute), Model: otherModel, Provider: "p2"})
	routing := newRoutingState(map[string]providerConfig{
		model:      {Order: []string{"fast", "cheap"}},
		otherModel: {Order: []string{"p2"}},
	}, time.Hour)
	routing.setCurrentModel(model)
	routing.pin(model, "cheap")
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("o")})
	dashboard = updated.(dashboardModel)

	header := func(width int) string {
		t.Helper()
		for _, line := range strings.Split(ansi.Strip(dashboard.renderRouting(dashboard.stats.snapshot(), width, 24)), "\n") {
			if strings.Contains(line, "Pin    ") {
				return line
			}
		}
		t.Fatalf("routing view at width %d has no pin line", width)
		return ""
	}
	for _, width := range []int{36, 40, 48, 60, 80, 120} {
		line := header(width)
		if got := lipgloss.Width(line); got > width {
			t.Fatalf("routing header is %d cells wide at width %d:\n%q", got, width, line)
		}
	}
	// The counter, the order indicator, the model, and the pin appear in that
	// order, so the two states read before the name they qualify.
	wide := header(120)
	positions := []string{"[1/2 Tab]", "Order $Mon (o)", "Model  " + model, "Pin    cheap (manual)"}
	previous := -1
	for _, segment := range positions {
		at := strings.Index(wide, segment)
		if at < 0 {
			t.Fatalf("wide routing header is missing %q:\n%q", segment, wide)
		}
		if at < previous {
			t.Fatalf("routing header puts %q out of order:\n%q", segment, wide)
		}
		previous = at
	}
	// A narrow pane keeps the model and the pin, dropping the indicator first.
	if line := header(40); strings.Contains(line, "Order ") || !strings.Contains(line, "Pin    cheap (manual)") {
		t.Fatalf("narrow routing header kept the wrong labels:\n%q", line)
	}
}

func TestProviderTableScopesObservedMetricsToProvider(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	defer lipgloss.SetColorProfile(previous)
	const model = "author/model"
	now := time.Now()
	stats := newStats()
	for _, record := range []requestRecord{
		{Time: now, Model: model, Provider: "healthy", Status: 200, ToolCalls: 1, TTFT: 200 * time.Millisecond, PromptTokens: 100, CachedTokens: 75},
		{Time: now.Add(-31 * time.Minute), Model: model, Provider: "healthy", Status: 500, Err: true, ToolCalls: 1},
		{Time: now, Model: model, Provider: "failing", Status: 500, Err: true, TTFT: 800 * time.Millisecond, PromptTokens: 100},
		{Time: now, Model: model, Provider: "failing", Status: 500, Err: true, ToolCalls: 1, TTFT: 1200 * time.Millisecond, PromptTokens: 100},
		{Time: now, Model: "other/model", Provider: "healthy", Status: 500, Err: true, ToolCalls: 1},
	} {
		stats.record(record)
	}
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"healthy", "failing"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	dashboard.model = model
	dashboard.selection = -1
	for _, width := range []int{59, 84, 160} {
		colored := dashboard.renderProviderTable(stats.snapshot(), width, 100)
		if strings.Contains(ansi.Strip(colored), "Cache%") {
			t.Fatalf("provider table still shows Cache%% at width %d", width)
		}
		for _, want := range []string{
			errorStyle.Render("100.0%"),
			lipgloss.NewStyle().Foreground(gradientColor(1)).Render("200"),
		} {
			if !strings.Contains(colored, want) {
				t.Fatalf("missing colored metric %q at width %d: %q", want, width, colored)
			}
		}
		for _, field := range strings.Fields(ansi.Strip(colored)) {
			if field == "0.0%" {
				t.Fatalf("zero error rate still visible at width %d: %q", width, colored)
			}
		}
	}

	view := ansi.Strip(dashboard.renderRouting(stats.snapshot(), 160, 24))
	rows := make(map[string]string)
	for _, line := range strings.Split(view, "\n") {
		for _, provider := range []string{"healthy", "failing"} {
			if strings.Contains(line, provider) {
				rows[provider] = line
			}
		}
	}
	if strings.Contains(rows["healthy"], "0.0%") {
		t.Fatalf("healthy API/tool rates should be blank: %q", rows["healthy"])
	}
	if strings.Contains(rows["healthy"], "50.0%") {
		t.Fatalf("expired API/tool error leaked into healthy row: %q", rows["healthy"])
	}
	if !strings.Contains(rows["healthy"], "200") {
		t.Fatalf("healthy mLat missing from its row: %q", rows["healthy"])
	}
	if got := strings.Count(rows["failing"], "100.0%"); got != 2 {
		t.Fatalf("failing API/tool rates = %q, want two 100.0%% values:\n%s", rows["failing"], view)
	}
	for _, field := range strings.Fields(rows["failing"]) {
		if field == "0%" {
			t.Fatalf("zero cache-hit rate should be blank: %q", rows["failing"])
		}
	}
}

func TestProviderTableUsesMetricSpecificWidths(t *testing.T) {
	rows := [][]string{
		{"Provider", "In", "Out", "Cache", "Tp", "mTp", "Lat", "mLat"},
		{"  siliconflow/fp8", "0.15", "0.60", "0.020", "119", "138", "1040", "4623"},
	}
	const width = 100
	columnWidths := providerTableColumnWidths(rows, width)
	header := renderProviderTableRow(rows[0], columnWidths, width)
	values := renderProviderTableRow(rows[1], columnWidths, width)

	for _, want := range rows[0] {
		if !strings.Contains(header, want) {
			t.Fatalf("provider header truncates %q at width %d:\n%s", want, width, header)
		}
	}
	for _, want := range rows[1] {
		if !strings.Contains(values, want) {
			t.Fatalf("provider row truncates %q at width %d:\n%s", want, width, values)
		}
	}
	for _, line := range []string{header, values} {
		if got := lipgloss.Width(line); got > width {
			t.Fatalf("provider row width = %d, want <= %d:\n%s", got, width, line)
		}
		if strings.Contains(line, "…") {
			t.Fatalf("provider row is still ellipsized at width %d:\n%s", width, line)
		}
	}
}

func TestExpandedProviderTableFitsAllConsolidatedMetrics(t *testing.T) {
	rows := [][]string{
		{"Provider", "In", "Out", "Cache", "Tp", "mTp", "Lat", "mLat", "mApi", "mTool"},
		{"  provider", "0.15", "0.60", "0.020", "119", "138", "1040", "4623", "100.0%", "100.0%"},
	}
	const width = 140
	columnWidths := providerTableColumnWidths(rows, width)
	header := renderProviderTableRow(rows[0], columnWidths, width)
	values := renderProviderTableRow(rows[1], columnWidths, width)

	for _, want := range rows[0] {
		if !strings.Contains(header, want) {
			t.Fatalf("consolidated header truncates %q at width %d:\n%s", want, width, header)
		}
	}
	for _, want := range rows[1] {
		if !strings.Contains(values, want) {
			t.Fatalf("consolidated row truncates %q at width %d:\n%s", want, width, values)
		}
	}
	for _, line := range []string{header, values} {
		if got := lipgloss.Width(line); got > width {
			t.Fatalf("consolidated row width = %d, want <= %d:\n%s", got, width, line)
		}
		if strings.Contains(line, "…") {
			t.Fatalf("consolidated row is ellipsized at width %d:\n%s", width, line)
		}
	}
}

func TestRoutingSelectionHighlightsRow(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"fast", "cheap"}}}, time.Hour)
	routing.setCurrentModel(model)
	routing.endpointCache[model] = []endpointMeta{
		{Tag: "fast", Pricing: endpointPricing{Prompt: 0.000001, Completion: 0.000004, InputCacheRead: 0.0000002}, Throughput: 120, Latency: 350},
		{Tag: "cheap", Pricing: endpointPricing{Prompt: 0.0000005, Completion: 0.000003, InputCacheRead: 0.0000001}, Throughput: 80, Latency: 500},
	}
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	dashboard.selection = 1

	// Tests run without a TTY, so lipgloss would otherwise render no ANSI at
	// all; pin a color profile so the highlight is actually emitted.
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	defer lipgloss.SetColorProfile(prev)

	const (
		selBg   = "\x1b[48;5;237m"
		ansiRst = "\x1b[0m"
	)
	assertHighlighted := func(line string, width int) {
		t.Helper()
		if !strings.HasPrefix(line, selBg) {
			t.Fatalf("selected row does not start with the highlight:\n%q", line)
		}
		if !strings.HasSuffix(line, ansiRst) {
			t.Fatalf("selected row does not close the highlight:\n%q", line)
		}
		// The background must span the whole row: every reset the styled cells
		// embed has to re-assert it, not just the trailling one.
		if strings.Contains(strings.ReplaceAll(strings.TrimSuffix(line, ansiRst), ansiRst+selBg, ""), ansiRst) {
			t.Fatalf("highlight breaks at a cell reset instead of covering the row:\n%q", line)
		}
		if got := lipgloss.Width(line); got != width {
			t.Fatalf("selected row width = %d, want %d:\n%q", got, width, line)
		}
	}

	check := func(view string, width int) {
		t.Helper()
		for _, line := range strings.Split(view, "\n") {
			switch {
			case strings.Contains(line, "cheap"):
				assertHighlighted(line, width)
			case strings.Contains(line, "fast"):
				if strings.Contains(line, selBg) {
					t.Fatalf("unselected row is highlighted:\n%q", line)
				}
			}
		}
	}

	check(dashboard.renderRouting(dashboard.stats.snapshot(), 100, 20), 100)
	check(dashboard.renderRouting(dashboard.stats.snapshot(), 36, 20), 36)
}

func TestProviderMeasuredMetricsRespectsTTL(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	records := []requestRecord{
		{
			Time:             now.Add(-10 * time.Minute),
			Model:            model,
			Provider:         "fast",
			Status:           200,
			TTFT:             200 * time.Millisecond,
			Duration:         1200 * time.Millisecond,
			CompletionTokens: 100, // 100 TPS
		},
		{
			Time:             now.Add(-20 * time.Minute),
			Model:            model,
			Provider:         "fast",
			Status:           200,
			TTFT:             400 * time.Millisecond,
			Duration:         1400 * time.Millisecond,
			CompletionTokens: 50, // 50 TPS
		},
		{
			Time:             now.Add(-31 * time.Minute), // expired (TTL 30m)
			Model:            model,
			Provider:         "fast",
			Status:           200,
			TTFT:             1000 * time.Millisecond,
			Duration:         2000 * time.Millisecond,
			CompletionTokens: 10,
		},
		{
			Time:             now.Add(-5 * time.Minute),
			Model:            "other/model",
			Provider:         "fast",
			Status:           200,
			TTFT:             100 * time.Millisecond,
			Duration:         600 * time.Millisecond,
			CompletionTokens: 100,
		},
		{
			Time:             now.Add(-5 * time.Minute),
			Model:            model,
			Provider:         "fast",
			Status:           500,
			Err:              true,
			TTFT:             50 * time.Millisecond,
			Duration:         100 * time.Millisecond,
			CompletionTokens: 500,
		},
	}

	tps, lat := providerMeasuredMetrics(records, model, "fast", now)
	if tps != 75 { // Interpolated P50 of 50 and 100.
		t.Fatalf("measured TPS = %v, want 75", tps)
	}
	if lat != 300 { // Interpolated P50 time to first token of 200ms and 400ms.
		t.Fatalf("measured Lat = %v, want 300", lat)
	}

	tpsCheap, latCheap := providerMeasuredMetrics(records, model, "cheap", now)
	if tpsCheap != 0 || latCheap != 0 {
		t.Fatalf("expected 0 for unrequested provider, got tps=%v, lat=%v", tpsCheap, latCheap)
	}
}

func TestProviderMeasuredMetricsIgnoresBenchmarkPings(t *testing.T) {
	const model = "author/model"
	now := time.Date(2026, time.November, 23, 18, 0, 0, 0, time.UTC)
	records := []requestRecord{
		{
			Time:             now.Add(-time.Minute),
			Model:            model,
			Provider:         "provider",
			Status:           200,
			TTFT:             200 * time.Millisecond,
			Duration:         time.Second,
			CompletionTokens: 100,
		},
		{
			Time:             now.Add(-time.Minute),
			Model:            model,
			Provider:         "provider",
			Status:           200,
			TTFT:             50 * time.Microsecond,
			Duration:         100 * time.Microsecond,
			CompletionTokens: 64,
			Benchmark:        true,
		},
	}
	tps, latency := providerMeasuredMetrics(records, model, "provider", now)
	if tps != 125 {
		t.Fatalf("measured TPS = %v, want the 125 client tokens/s", tps)
	}
	if latency != 200 {
		t.Fatalf("measured latency = %v, want the 200ms client TTFT", latency)
	}
}

func TestActiveModelsOrdersByRecencyWithinWindow(t *testing.T) {
	now := time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
	snap := statsSnapshot{Records: []requestRecord{
		{Time: now.Add(-2 * time.Minute), Model: "a/b"},
		{Time: now.Add(-30 * time.Second), Model: "c/d"},
		{Time: now.Add(-11 * time.Minute), Model: "e/f"},
		{Time: now.Add(-time.Minute), Model: "a/b"},
		// A startup benchmark ping is not a request the user sent, so it must
		// not open a tab for the model it measured.
		{Time: now.Add(-10 * time.Second), Model: "g/h", Provider: "p", Status: 200, Benchmark: true},
	}}
	got := activeModels(snap, now)
	want := []string{"c/d", "a/b"}
	if !slices.Equal(got, want) {
		t.Fatalf("active models = %v, want %v", got, want)
	}
}

func TestSyncModelKeepsSelectedModelWhileOthersActive(t *testing.T) {
	const modelA, modelB = "a/b", "c/d"
	stats := newStats()
	now := time.Now()
	stats.record(requestRecord{Time: now, Model: modelA, Provider: "p1"})
	routing := newRoutingState(map[string]providerConfig{
		modelA: {Order: []string{"p1"}},
		modelB: {Order: []string{"p2"}},
	}, time.Hour)
	routing.setCurrentModel(modelA)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	if dashboard.model != modelA {
		t.Fatalf("initial model = %q, want %q", dashboard.model, modelA)
	}

	// A concurrent request for another model must not yank the panel away.
	stats.record(requestRecord{Time: now.Add(time.Second), Model: modelB, Provider: "p2"})
	dashboard.syncModel()
	if dashboard.model != modelA {
		t.Fatalf("panel switched to %q while %q still active", dashboard.model, modelA)
	}
	if len(dashboard.activeModels) != 2 {
		t.Fatalf("active models = %v, want 2 entries", dashboard.activeModels)
	}

	// Tab cycles to the other model.
	updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyTab})
	tabbed := updated.(dashboardModel)
	if tabbed.model != modelB {
		t.Fatalf("Tab switched to %q, want %q", tabbed.model, modelB)
	}
}

func TestSyncModelFallsBackWhenDisplayedModelGoesStale(t *testing.T) {
	const modelA, modelB = "a/b", "c/d"
	stats := newStats()
	// modelA is already outside the active window; syncModel falls back to the
	// last requested model for the initial display.
	stats.record(requestRecord{Time: time.Now().Add(-activeModelWindow - time.Minute), Model: modelA, Provider: "p1"})
	routing := newRoutingState(map[string]providerConfig{
		modelA: {Order: []string{"p1"}},
		modelB: {Order: []string{"p2"}},
	}, time.Hour)
	routing.setCurrentModel(modelA)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	if dashboard.model != modelA {
		t.Fatalf("initial model = %q, want %q", dashboard.model, modelA)
	}

	// modelA has no recent request; the panel falls back to modelB.
	stats.record(requestRecord{Time: time.Now(), Model: modelB, Provider: "p2"})
	dashboard.syncModel()
	if dashboard.model != modelB {
		t.Fatalf("stale model kept: %q, want %q", dashboard.model, modelB)
	}
}

func TestSyncModelPreservesSelectionWhenModelStaysStale(t *testing.T) {
	const model = "a/b"
	stats := newStats()
	// model is outside the active window; routing.current() keeps it displayed.
	stats.record(requestRecord{Time: time.Now().Add(-activeModelWindow - time.Minute), Model: model, Provider: "p1"})
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"p1", "p2"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	if dashboard.model != model {
		t.Fatalf("initial model = %q, want %q", dashboard.model, model)
	}
	// The user moves the selection away from the pinned provider.
	dashboard.selection = 1
	// Ticks keep coming while the model stays stale; the selection must survive.
	dashboard.syncModel()
	if dashboard.model != model {
		t.Fatalf("stale model was switched away: %q, want %q", dashboard.model, model)
	}
	if dashboard.selection != 1 {
		t.Fatalf("selection reset to %d, want 1", dashboard.selection)
	}
}

func TestRoutingShowsActiveModelCounter(t *testing.T) {
	const modelA, modelB = "a/b", "c/d"
	stats := newStats()
	now := time.Now()
	stats.record(requestRecord{Time: now.Add(-time.Minute), Model: modelB, Provider: "p2"})
	stats.record(requestRecord{Time: now, Model: modelA, Provider: "p1"})
	routing := newRoutingState(map[string]providerConfig{
		modelA: {Order: []string{"p1"}},
		modelB: {Order: []string{"p2"}},
	}, time.Hour)
	routing.setCurrentModel(modelA)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	got := dashboard.renderRouting(dashboard.stats.snapshot(), 60, 12)
	if !strings.Contains(got, "[1/2 Tab]") {
		t.Fatalf("routing panel missing active model counter:\n%s", got)
	}
	if !strings.Contains(got, "(Tab) switch") {
		t.Fatalf("routing panel missing Tab hint:\n%s", got)
	}
}

// Pooled benchmark results carry no latency, so they rank providers but must
// never land in the display cache: a pooled entry stamped as just-tested
// blanked mLat behind a fresh timestamp, and it re-armed the freshness window
// of providers the run never tested.
func TestKeyAStoresFreshResultsNotPooledOnes(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {
		Order:     []string{"tested", "pooled"},
		UpdatedAt: time.Now(),
	}}, time.Hour)
	routing.setCurrentModel(model)
	stats := newStats()
	// "tested" already has pooled history and "pooled" exists only there, the
	// way a provider cancelled by the run's deadline does.
	stats.addBenchmarkSampleLocked(model, "tested", benchmarkSample{Time: time.Now(), TPS: 150, TTFTms: 300})
	stats.addBenchmarkSampleLocked(model, "pooled", benchmarkSample{Time: time.Now(), TPS: 90, TTFTms: 200})
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	dashboard.testAllProviders = func(string, []string) []providerTestResult {
		return []providerTestResult{
			{provider: "tested", tps: 100, ttft: 250 * time.Millisecond, latency: 2 * time.Second, samples: 3},
		}
	}

	updated, cmd := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	updated, _ = updated.(dashboardModel).Update(cmd())
	result := updated.(dashboardModel)

	r, fresh := result.testResultFor(model, "tested")
	if !fresh || r.latency != 2*time.Second || r.tps != 100 {
		t.Fatalf("testResults for tested = %+v fresh=%v, want the run's own measurement", r, fresh)
	}
	if _, ok := result.testResults[testResultKey(model, "pooled")]; ok {
		t.Fatal("a pool-only provider was stored as freshly tested, re-arming its freshness window")
	}
}

// The measured columns describe successful requests from the last 30 minutes.
// Intermittent errors are a separate reliability signal: they must not erase
// valid measurements from later successful requests.
func TestRoutingTableKeepsMeasuredColumnsAlongsideRecentErrors(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	routing := newRoutingState(map[string]providerConfig{model: {
		Order:     []string{"failing", "steady"},
		UpdatedAt: time.Now(),
	}}, time.Hour)
	routing.setCurrentModel(model)
	routing.endpointCache[model] = []endpointMeta{{Tag: "failing"}, {Tag: "steady"}}
	stats := newStats()
	now := time.Now()
	for _, record := range []requestRecord{
		// The provider answered, was rate-limited, and then recovered.
		{Time: now.Add(-10 * time.Minute), Model: model, Provider: "failing", Status: 200, TTFT: 2 * time.Second, Duration: 4 * time.Second, CompletionTokens: 100},
		{Time: now.Add(-2 * time.Minute), Model: model, Provider: "failing", Status: 429, Err: true, Duration: 100 * time.Millisecond},
		{Time: now.Add(-time.Minute), Model: model, Provider: "failing", Status: 200, TTFT: 2 * time.Second, Duration: 4 * time.Second, CompletionTokens: 100},
		{Time: now.Add(-time.Minute), Model: model, Provider: "steady", Status: 200, Duration: 3 * time.Second, CompletionTokens: 150},
	} {
		stats.record(record)
	}
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	stripped := ansi.Strip(dashboard.renderRouting(stats.snapshot(), 140, 20))
	lines := map[string]string{}
	for _, line := range strings.Split(stripped, "\n") {
		if strings.Contains(line, "failing") {
			lines["failing"] = line
		}
		if strings.Contains(line, "steady") {
			lines["steady"] = line
		}
	}
	if !strings.Contains(lines["failing"], "50") || !strings.Contains(lines["failing"], "2000") {
		t.Fatalf("a recent 429 erased successful measurements:\n%s", lines["failing"])
	}
	if !strings.Contains(lines["steady"], "50") {
		t.Fatalf("healthy provider lost its measured throughput:\n%s", lines["steady"])
	}

	compact := ansi.Strip(dashboard.renderRouting(stats.snapshot(), 36, 30))
	failingStart := strings.Index(compact, "failing")
	steadyStart := strings.Index(compact, "steady")
	if failingStart < 0 || steadyStart <= failingStart {
		t.Fatalf("compact provider rows are missing:\n%s", compact)
	}
	failingBlock := compact[failingStart:steadyStart]
	if !strings.Contains(failingBlock, "mTp 50") || !strings.Contains(failingBlock, "mLat 2000") {
		t.Fatalf("compact view erased successful measurements after a 429:\n%s", failingBlock)
	}
}

// A benchmark round cancelled by orr's own gate has no response status, and
// aborting it says nothing about the provider. Such records must not count as
// API errors — neither in the share that drives automatic selection nor in
// the rate the performance table shows.
func TestCancelledRoundsAreNotAPIErrors(t *testing.T) {
	const model = "author/model"
	now := time.Now()
	records := []requestRecord{
		{Time: now.Add(-time.Minute), Model: model, Provider: "slow", Status: 200, Duration: 2 * time.Second},
		{Time: now.Add(-time.Minute), Model: model, Provider: "slow", Status: 200, Duration: 2 * time.Second},
		// The gate closed while the third round was in flight.
		{Time: now, Model: model, Provider: "slow", Duration: 3 * time.Second},
		{Time: now, Model: model, Provider: "answering", Status: 500, Err: true, Duration: time.Second},
	}
	rates := providerAPIErrorRates(records, model, now)
	if rates["slow"] != 0 {
		t.Fatalf("slow error share = %v, want 0: orr's cancelled round is not the provider failing", rates["slow"])
	}
	if rates["answering"] != 1 {
		t.Fatalf("answering error share = %v, want 1 for a provider that answered with an error", rates["answering"])
	}
	api, _ := groupErrorRates(records)
	if api != "33.3%" {
		t.Fatalf("group API error rate = %q, want 33.3%% over the three answered requests, with the cancelled one ignored", api)
	}
}

// The speed/price slider is the dashboard's live control over automatic
// selection: each press re-picks the pin from measurements already held, and the
// position is mirrored into stats so it outlives the process.
func TestTimeWeightSliderMovesPinAndPersists(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	defer lipgloss.SetColorProfile(previous)

	const model = "moonshotai/kimi-k3"
	now := time.Now()
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"cheap", "fast"}}}, time.Hour)
	routing.setCurrentModel(model)
	routing.now = func() time.Time { return now }
	routing.endpointCache[model] = []endpointMeta{
		{Tag: "cheap", Pricing: testPricing(0.4, 1.6, 0.04)},
		{Tag: "fast", Pricing: testPricing(1.5, 6, 0.15)},
	}
	stats := newStats()
	stats.addBenchmarkSampleLocked(model, "cheap", benchmarkSample{Time: now, TPS: 200, TTFTms: 500})
	stats.addBenchmarkSampleLocked(model, "fast", benchmarkSample{Time: now, TPS: 500, TTFTms: 150})
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	press := func(key tea.KeyType, times int) {
		t.Helper()
		for range times {
			updated, _ := dashboard.Update(tea.KeyMsg{Type: key})
			dashboard = updated.(dashboardModel)
		}
	}
	// The lit stop keeps the terminal's default foreground, like the model and
	// pin labels, so the other names are the ones carrying the dim style.
	dimPrefix, _ := stylePrefixSuffix(dimStyle)
	assertLit := func(name string) {
		t.Helper()
		raw := dashboard.renderRouting(stats.snapshot(), 100, 24)
		if !strings.Contains(ansi.Strip(raw), name) {
			t.Fatalf("%q is missing from the control:\n%s", name, ansi.Strip(raw))
		}
		if strings.Contains(raw, dimPrefix+name) {
			t.Fatalf("%q is dim, want the selected style:\n%s", name, ansi.Strip(raw))
		}
	}

	// The control sits one blank line under the two key hint lines.
	lines := strings.Split(ansi.Strip(dashboard.renderRouting(stats.snapshot(), 100, 24)), "\n")
	hint, slider := -1, -1
	for i, line := range lines {
		if strings.Contains(line, "(↑/↓) select") {
			hint = i
		}
		if strings.Contains(line, "Speed/price") {
			slider = i
		}
	}
	if hint < 0 || slider != hint+3 {
		t.Fatalf("speed/price control is on line %d, want line %d, one blank line under the key hint lines:\n%s",
			slider, hint+3, strings.Join(lines, "\n"))
	}
	if !strings.Contains(lines[slider], "price · balanced · performance") {
		t.Fatalf("slider does not name its three stops: %q", lines[slider])
	}
	if !strings.Contains(lines[slider], "(←/→)") {
		t.Fatalf("slider does not carry its own keys: %q", lines[slider])
	}
	// The hint no longer repeats the speed/price keys; the control line owns
	// them, so they survive the hint truncating in a narrow pane.
	if hintLine := ansi.Strip(lines[hint]); strings.Contains(hintLine, "speed/price") || strings.Contains(hintLine, "←/→") {
		t.Fatalf("key hint still repeats the speed/price keys: %q", hintLine)
	}
	// The exponents are gone: the control offers named stops, and the current
	// one is the only position the pane has to show.
	assertLit("balanced")
	// A pane too narrow for all three names keeps the current stop and its keys.
	narrow := ansi.Strip(dashboard.renderRouting(stats.snapshot(), 28, 24))
	if !strings.Contains(narrow, "balanced") || strings.Contains(narrow, " · ") || !strings.Contains(narrow, "(←/→)") {
		t.Fatalf("narrow pane did not fall back to the current stop with its keys:\n%s", narrow)
	}
	for _, line := range strings.Split(narrow, "\n") {
		if got := lipgloss.Width(line); got > 28 {
			t.Fatalf("narrow routing pane line is %d cells wide, want at most 28: %q", got, line)
		}
	}

	press(tea.KeyRight, 5)
	if got := routing.currentTimeWeight(); got != benchmarkTimeWeightMax {
		t.Fatalf("weight after 5 right presses = %v, want %v", got, benchmarkTimeWeightMax)
	}
	if got := stats.currentTimeWeight(); got != benchmarkTimeWeightMax {
		t.Fatalf("persisted weight = %v, want %v", got, benchmarkTimeWeightMax)
	}
	if pin, manual := routing.pinInfo(model); pin != "fast" || manual {
		t.Fatalf("pin at the speed end = %q manual=%t, want automatic fast", pin, manual)
	}
	assertLit("performance")

	// The other end is price alone: the exponent drops duration out of the
	// score, so the cheapest provider wins however slow it is.
	press(tea.KeyLeft, 5)
	if got := routing.currentTimeWeight(); got != benchmarkTimeWeightMin {
		t.Fatalf("weight after 5 left presses = %v, want %v", got, benchmarkTimeWeightMin)
	}
	if got := stats.currentTimeWeight(); got != benchmarkTimeWeightMin {
		t.Fatalf("persisted weight = %v, want %v", got, benchmarkTimeWeightMin)
	}
	if pin, manual := routing.pinInfo(model); pin != "cheap" || manual {
		t.Fatalf("pin at the price end = %q manual=%t, want automatic cheap", pin, manual)
	}
	assertLit("price")

	// Both ends hold: extra presses do not run past the control's range.
	press(tea.KeyLeft, 5)
	if got := routing.currentTimeWeight(); got != benchmarkTimeWeightMin {
		t.Fatalf("weight ran past the price end: %v", got)
	}
	press(tea.KeyRight, 5)
	if got := routing.currentTimeWeight(); got != benchmarkTimeWeightMax {
		t.Fatalf("weight ran past the speed end: %v", got)
	}
}

// A manual pin outranks the slider: the control still moves and persists, but
// the user's chosen provider stays selected.
func TestTimeWeightSliderLeavesManualPinAlone(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	now := time.Now()
	routing := newRoutingState(map[string]providerConfig{model: {
		Order:     []string{"cheap", "fast"},
		ManualPin: "fast",
	}}, time.Hour)
	routing.setCurrentModel(model)
	routing.now = func() time.Time { return now }
	routing.endpointCache[model] = []endpointMeta{
		{Tag: "cheap", Pricing: testPricing(0.4, 1.6, 0.04)},
		{Tag: "fast", Pricing: testPricing(1.5, 6, 0.15)},
	}
	stats := newStats()
	stats.addBenchmarkSampleLocked(model, "cheap", benchmarkSample{Time: now, TPS: 200, TTFTms: 500})
	stats.addBenchmarkSampleLocked(model, "fast", benchmarkSample{Time: now, TPS: 500, TTFTms: 150})
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()

	for range 40 {
		updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyLeft})
		dashboard = updated.(dashboardModel)
	}
	if got := routing.currentTimeWeight(); got != benchmarkTimeWeightMin {
		t.Fatalf("weight under a manual pin = %v, want %v", got, benchmarkTimeWeightMin)
	}
	if pin, manual := routing.pinInfo(model); pin != "fast" || !manual {
		t.Fatalf("manual pin after moving the slider = %q manual=%t, want fast", pin, manual)
	}
}

// The degradation switch is a dashboard preference like the speed/price stop:
// `d` flips it, the pane names it next to the key hint, and stats carries it
// across a restart.
func TestDegradationToggleFlipsAndPersists(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	defer lipgloss.SetColorProfile(previous)

	const model = "moonshotai/kimi-k3"
	now := time.Now()
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"cheap", "fast"}}}, time.Hour)
	routing.setCurrentModel(model)
	routing.now = func() time.Time { return now }
	stats := newStats()
	cfg := config{DegradationThreshold: defaultDegradationThreshold, DegradationWindow: defaultDegradationWindow}
	dashboard := newDashboard(cfg, stats, routing)
	dashboard.syncModel()

	press := func() {
		t.Helper()
		updated, _ := dashboard.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")})
		dashboard = updated.(dashboardModel)
	}

	raw := ansi.Strip(dashboard.renderRouting(stats.snapshot(), 200, 24))
	if !strings.Contains(raw, "Degradation recovery  on  60% / 2m  (d)") {
		t.Fatalf("routing pane does not show the watch and its rule:\n%s", raw)
	}
	// d is named by the switch line, not repeated in the key hint above it.
	if strings.Contains(raw, "(d) degradation recovery") {
		t.Fatalf("key hint repeats the d switch:\n%s", raw)
	}
	if !strings.Contains(raw, "(r) reload provider list") {
		t.Fatalf("key hint does not name the reload key:\n%s", raw)
	}
	// The enabled state keeps the terminal's foreground, like the model and pin
	// labels; the disabled state is one of the dim labels.
	dimPrefix, _ := stylePrefixSuffix(dimStyle)
	styled := dashboard.renderRouting(stats.snapshot(), 200, 24)
	if strings.Contains(styled, dimPrefix+"on") {
		t.Fatalf("enabled state is dim, want the selected style:\n%s", ansi.Strip(styled))
	}

	press()
	if routing.degradationEnabled() || stats.degradationEnabled() {
		t.Fatal("d did not turn the watch off in routing and stats")
	}
	if raw := ansi.Strip(dashboard.renderRouting(stats.snapshot(), 200, 24)); !strings.Contains(raw, "Degradation recovery  off  (d)") {
		t.Fatalf("routing pane still shows the watch on:\n%s", raw)
	}
	if styled := dashboard.renderRouting(stats.snapshot(), 200, 24); !strings.Contains(styled, dimPrefix+"off") {
		t.Fatalf("disabled state is not dim:\n%q", styled)
	}

	checks := 0
	dashboard.checkDegradation = func(got string) {
		checks++
		if got != model {
			t.Fatalf("check ran for %q, want %q", got, model)
		}
	}
	press()
	if !routing.degradationEnabled() || !stats.degradationEnabled() {
		t.Fatal("d did not turn the watch back on")
	}
	if checks != 1 {
		t.Fatalf("turning the watch on ran %d checks, want 1", checks)
	}
}

// The switch has to stay readable in a pane too narrow for its rule, it must
// keep its key when the key hint above has already truncated, and it must never
// exceed the space it was given.
func TestDegradationLineFitsNarrowPanes(t *testing.T) {
	cfg := config{DegradationThreshold: 0.6, DegradationWindow: 2 * time.Minute}
	if got := ansi.Strip(renderDegradationLine(false, cfg, 80)); got != "Degradation recovery  off  (d)" {
		t.Fatalf("off line = %q", got)
	}
	if got := ansi.Strip(renderDegradationLine(true, cfg, 80)); got != "Degradation recovery  on  60% / 2m  (d)" {
		t.Fatalf("on line = %q", got)
	}
	if got := ansi.Strip(renderDegradationLine(true, cfg, 30)); got != "Degradation recovery  on  (d)" {
		t.Fatalf("narrow line = %q, want the rule dropped first", got)
	}
	if got := ansi.Strip(renderDegradationLine(true, cfg, 20)); got != "on  (d)" {
		t.Fatalf("narrower line = %q, want the label dropped before the key", got)
	}
	if got := ansi.Strip(renderDegradationLine(true, cfg, 3)); got != "(d)" {
		t.Fatalf("narrowest line = %q, want the key kept", got)
	}
	for _, width := range []int{30, 16, 12, 3, 1} {
		if got := lipgloss.Width(renderDegradationLine(true, cfg, width)); got > width {
			t.Fatalf("line at width %d is %d cells: %q", width, got, ansi.Strip(renderDegradationLine(true, cfg, width)))
		}
	}
}

// The e2e harness configures a 300ms window, so the pane must show it rather
// than reporting a zero-length window for a watch that is judging one.
func TestShortDurationKeepsSubSecondWindows(t *testing.T) {
	for _, test := range []struct {
		in   time.Duration
		want string
	}{
		{0, ""},
		{-time.Second, ""},
		{300 * time.Millisecond, "300ms"},
		{90 * time.Second, "90s"},
		{2 * time.Minute, "2m"},
		{3 * time.Hour, "3h"},
	} {
		if got := shortDuration(test.in); got != test.want {
			t.Fatalf("shortDuration(%v) = %q, want %q", test.in, got, test.want)
		}
	}
	cfg := config{DegradationThreshold: 0.6, DegradationWindow: 300 * time.Millisecond}
	if got := ansi.Strip(renderDegradationLine(true, cfg, 80)); got != "Degradation recovery  on  60% / 300ms  (d)" {
		t.Fatalf("sub-second line = %q", got)
	}
}

// The speed/price control carries its own keys, so a pane too narrow for the key
// hint still says how to move it. It gives up the other stop names first, then
// the label, then the lit stop, and never the keys.
func TestTimeWeightLineKeepsItsKeysInNarrowPanes(t *testing.T) {
	for _, test := range []struct {
		width int
		want  string
	}{
		{60, "Speed/price  price · balanced · performance  (←/→)"},
		{28, "Speed/price  balanced  (←/→)"},
		{20, "balanced  (←/→)"},
		{12, "(←/→)"},
		{4, "Spe…"},
	} {
		got := ansi.Strip(renderTimeWeightSlider(defaultBenchmarkTimeWeight, test.width))
		if got != test.want {
			t.Fatalf("line at width %d = %q, want %q", test.width, got, test.want)
		}
		if width := lipgloss.Width(got); width > test.width {
			t.Fatalf("line at width %d is %d cells: %q", test.width, width, got)
		}
	}
}

func pressKey(t *testing.T, dashboard dashboardModel, msg tea.KeyMsg) (dashboardModel, tea.Cmd) {
	t.Helper()
	updated, cmd := dashboard.Update(msg)
	return updated.(dashboardModel), cmd
}

func typeKey(t *testing.T, dashboard dashboardModel, text string) dashboardModel {
	t.Helper()
	dashboard, _ = pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(text)})
	return dashboard
}

func pickerIDs(models []catalogModel) []string {
	ids := make([]string, len(models))
	for i, model := range models {
		ids[i] = model.ID
	}
	return ids
}

// The `k` modal searches the models orr already knows before the upstream
// catalog arrives, and ranks prefix matches ahead of the rest so a typed model
// family leads with its own ids.
func TestPickerRowsPreferKnownModelsAndPrefixMatches(t *testing.T) {
	const active, configured = "moonshotai/kimi-k3", "moonshotai/kimi-k2"
	stats := newStats()
	stats.record(requestRecord{Time: time.Now(), Model: active, Provider: "p1"})
	routing := newRoutingState(map[string]providerConfig{
		active:      {Order: []string{"p1"}},
		configured:  {},
		"zai/glm-5": {},
	}, time.Hour)
	routing.setCurrentModel(active)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	dashboard.picker.catalog = []catalogModel{
		{ID: "moonshotai/kimi-vl", Name: "Kimi Vision"},
		{ID: "zai/glm-air", Name: "GLM Air"},
	}

	// Known models keep their place ahead of catalog-only entries, which sort
	// by id so an empty query is stable from one open to the next.
	want := []string{active, configured, "zai/glm-5", "moonshotai/kimi-vl", "zai/glm-air"}
	if got := pickerIDs(dashboard.pickerRows()); !slices.Equal(got, want) {
		t.Fatalf("rows for an empty query = %v, want %v", got, want)
	}

	dashboard.picker.query = "KIMI"
	want = []string{active, configured, "moonshotai/kimi-vl"}
	if got := pickerIDs(dashboard.pickerRows()); !slices.Equal(got, want) {
		t.Fatalf("rows for %q = %v, want %v", dashboard.picker.query, got, want)
	}

	// A match on the display name finds models whose id says nothing.
	dashboard.picker.query = "vision"
	want = []string{"moonshotai/kimi-vl"}
	if got := pickerIDs(dashboard.pickerRows()); !slices.Equal(got, want) {
		t.Fatalf("rows for a display-name match = %v, want %v", got, want)
	}

	dashboard.picker.query = "nothing-like-this"
	if got := dashboard.pickerRows(); len(got) != 0 {
		t.Fatalf("rows for an unmatched query = %v, want none", pickerIDs(got))
	}
}

// `k` opens the modal on the models orr knows, Enter switches to the highlighted
// model and keeps it on the tab list even though nothing has requested it.
func TestKeyKOpensPickerAndEnterAddsTab(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	defer lipgloss.SetColorProfile(previous)

	const modelA, modelB, picked = "a/b", "c/d", "zai/glm-5"
	stats := newStats()
	now := time.Now()
	stats.record(requestRecord{Time: now.Add(-time.Minute), Model: modelA, Provider: "p1"})
	stats.record(requestRecord{Time: now, Model: modelB, Provider: "p2"})
	routing := newRoutingState(map[string]providerConfig{
		modelA: {Order: []string{"p1"}},
		modelB: {Order: []string{"p2"}},
	}, time.Hour)
	routing.setCurrentModel(modelB)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.fetchCatalog = func() ([]catalogModel, error) {
		return []catalogModel{{ID: picked, Name: "GLM 5"}}, nil
	}
	dashboard.syncModel()
	if dashboard.model != modelB {
		t.Fatalf("displayed model = %q, want %q", dashboard.model, modelB)
	}

	dashboard, cmd := pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("k")})
	if !dashboard.picker.open {
		t.Fatal("k did not open the model picker")
	}
	if cmd == nil {
		t.Fatal("k did not start the catalog fetch")
	}
	updated, _ := dashboard.Update(cmd())
	dashboard = updated.(dashboardModel)
	if len(dashboard.picker.catalog) != 1 || dashboard.picker.catalog[0].ID != picked {
		t.Fatalf("catalog after fetch = %v, want %q", pickerIDs(dashboard.picker.catalog), picked)
	}

	dashboard = typeKey(t, dashboard, "glm")
	if rows := pickerIDs(dashboard.pickerRows()); !slices.Equal(rows, []string{picked}) {
		t.Fatalf("rows after typing = %v, want [%s]", rows, picked)
	}
	dashboard, _ = pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyEnter})
	if dashboard.picker.open {
		t.Fatal("Enter left the model picker open")
	}
	if dashboard.model != picked {
		t.Fatalf("displayed model after Enter = %q, want %q", dashboard.model, picked)
	}
	if !containsString(dashboard.watchedModels, picked) {
		t.Fatalf("watched models = %v, want %q", dashboard.watchedModels, picked)
	}
	if _, ok := dashboard.routing.modelsSnapshot()[picked]; !ok {
		t.Fatalf("picked model %q is missing from the routing state", picked)
	}
	raw := ansi.Strip(dashboard.renderRouting(stats.snapshot(), 200, 24))
	if !strings.Contains(raw, "[3/3 Tab]") {
		t.Fatalf("picked model did not join the tab list:\n%s", raw)
	}
}

// `x` closes the displayed tab. Traffic that completes for the closed model
// afterwards brings it back, which is what a request still in flight does.
func TestKeyXClosesTabUntilTrafficReturns(t *testing.T) {
	const modelA, modelB = "a/b", "c/d"
	stats := newStats()
	now := time.Now()
	stats.record(requestRecord{Time: now.Add(-time.Minute), Model: modelA, Provider: "p1"})
	stats.record(requestRecord{Time: now, Model: modelB, Provider: "p2"})
	routing := newRoutingState(map[string]providerConfig{
		modelA: {Order: []string{"p1"}},
		modelB: {Order: []string{"p2"}},
	}, time.Hour)
	routing.setCurrentModel(modelB)
	routing.now = func() time.Time { return now }
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	if dashboard.model != modelB {
		t.Fatalf("displayed model = %q, want %q", dashboard.model, modelB)
	}

	dashboard, _ = pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if dashboard.model != modelA {
		t.Fatalf("displayed model after x = %q, want %q", dashboard.model, modelA)
	}
	if slices.Contains(dashboard.activeModels, modelB) {
		t.Fatalf("closed model is still on the tab list: %v", dashboard.activeModels)
	}

	stats.record(requestRecord{Time: now.Add(time.Second), Model: modelB, Provider: "p2"})
	dashboard.syncModel()
	if !slices.Contains(dashboard.activeModels, modelB) {
		t.Fatalf("a request after the close did not reopen the tab: %v", dashboard.activeModels)
	}
	// The request does not steal the panel from the tab the user is watching.
	if dashboard.model != modelA {
		t.Fatalf("displayed model = %q after new traffic for %q", dashboard.model, modelB)
	}
	// The reopen is permanent: the close is forgotten, so the idle fallback can
	// still show the model once its traffic leaves the active window.
	if dashboard.modelClosed(modelB) {
		t.Fatalf("closed tab entry survived its reopening traffic: %v", dashboard.closedModels)
	}
	now = now.Add(activeModelWindow + time.Minute)
	dashboard.syncModel()
	if dashboard.model != modelB {
		t.Fatalf("idle fallback displayed %q, want the reopened %q", dashboard.model, modelB)
	}
}

// A request that began before its tab was closed and finishes afterwards reopens
// the tab: the close is documented as temporary while traffic is in flight.
// Records carry the request's start time, so the completion time decides.
func TestClosedTabReopensWhenAnInFlightRequestCompletes(t *testing.T) {
	const modelA, modelB = "a/b", "c/d"
	stats := newStats()
	started := time.Now()
	stats.record(requestRecord{Time: started.Add(-time.Minute), Model: modelA, Provider: "p1", Duration: time.Second})
	routing := newRoutingState(map[string]providerConfig{
		modelA: {Order: []string{"p1"}},
		modelB: {Order: []string{"p2"}},
	}, time.Hour)
	routing.setCurrentModel(modelA)
	now := started
	routing.now = func() time.Time { return now }
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	if dashboard.model != modelA {
		t.Fatalf("displayed model = %q, want %q", dashboard.model, modelA)
	}

	dashboard, _ = pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if dashboard.model != "" {
		t.Fatalf("displayed model after closing the only tab = %q, want none", dashboard.model)
	}

	stats.record(requestRecord{Time: started, Model: modelA, Provider: "p1", Duration: 2 * time.Minute})
	now = started.Add(3 * time.Minute)
	dashboard.syncModel()
	if !slices.Contains(dashboard.activeModels, modelA) {
		t.Fatalf("completed in-flight request did not reopen the tab: %v", dashboard.activeModels)
	}
	if dashboard.model != modelA {
		t.Fatalf("displayed model = %q, want the reopened %q", dashboard.model, modelA)
	}
}

// A stream longer than the active window must still bring its tab back when it
// ends. Activity dates from completion on both sides of the close: a start time
// outside the window would drop the model from the tab list while the close was
// being released, leaving the panel on a model the tab list no longer held.
func TestClosedTabReopensWhenALongStreamEnds(t *testing.T) {
	const model = "a/b"
	stats := newStats()
	started := time.Now()
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"p1"}}}, time.Hour)
	routing.setCurrentModel(model)
	now := started
	routing.now = func() time.Time { return now }
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	if dashboard.model != model {
		t.Fatalf("displayed model = %q, want %q", dashboard.model, model)
	}

	// The tab is closed while a stream that began before the window is still
	// running; its record only appears when it ends.
	dashboard, _ = pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if dashboard.model != "" {
		t.Fatalf("displayed model after closing the only tab = %q, want none", dashboard.model)
	}
	stats.record(requestRecord{Time: started.Add(-12 * time.Minute), Model: model, Provider: "p1", Duration: 13 * time.Minute})
	now = started.Add(time.Minute)
	dashboard.syncModel()

	if dashboard.modelClosed(model) {
		t.Fatalf("completed stream did not release the close: %v", dashboard.closedModels)
	}
	if !slices.Contains(dashboard.activeModels, model) {
		t.Fatalf("completed stream did not restore the tab: %v", dashboard.activeModels)
	}
	if dashboard.model != model {
		t.Fatalf("displayed model = %q, want the restored %q", dashboard.model, model)
	}
}

// Closing the last tab leaves the panel empty instead of falling back to the
// last proxied model, which is the one just closed.
func TestKeyXClosesTheOnlyTab(t *testing.T) {
	const model = "a/b"
	stats := newStats()
	// The model is already outside the active window, so routing.current() is
	// the only thing keeping it on screen.
	stats.record(requestRecord{Time: time.Now().Add(-activeModelWindow - time.Minute), Model: model, Provider: "p1"})
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"p1"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	if dashboard.model != model {
		t.Fatalf("displayed model = %q, want %q", dashboard.model, model)
	}

	dashboard, _ = pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if dashboard.model != "" {
		t.Fatalf("displayed model after closing the only tab = %q, want none", dashboard.model)
	}
	dashboard.syncModel()
	if dashboard.model != "" {
		t.Fatalf("the closed tab came back on the next tick as %q", dashboard.model)
	}
}

// While the picker is open every printable key belongs to the query, so `q`
// types instead of quitting, and Esc closes the modal.
func TestPickerKeepsGlobalKeysAsQuery(t *testing.T) {
	routing := newRoutingState(map[string]providerConfig{"a/b": {Order: []string{"p1"}}}, time.Hour)
	routing.setCurrentModel("a/b")
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard, _ = pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("k")})

	dashboard, cmd := pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if cmd != nil {
		t.Fatal("q quit the dashboard while the picker was open")
	}
	if !dashboard.picker.open || dashboard.picker.query != "q" {
		t.Fatalf("picker open=%t query=%q after q", dashboard.picker.open, dashboard.picker.query)
	}

	dashboard, _ = pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyEsc})
	if dashboard.picker.open {
		t.Fatal("Esc left the picker open")
	}
}

// A page jump longer than the result list must wrap: a negative cursor would
// make Enter index out of range and take the dashboard, and the proxy it serves,
// down with it.
func TestPickerPageKeysWrapLongJumps(t *testing.T) {
	const first, second, third = "a/one", "b/two", "c/three"
	routing := newRoutingState(map[string]providerConfig{
		first: {}, second: {}, third: {},
	}, time.Hour)
	routing.setCurrentModel(first)
	dashboard := newDashboard(config{}, newStats(), routing)
	dashboard.syncModel()
	dashboard, _ = pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("k")})

	rows := pickerIDs(dashboard.pickerRows())
	if len(rows) != 3 {
		t.Fatalf("picker rows = %v, want the three configured models", rows)
	}
	for _, test := range []struct {
		key  tea.KeyType
		want string
	}{
		{tea.KeyPgUp, rows[1]},
		{tea.KeyPgDown, rows[2]},
	} {
		dashboard.picker.open = true
		dashboard.picker.query = ""
		dashboard.picker.cursor = 0
		dashboard, _ = pressKey(t, dashboard, tea.KeyMsg{Type: test.key})
		if dashboard.picker.cursor < 0 || dashboard.picker.cursor >= len(rows) {
			t.Fatalf("cursor after %v = %d, want [0,%d)", test.key, dashboard.picker.cursor, len(rows))
		}
		dashboard, _ = pressKey(t, dashboard, tea.KeyMsg{Type: tea.KeyEnter})
		if dashboard.picker.open {
			t.Fatalf("Enter after %v left the picker open", test.key)
		}
		if dashboard.model != test.want {
			t.Fatalf("model after %v = %q, want %q", test.key, dashboard.model, test.want)
		}
	}
}

// The modal sits inside the terminal: it is centered over the dashboard, and
// the dashboard keeps its exact width around it.
func TestPickerOverlayFitsTerminal(t *testing.T) {
	const model = "moonshotai/kimi-k3"
	stats := newStats()
	stats.record(requestRecord{Time: time.Now(), Model: model, Provider: "p1"})
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"p1"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	updated, _ := dashboard.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	dashboard = updated.(dashboardModel)
	dashboard.picker.open = true
	dashboard.picker.catalog = []catalogModel{
		{ID: model, Name: "Kimi K3"},
		{ID: "zai/glm-5", Name: "GLM 5"},
	}

	view := dashboard.View()
	if got := lipgloss.Width(view); got != 120 {
		t.Fatalf("view width = %d with the picker open, want 120:\n%s", got, ansi.Strip(view))
	}
	if got := lipgloss.Height(view); got > 40 {
		t.Fatalf("view height = %d with the picker open, want <= 40", got)
	}
	raw := ansi.Strip(view)
	for _, want := range []string{"Find model", "Search", "(Enter) select", "zai/glm-5", "Expenses", "Routing"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("picker view is missing %q:\n%s", want, raw)
		}
	}
}

// The Routing pane names the new keys next to the ones it already advertised.
func TestRoutingHintsNamePickerAndCloseKeys(t *testing.T) {
	const model = "a/b"
	stats := newStats()
	stats.record(requestRecord{Time: time.Now(), Model: model, Provider: "p1"})
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"p1"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	raw := ansi.Strip(dashboard.renderRouting(stats.snapshot(), 200, 24))
	for _, want := range []string{"(↑/↓) select", "(Enter) toggle", "(k) models", "(x) close tab", "(r) reload provider list", "(t) test provider", "(a) test all", "(O) openrouter default"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("routing hints are missing %q:\n%s", want, raw)
		}
	}
	// The provider-table keys keep their own line, so the model keys above them
	// do not compete for the pane's width.
	modelLine, providerLine := -1, -1
	for i, line := range strings.Split(raw, "\n") {
		if strings.Contains(line, "(k) models") {
			modelLine = i
		}
		if strings.Contains(line, "(r) reload provider list") {
			providerLine = i
		}
	}
	if modelLine < 0 || providerLine != modelLine+1 {
		t.Fatalf("provider keys are not on the line below the model keys:\n%s", raw)
	}
}

// The `O` probe marks the provider OpenRouter's default routing picked with an
// `o` on its row.
func TestRoutingMarksDefaultProviderPick(t *testing.T) {
	const model = "a/b"
	stats := newStats()
	routing := newRoutingState(map[string]providerConfig{model: {Order: []string{"p1", "p2"}}}, time.Hour)
	routing.setCurrentModel(model)
	dashboard := newDashboard(config{}, stats, routing)
	dashboard.syncModel()
	dashboard.defaultPicks[model] = providerDefaultPick{provider: "p2", testedAt: time.Now()}
	raw := ansi.Strip(dashboard.renderRouting(stats.snapshot(), 200, 24))
	if !strings.Contains(raw, "p2 o") {
		t.Fatalf("default pick marker missing:\n%s", raw)
	}
	if strings.Contains(raw, "p1 o") {
		t.Fatalf("default pick marker landed on the wrong row:\n%s", raw)
	}
}

func TestLogCheckTimeText(t *testing.T) {
	cases := []struct {
		name  string
		given time.Duration
		want  string
	}{
		{"no check", 0, ""},
		{"milliseconds", 24 * time.Millisecond, "24"},
		{"sub-millisecond", 400 * time.Microsecond, "1"},
		{"grouped", 1234 * time.Millisecond, "1 234"},
	}
	for _, tc := range cases {
		if got := logCheckTimeText(tc.given); got != tc.want {
			t.Errorf("%s: logCheckTimeText(%s) = %q, want %q", tc.name, tc.given, got, tc.want)
		}
	}
}

// The two check columns render the split a request recorded, and a request the
// gate never checked leaves both blank rather than showing zeros.
func TestLogCheckColumnsRenderSplitPerRequest(t *testing.T) {
	base := requestRecord{
		Time:     time.Date(2026, time.November, 19, 21, 49, 10, 0, time.UTC),
		Model:    "deepseek/deepseek-v4.1-flash-1017",
		Provider: "mistral/fp8",
		Status:   200,
	}
	checked := base
	checked.GuardNonModel = 3 * time.Millisecond
	checked.GuardModel = 24 * time.Millisecond

	header := ansi.Strip(renderLogTableHeader(logTableMinWidth))
	for _, want := range []string{"Chk", "Mod"} {
		if !strings.Contains(header, want) {
			t.Fatalf("missing header %q:\n%s", want, header)
		}
	}
	row := ansi.Strip(renderLogRows([]requestRecord{checked}, logTableMinWidth))
	plain := ansi.Strip(renderLogRows([]requestRecord{base}, logTableMinWidth))
	if row == plain {
		t.Fatalf("a checked request rendered like an unchecked one:\n%s", row)
	}
	if !strings.Contains(row, " 3 ") || !strings.Contains(row, "24") {
		t.Fatalf("check split did not render:\n%s", row)
	}
}

// The compact layout draws its row from a fixed field list, so its header has to
// label every one of them: a missing label shifts every value after it under the
// wrong name.
func TestRenderCompactLogHeaderLabelsEveryField(t *testing.T) {
	record := requestRecord{
		Time:  time.Date(2026, time.November, 20, 12, 0, 0, 0, time.UTC),
		Model: "model/name", Provider: "provider", Status: 200,
		Duration: 1500 * time.Millisecond, TTFT: 420 * time.Millisecond,
		PromptTokens: 1234, CompletionTokens: 567, CachedTokens: 200, CacheWriteTokens: 80,
		GuardNonModel: 31 * time.Millisecond, GuardModel: 12 * time.Millisecond,
		Cost: 0.0123,
	}
	const width = 120
	lines := strings.Split(ansi.Strip(renderLogTableHeader(width)), "\n")
	rows := strings.Split(ansi.Strip(renderLogRows([]requestRecord{record}, width)), "\n")
	if len(lines) != 2 || len(rows) != 2 {
		t.Fatalf("compact layout is not two lines:\n%v\n%v", lines, rows)
	}
	want := "Model / Provider  Reason  In  Uncached  Out  Think%  Tp  Lat  Chk  Mod  CR  CW  C%"
	if lines[1] != want {
		t.Fatalf("compact header = %q, want %q", lines[1], want)
	}
	// The row has to agree: the two check times come after the latency and before
	// the cache figures, which is the only place those numbers can come from.
	lat := strings.Index(rows[1], "420")
	check := strings.Index(rows[1], "31")
	model := strings.Index(rows[1], "12")
	cache := strings.Index(rows[1], "200")
	if lat < 0 || check < 0 || model < 0 || cache < 0 || !(lat < check && check < model && model < cache) {
		t.Fatalf("compact row does not place Chk and Mod between Lat and CR: %q", rows[1])
	}
}
