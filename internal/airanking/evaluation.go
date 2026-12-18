// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking

import "time"

// PredictionPair contains scores from the same decision, before any feedback.
type PredictionPair struct {
	EntryID                    int64
	ScoredAt                   time.Time
	PreAnalysis, Full          float64
	WatchesEnabled, WatchMatch bool
}

type Comparison struct {
	Threshold           float64
	Scored              int
	ExplicitRejected    int
	ExplicitWanted      int
	Implicit            int
	Unknown             int
	HighRisk            int
	FullHighRisk        int
	FullRejected        int
	FullWanted          int
	FullUnconfirmed     int
	WatchMatches        int
	Eligible            int
	EligibleRejected    int
	EligibleWanted      int
	EligibleUnconfirmed int
	AUCAvailable        bool
	PreAnalysisAUC      float64
	FullAUC             float64
}

// ComparePredictions treats skips as hypothetical. Whether a watch matches
// is unknown before analysis, so every enabled watch protects the article.
func ComparePredictions(pairs []PredictionPair, events []FeedbackEvent, threshold float64) Comparison {
	result := Comparison{Threshold: threshold}
	_, states := resolveFeedback(events)
	first := map[int64]time.Time{}
	for _, e := range events {
		if at, ok := first[e.EntryID]; !ok || e.CreatedAt.Before(at) {
			first[e.EntryID] = e.CreatedAt
		}
	}
	var earlyRejected, earlyWanted, fullRejected, fullWanted []float64
	for _, pair := range pairs {
		if at, ok := first[pair.EntryID]; ok && !at.After(pair.ScoredAt) {
			continue
		}
		result.Scored++
		var label Label
		if state := states[pair.EntryID]; state != nil {
			label = state.label(1)
		}
		switch {
		case label.Weight == 0:
			result.Unknown++
		case !label.Explicit():
			result.Implicit++
		case label.Y == 1:
			result.ExplicitRejected++
			earlyRejected = append(earlyRejected, pair.PreAnalysis)
			fullRejected = append(fullRejected, pair.Full)
		default:
			result.ExplicitWanted++
			earlyWanted = append(earlyWanted, pair.PreAnalysis)
			fullWanted = append(fullWanted, pair.Full)
		}
		// Count full-model scores independently, before watches or exploration.
		if pair.Full >= threshold {
			result.FullHighRisk++
			switch {
			case !label.Explicit():
				result.FullUnconfirmed++
			case label.Y == 1:
				result.FullRejected++
			default:
				result.FullWanted++
			}
		}
		if pair.PreAnalysis < threshold {
			continue
		}
		result.HighRisk++
		if pair.WatchMatch {
			result.WatchMatches++
		}
		if pair.WatchesEnabled || pair.WatchMatch {
			continue
		}
		result.Eligible++
		switch {
		case !label.Explicit():
			result.EligibleUnconfirmed++
		case label.Y == 1:
			result.EligibleRejected++
		default:
			result.EligibleWanted++
		}
	}
	if result.ExplicitRejected >= rankingAUCMinimumPerClass && result.ExplicitWanted >= rankingAUCMinimumPerClass {
		result.AUCAvailable = true
		result.PreAnalysisAUC = RankingAUC(earlyRejected, earlyWanted)
		result.FullAUC = RankingAUC(fullRejected, fullWanted)
	}
	return result
}
