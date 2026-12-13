// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"math"
	"sort"
)

// MetricEvent is a feedback event with the display context recorded by
// the web UI.
type MetricEvent struct {
	EntryID     int64
	Type        string
	Reason      string
	Folded      bool
	Exploration bool
}

// WeeklyMetrics are the quality indicators shown in the settings page.
type WeeklyMetrics struct {
	VisibleSeen      int            `json:"visible_seen"`
	VisibleRejected  int            `json:"visible_rejected"`
	LeakRate         float64        `json:"leak_rate"`
	FoldedReviewed   int            `json:"folded_reviewed"`
	FoldCorrections  int            `json:"fold_corrections"`
	FalseFoldRate    float64        `json:"false_fold_rate"`
	ExplorationSeen  int            `json:"exploration_seen"`
	ExplorationHits  int            `json:"exploration_hits"`
	ExplorationRate  float64        `json:"exploration_rate"`
	ThumbDownReasons map[string]int `json:"thumb_down_reasons"`
	// RankingAUC is the probability that a displayed article the user
	// rejected had a higher P(reject) than one the user kept. 0.5 is a
	// random ranking. It is valid only when RankingAUCAvailable is true.
	RankingAUC          float64 `json:"ranking_auc"`
	RankingAUCAvailable bool    `json:"ranking_auc_available"`
}

// Minimum rejected and kept articles before the AUC is shown; fewer make
// it swing from one article to the next.
const rankingAUCMinimumPerClass = 5

// ComputeWeeklyMetrics derives the metrics from one period of events.
// Leak rate: share of displayed (not folded) articles that got 👎.
// False fold rate: share of reviewed folded articles the user corrected.
// pReject holds the P(reject) frozen when each article was displayed.
func ComputeWeeklyMetrics(events []MetricEvent, reasons []string, pReject map[int64]float64) WeeklyMetrics {
	visible := map[int64]bool{}
	visibleRejected := map[int64]bool{}
	foldedReviewed := map[int64]bool{}
	corrected := map[int64]bool{}
	exploration := map[int64]bool{}
	explorationRejected := map[int64]bool{}
	for _, event := range events {
		switch event.Type {
		case EventSeenMarkedRead:
			if event.Folded {
				foldedReviewed[event.EntryID] = true
			} else {
				visible[event.EntryID] = true
			}
			if event.Exploration {
				exploration[event.EntryID] = true
			}
		case EventThumbUp:
			if !event.Folded {
				visible[event.EntryID] = true
			}
		case EventThumbDown:
			if event.Folded {
				foldedReviewed[event.EntryID] = true
			} else {
				visible[event.EntryID] = true
				// A duplicate was not a wrong ranking decision.
				if event.Reason != ReasonDuplicate {
					visibleRejected[event.EntryID] = true
				}
			}
			if event.Exploration {
				exploration[event.EntryID] = true
				explorationRejected[event.EntryID] = true
			}
		case EventUnfoldCorrection:
			foldedReviewed[event.EntryID] = true
			corrected[event.EntryID] = true
		}
	}
	metrics := WeeklyMetrics{
		VisibleSeen:      len(visible),
		VisibleRejected:  len(visibleRejected),
		FoldedReviewed:   len(foldedReviewed),
		FoldCorrections:  len(corrected),
		ExplorationSeen:  len(exploration),
		ExplorationHits:  len(explorationRejected),
		ThumbDownReasons: map[string]int{},
	}
	metrics.LeakRate = ratio(metrics.VisibleRejected, metrics.VisibleSeen)
	metrics.FalseFoldRate = ratio(metrics.FoldCorrections, metrics.FoldedReviewed)
	metrics.ExplorationRate = ratio(metrics.ExplorationHits, metrics.ExplorationSeen)
	for _, reason := range reasons {
		metrics.ThumbDownReasons[reason]++
	}
	var rejectedScores, keptScores []float64
	for entryID := range visible {
		p, ok := pReject[entryID]
		switch {
		case !ok:
		case visibleRejected[entryID]:
			rejectedScores = append(rejectedScores, p)
		default:
			keptScores = append(keptScores, p)
		}
	}
	if len(rejectedScores) >= rankingAUCMinimumPerClass && len(keptScores) >= rankingAUCMinimumPerClass {
		metrics.RankingAUC = RankingAUC(rejectedScores, keptScores)
		metrics.RankingAUCAvailable = true
	}
	return metrics
}

// RankingAUC returns the share of (rejected, kept) pairs ranked correctly,
// counting ties as half. Both lists must be non-empty.
func RankingAUC(rejectedScores, keptScores []float64) float64 {
	sorted := append([]float64(nil), keptScores...)
	sort.Float64s(sorted)
	correct := 0.0
	for _, score := range rejectedScores {
		below := sort.SearchFloat64s(sorted, score)
		tied := sort.Search(len(sorted), func(i int) bool { return sorted[i] > score }) - below
		correct += float64(below) + float64(tied)/2
	}
	return correct / float64(len(rejectedScores)*len(keptScores))
}

func ratio(numerator, denominator int) float64 {
	if denominator == 0 {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

// FeedReportInput holds the per-feed counts of one period.
type FeedReportInput struct {
	FeedID        int64
	FeedTitle     string
	Analyzed      int
	DuplicateOnly int
	Seen          float64
	Rejected      float64
	Engaged       int
}

// Feed report suggestions. They are hints; the reader never changes
// subscriptions automatically.
const (
	FeedSuggestionUnsubscribe = "unsubscribe"
	FeedSuggestionDuplicate   = "duplicate"
	FeedSuggestionBoost       = "boost"
)

// FeedReport is one row of the weekly feed report.
type FeedReport struct {
	FeedID      int64   `json:"feed_id"`
	FeedTitle   string  `json:"feed_title"`
	Analyzed    int     `json:"analyzed"`
	Seen        float64 `json:"seen"`
	RejectRate  float64 `json:"reject_rate"`
	RejectLow   float64 `json:"reject_low"`
	RejectHigh  float64 `json:"reject_high"`
	UniqueShare float64 `json:"unique_share"`
	EngageRate  float64 `json:"engage_rate"`
	Suggestion  string  `json:"suggestion"`
}

// Minimum evidence before a feed gets a suggestion.
const feedReportMinEvidence = 10

// BuildFeedReport computes shrunk reject rates with a 90% interval and
// suggestions, sorted by reject rate (worst first).
func BuildFeedReport(inputs []FeedReportInput, globalRejectRate float64) []FeedReport {
	reports := make([]FeedReport, 0, len(inputs))
	global := clampProbability(globalRejectRate)
	for _, input := range inputs {
		stats := RateStats{Rejects: input.Rejected, Total: input.Seen}
		mean := betaMean(stats, global)
		alpha := input.Rejected + betaPriorStrength*global
		beta := input.Seen - input.Rejected + betaPriorStrength*(1-global)
		low, high := betaInterval(alpha, beta)
		report := FeedReport{
			FeedID:      input.FeedID,
			FeedTitle:   input.FeedTitle,
			Analyzed:    input.Analyzed,
			Seen:        input.Seen,
			RejectRate:  mean,
			RejectLow:   low,
			RejectHigh:  high,
			UniqueShare: 1 - ratio(input.DuplicateOnly, input.Analyzed),
			EngageRate:  ratio(input.Engaged, int(math.Round(input.Seen))),
		}
		switch {
		case input.Seen >= feedReportMinEvidence && low > 0.5:
			report.Suggestion = FeedSuggestionUnsubscribe
		case input.Analyzed >= feedReportMinEvidence && report.UniqueShare < 0.3:
			report.Suggestion = FeedSuggestionDuplicate
		case input.Seen >= feedReportMinEvidence && mean < 0.1 && report.EngageRate >= 0.3:
			report.Suggestion = FeedSuggestionBoost
		}
		reports = append(reports, report)
	}
	sort.SliceStable(reports, func(i, j int) bool { return reports[i].RejectRate > reports[j].RejectRate })
	return reports
}

// betaInterval approximates the central 90% interval of Beta(alpha, beta)
// with the normal approximation, clamped to [0, 1].
func betaInterval(alpha, beta float64) (float64, float64) {
	if alpha <= 0 || beta <= 0 {
		return 0, 1
	}
	mean := alpha / (alpha + beta)
	variance := alpha * beta / ((alpha + beta) * (alpha + beta) * (alpha + beta + 1))
	margin := 1.645 * math.Sqrt(variance)
	return math.Max(0, mean-margin), math.Min(1, mean+margin)
}
