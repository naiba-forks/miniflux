// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"math"
	"slices"
)

// FeatureSchemaVersion changes whenever FeatureNames or their encoding
// changes. Stored models with another schema are remapped by name.
const FeatureSchemaVersion = 4

// FeatureNames is the ordered list of model inputs. Raw embeddings are not
// fed to the model: a few hundred labels cannot fit hundreds of weights.
var FeatureNames = []string{
	"bias",
	"clickbait",
	"info_density",
	"promotional",
	"originality",
	"writing_quality",
	"llm_reject",
	"type_news",
	"type_tutorial",
	"type_review",
	"type_opinion",
	"type_promotion",
	"neighbor_reject",
	"neighbor_support",
	"max_reject_similarity",
	"feed_reject",
	"feed_evidence",
	"topic_reject",
	"topic_evidence",
	"duplicate_member",
	"cluster_size",
	"length_short",
	"length_long",
	"type_question",
}

// Beta prior strength used to shrink per-feed and per-topic reject rates
// toward the global rate, so one 👎 on a new feed does not condemn it.
const betaPriorStrength = 5.0

// neighborPriorStrength shrinks the neighbor vote toward the global rate
// when only a few weakly similar labeled articles exist.
const neighborPriorStrength = 2.0

// RateStats counts labeled outcomes for a feed or a topic.
type RateStats struct {
	Rejects float64
	Total   float64
}

// NeighborStats summarizes the labeled articles closest to a new article.
type NeighborStats struct {
	WeightedRejects     float64
	WeightedTotal       float64
	MaxRejectSimilarity float64
}

// FeatureInput is everything needed to compute the features of one article.
type FeatureInput struct {
	Analysis         *Analysis
	GlobalRejectRate float64
	Neighbors        NeighborStats
	Feed             RateStats
	Topics           []RateStats
	ClusterSize      int
	IsRepresentative bool
	ContentLength    int
}

// featureIndex maps feature names to their position in FeatureNames.
// Features are set by name so adding or removing one cannot shift others.
var featureIndex = func() map[string]int {
	index := make(map[string]int, len(FeatureNames))
	for i, name := range FeatureNames {
		index[name] = i
	}
	return index
}()

// contentTypeFeatures maps content types to their indicator feature.
// "other" is the baseline and has no feature.
var contentTypeFeatures = map[string]string{
	ContentTypeNews: "type_news", ContentTypeTutorial: "type_tutorial", ContentTypeReview: "type_review",
	ContentTypeOpinion: "type_opinion", ContentTypePromotion: "type_promotion", ContentTypeQuestion: "type_question",
}

// BuildFeatures encodes the input in FeatureNames order. Every value is kept
// roughly within [-1, 1] so prior variances are comparable across features.
func BuildFeatures(input FeatureInput) []float64 {
	a := input.Analysis
	global := clampProbability(input.GlobalRejectRate)
	x := make([]float64, len(FeatureNames))
	set := func(name string, value float64) {
		index, ok := featureIndex[name]
		if !ok {
			// A misspelled name would otherwise overwrite the bias.
			panic("airanking: unknown feature " + name)
		}
		x[index] = value
	}

	set("bias", 1)
	set("clickbait", centeredOrdinal(a.Clickbait))
	set("info_density", centeredOrdinal(a.InfoDensity))
	set("promotional", centeredOrdinal(a.Promotional))
	set("originality", centeredOrdinal(a.Originality))
	set("writing_quality", centeredOrdinal(a.WritingQuality))
	set("llm_reject", (float64(a.RejectLikelihood)/100-0.5)*2)
	if name, ok := contentTypeFeatures[a.ContentType]; ok {
		set(name, 1)
	}

	neighborRate := (input.Neighbors.WeightedRejects + neighborPriorStrength*global) / (input.Neighbors.WeightedTotal + neighborPriorStrength)
	set("neighbor_reject", logitDifference(neighborRate, global))
	set("neighbor_support", math.Min(input.Neighbors.WeightedTotal, 5)/5)
	if input.Neighbors.MaxRejectSimilarity > 0.5 {
		set("max_reject_similarity", math.Min((input.Neighbors.MaxRejectSimilarity-0.5)/0.5, 1))
	}

	set("feed_reject", logitDifference(betaMean(input.Feed, global), global))
	set("feed_evidence", evidence(input.Feed.Total))

	// Use the topic with the strongest evidence of rejection among the
	// article's topics; an article is unwanted if any of its topics is.
	topicReject, topicEvidence := 0.0, 0.0
	for _, topic := range input.Topics {
		value := logitDifference(betaMean(topic, global), global)
		if value > topicReject {
			topicReject = value
		}
		topicEvidence = math.Max(topicEvidence, evidence(topic.Total))
	}
	set("topic_reject", topicReject)
	set("topic_evidence", topicEvidence)

	if input.ClusterSize > 1 && !input.IsRepresentative {
		set("duplicate_member", 1)
	}
	if input.ClusterSize > 1 {
		set("cluster_size", math.Min(math.Log2(float64(input.ClusterSize))/4, 1))
	}
	if input.ContentLength < 300 {
		set("length_short", 1)
	}
	if input.ContentLength > 3000 {
		set("length_long", 1)
	}
	return x
}

func centeredOrdinal(value int) float64 {
	return (float64(value) - float64(maxOrdinal)/2) / (float64(maxOrdinal) / 2)
}

func betaMean(stats RateStats, global float64) float64 {
	return (stats.Rejects + betaPriorStrength*global) / (stats.Total + betaPriorStrength)
}

// BetaMean exposes the shrunk reject rate for reports.
func BetaMean(stats RateStats, global float64) float64 {
	return betaMean(stats, clampProbability(global))
}

func evidence(total float64) float64 {
	return math.Min(math.Log1p(total)/math.Log(100), 1)
}

func logitDifference(rate, global float64) float64 {
	value := (logit(clampProbability(rate)) - logit(global)) / 2
	return math.Max(-2, math.Min(2, value))
}

func clampProbability(p float64) float64 {
	if math.IsNaN(p) {
		return 0.5
	}
	return math.Max(0.01, math.Min(0.99, p))
}

func logit(p float64) float64 {
	return math.Log(p / (1 - p))
}

func sigmoid(z float64) float64 {
	if z >= 0 {
		return 1 / (1 + math.Exp(-z))
	}
	e := math.Exp(z)
	return e / (1 + e)
}

// coldStartMeans encodes the prior direction of each feature before any
// feedback exists. Features without an obvious direction start at zero and
// are learned from data. Unsupported LLM judgments lose weight over time.
var coldStartMeans = map[string]float64{
	"bias":                  -1.0,
	"clickbait":             1.2,
	"info_density":          -0.8,
	"promotional":           1.0,
	"originality":           -0.5,
	"writing_quality":       -0.7,
	"llm_reject":            1.5,
	"type_promotion":        0.8,
	"neighbor_reject":       1.5,
	"max_reject_similarity": 1.0,
	"feed_reject":           1.0,
	"topic_reject":          0.8,
	"duplicate_member":      1.5,
}

// Prior precision: 1 means a prior standard deviation of 1 per weight, low
// enough for a few dozen labels to move a weight noticeably.
const coldStartPrecision = 1.0

func keepFeatures(x []float64, names ...string) {
	for i, name := range FeatureNames {
		if !slices.Contains(names, name) {
			x[i] = 0
		}
	}
}

// PreAnalysisFeatures is an allow list. In particular, cluster membership
// and representative selection are only known after LLM analysis.
func PreAnalysisFeatures(features []float64) []float64 {
	x := slices.Clone(features)
	keepFeatures(x, "bias", "neighbor_reject", "neighbor_support", "max_reject_similarity", "feed_reject", "feed_evidence", "length_short", "length_long")
	return x
}
