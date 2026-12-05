// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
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
	Feeds            map[int64]RateStats
	Topics           map[string]RateStats
	Neighbors        []LabeledNeighbor
	labels           map[int64]Label
	facts            map[int64]EntryFacts
}

// BuildRankingStats aggregates labels per feed and topic and collects the
// labeled vectors used for neighbor retrieval.
func BuildRankingStats(labels []Label, facts map[int64]EntryFacts) *RankingStats {
	stats := &RankingStats{
		GlobalRejectRate: GlobalRejectRate(labels),
		Feeds:            make(map[int64]RateStats),
		Topics:           make(map[string]RateStats),
		labels:           make(map[int64]Label, len(labels)),
		facts:            facts,
	}
	for _, label := range labels {
		stats.labels[label.EntryID] = label
		fact, ok := facts[label.EntryID]
		if !ok {
			continue
		}
		feed := stats.Feeds[fact.FeedID]
		feed.Total += label.Weight
		feed.Rejects += label.Weight * label.Y
		stats.Feeds[fact.FeedID] = feed
		for _, topic := range fact.Analysis.Topics {
			value := stats.Topics[topic]
			value.Total += label.Weight
			value.Rejects += label.Weight * label.Y
			stats.Topics[topic] = value
		}
		if len(fact.Vector) > 0 {
			stats.Neighbors = append(stats.Neighbors, LabeledNeighbor{
				EntryID: label.EntryID, Title: fact.Title, Vector: fact.Vector, Y: label.Y, Reason: label.Reason,
			})
		}
	}
	return stats
}

// LabelCount returns the number of labeled articles.
func (s *RankingStats) LabelCount() int {
	return len(s.labels)
}

// FeatureInputFor builds the feature input of an article. When the article
// itself is labeled (training), its own label is removed from the feed and
// topic statistics so the model cannot read its answer from them.
func (s *RankingStats) FeatureInputFor(fact EntryFacts) (FeatureInput, []LabeledNeighbor) {
	input := FeatureInput{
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
	}
	for _, topic := range fact.Analysis.Topics {
		value := s.Topics[topic]
		if labeled {
			value = subtractLabel(value, own)
		}
		input.Topics = append(input.Topics, value)
	}
	var examples []LabeledNeighbor
	if len(fact.Vector) > 0 {
		input.Neighbors, examples = FindNeighbors(fact.EntryID, fact.Vector, s.Neighbors)
	}
	return input, examples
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

// TrainingSamples builds decayed samples for every labeled article with facts.
func (s *RankingStats) TrainingSamples(now time.Time, halfLifeDays int) []Sample {
	samples := make([]Sample, 0, len(s.labels))
	for entryID, label := range s.labels {
		fact, ok := s.facts[entryID]
		if !ok {
			continue
		}
		input, _ := s.FeatureInputFor(fact)
		samples = append(samples, Sample{
			X:      BuildFeatures(input),
			Y:      label.Y,
			Weight: label.Weight * DecayWeight(label.Time, now, halfLifeDays),
		})
	}
	return samples
}
