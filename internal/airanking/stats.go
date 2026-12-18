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

// Keep a bounded reference set for nearest-neighbor retrieval. Reserve space for
// explicit votes even when a reader opens thousands of entries.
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

type trainingLabel struct {
	Label
	promptExample bool
}

// Bound implicit evidence after decay and after removing missing articles.
// A quarter of explicit weight is at most one fifth of total weight.
// Apply the budget before any feed, topic, vector or model consumes it.
func trainingLabels(labels []Label, facts map[int64]EntryFacts, now time.Time, halfLifeDays int) []trainingLabel {
	ordered := labelsByRecency(labels)
	var wanted, rejected, implicit float64
	for i := range ordered {
		l := &ordered[i]
		if _, ok := facts[l.EntryID]; !ok {
			l.Weight = 0
			continue
		}
		l.Weight *= DecayWeight(l.Time, now, halfLifeDays)
		if !l.Explicit() {
			implicit += l.Weight
		} else if l.Y == 1 {
			rejected += l.Weight
		} else {
			wanted += l.Weight
		}
	}
	// Votes are self-selected. Limit excess evidence from either side
	// before allocating the implicit budget, including for neighbor votes.
	const maxExcess = 5.0
	keptRejected, keptWanted := min(rejected, wanted+maxExcess), min(wanted, rejected+maxExcess)
	explicit := keptRejected + keptWanted
	scale := 1.0
	if implicit > explicit/4 {
		scale = explicit / 4 / implicit
	}
	usable := make([]trainingLabel, 0, len(ordered))
	for _, l := range ordered {
		// Prompt eligibility depends on age, not the class distribution.
		example := l.Explicit() && l.Weight >= .25
		if !l.Explicit() {
			l.Weight *= scale
		} else if l.Y == 1 && rejected > keptRejected {
			l.Weight *= keptRejected / rejected
		} else if l.Y == 0 && wanted > keptWanted {
			l.Weight *= keptWanted / wanted
		}
		if l.Weight > 0 {
			usable = append(usable, trainingLabel{l, example})
		}
	}
	return usable
}

func BuildRankingStats(labels []Label, facts map[int64]EntryFacts, now time.Time, halfLifeDays int) *RankingStats {
	stats := &RankingStats{Feeds: map[int64]RateStats{}, Topics: map[string]RateStats{}, labels: make(map[int64]Label, len(labels)), facts: facts}
	counts := map[bool]int{}
	for _, weighted := range trainingLabels(labels, facts, now, halfLifeDays) {
		label := weighted.Label
		fact := facts[label.EntryID]
		stats.labels[label.EntryID] = label
		stats.order = append(stats.order, label.EntryID)
		// A poorly written article says nothing about the reader's
		// interest in its source, topics or similar articles.
		if label.topicPreference() {
			stats.global = addLabel(stats.global, label)
			stats.Feeds[fact.FeedID] = addLabel(stats.Feeds[fact.FeedID], label)
			for _, topic := range fact.Analysis.Topics {
				stats.Topics[topic] = addLabel(stats.Topics[topic], label)
			}
		}
		explicit := label.Explicit()
		if len(fact.Vector) > 0 && counts[explicit] < neighborReferencesPerGroup {
			counts[explicit]++
			stats.Neighbors = append(stats.Neighbors, LabeledNeighbor{EntryID: label.EntryID, Title: fact.Title, Vector: fact.Vector, Y: label.Y, Reason: label.Reason, Weight: label.Weight, Explicit: weighted.promptExample})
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
	if labeled && own.topicPreference() {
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
					keepFeatures(x, "bias", "clickbait", "info_density", "originality", "writing_quality", "llm_reject")
				case ReasonPromotional:
					keepFeatures(x, "promotional", "type_promotion")
				case ReasonNotInterested:
					keepFeatures(x, "bias", "neighbor_reject", "max_reject_similarity", "feed_reject", "topic_reject")
				}
				samples[i] = Sample{X: x, preAnalysis: before, Y: label.Y, Weight: label.Weight}
			}
		})
	}
	group.Wait()
	return samples
}
