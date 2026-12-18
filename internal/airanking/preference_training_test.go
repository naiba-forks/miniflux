// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking

import (
	"math"
	"testing"
	"time"
)

func TestImplicitBudgetAfterDecay(t *testing.T) {
	now := time.Now()
	labels := []Label{{EntryID: 1, Time: now.Add(-60 * 24 * time.Hour), Source: EventThumbDown, Y: 1, Weight: 1}, {EntryID: 2, Time: now, Source: EventOpened, Weight: .5}, {EntryID: 3, Time: now, Source: EventSeenMarkedRead, Weight: .3}, {EntryID: 4, Time: now, Source: EventThumbUp, Weight: 1}}
	facts := map[int64]EntryFacts{1: {EntryID: 1, FeedID: 1}, 2: {EntryID: 2, FeedID: 2, Vector: []float32{1}, Analysis: Analysis{Topics: []string{"go"}}}, 3: {EntryID: 3, FeedID: 2, Vector: []float32{1}, Analysis: Analysis{Topics: []string{"go"}}}}
	stats := BuildRankingStats(labels, facts, now, 60)
	input, examples := stats.FeatureInputFor(EntryFacts{EntryID: 5, FeedID: 2, Vector: []float32{1}})
	if len(examples) != 0 || math.Abs(input.Neighbors.WeightedTotal-.125) > 1e-9 || stats.Feeds[2].Total != .125 || stats.Topics["go"].Total != .125 || stats.Feeds[1].Total != .5 {
		t.Fatalf("implicit budget inconsistent: %+v", stats)
	}
	var total float64
	for _, s := range stats.TrainingSamples() {
		total += s.Weight
	}
	if math.Abs(total-.625) > 1e-9 || stats.LabelCount() != 3 {
		t.Fatal(total, stats.LabelCount())
	}
	if only := BuildRankingStats(labels[1:], facts, now, 60); only.LabelCount() != 0 || len(only.Neighbors) != 0 || only.GlobalRejectRate != .2 {
		t.Fatal("implicit-only training", only)
	}
}

func TestDirectionalRankingConstraints(t *testing.T) {
	for name, sign := range map[string]float64{"originality": -1, "writing_quality": -1, "info_density": -1, "llm_reject": 1, "promotional": 1, "clickbait": 1, "type_promotion": 1, "feed_reject": 1, "neighbor_reject": 1, "topic_reject": 1} {
		i := featureIndex[name]
		x := make([]float64, len(FeatureNames))
		x[i] = sign
		model, err := FitRanking([]Sample{{X: x, Y: 0, Weight: 500}})
		if err != nil {
			t.Fatal(err)
		}
		if model.Mean[i]*sign < 0 || math.IsNaN(model.Mean[i]) {
			t.Errorf("%s learned reversed direction %.3f", name, model.Mean[i])
		}
	}
}

func TestQualityComplaintDoesNotRejectSourceOrRewardMissingAds(t *testing.T) {
	now := time.Now()
	facts := map[int64]EntryFacts{}
	var labels []Label
	question := Analysis{ContentType: ContentTypeQuestion, InfoDensity: 0, WritingQuality: 1, RejectLikelihood: 62, Topics: []string{"go"}}
	for id := int64(1); id <= 12; id++ {
		facts[id] = EntryFacts{EntryID: id, FeedID: 7, Analysis: question, ContentLength: 15}
		labels = append(labels, Label{EntryID: id, Source: EventThumbDown, Y: 1, Time: now, Weight: 1, Reason: ReasonLowQuality})
	}
	stats := BuildRankingStats(labels, facts, now, 60)
	if stats.Feeds[7].Total != 0 || len(stats.Topics) != 0 {
		t.Errorf("quality complaint leaked to interests: %+v", stats.Feeds)
	}
	model, err := FitRanking(stats.TrainingSamples())
	if err != nil {
		t.Fatal(err)
	}
	input, _ := stats.FeatureInputFor(EntryFacts{EntryID: 20, FeedID: 7, Analysis: question, ContentLength: 15})
	x := BuildFeatures(input)
	if x[featureIndex["clickbait"]] != 0 || x[featureIndex["promotional"]] != 0 || model.Predict(x) < .6 {
		t.Errorf("low quality ignored %.3f", model.Predict(x))
	}
	input.Analysis = &Analysis{ContentType: ContentTypeQuestion, InfoDensity: 3, Originality: 3, WritingQuality: 3, RejectLikelihood: 20, Topics: question.Topics}
	if p := model.Predict(BuildFeatures(input)); p >= .3 {
		t.Errorf("high quality on same topic rejected %.3f", p)
	}
}

func TestSingleReadIsNotRefreshedByPageClearOrReview(t *testing.T) {
	now := time.Now()
	events := []FeedbackEvent{
		{EntryID: 1, Type: EventSeenMarkedRead, CreatedAt: now.Add(time.Hour)},
		{EntryID: 1, Type: EventSeenMarkedRead, SingleRead: true, CreatedAt: now},
		{EntryID: 1, Type: EventSeenMarkedRead, SingleRead: true, Folded: true, CreatedAt: now.Add(time.Minute)},
		{EntryID: 2, Type: EventSeenMarkedRead, CreatedAt: now},
		{EntryID: 2, Type: EventThumbDown, CreatedAt: now.Add(time.Minute)},
		{EntryID: 2, Type: EventThumbDownRevoked, CreatedAt: now.Add(time.Hour)},
	}
	if labels := BuildLabels(events, 1); len(labels) != 1 || labels[0].EntryID != 1 || labels[0].Time != now || labels[0].Explicit() {
		t.Fatal(labels)
	}
	if labels := BuildLabels(events, 0); len(labels) != 0 {
		t.Fatal(labels)
	}
	inputs, rate := FeedOutcomes(events, map[int64]int64{1: 8, 2: 8})
	if len(inputs) != 1 || inputs[8] == nil || inputs[8].Seen != 2 || inputs[8].Engaged != 0 || inputs[8].Rejected != 0 || rate != 2.0/12 {
		t.Fatal(inputs, rate)
	}
}

func TestOneSidedVotesCannotDominateUnrelatedArticles(t *testing.T) {
	now := time.Now()
	for _, source := range []string{EventThumbDown, EventThumbUp} {
		var labels []Label
		facts := map[int64]EntryFacts{}
		for id := int64(1); id <= 100; id++ {
			label := Label{EntryID: id, Time: now, Source: source, Weight: 1}
			if source == EventThumbDown {
				label.Y = 1
			}
			labels = append(labels, label)
			facts[id] = EntryFacts{EntryID: id, FeedID: 1, Analysis: *neutralAnalysis(), ContentLength: 100}
		}
		stats := BuildRankingStats(labels, facts, now, 60)
		if stats.LabelCount() != 100 || math.Abs(stats.Feeds[1].Total-5) > 1e-9 || labels[0].Weight != 1 {
			t.Fatal(stats.Feeds, labels[0])
		}
		m, err := FitRanking(stats.TrainingSamples())
		if err != nil {
			t.Fatal(err)
		}
		input, _ := stats.FeatureInputFor(EntryFacts{EntryID: 101, FeedID: 2, Analysis: *neutralAnalysis(), ContentLength: 100})
		x := BuildFeatures(input)
		if m.Predict(x) >= .6 || m.PreAnalysis.Predict(PreAnalysisFeatures(x)) >= .6 {
			t.Fatal("one-sided feedback generalized to unrelated articles")
		}
	}
}

func TestFullThresholdCountsIncludeProtectedAndUnknownOutcomes(t *testing.T) {
	at := time.Now()
	pairs := []PredictionPair{{EntryID: 1, Full: .6, ScoredAt: at, WatchMatch: true}, {EntryID: 2, Full: .61, ScoredAt: at}, {EntryID: 3, Full: .599, ScoredAt: at}, {EntryID: 4, Full: 1, ScoredAt: at}}
	events := []FeedbackEvent{{EntryID: 1, Type: EventThumbUp, CreatedAt: at.Add(time.Second)}, {EntryID: 2, Type: EventOpened, CreatedAt: at.Add(time.Minute)}, {EntryID: 4, Type: EventThumbDown, CreatedAt: at}}
	got := ComparePredictions(pairs, events, .6)
	if got.Scored != 3 || got.FullHighRisk != 2 || got.FullWanted != 1 || got.FullRejected != 0 || got.FullUnconfirmed != 1 || got.HighRisk != 0 || got.AUCAvailable {
		t.Fatal(got)
	}
}
