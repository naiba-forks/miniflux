// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

type RankingEvaluation struct {
	Since, Until                 time.Time
	DaysFitted, SkippedColdStart int
	Replay, Observed             airanking.Comparison
}

// EvaluateAIRanking only reads existing data. Historical watch configuration
// isn't available, so the replay assumes today's settings. Observed scores
// retain the actual protection at the time of each prediction.
func EvaluateAIRanking(store *storage.Storage, user *model.User, now time.Time) (*RankingEvaluation, error) {
	settings, err := store.AISettings(user.ID)
	if err != nil {
		return nil, err
	}
	since := startOfUserDay(now, user.Timezone).AddDate(0, 0, -29)
	raw, err := store.AIFeedbackEvents(user.ID, since.Add(-aiRankingEventWindow))
	if err != nil {
		return nil, err
	}
	ids, err := store.AIAnalyzedIDsSince(user.ID, since)
	if err != nil {
		return nil, err
	}
	var events []airanking.FeedbackEvent
	for _, event := range raw {
		if event.EntryID > 0 && event.CreatedAt.Before(now) {
			events = append(events, toFeedbackEvent(event))
			ids = append(ids, event.EntryID)
		}
	}
	rows, err := store.AIEntryTrainingRows(user.ID, ids, settings.EmbeddingModel)
	if err != nil {
		return nil, err
	}
	watches, err := store.AIWatches(user.ID)
	if err != nil {
		return nil, err
	}
	enabled := false
	for _, watch := range watches {
		enabled = enabled || watch.Enabled
	}
	report, err := replayRanking(settings, rows, events, since, now, enabled)
	if err != nil {
		return nil, err
	}
	observed, err := store.InitialAIPredictions(user.ID, since, now)
	if err != nil {
		return nil, err
	}
	report.Observed = airanking.ComparePredictions(observed, events, settings.FoldThreshold)
	return report, nil
}

func replayRanking(settings *model.AISettings, rows map[int64]*storage.AIEntryTrainingRow, events []airanking.FeedbackEvent, since, until time.Time, watchesEnabled bool) (*RankingEvaluation, error) {
	report := &RankingEvaluation{Since: since, Until: until}
	facts := make(map[int64]airanking.EntryFacts, len(rows))
	days := map[string][]int64{}
	for id, row := range rows {
		if !row.AnalyzedAt.Before(until) {
			continue
		}
		fact := entryFactsFromRow(row)
		// Cluster membership changes after analysis and cannot be reconstructed.
		fact.ClusterSize = 1
		fact.IsRepresentative = true
		facts[id] = fact
		if !row.Analysis.Excerpt && !row.AnalyzedAt.Before(since) {
			key := row.AnalyzedAt.In(since.Location()).Format(time.DateOnly)
			days[key] = append(days[key], id)
		}
	}
	var pairs []airanking.PredictionPair
	for day := since; day.Before(until); day = day.AddDate(0, 0, 1) {
		ids := days[day.Format(time.DateOnly)]
		if len(ids) == 0 {
			continue
		}
		start := day.Add(-aiRankingEventWindow)
		var history []airanking.FeedbackEvent
		for _, event := range events {
			row := rows[event.EntryID]
			// Apply the cutoff before resolving votes. A later revocation cannot
			// change what a model would have learned on a previous day.
			// Re-analysis can incorporate past votes into the stored LLM
			// features. Never train on a vote predating those features.
			if row != nil && event.CreatedAt.After(row.AnalyzedAt) &&
				event.CreatedAt.Before(day) && !event.CreatedAt.Before(start) {
				history = append(history, event)
			}
		}
		stats := airanking.BuildRankingStats(airanking.BuildLabels(history, settings.WeakNegativeWeight), facts, day, settings.DecayHalfLifeDays)
		if stats.LabelCount() == 0 {
			report.SkippedColdStart += len(ids)
			continue
		}
		m, err := airanking.FitRanking(stats.TrainingSamples())
		if err != nil {
			return nil, err
		}
		report.DaysFitted++
		for _, id := range ids {
			input, _ := stats.FeatureInputFor(facts[id])
			x := airanking.BuildFeatures(input)
			pairs = append(pairs, airanking.PredictionPair{
				EntryID: id, ScoredAt: rows[id].AnalyzedAt,
				PreAnalysis: m.PreAnalysis.Predict(airanking.PreAnalysisFeatures(x)),
				Full:        m.Predict(x), WatchesEnabled: watchesEnabled,
				WatchMatch: len(facts[id].Analysis.WatchMatches) > 0,
			})
		}
	}
	report.Replay = airanking.ComparePredictions(pairs, events, settings.FoldThreshold)
	return report, nil
}
