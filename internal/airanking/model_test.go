// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

func neutralAnalysis() *Analysis {
	return &Analysis{Summary: "s", ContentType: ContentTypeNews, Clickbait: 1, InfoDensity: 2, Promotional: 0, Originality: 2, WritingQuality: 2, RejectLikelihood: 20}
}

func TestColdStartFoldsObviousJunkAndKeepsNormalArticles(t *testing.T) {
	model := NewColdStartModel()
	normal := BuildFeatures(FeatureInput{Analysis: neutralAnalysis(), GlobalRejectRate: 0.2, ContentLength: 1500})
	junk := BuildFeatures(FeatureInput{Analysis: &Analysis{Summary: "s", ContentType: ContentTypePromotion, Clickbait: 3, InfoDensity: 0, Promotional: 3, Originality: 0, WritingQuality: 1, RejectLikelihood: 85}, GlobalRejectRate: 0.2, ContentLength: 800})

	normalDecision := Decide(model, DecisionInput{EntryID: 1, Features: normal, Quality: 0.6, FoldThreshold: 0.6})
	junkDecision := Decide(model, DecisionInput{EntryID: 2, Features: junk, Quality: 0.1, FoldThreshold: 0.6})
	if normalDecision.Folded || normalDecision.PReject > 0.3 {
		t.Fatalf("normal article should stay visible, got p=%.3f folded=%v", normalDecision.PReject, normalDecision.Folded)
	}
	if !junkDecision.Folded || junkDecision.PReject < 0.9 {
		t.Fatalf("junk should be folded, got p=%.3f folded=%v", junkDecision.PReject, junkDecision.Folded)
	}
	if len(junkDecision.Reasons) == 0 || junkDecision.Reasons[0].Value <= 0 {
		t.Fatalf("junk decision must explain the main positive contribution, got %+v", junkDecision.Reasons)
	}
	if normalDecision.RankScore <= junkDecision.RankScore {
		t.Fatalf("normal article must rank above junk: %.3f <= %.3f", normalDecision.RankScore, junkDecision.RankScore)
	}
}

// syntheticSamples draws labels from a known logistic model so Fit can be
// checked against the generating weights.
func syntheticSamples(trueWeights []float64, count int, seed uint64) []Sample {
	rng := rand.New(rand.NewPCG(seed, seed+1))
	samples := make([]Sample, count)
	for i := range samples {
		x := make([]float64, len(trueWeights))
		x[0] = 1
		for j := 1; j < len(x); j++ {
			x[j] = rng.Float64()*2 - 1
		}
		y := 0.0
		if rng.Float64() < sigmoid(dot(trueWeights, x)) {
			y = 1
		}
		samples[i] = Sample{X: x, Y: y, Weight: 1}
	}
	return samples
}

func TestFitRecoversKnownWeights(t *testing.T) {
	trueWeights := make([]float64, len(FeatureNames))
	trueWeights[0] = -0.5
	trueWeights[1] = 2.0  // clickbait strongly disliked
	trueWeights[2] = -1.5 // info density liked
	trueWeights[3] = 0    // promotional irrelevant for this user
	prior := NewColdStartModel()
	model, err := Fit(prior, syntheticSamples(trueWeights, 6000, 7))
	if err != nil {
		t.Fatal(err)
	}
	for _, index := range []int{1, 2, 3} {
		if math.Abs(model.Mean[index]-trueWeights[index]) > 0.25 {
			t.Errorf("weight %s = %.3f, want about %.3f", FeatureNames[index], model.Mean[index], trueWeights[index])
		}
	}
	// The prior said promotional is bad; data says irrelevant, so the
	// learned weight must move well below the prior mean of 1.0.
	if model.Mean[3] > 0.3 {
		t.Errorf("unsupported prior weight not reduced: %.3f", model.Mean[3])
	}
	for i := range model.Precision {
		if model.Precision[i] < prior.Precision[i] {
			t.Fatalf("precision of %s decreased: %.3f < %.3f", FeatureNames[i], model.Precision[i], prior.Precision[i])
		}
	}
	if prior.Mean[3] != coldStartMeans["promotional"] {
		t.Fatal("Fit must not modify the prior model")
	}
}

func TestFitRankingObservationsAndReset(t *testing.T) {
	x := BuildFeatures(FeatureInput{Analysis: neutralAnalysis(), GlobalRejectRate: 0.2, ContentLength: 1500})
	prior := NewColdStartModel()
	samples := make([]Sample, 5)
	for i := range samples {
		samples[i] = Sample{X: x, Y: 1, Weight: 1}
	}
	m, err := FitRanking(samples)
	if err != nil || m.Predict(x) <= prior.Predict(x)+0.2 || m.Precision[0] <= 1 || m.PreAnalysis == nil {
		t.Fatalf("fit: %+v %v", m, err)
	}
	unchanged, err := FitRanking(append(samples, Sample{X: x, Y: 0, Weight: 0}))
	if err != nil || unchanged.Predict(x) != m.Predict(x) {
		t.Fatal("zero-weight sample changed posterior", err)
	}
	reset, err := FitRanking(nil)
	if err != nil || reset.Predict(x) != prior.Predict(x) || reset.PreAnalysis != nil {
		t.Fatalf("reset: %+v %v", reset, err)
	}
}

func TestThompsonSamplingIsReproducibleAndOnlyUnfolds(t *testing.T) {
	model := NewColdStartModel()
	model.Version = 3
	x := BuildFeatures(FeatureInput{Analysis: &Analysis{Summary: "s", ContentType: ContentTypeOther, Clickbait: 2, InfoDensity: 1, Promotional: 2, Originality: 1, WritingQuality: 1, RejectLikelihood: 70}, GlobalRejectRate: 0.2, ContentLength: 1000})
	if model.PredictSampled(x, 42) != model.PredictSampled(x, 42) {
		t.Fatal("same seed must give the same draw")
	}

	unfolded := 0
	for entryID := int64(1); entryID <= 200; entryID++ {
		withoutExploration := Decide(model, DecisionInput{EntryID: entryID, Features: x, Quality: 0.3, FoldThreshold: 0.5})
		withExploration := Decide(model, DecisionInput{EntryID: entryID, Features: x, Quality: 0.3, FoldThreshold: 0.5, ExplorationAllowed: true})
		if !withoutExploration.Folded {
			t.Fatalf("test setup: article must be folded by the posterior mean, p=%.3f", withoutExploration.PReject)
		}
		if withExploration.Exploration {
			unfolded++
			if withExploration.Folded {
				t.Fatal("exploration articles must be visible")
			}
		} else if !withExploration.Folded {
			t.Fatal("an article may only be unfolded as exploration")
		}
		again := Decide(model, DecisionInput{EntryID: entryID, Features: x, Quality: 0.3, FoldThreshold: 0.5, ExplorationAllowed: true})
		if again.Exploration != withExploration.Exploration {
			t.Fatal("exploration decision must be stable for the same article and model version")
		}
	}
	if unfolded == 0 || unfolded == 200 {
		t.Fatalf("uncertain articles should sometimes be explored, got %d/200", unfolded)
	}
}

func TestBuildLabelsRules(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := []FeedbackEvent{
		{EntryID: 1, Type: EventSeenMarkedRead, SingleRead: true, CreatedAt: base},
		{EntryID: 1, Type: EventThumbDown, Reason: ReasonLowQuality, CreatedAt: base.Add(time.Minute)},
		{EntryID: 2, Type: EventThumbDown, CreatedAt: base},
		{EntryID: 2, Type: EventThumbDownRevoked, CreatedAt: base.Add(time.Minute)},
		{EntryID: 2, Type: EventSeenMarkedRead, SingleRead: true, CreatedAt: base.Add(2 * time.Minute)},
		{EntryID: 3, Type: EventSeenMarkedRead, SingleRead: true, CreatedAt: base},
		{EntryID: 3, Type: EventStarred, CreatedAt: base.Add(time.Minute)},
		{EntryID: 4, Type: EventFoldedExpanded, CreatedAt: base},
		// Stored by the removed deals feature; old rows stay in the database.
		{EntryID: 5, Type: "deal_feedback", Reason: "not_needed", CreatedAt: base},
	}
	labels := BuildLabels(events, 0.3)
	got := map[int64]Label{}
	for _, label := range labels {
		got[label.EntryID] = label
	}
	if len(got) != 3 {
		t.Fatalf("expected labels for entries 1-3 only, got %+v", labels)
	}
	if got[1].Y != 1 || got[1].Weight != 1 || got[1].Reason != ReasonLowQuality {
		t.Errorf("thumb-down must win over seen: %+v", got[1])
	}
	if got[2].Y != 0 || got[2].Weight != 0.3 {
		t.Errorf("revoked thumb-down falls back to weak negative: %+v", got[2])
	}
	if got[3].Y != 0 || got[3].Weight != 0.9 {
		t.Errorf("starred is a strong negative: %+v", got[3])
	}
	if _, ok := got[4]; ok {
		t.Error("expanding the folded section alone is not a label")
	}
	if _, ok := got[5]; ok {
		t.Error("event types without a label rule (legacy deal feedback) must be ignored")
	}
}

func TestDecayWeightHalvesPerHalfLife(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if w := DecayWeight(now.Add(-60*24*time.Hour), now, 60); math.Abs(w-0.5) > 1e-9 {
		t.Fatalf("got %.4f", w)
	}
	if w := DecayWeight(now, now, 60); w != 1 {
		t.Fatalf("fresh label weight = %.4f", w)
	}
}

func TestAlignToCurrentSchemaKeepsKnownWeights(t *testing.T) {
	stored := &Model{Version: 9, Names: []string{"bias", "clickbait", "removed_feature"}, Mean: []float64{-2, 3, 5}, Precision: []float64{10, 20, 30}}
	aligned := stored.AlignToCurrentSchema()
	if aligned.Version != 9 || aligned.Mean[0] != -2 || aligned.Mean[1] != 3 || aligned.Precision[1] != 20 {
		t.Fatalf("known weights not kept: %+v", aligned)
	}
	if aligned.Mean[2] != coldStartMeans["info_density"] || len(aligned.Mean) != len(FeatureNames) {
		t.Fatal("new features must use the cold start prior")
	}
}

func TestFindNeighborsAndClusters(t *testing.T) {
	a, _ := PrepareEmbedding([]float32{1, 0, 0}, 0)
	b, _ := PrepareEmbedding([]float32{0.95, 0.1, 0}, 0)
	c, _ := PrepareEmbedding([]float32{0, 1, 0}, 0)
	stats, examples := FindNeighbors(10, a, []LabeledNeighbor{
		{EntryID: 10, Vector: a, Y: 1, Weight: 1, Explicit: true},
		{EntryID: 11, Vector: b, Y: 1, Reason: ReasonNotInterested, Weight: 1, Explicit: true},
		{EntryID: 12, Vector: c, Y: 0, Weight: 1},
	})
	if len(examples) != 1 || examples[0].EntryID != 11 {
		t.Fatalf("expected only the similar labeled article, got %+v", examples)
	}
	if stats.MaxRejectSimilarity < 0.99 || stats.WeightedRejects != stats.WeightedTotal {
		t.Fatalf("unexpected stats %+v", stats)
	}

	candidate, similarity, ok := FindCluster(a, []ClusterCandidate{{EntryID: 11, ClusterID: 5, Vector: b}, {EntryID: 12, Vector: c}}, 0.9, nil)
	if !ok || candidate.EntryID != 11 || similarity < 0.9 {
		t.Fatalf("expected to join cluster 5, got %+v %.3f %v", candidate, similarity, ok)
	}
	if _, _, ok := FindCluster(a, []ClusterCandidate{{EntryID: 11, ClusterID: 5, Vector: b}}, 0.9, map[int64]bool{5: true}); ok {
		t.Fatal("excluded cluster must not be joined")
	}

	decoded, err := DecodeEmbedding(EncodeEmbedding(b))
	if err != nil || Similarity(decoded, b) < 0.9999 {
		t.Fatalf("embedding round trip failed: %v", err)
	}
	if _, err := PrepareEmbedding([]float32{0, 0}, 0); err == nil {
		t.Fatal("zero vector must be rejected")
	}
}

func TestChooseRepresentativePrefersInformationThenEarliest(t *testing.T) {
	now := time.Now()
	id := ChooseRepresentative([]RepresentativeCandidate{
		{EntryID: 1, InfoDensity: 1, Originality: 1, PublishedAt: now},
		{EntryID: 2, InfoDensity: 3, Originality: 1, PublishedAt: now.Add(time.Hour)},
		{EntryID: 3, InfoDensity: 2, Originality: 2, PublishedAt: now.Add(-time.Hour)},
	})
	if id != 3 {
		t.Fatalf("expected earliest of the most informative, got %d", id)
	}
}

func TestAnalysisNormalize(t *testing.T) {
	a := &Analysis{Summary: " ok ", ContentType: "NEWS", Clickbait: 7, RejectLikelihood: 120, Topics: []string{"AI", "ai", " "}}
	if err := a.Normalize(); err != nil {
		t.Fatal(err)
	}
	if a.Clickbait != 3 || a.RejectLikelihood != 100 || len(a.Topics) != 1 || a.ContentType != "news" {
		t.Fatalf("unexpected normalization %+v", a)
	}
	if err := (&Analysis{Summary: "x", ContentType: "rumor"}).Normalize(); err == nil {
		t.Fatal("unknown content type must fail")
	}
}

// The displayed score must separate articles the ranking separates. At cold
// start P(reject) is near 0 for almost every article, so a score from
// P(reject) alone showed 10/10 for most of a list.
func TestDisplayScoreFollowsRankScore(t *testing.T) {
	excellent := Decision{PReject: 0.01, RankScore: 0.99}
	ordinary := Decision{PReject: 0.01, RankScore: 0.6}
	if excellent.DisplayScore() != 10 || ordinary.DisplayScore() != 6 {
		t.Fatalf("expected 10 and 6, got %d and %d", excellent.DisplayScore(), ordinary.DisplayScore())
	}
	if (Decision{PReject: 1, RankScore: 0}).DisplayScore() != 1 {
		t.Fatal("the lowest rank must show 1")
	}
}

// Forum questions are their own content type and feature, so feedback
// such as "question without good answers" can be learned separately.
func TestQuestionContentTypeAndReason(t *testing.T) {
	a := &Analysis{Summary: "s", ContentType: "Question"}
	if err := a.Normalize(); err != nil || a.ContentType != ContentTypeQuestion {
		t.Fatalf("question must be a valid content type: %v %q", err, a.ContentType)
	}
	x := BuildFeatures(FeatureInput{Analysis: a, GlobalRejectRate: 0.2, ContentLength: 500})
	found := false
	for i, name := range FeatureNames {
		if name == "type_question" {
			found = x[i] == 1
		}
	}
	if !found {
		t.Fatal("type_question feature must be set for questions")
	}
	if IsValidReason(EventThumbDown, "unanswered_question") {
		t.Fatal("unanswered_question was merged into not_interested and must be rejected")
	}
	stored := &Model{Version: 2, Names: FeatureNames[:len(FeatureNames)-1], Mean: make([]float64, len(FeatureNames)-1), Precision: make([]float64, len(FeatureNames)-1)}
	for i := range stored.Precision {
		stored.Precision[i] = 2
	}
	if aligned := stored.AlignToCurrentSchema(); len(aligned.Mean) != len(FeatureNames) {
		t.Fatal("models stored before the new feature must still load")
	}
}

// Marking a page read after expanding the folded section is not a judgment
// of the folded entries (users skim them): it must not become an
// "accepted" label, or folded junk would teach the model not to fold.
func TestSeenFoldedEntriesAreNotLabels(t *testing.T) {
	now := time.Now()
	labels := BuildLabels([]FeedbackEvent{
		{EntryID: 1, Type: EventSeenMarkedRead, SingleRead: true, Folded: true, CreatedAt: now},
		{EntryID: 2, Type: EventSeenMarkedRead, SingleRead: true, CreatedAt: now},
		{EntryID: 3, Type: EventSeenMarkedRead, SingleRead: true, Folded: true, CreatedAt: now},
		{EntryID: 3, Type: EventUnfoldCorrection, Folded: true, CreatedAt: now.Add(time.Second)},
	}, 0.3)
	got := map[int64]Label{}
	for _, label := range labels {
		got[label.EntryID] = label
	}
	if _, ok := got[1]; ok {
		t.Fatal("a folded entry marked read with the page must not be a label")
	}
	if got[2].Weight != 0.3 {
		t.Fatalf("visible entries stay weak negatives, got %+v", got[2])
	}
	if got[3].Y != 0 || got[3].Weight != 1 {
		t.Fatalf("an explicit 'should not be folded' is still a strong negative, got %+v", got[3])
	}
}

// Every branch of BuildFeatures must reach a declared feature, and each
// content type must set exactly its own indicator.
func TestBuildFeaturesCoversEveryBranch(t *testing.T) {
	for contentType, feature := range contentTypeFeatures {
		x := BuildFeatures(FeatureInput{
			Analysis:         &Analysis{ContentType: contentType, Clickbait: 3},
			GlobalRejectRate: 0.2,
			Neighbors:        NeighborStats{WeightedRejects: 2, WeightedTotal: 2, MaxRejectSimilarity: 0.9},
			Feed:             RateStats{Rejects: 5, Total: 10},
			Topics:           []RateStats{{Rejects: 3, Total: 4}},
			ClusterSize:      3,
			ContentLength:    100,
		})
		if x[featureIndex[feature]] != 1 || x[featureIndex["bias"]] != 1 {
			t.Fatalf("%s: indicator or bias wrong: %v", contentType, x)
		}
		for other, otherFeature := range contentTypeFeatures {
			if other != contentType && x[featureIndex[otherFeature]] != 0 {
				t.Fatalf("%s also set %s", contentType, otherFeature)
			}
		}
		for _, name := range []string{"neighbor_reject", "max_reject_similarity", "feed_reject", "topic_reject", "duplicate_member", "cluster_size", "length_short"} {
			if x[featureIndex[name]] == 0 {
				t.Fatalf("%s must be set by this input", name)
			}
		}
	}
	other := BuildFeatures(FeatureInput{Analysis: &Analysis{ContentType: ContentTypeOther}, GlobalRejectRate: 0.2, ContentLength: 5000})
	for _, feature := range contentTypeFeatures {
		if other[featureIndex[feature]] != 0 {
			t.Fatal("other is the baseline without indicator")
		}
	}
	if other[featureIndex["length_long"]] != 1 {
		t.Fatal("long articles set length_long")
	}
}

func TestKeepWatchMatchesDropsUnknownAndDuplicates(t *testing.T) {
	a := &Analysis{WatchMatches: []WatchMatch{{WatchID: 1, Reason: " ok "}, {WatchID: 9, Reason: "invented"}, {WatchID: 1, Reason: "again"}}}
	a.KeepWatchMatches(map[int64]bool{1: true, 2: true})
	if len(a.WatchMatches) != 1 || a.WatchMatches[0].WatchID != 1 || a.WatchMatches[0].Reason != "ok" {
		t.Fatalf("unexpected matches %+v", a.WatchMatches)
	}
}

func TestThumbUpIsAStrongNegativeAndExcludesThumbDown(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := []FeedbackEvent{
		{EntryID: 1, Type: EventSeenMarkedRead, SingleRead: true, CreatedAt: base},
		{EntryID: 1, Type: EventThumbUp, CreatedAt: base.Add(time.Minute)},
		{EntryID: 2, Type: EventThumbDown, Reason: ReasonNotInterested, CreatedAt: base},
		{EntryID: 2, Type: EventThumbUp, CreatedAt: base.Add(time.Minute)},
		{EntryID: 3, Type: EventThumbUp, CreatedAt: base},
		{EntryID: 3, Type: EventThumbDown, Reason: ReasonPromotional, CreatedAt: base.Add(time.Minute)},
		{EntryID: 4, Type: EventThumbUp, CreatedAt: base},
		{EntryID: 4, Type: EventThumbUpRevoked, CreatedAt: base.Add(time.Minute)},
		{EntryID: 4, Type: EventSeenMarkedRead, SingleRead: true, CreatedAt: base.Add(2 * time.Minute)},
	}
	got := map[int64]Label{}
	for _, label := range BuildLabels(events, 0.3) {
		got[label.EntryID] = label
	}
	if got[1].Y != 0 || got[1].Weight != 1 || !got[1].Time.Equal(base.Add(time.Minute)) {
		t.Errorf("👍 must be a strong negative over seen: %+v", got[1])
	}
	if got[2].Y != 0 || got[2].Weight != 1 || got[2].Reason != "" {
		t.Errorf("a later 👍 must replace an earlier 👎: %+v", got[2])
	}
	if got[3].Y != 1 || got[3].Reason != ReasonPromotional {
		t.Errorf("a later 👎 must replace an earlier 👍: %+v", got[3])
	}
	if got[4].Y != 0 || got[4].Weight != 0.3 {
		t.Errorf("a revoked 👍 falls back to the weak negative: %+v", got[4])
	}
}

func TestDuplicateThumbDownIsNotALabel(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := []FeedbackEvent{
		{EntryID: 1, Type: EventSeenMarkedRead, SingleRead: true, CreatedAt: base},
		{EntryID: 1, Type: EventThumbDown, Reason: ReasonDuplicate, CreatedAt: base.Add(time.Minute)},
		{EntryID: 2, Type: EventThumbDown, CreatedAt: base},
		{EntryID: 2, Type: EventThumbDown, Reason: ReasonDuplicate, CreatedAt: base.Add(time.Minute)},
		{EntryID: 2, Type: EventThumbDown, Reason: ReasonNotInterested, CreatedAt: base.Add(2 * time.Minute)},
	}
	got := map[int64]Label{}
	for _, label := range BuildLabels(events, 0.3) {
		got[label.EntryID] = label
	}
	if _, labeled := got[1]; labeled {
		t.Errorf("a duplicate 👎 must produce no label, got %+v", got[1])
	}
	if got[2].Y != 1 || got[2].Reason != ReasonNotInterested {
		t.Errorf("changing the reason away from duplicate restores the 👎 label: %+v", got[2])
	}
	if len(got) != 1 {
		t.Fatalf("expected one label, got %+v", got)
	}
}

func TestRankingAUCCountsCorrectPairsAndTies(t *testing.T) {
	if got := RankingAUC([]float64{0.9, 0.8}, []float64{0.1, 0.2}); got != 1 {
		t.Errorf("perfect ranking AUC = %v, want 1", got)
	}
	if got := RankingAUC([]float64{0.1}, []float64{0.9}); got != 0 {
		t.Errorf("inverted ranking AUC = %v, want 0", got)
	}
	// 0.5 beats 0.2, ties 0.5 and loses to 0.7: (1 + 0.5 + 0) / 3.
	if got := RankingAUC([]float64{0.5}, []float64{0.2, 0.5, 0.7}); math.Abs(got-0.5) > 1e-9 {
		t.Errorf("AUC with a tie = %v, want 0.5", got)
	}
}

func TestWeeklyMetricsRankingAUCAndDuplicates(t *testing.T) {
	var events []FeedbackEvent
	pReject := map[int64]float64{}
	for id := int64(1); id <= 5; id++ {
		events = append(events, FeedbackEvent{EntryID: id, Type: EventThumbDown, Reason: ReasonNotInterested})
		pReject[id] = 0.8
	}
	for id := int64(11); id <= 14; id++ {
		events = append(events, FeedbackEvent{EntryID: id, Type: EventSeenMarkedRead, SingleRead: id%2 == 0})
		pReject[id] = 0.1
	}
	events = append(events, FeedbackEvent{EntryID: 15, Type: EventThumbUp})
	pReject[15] = 0.2
	// A duplicate report is displayed but not counted as a leak.
	events = append(events, FeedbackEvent{EntryID: 21, Type: EventThumbDown, Reason: ReasonDuplicate})
	pReject[21] = 0.05
	metrics := ComputeWeeklyMetrics(events, pReject)
	if metrics.VisibleSeen != 11 || metrics.VisibleRejected != 5 {
		t.Fatalf("visible = %d rejected = %d, want 11 and 5", metrics.VisibleSeen, metrics.VisibleRejected)
	}
	if metrics.RankingAUCAvailable {
		t.Fatal("implicit and page reads counted as explicit votes")
	}
	for id := int64(11); id <= 14; id++ {
		events = append(events, FeedbackEvent{EntryID: id, Type: EventThumbUp})
	}
	metrics = ComputeWeeklyMetrics(events, pReject)
	if !metrics.RankingAUCAvailable || metrics.RankingAUC != 1 {
		t.Fatalf("ranking AUC = %v available = %v, want 1 and true", metrics.RankingAUC, metrics.RankingAUCAvailable)
	}

	few := ComputeWeeklyMetrics(events[:7], pReject)
	if few.RankingAUCAvailable {
		t.Fatal("the AUC needs at least five rejected and five kept articles")
	}
}

func TestFeedbackStrengthAndRevocation(t *testing.T) {
	now := time.Now()
	events := []FeedbackEvent{{EntryID: 1, Type: EventOpened, CreatedAt: now}, {EntryID: 1, Type: EventStarred, CreatedAt: now}, {EntryID: 1, Type: EventUnstarred, CreatedAt: now}, {EntryID: 2, Type: EventStarred, CreatedAt: now}, {EntryID: 3, Type: EventStarred, CreatedAt: now}, {EntryID: 3, Type: EventUnstarred, CreatedAt: now}}
	labels := BuildLabels(events, 0.3)
	if len(labels) != 2 || labels[0].EntryID != 1 || labels[0].Weight != 0.5 || labels[1].EntryID != 2 || labels[1].Weight != 0.9 {
		t.Fatalf("expected only an open and an active star: %+v", labels)
	}
}

func TestWeakReadNeverBecomesAnExplicitExample(t *testing.T) {
	now := time.Now()
	labels := BuildLabels([]FeedbackEvent{{EntryID: 1, Type: EventSeenMarkedRead, SingleRead: true, CreatedAt: now.Add(-120 * 24 * time.Hour)}, {EntryID: 3, Type: EventThumbUp, CreatedAt: now}}, 0.3)
	stats := BuildRankingStats(labels, map[int64]EntryFacts{1: {EntryID: 1, FeedID: 1, Vector: []float32{1}}, 3: {EntryID: 3, FeedID: 3}}, now, 60)
	input, examples := stats.FeatureInputFor(EntryFacts{EntryID: 2, FeedID: 1, Vector: []float32{1}})
	samples := stats.TrainingSamples()
	if len(samples) != 2 || samples[0].Weight != 1 || samples[1].Weight != 0.075 || input.Neighbors.WeightedTotal != 0.075 || input.Feed.Total != 0.075 || len(examples) != 0 {
		t.Errorf("sample=%+v, feed=%+v, neighbors=%+v examples=%+v", samples, input.Feed, input.Neighbors, examples)
	}
}

func TestWeeklyMetricsRespectFinalFeedback(t *testing.T) {
	events := []FeedbackEvent{{EntryID: 1, Type: EventThumbDown, Reason: ReasonLowQuality, Exploration: true}, {EntryID: 1, Type: EventThumbUp}, {EntryID: 2, Type: EventThumbDown}, {EntryID: 2, Type: EventThumbDownRevoked}, {EntryID: 3, Type: EventThumbDown}, {EntryID: 3, Type: EventThumbDown, Reason: ReasonDuplicate}}
	m := ComputeWeeklyMetrics(events, nil)
	if m.VisibleRejected != 0 || m.ExplorationHits != 0 || m.ExplorationSeen != 1 || len(m.ThumbDownReasons) != 1 || m.ThumbDownReasons[ReasonDuplicate] != 1 {
		t.Fatalf("stale feedback in report: %+v", m)
	}
}

func BenchmarkRankingTraining(b *testing.B) {
	for _, size := range []int{900, 3000, 6000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			random := rand.New(rand.NewPCG(123, 456))
			now := time.Now()
			labels := make([]Label, size)
			facts := make(map[int64]EntryFacts, size)
			for i := range labels {
				id := int64(i + 1)
				vector := make([]float32, StoredEmbeddingDims)
				for j := range vector {
					vector[j] = random.Float32()
				}
				normalized, err := PrepareEmbedding(vector, StoredEmbeddingDims)
				if err != nil {
					b.Fatal(err)
				}
				facts[id] = EntryFacts{EntryID: id, FeedID: id % 30, Vector: normalized, Analysis: *neutralAnalysis()}
				labels[i] = Label{EntryID: id, Source: EventSeenMarkedRead, Time: now, Weight: 0.3}
				if i%3 == 0 {
					labels[i] = Label{EntryID: id, Source: EventThumbDown, Time: now, Weight: 1, Y: 1}
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				stats := BuildRankingStats(labels, facts, now, 60)
				if m, err := FitRanking(stats.TrainingSamples()); err != nil || m.PreAnalysis == nil || stats.LabelCount() != size {
					b.Fatalf("training failed: %v", err)
				}
			}
		})
	}
}

func TestReasonIsolationAndPreAnalysisFeatures(t *testing.T) {
	now := time.Now()
	facts := map[int64]EntryFacts{1: {EntryID: 1, Vector: []float32{1}, Analysis: Analysis{Topics: []string{"go"}, ContentType: ContentTypePromotion, Promotional: 3}, ClusterSize: 4}}
	for _, reason := range []string{ReasonLowQuality, ReasonPromotional} {
		stats := BuildRankingStats([]Label{{EntryID: 1, Time: now, Source: EventThumbDown, Y: 1, Weight: 1, Reason: reason}}, facts, now, 60)
		input, examples := stats.FeatureInputFor(EntryFacts{EntryID: 2, Vector: []float32{1}, Analysis: facts[1].Analysis})
		if len(stats.Topics) != 0 || input.Neighbors.WeightedTotal != 0 || len(examples) != 1 || examples[0].Reason != reason {
			t.Fatalf("complaint leaked into topics: %+v %+v", input, examples)
		}
		own, _ := stats.FeatureInputFor(facts[1])
		if own.GlobalRejectRate != 0.2 || own.Feed.Total != 0 {
			t.Fatal("label contributed to its own prior")
		}
		sample := stats.TrainingSamples()[0]
		if sample.X[featureIndex["length_short"]] != 0 || sample.preAnalysis[featureIndex["length_short"]] != 1 {
			t.Fatal("reason leaked into pre-analysis")
		}
		for _, name := range []string{"promotional", "llm_reject", "duplicate_member", "cluster_size", "type_promotion", "topic_reject"} {
			if sample.preAnalysis[featureIndex[name]] != 0 {
				t.Fatalf("future feature: %s", name)
			}
		}
	}
}

func TestComparisonUsesPairedExplicitOutcomesOnly(t *testing.T) {
	at := time.Now()
	var events []FeedbackEvent
	var pairs []PredictionPair
	for id := int64(1); id <= 14; id++ {
		pair := PredictionPair{EntryID: id, ScoredAt: at, PreAnalysis: 0.9, Full: 0.1, WatchesEnabled: id == 1 || id == 2, WatchMatch: id == 1}
		event := FeedbackEvent{EntryID: id, Type: EventThumbUp, CreatedAt: at.Add(time.Hour)}
		switch {
		case id <= 5:
			event.Type = EventThumbDown
			pair.PreAnalysis = 0.1
			pair.Full = 0.9
		case id == 11:
			event.Type = EventSeenMarkedRead
		case id == 12:
			event.Type = EventThumbDown
			event.Reason = ReasonDuplicate
		case id == 13:
			event.CreatedAt = at
		case id == 14:
			event.Type = EventOpened
		}
		pairs = append(pairs, pair)
		events = append(events, event)
	}
	pairs[5].WatchesEnabled = true
	pairs[5].WatchMatch = true
	pairs[6].WatchesEnabled = true
	got := ComparePredictions(pairs, events, 0.6)
	if !got.AUCAvailable || got.FullAUC != 1 || got.PreAnalysisAUC != 0 || got.Scored != 13 || got.ExplicitRejected != 5 || got.ExplicitWanted != 5 || got.Implicit != 1 || got.Unknown != 2 || got.FullHighRisk != 5 || got.FullRejected != 5 || got.FullWanted != 0 || got.FullUnconfirmed != 0 || got.HighRisk != 8 || got.Eligible != 6 || got.EligibleWanted != 3 || got.EligibleUnconfirmed != 3 || got.WatchMatches != 1 {
		t.Fatalf("invalid paired comparison: %+v", got)
	}
}

func TestPredictionReferencesMatchTrainingWithSparseVectors(t *testing.T) {
	now := time.Now()
	var labels []Label
	facts := map[int64]EntryFacts{}
	available := map[int64]bool{}
	for id := int64(1); id <= 1200; id++ {
		source := EventThumbUp
		if id%2 == 0 {
			source = EventOpened
		}
		labels = append(labels, Label{EntryID: id, Weight: 1, Source: source, Time: now.Add(time.Duration(id) * time.Minute)})
		fact := EntryFacts{EntryID: id}
		if id%5 != 0 {
			fact.Vector = []float32{1}
			available[id] = true
		}
		facts[id] = fact
	}
	stats := BuildRankingStats(labels, facts, now, 60)
	refs := PredictionReferenceIDs(labels, available)
	if len(refs) != 512 || len(stats.Neighbors) != 512 || stats.LabelCount() != 1200 {
		t.Fatalf("references=%d, neighbors=%d, labels=%d", len(refs), len(stats.Neighbors), stats.LabelCount())
	}
	explicit := 0
	for i, id := range refs {
		if id != stats.Neighbors[i].EntryID || !available[id] {
			t.Fatalf("reference mismatch at %d", i)
		}
		if stats.Neighbors[i].Explicit {
			explicit++
		}
	}
	if explicit != 256 {
		t.Fatalf("explicit reference count %d", explicit)
	}
}
