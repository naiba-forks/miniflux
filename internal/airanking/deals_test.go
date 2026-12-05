// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"math"
	"testing"
	"time"
)

func builtinCategory(t *testing.T, key string) *DealCategory {
	t.Helper()
	for _, category := range BuiltinDealCategories() {
		if category.Key == key {
			if err := category.Validate(); err != nil {
				t.Fatalf("builtin %s invalid: %v", key, err)
			}
			return &category
		}
	}
	t.Fatalf("no builtin category %s", key)
	return nil
}

func TestBuiltinDealCategoriesAreValid(t *testing.T) {
	for _, category := range BuiltinDealCategories() {
		if err := category.Validate(); err != nil {
			t.Errorf("%s: %v", category.Key, err)
		}
	}
}

func TestDealCategoryValidateRejectsInconsistentDefinitions(t *testing.T) {
	category := builtinCategory(t, "vps")
	category.Compare.PriceField = "memory"
	if err := category.Validate(); err == nil {
		t.Error("price field must be a money field")
	}
	category = builtinCategory(t, "vps")
	category.GroupBy = []string{"unknown"}
	if err := category.Validate(); err == nil {
		t.Error("grouping on an unknown field must fail")
	}
	category = builtinCategory(t, "vps")
	category.Compare.Normalizer = "eval"
	if err := category.Validate(); err == nil {
		t.Error("only fixed normalizers are allowed")
	}
	category = builtinCategory(t, "vps")
	category.Key = "Bad Key"
	if err := category.Validate(); err == nil {
		t.Error("invalid key must fail")
	}
}

func TestNormalizeVPSDealAnnualizesAndBuckets(t *testing.T) {
	category := builtinCategory(t, "vps")
	observation, err := NormalizeDeal(category, &DealExtraction{
		Category: "vps",
		Fields: map[string]any{
			"memory":        "2.5GB",
			"disk":          40.0,
			"price":         map[string]any{"amount": 2.5, "currency": "usd"},
			"billing_cycle": "Month",
			"location":      "Japan, Tokyo",
			"merchant":      "ExampleHost",
		},
		ExpiresAt: "2026-12-31",
	})
	if err != nil {
		t.Fatal(err)
	}
	if observation.ComparablePrice != 30 || observation.Price.Currency != "USD" {
		t.Fatalf("monthly 2.5 USD must annualize to 30 USD, got %v %s", observation.ComparablePrice, observation.Price.Currency)
	}
	if observation.Fields["memory"] != 2.5 {
		t.Fatalf("memory must be parsed from text, got %v", observation.Fields["memory"])
	}
	// 2.5 GB rounds to the 2^1 bucket like 2 GB plans.
	if observation.GroupKey != "vps|japan, tokyo|1" {
		t.Fatalf("unexpected group key %q", observation.GroupKey)
	}
	if observation.ExpiresAt == nil || observation.ExpiresAt.Format("2006-01-02") != "2026-12-31" {
		t.Fatalf("expiry not parsed: %v", observation.ExpiresAt)
	}

	once, err := NormalizeDeal(category, &DealExtraction{Fields: map[string]any{
		"memory": 2.0, "price": "$20", "billing_cycle": "once", "location": "Japan, Tokyo",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if once.GroupKey == observation.GroupKey {
		t.Fatal("one-time offers must not be compared with recurring prices")
	}
}

func TestNormalizeDealRequiresPriceAndRenewalForDomains(t *testing.T) {
	domain := builtinCategory(t, "domain")
	if _, err := NormalizeDeal(domain, &DealExtraction{Fields: map[string]any{
		"tld": "com", "first_year_price": map[string]any{"amount": 1.0, "currency": "USD"},
	}}); err == nil {
		t.Fatal("a cheap first year without renewal price must not become a comparable deal")
	}
	observation, err := NormalizeDeal(domain, &DealExtraction{Fields: map[string]any{
		"tld": "com", "first_year_price": map[string]any{"amount": 1.0, "currency": "USD"},
		"renewal_price": map[string]any{"amount": 12.0, "currency": "USD"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if observation.ComparablePrice != 12 {
		t.Fatalf("domains compare by renewal price, got %v", observation.ComparablePrice)
	}
	if _, err := NormalizeDeal(builtinCategory(t, "vps"), &DealExtraction{Fields: map[string]any{"price": "10 USD", "billing_cycle": "weekly"}}); err == nil {
		t.Fatal("unknown billing cycle must fail")
	}
}

func TestCoerceMoneyCurrencySymbols(t *testing.T) {
	for input, expected := range map[string]Money{
		"HK$88":     {Amount: 88, Currency: "HKD"},
		"¥199":      {Amount: 199, Currency: "CNY"},
		"12,50 EUR": {Amount: 12.5, Currency: "EUR"},
		"$9.99/yr":  {Amount: 9.99, Currency: "USD"},
	} {
		money, err := coerceMoney(input)
		if err != nil || money != expected {
			t.Errorf("%q -> %+v, %v; want %+v", input, money, err, expected)
		}
	}
	if _, err := coerceMoney("99"); err == nil {
		t.Error("a price without currency must fail")
	}
}

func TestValueDealNeedsEnoughSamples(t *testing.T) {
	if valuation := ValueDeal(10, []float64{20, 30, 40, 50}); valuation.Sufficient {
		t.Fatal("four samples are not enough")
	}
	valuation := ValueDeal(15, []float64{10, 20, 30, 40, 50})
	if !valuation.Sufficient || valuation.Median != 30 {
		t.Fatalf("unexpected valuation %+v", valuation)
	}
	if math.Abs(valuation.DiscountVsMedian-0.5) > 1e-9 || math.Abs(valuation.CheaperThanShare-0.8) > 1e-9 {
		t.Fatalf("unexpected discount/share %+v", valuation)
	}
}

func TestFXRatesConvert(t *testing.T) {
	rates := &FXRates{Date: time.Now(), PerEUR: map[string]float64{"USD": 1.25, "CNY": 9}}
	if value, ok := rates.Convert(10, "USD", "CNY"); !ok || math.Abs(value-72) > 1e-9 {
		t.Fatalf("10 USD -> %v CNY, ok=%v", value, ok)
	}
	if value, ok := rates.Convert(10, "EUR", "USD"); !ok || value != 12.5 {
		t.Fatalf("10 EUR -> %v USD", value)
	}
	if _, ok := rates.Convert(1, "USD", "XYZ"); ok {
		t.Fatal("unknown currency must not convert")
	}
	var missing *FXRates
	if value, ok := missing.Convert(5, "USD", "USD"); !ok || value != 5 {
		t.Fatal("same currency converts without rates")
	}
	if _, ok := missing.Convert(5, "USD", "CNY"); ok {
		t.Fatal("different currencies need rates")
	}
}

func TestDealWatchMatchesDeterministically(t *testing.T) {
	category := builtinCategory(t, "vps")
	observation, err := NormalizeDeal(category, &DealExtraction{Fields: map[string]any{
		"memory": 2.0, "price": map[string]any{"amount": 200.0, "currency": "CNY"}, "billing_cycle": "year", "location": "Japan, Osaka",
	}})
	if err != nil {
		t.Fatal(err)
	}
	rates := &FXRates{PerEUR: map[string]float64{"USD": 1, "CNY": 8}}
	watch := &DealWatch{Enabled: true, CategoryKey: "vps", Conditions: []WatchCondition{
		{Field: "location", Op: "in", Value: []any{"japan", "singapore"}},
		{Field: "memory", Op: "gte", Value: 2},
		{Field: ComparablePriceField, Op: "lte", Value: 30, Currency: "USD"},
	}}
	if err := ValidateWatch(watch, category); err != nil {
		t.Fatal(err)
	}
	if !watch.Matches(observation, rates.Convert) {
		t.Fatal("200 CNY = 25 USD per year in Japan with 2 GB must match")
	}
	watch.Conditions[2].Value = 20
	if watch.Matches(observation, rates.Convert) {
		t.Fatal("price above the limit must not match")
	}
	watch.Conditions[2].Value = 30
	var noRates *FXRates
	if watch.Matches(observation, noRates.Convert) {
		t.Fatal("a cross-currency condition cannot match without exchange rates")
	}
	watch.Conditions = append(watch.Conditions, WatchCondition{Field: "network_route", Op: "contains", Value: "cn2"})
	if watch.Matches(observation, rates.Convert) {
		t.Fatal("a condition on a missing field must not match")
	}
	if err := ValidateWatch(&DealWatch{CategoryKey: "vps", Conditions: []WatchCondition{{Field: ComparablePriceField, Op: "lte", Value: 1}}}, category); err == nil {
		t.Fatal("comparable price condition needs a currency")
	}
}

func TestComputeWeeklyMetrics(t *testing.T) {
	metrics := ComputeWeeklyMetrics([]MetricEvent{
		{EntryID: 1, Type: EventSeenMarkedRead},
		{EntryID: 2, Type: EventSeenMarkedRead},
		{EntryID: 2, Type: EventThumbDown},
		{EntryID: 3, Type: EventSeenMarkedRead, Exploration: true},
		{EntryID: 3, Type: EventThumbDown, Exploration: true},
		{EntryID: 4, Type: EventSeenMarkedRead, Folded: true},
		{EntryID: 5, Type: EventUnfoldCorrection, Folded: true},
	}, []string{"clickbait", "clickbait"})
	if metrics.VisibleSeen != 3 || metrics.VisibleRejected != 2 || math.Abs(metrics.LeakRate-2.0/3) > 1e-9 {
		t.Fatalf("leak metrics %+v", metrics)
	}
	if metrics.FoldedReviewed != 2 || metrics.FoldCorrections != 1 || metrics.FalseFoldRate != 0.5 {
		t.Fatalf("fold metrics %+v", metrics)
	}
	if metrics.ExplorationSeen != 1 || metrics.ExplorationHits != 1 || metrics.ThumbDownReasons["clickbait"] != 2 {
		t.Fatalf("exploration/reasons %+v", metrics)
	}
}

func TestBuildFeedReportSuggestions(t *testing.T) {
	reports := BuildFeedReport([]FeedReportInput{
		{FeedID: 1, FeedTitle: "spam", Analyzed: 30, Seen: 30, Rejected: 25},
		{FeedID: 2, FeedTitle: "copycat", Analyzed: 20, DuplicateOnly: 18, Seen: 20, Rejected: 4},
		{FeedID: 3, FeedTitle: "gem", Analyzed: 20, Seen: 20, Rejected: 0, Engaged: 10},
		{FeedID: 4, FeedTitle: "new", Analyzed: 2, Seen: 2, Rejected: 2},
	}, 0.2)
	suggestions := map[string]string{}
	for _, report := range reports {
		suggestions[report.FeedTitle] = report.Suggestion
		if report.RejectLow > report.RejectRate || report.RejectHigh < report.RejectRate {
			t.Errorf("interval must contain the estimate: %+v", report)
		}
	}
	if suggestions["spam"] != FeedSuggestionUnsubscribe || suggestions["copycat"] != FeedSuggestionDuplicate || suggestions["gem"] != FeedSuggestionBoost {
		t.Fatalf("unexpected suggestions %v", suggestions)
	}
	if suggestions["new"] != "" {
		t.Fatal("two rejections are not enough evidence for a suggestion")
	}
	if reports[0].FeedTitle != "spam" {
		t.Fatal("report must be sorted by reject rate")
	}
}

func TestRankingStatsExcludeOwnLabel(t *testing.T) {
	now := time.Now()
	labels := []Label{{EntryID: 1, Y: 1, Weight: 1, Time: now}, {EntryID: 2, Y: 0, Weight: 1, Time: now}}
	facts := map[int64]EntryFacts{
		1: {EntryID: 1, FeedID: 9, Analysis: Analysis{Topics: []string{"go"}}},
		2: {EntryID: 2, FeedID: 9, Analysis: Analysis{Topics: []string{"go"}}},
	}
	stats := BuildRankingStats(labels, facts)
	input, _ := stats.FeatureInputFor(facts[1])
	if input.Feed.Total != 1 || input.Feed.Rejects != 0 {
		t.Fatalf("own label must be removed from feed stats, got %+v", input.Feed)
	}
	if len(input.Topics) != 1 || input.Topics[0].Rejects != 0 {
		t.Fatalf("own label must be removed from topic stats, got %+v", input.Topics)
	}
	unlabeled, _ := stats.FeatureInputFor(EntryFacts{EntryID: 3, FeedID: 9, Analysis: Analysis{Topics: []string{"go"}}})
	if unlabeled.Feed.Total != 2 || unlabeled.Feed.Rejects != 1 {
		t.Fatalf("new articles see all labels of their feed, got %+v", unlabeled.Feed)
	}
	if samples := stats.TrainingSamples(now, 60); len(samples) != 2 {
		t.Fatalf("expected two samples, got %d", len(samples))
	}
}
