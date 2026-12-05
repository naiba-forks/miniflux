// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"math"
)

// FeatureSchemaVersion changes whenever FeatureNames or their encoding
// changes. Stored models with another schema are remapped by name.
const FeatureSchemaVersion = 2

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
	"type_deal",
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
	// Added in schema 2; stored models without it get the prior.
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

// BuildFeatures encodes the input in FeatureNames order. Every value is kept
// roughly within [-1, 1] so prior variances are comparable across features.
func BuildFeatures(input FeatureInput) []float64 {
	a := input.Analysis
	global := clampProbability(input.GlobalRejectRate)
	x := make([]float64, len(FeatureNames))
	x[0] = 1
	x[1] = centeredOrdinal(a.Clickbait)
	x[2] = centeredOrdinal(a.InfoDensity)
	x[3] = centeredOrdinal(a.Promotional)
	x[4] = centeredOrdinal(a.Originality)
	x[5] = centeredOrdinal(a.WritingQuality)
	x[6] = (float64(a.RejectLikelihood)/100 - 0.5) * 2
	switch a.ContentType {
	case ContentTypeNews:
		x[7] = 1
	case ContentTypeTutorial:
		x[8] = 1
	case ContentTypeReview:
		x[9] = 1
	case ContentTypeOpinion:
		x[10] = 1
	case ContentTypeDeal:
		x[11] = 1
	case ContentTypePromotion:
		x[12] = 1
	}

	neighborRate := (input.Neighbors.WeightedRejects + neighborPriorStrength*global) / (input.Neighbors.WeightedTotal + neighborPriorStrength)
	x[13] = logitDifference(neighborRate, global)
	x[14] = math.Min(input.Neighbors.WeightedTotal, 5) / 5
	if input.Neighbors.MaxRejectSimilarity > 0.5 {
		x[15] = math.Min((input.Neighbors.MaxRejectSimilarity-0.5)/0.5, 1)
	}

	x[16] = logitDifference(betaMean(input.Feed, global), global)
	x[17] = evidence(input.Feed.Total)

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
	x[18] = topicReject
	x[19] = topicEvidence

	if input.ClusterSize > 1 && !input.IsRepresentative {
		x[20] = 1
	}
	if input.ClusterSize > 1 {
		x[21] = math.Min(math.Log2(float64(input.ClusterSize))/4, 1)
	}
	if input.ContentLength < 300 {
		x[22] = 1
	}
	if input.ContentLength > 3000 {
		x[23] = 1
	}
	if a.ContentType == ContentTypeQuestion {
		x[24] = 1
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
