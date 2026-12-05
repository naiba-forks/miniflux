// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package airanking contains the pure logic of the personalized AI ranking:
// structured LLM analysis, features, the Bayesian logistic regression model,
// ranking decisions, event deduplication, the deal channel and metrics.
// It has no database or network access so every rule can be unit tested.
package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// AnalysisSchemaVersion is stored with every analysis so later prompt
// changes can be told apart from older rows.
const AnalysisSchemaVersion = 1

// Ordinal judgments use a 0-3 scale with explicit level definitions in the
// prompt, which spreads results better than a single 1-10 score.
const maxOrdinal = 3

// Content types returned by the LLM.
const (
	ContentTypeNews      = "news"
	ContentTypeTutorial  = "tutorial"
	ContentTypeReview    = "review"
	ContentTypeOpinion   = "opinion"
	ContentTypeDeal      = "deal"
	ContentTypePromotion = "promotion"
	ContentTypeQuestion  = "question"
	ContentTypeOther     = "other"
)

var validContentTypes = map[string]bool{
	ContentTypeNews: true, ContentTypeTutorial: true, ContentTypeReview: true, ContentTypeOpinion: true,
	ContentTypeDeal: true, ContentTypePromotion: true, ContentTypeQuestion: true, ContentTypeOther: true,
}

// Analysis is the structured output of the LLM for one article.
type Analysis struct {
	Summary          string          `json:"summary"`
	KeyPoints        []string        `json:"key_points"`
	ContentType      string          `json:"content_type"`
	Topics           []string        `json:"topics"`
	Clickbait        int             `json:"clickbait"`
	InfoDensity      int             `json:"info_density"`
	Promotional      int             `json:"promotional"`
	Originality      int             `json:"originality"`
	WritingQuality   int             `json:"writing_quality"`
	RejectLikelihood int             `json:"reject_likelihood"`
	Reason           string          `json:"reason"`
	Deal             *DealExtraction `json:"deal,omitempty"`
}

// DealExtraction holds the raw deal fields extracted by the LLM. Fields are
// normalized against the category definition by NormalizeDeal.
type DealExtraction struct {
	Category  string         `json:"category"`
	Fields    map[string]any `json:"fields"`
	ExpiresAt string         `json:"expires_at,omitempty"`
}

// RequiredAnalysisKeys lists keys the model must return. A missing key is a
// failed analysis rather than a silently defaulted value.
var RequiredAnalysisKeys = []string{
	"summary", "content_type", "clickbait", "info_density", "promotional",
	"originality", "writing_quality", "reject_likelihood", "reason",
}

// Normalize validates the analysis and clamps ordinal values into range.
func (a *Analysis) Normalize() error {
	a.Summary = strings.TrimSpace(a.Summary)
	if a.Summary == "" {
		return errors.New("summary is empty")
	}
	a.ContentType = strings.ToLower(strings.TrimSpace(a.ContentType))
	if !validContentTypes[a.ContentType] {
		return fmt.Errorf("invalid content_type %q", a.ContentType)
	}
	a.Clickbait = clampInt(a.Clickbait, 0, maxOrdinal)
	a.InfoDensity = clampInt(a.InfoDensity, 0, maxOrdinal)
	a.Promotional = clampInt(a.Promotional, 0, maxOrdinal)
	a.Originality = clampInt(a.Originality, 0, maxOrdinal)
	a.WritingQuality = clampInt(a.WritingQuality, 0, maxOrdinal)
	a.RejectLikelihood = clampInt(a.RejectLikelihood, 0, 100)
	a.Reason = strings.TrimSpace(a.Reason)
	a.KeyPoints = compactStrings(a.KeyPoints, 6)
	a.Topics = normalizeTopics(a.Topics)
	if a.Deal != nil && strings.TrimSpace(a.Deal.Category) == "" {
		a.Deal = nil
	}
	if a.Deal != nil {
		a.Deal.Category = strings.ToLower(strings.TrimSpace(a.Deal.Category))
	}
	return nil
}

// QualityScore returns a value in [0,1] built from the quality judgments.
func (a *Analysis) QualityScore() float64 {
	return float64(a.InfoDensity+a.Originality+a.WritingQuality) / float64(3*maxOrdinal)
}

// LegacyScore maps a reject probability to the historical 1-10 ai_score so
// existing templates and API clients keep working.
func LegacyScore(pReject float64) int {
	score := 1 + int(math.Round(9*(1-pReject)))
	return clampInt(score, 1, 10)
}

func clampInt(value, minValue, maxValue int) int {
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

func compactStrings(values []string, limit int) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		result = append(result, value)
		if len(result) == limit {
			break
		}
	}
	return result
}

// normalizeTopics lowercases and deduplicates topic labels so per-topic
// statistics do not split on spelling variants.
func normalizeTopics(topics []string) []string {
	seen := make(map[string]bool, len(topics))
	result := make([]string, 0, len(topics))
	for _, topic := range topics {
		topic = strings.ToLower(strings.TrimSpace(topic))
		if topic == "" || seen[topic] {
			continue
		}
		seen[topic] = true
		result = append(result, topic)
		if len(result) == 5 {
			break
		}
	}
	return result
}
