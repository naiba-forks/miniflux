// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model // import "miniflux.app/v2/internal/model"

import (
	"time"

	"miniflux.app/v2/internal/airanking"
)

// AISettings holds the personalized ranking, watch and push settings of a user.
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
	PushChannels               []string
	PushDailyLimit             int
	PushHighValueEnabled       bool
	PushQuietStart             int
	PushQuietEnd               int
	InterestProfile            string
	InterestProfileGeneratedAt *time.Time
	InterestProfileEdited      bool
	LearnedInterestProfile     string
	ProfileCheckedAt           *time.Time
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
	EntryID           int64
	UserID            int64
	Analysis          airanking.Analysis
	LLMModel          string
	Embedding         []float32
	EmbeddingModel    string
	ClusterID         int64
	PReject           float64
	PreAnalysisReject *float64
	WatchesEnabled    bool
	RankScore         float64
	Folded            bool
	FoldReasons       []airanking.Contribution
	Exploration       bool
	ModelVersion      int64
	AnalyzedAt        time.Time
	FrozenAt          *time.Time
}

// AIClusterMember is another article of the same event cluster.
type AIClusterMember struct {
	EntryID   int64
	Title     string
	FeedTitle string
	URL       string
}

// AIWatch is a natural language condition checked on every article.
type AIWatch struct {
	ID          int64
	UserID      int64
	Condition   string
	Enabled     bool
	PushEnabled bool
	CreatedAt   time.Time
	MatchCount  int
}

// AIWatchMatch is a watch an article satisfies.
type AIWatchMatch struct {
	WatchID   int64
	Condition string
	Reason    string
}

// EntryAIInsight is everything the list templates show for an article.
type EntryAIInsight struct {
	EntryID           int64
	Analysis          airanking.Analysis
	PReject           float64
	PreAnalysisReject *float64
	WatchesEnabled    bool
	Folded            bool
	Exploration       bool
	Reasons           []airanking.Contribution
	ClusterID         int64
	ClusterMembers    []AIClusterMember
	WatchMatches      []AIWatchMatch
	ThumbedDown       bool
	ThumbReason       string
	ThumbedUp         bool
}

// FoldReasonFeatures returns the features of the two strongest reasons
// that raised the probability of rejection. Reasons are sorted by absolute
// value, so reasons that lowered it are skipped.
func (i *EntryAIInsight) FoldReasonFeatures() []string {
	var features []string
	for _, reason := range i.Reasons {
		if reason.Value > 0 && len(features) < 2 {
			features = append(features, reason.Feature)
		}
	}
	return features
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
	StoredFeatureSchema int
	Model               *airanking.Model
	TrainedAt           time.Time
	TrainingEvents      int
	Metrics             map[string]any
}
