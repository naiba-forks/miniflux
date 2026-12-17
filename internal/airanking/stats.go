// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"runtime"
	"sort"
	"sync"
	"time"
)

// EntryFacts are the stored facts of an analyzed article.
type EntryFacts struct {
	EntryID          int64
	FeedID           int64
	Title            string
	Analysis         Analysis
	Vector           []float32
	ContentLength    int
	ClusterSize      int
	IsRepresentative bool
}

// RankingStats aggregates labels into the context features need.
type RankingStats struct {
	GlobalRejectRate float64
	global           RateStats
	order            []int64
	Feeds            map[int64]RateStats
	Topics           map[string]RateStats
	Neighbors        []LabeledNeighbor
	labels           map[int64]Label
	facts            map[int64]EntryFacts
}

// Keep a bounded reference set for nearest-neighbor retrieval. All labels
// still train both models and the feed/topic statistics. Reserve space for
// explicit feedback even when a reader clears thousands of entries at once.
const neighborReferencesPerGroup = 256

func labelsByRecency(labels []Label) []Label {
	ordered := append([]Label(nil), labels...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Time.Equal(ordered[j].Time) {
			return ordered[i].EntryID < ordered[j].EntryID
		}
		return ordered[i].Time.After(ordered[j].Time)
	})
	return ordered
}

// PredictionReferenceIDs limits vector I/O to the same candidates retained
// for training. Missing embeddings do not consume a reference slot.
func PredictionReferenceIDs(labels []Label, available map[int64]bool) []int64 {
	var ids []int64
	counts := map[bool]int{}
	for _, l := range labelsByRecency(labels) {
		if available[l.EntryID] && counts[l.Explicit()] < neighborReferencesPerGroup {
			counts[l.Explicit()]++
			ids = append(ids, l.EntryID)
		}
	}
	return ids
}

func BuildRankingStats(labels []Label, facts map[int64]EntryFacts, now time.Time, halfLifeDays int) *RankingStats {
	stats := &RankingStats{Feeds: map[int64]RateStats{}, Topics: map[string]RateStats{}, labels: make(map[int64]Label, len(labels)), facts: facts}
	ordered := labelsByRecency(labels)
	counts := map[bool]int{}
	for _, label := range ordered {
		fact, ok := facts[label.EntryID]
		if !ok {
			continue
		}
		// Decay exactly once, before any consumer sees the evidence.
		label.Weight *= DecayWeight(label.Time, now, halfLifeDays)
		stats.labels[label.EntryID] = label
		stats.order = append(stats.order, label.EntryID)
		stats.global = addLabel(stats.global, label)
		stats.Feeds[fact.FeedID] = addLabel(stats.Feeds[fact.FeedID], label)
		if label.topicPreference() {
			for _, topic := range fact.Analysis.Topics {
				stats.Topics[topic] = addLabel(stats.Topics[topic], label)
			}
		}
		explicit := label.Explicit()
		if len(fact.Vector) > 0 && counts[explicit] < neighborReferencesPerGroup {
			counts[explicit]++
			stats.Neighbors = append(stats.Neighbors, LabeledNeighbor{EntryID: label.EntryID, Title: fact.Title, Vector: fact.Vector, Y: label.Y, Reason: label.Reason, Weight: label.Weight, Explicit: explicit && label.Weight >= 0.25})
		}
	}
	stats.GlobalRejectRate = smoothedRate(stats.global)
	return stats
}

func addLabel(stats RateStats, label Label) RateStats {
	stats.Total += label.Weight
	stats.Rejects += label.Weight * label.Y
	return stats
}

func smoothedRate(stats RateStats) float64 { return (stats.Rejects + 2) / (stats.Total + 10) }

// LabelCount returns the number of labeled articles.
func (s *RankingStats) LabelCount() int {
	return len(s.labels)
}

// FeatureInputFor builds the feature input of an article. When the article
// itself is labeled (training), its own label is removed from the feed and
// topic statistics so the model cannot read its answer from them.
func (s *RankingStats) FeatureInputFor(fact EntryFacts) (FeatureInput, []LabeledNeighbor) {
	var neighbors NeighborStats
	var examples []LabeledNeighbor
	if len(fact.Vector) > 0 {
		neighbors, examples = FindNeighbors(fact.EntryID, fact.Vector, s.Neighbors)
	}
	return s.FeatureInputWithNeighbors(fact, neighbors), examples
}

// FeatureInputWithNeighbors reuses the pre-analysis search once the LLM
// has supplied topics and the article has been assigned to a cluster.
func (s *RankingStats) FeatureInputWithNeighbors(fact EntryFacts, neighbors NeighborStats) FeatureInput {
	input := FeatureInput{
		Neighbors:        neighbors,
		Analysis:         &fact.Analysis,
		GlobalRejectRate: s.GlobalRejectRate,
		Feed:             s.Feeds[fact.FeedID],
		ClusterSize:      fact.ClusterSize,
		IsRepresentative: fact.IsRepresentative,
		ContentLength:    fact.ContentLength,
	}
	own, labeled := s.labels[fact.EntryID]
	if labeled {
		input.Feed = subtractLabel(input.Feed, own)
		input.GlobalRejectRate = smoothedRate(subtractLabel(s.global, own))
	}
	for _, topic := range fact.Analysis.Topics {
		value := s.Topics[topic]
		if labeled && own.topicPreference() {
			value = subtractLabel(value, own)
		}
		input.Topics = append(input.Topics, value)
	}
	return input
}

func subtractLabel(stats RateStats, label Label) RateStats {
	stats.Total -= label.Weight
	stats.Rejects -= label.Weight * label.Y
	if stats.Total < 0 {
		stats.Total = 0
	}
	if stats.Rejects < 0 {
		stats.Rejects = 0
	}
	return stats
}

// TrainingSamples keeps a deterministic order across workers. Both models
// reuse the same neighbor search and the same decayed observation.
func (s *RankingStats) TrainingSamples() []Sample {
	samples := make([]Sample, len(s.order))
	workers := min(runtime.GOMAXPROCS(0), 4, 1+len(samples)/256)
	var group sync.WaitGroup
	for worker := range workers {
		group.Go(func() {
			for i := worker; i < len(samples); i += workers {
				id := s.order[i]
				label := s.labels[id]
				input, _ := s.FeatureInputFor(s.facts[id])
				x := BuildFeatures(input)
				// The pre-analysis branch cannot know the user’s future reason.
				before := PreAnalysisFeatures(x)
				// Fit the relevant evidence rather than generalizing an advertorial
				// or poor writing to every article about the same subject.
				switch label.Reason {
				case ReasonLowQuality:
					keepFeatures(x, "bias", "clickbait", "info_density", "originality", "writing_quality", "llm_reject", "feed_reject")
				case ReasonPromotional:
					keepFeatures(x, "bias", "promotional", "type_promotion", "llm_reject", "feed_reject")
				case ReasonNotInterested:
					for _, name := range []string{"clickbait", "info_density", "originality", "writing_quality", "promotional"} {
						x[featureIndex[name]] = 0
					}
				}
				samples[i] = Sample{X: x, preAnalysis: before, Y: label.Y, Weight: label.Weight}
			}
		})
	}
	group.Wait()
	return samples
}
