// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model // import "miniflux.app/v2/internal/model"

import (
	"time"

	"miniflux.app/v2/internal/airanking"
)

// AISettings holds the personalized ranking, deal and push settings of a user.
type AISettings struct {
	UserID                     int64
	EmbeddingURL               string
	EmbeddingModel             string
	EmbeddingAPIKey            string
	FoldThreshold              float64
	WeakNegativeWeight         float64
	DecayHalfLifeDays          int
	DailyExplorationLimit      int
	DedupThreshold             float64
	DedupWindowHours           int
	AutoReadFoldedDays         int
	BaseCurrency               string
	PushChannels               []string
	PushDailyLimit             int
	PushHighValueEnabled       bool
	PushQuietStart             int
	PushQuietEnd               int
	InterestProfile            string
	InterestProfileGeneratedAt *time.Time
	InterestProfileEdited      bool
}

// DefaultAISettings returns the defaults confirmed in the design document.
func DefaultAISettings(userID int64) *AISettings {
	return &AISettings{
		UserID:                userID,
		FoldThreshold:         0.6,
		WeakNegativeWeight:    0.3,
		DecayHalfLifeDays:     60,
		DailyExplorationLimit: 5,
		DedupThreshold:        0.85,
		DedupWindowHours:      48,
		BaseCurrency:          "USD",
		PushChannels:          []string{},
		PushDailyLimit:        10,
		PushQuietStart:        -1,
		PushQuietEnd:          -1,
	}
}

// EmbeddingEnabled reports whether a vector service is configured. Without
// one, vector features and deduplication are explicitly disabled.
func (s *AISettings) EmbeddingEnabled() bool {
	return s.EmbeddingURL != "" && s.EmbeddingModel != ""
}

// PushChannelEnabled reports whether AI push uses the integration channel.
func (s *AISettings) PushChannelEnabled(channel string) bool {
	for _, value := range s.PushChannels {
		if value == channel {
			return true
		}
	}
	return false
}

// EntryAIAnalysis is one row of entry_ai_analysis.
type EntryAIAnalysis struct {
	EntryID        int64
	UserID         int64
	Analysis       airanking.Analysis
	LLMModel       string
	Embedding      []float32
	EmbeddingModel string
	ClusterID      int64
	PReject        float64
	RankScore      float64
	Folded         bool
	FoldReasons    []airanking.Contribution
	Exploration    bool
	ModelVersion   int64
	AnalyzedAt     time.Time
	FrozenAt       *time.Time
}

// AIClusterMember is another article of the same event cluster.
type AIClusterMember struct {
	EntryID   int64
	Title     string
	FeedTitle string
	URL       string
}

// AIDealInsight is the deal card shown for a deal article.
type AIDealInsight struct {
	Unstructured     bool
	CategoryKey      string
	CategoryName     string
	Fields           []AIDealField
	Price            airanking.Money
	ComparablePrice  float64
	ComparableInBase *float64
	BaseCurrency     string
	FXDate           *time.Time
	Valuation        airanking.DealValuation
	ExpiresAt        *time.Time
	Expired          bool
	MatchedWatches   []string
	DuplicateCount   int
}

// AIDealField is one displayed deal field.
type AIDealField struct {
	Label string
	Value string
}

// EntryAIInsight is everything the list templates show for an article.
type EntryAIInsight struct {
	EntryID        int64
	Analysis       airanking.Analysis
	PReject        float64
	Folded         bool
	Exploration    bool
	Reasons        []airanking.Contribution
	ClusterID      int64
	ClusterMembers []AIClusterMember
	IsDeal         bool
	Deal           *AIDealInsight
	ThumbedDown    bool
	ThumbReason    string
}

// AIFeedbackEvent is one row of ai_feedback_events.
type AIFeedbackEvent struct {
	ID        int64
	UserID    int64
	EntryID   int64
	Type      string
	Reason    string
	Context   map[string]any
	RequestID string
	CreatedAt time.Time
}

// AIFeedbackRequest is sent by the web UI for one event.
type AIFeedbackRequest struct {
	RequestID string         `json:"request_id"`
	EntryID   int64          `json:"entry_id"`
	EventType string         `json:"event_type"`
	Reason    string         `json:"reason"`
	Context   map[string]any `json:"context"`
}

// AISeenContext tells the status handler how read entries were seen, so
// only articles that were really shown produce a "seen" event.
type AISeenContext struct {
	Source           string  `json:"source"`
	RequestID        string  `json:"request_id"`
	FoldedEntryIDs   []int64 `json:"folded_entry_ids"`
	FoldedExpanded   bool    `json:"folded_expanded"`
	FailedEntryIDs   []int64 `json:"failed_entry_ids"`
	ClusterMemberIDs []int64 `json:"cluster_member_ids"`
	ExplorationIDs   []int64 `json:"exploration_entry_ids"`
	PageName         string  `json:"page"`
}

// Sources of read status changes that count as "seen".
const (
	AISeenSourcePage   = "page"
	AISeenSourceSingle = "single"
)

// AIHealth tells whether AI processing works well enough to hide the
// Unread page.
type AIHealth struct {
	Configured bool
	Healthy    bool
	Problems   []string
}

// AIRankingModelRow is a stored model version.
type AIRankingModelRow struct {
	Model          *airanking.Model
	TrainedAt      time.Time
	TrainingEvents int
	Metrics        map[string]any
}
