// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"math"
	"sort"
	"time"
)

// Decision is the ranking outcome of one article.
type Decision struct {
	PReject     float64
	RankScore   float64
	Folded      bool
	Exploration bool
	Reasons     []Contribution
}

// DecisionInput holds what Decide needs besides the model.
type DecisionInput struct {
	EntryID            int64
	Features           []float64
	Quality            float64
	FoldThreshold      float64
	ExplorationAllowed bool
}

// Decide folds an article when the posterior-mean P(reject) reaches the
// threshold. Thompson sampling is used only to unfold: an article folded by
// the mean but not by a posterior draw is shown as exploration. Folding by
// a random draw is avoided because early posteriors are wide and would hide
// good articles at random.
func Decide(m *Model, input DecisionInput) Decision {
	p := m.Predict(input.Features)
	decision := Decision{
		PReject:   p,
		RankScore: (1 - p) * (0.5 + 0.5*input.Quality),
		Folded:    p >= input.FoldThreshold,
		Reasons:   m.Contributions(input.Features),
	}
	if decision.Folded && input.ExplorationAllowed {
		sampled := m.PredictSampled(input.Features, ExplorationSeed(input.EntryID, m.Version))
		if sampled < input.FoldThreshold {
			decision.Folded = false
			decision.Exploration = true
		}
	}
	if len(decision.Reasons) > 6 {
		decision.Reasons = decision.Reasons[:6]
	}
	return decision
}

// Feedback event types stored in ai_feedback_events.
const (
	EventSeenMarkedRead   = "seen_marked_read"
	EventThumbDown        = "thumb_down"
	EventThumbDownRevoked = "thumb_down_revoked"
	EventThumbUp          = "thumb_up"
	EventThumbUpRevoked   = "thumb_up_revoked"
	EventOpened           = "opened"
	EventStarred          = "starred"
	EventUnstarred        = "unstarred"
	EventUnfoldCorrection = "unfold_correction"
	EventFoldedExpanded   = "folded_expanded"
	EventClusterSplit     = "cluster_split"
)

// Thumb-down reasons. A reason is context for the language model and the
// interest profile; only ReasonDuplicate changes training (see BuildLabels).
const (
	ReasonNotInterested = "not_interested"
	ReasonLowQuality    = "low_quality"
	ReasonPromotional   = "promotional"
	ReasonDuplicate     = "duplicate"
)

// ThumbDownReasons lists the reasons offered after a 👎, in display order.
var ThumbDownReasons = []string{ReasonNotInterested, ReasonLowQuality, ReasonPromotional, ReasonDuplicate}

// ValidEventTypes lists event types accepted from the web UI.
var ValidEventTypes = map[string]bool{
	EventThumbDown: true, EventThumbDownRevoked: true, EventThumbUp: true, EventThumbUpRevoked: true, EventOpened: true, EventStarred: true,
	EventUnstarred: true, EventUnfoldCorrection: true, EventFoldedExpanded: true,
	EventClusterSplit: true, EventSeenMarkedRead: true,
}

// IsValidReason reports whether the reason is allowed for the event type.
func IsValidReason(eventType, reason string) bool {
	if reason == "" {
		return true
	}
	var allowed []string
	switch eventType {
	case EventThumbDown:
		allowed = ThumbDownReasons
	default:
		return false
	}
	for _, value := range allowed {
		if value == reason {
			return true
		}
	}
	return false
}

// FeedbackEvent is the subset of a stored event used for training.
type FeedbackEvent struct {
	EntryID   int64
	Type      string
	Reason    string
	CreatedAt time.Time
	// Folded is true when the entry was in the folded section when the
	// event happened (recorded by the web UI).
	Folded bool
}

// Label is the training label derived from all events of an article.
type Label struct {
	EntryID int64
	Y       float64
	Weight  float64
	Time    time.Time
	Reason  string
}

// BuildLabels derives one label per article from its events, in time order.
// A 👎 that was not revoked is a positive; 👍, opening, starring and
// correcting a fold are strong negatives; being seen and marked read without
// 👎 is a weak negative because skipping 👎 does not prove an article was
// wanted. Offline evaluation on real feedback showed the weak negatives
// carry most of the ranking signal, including pages marked read in bulk.
func BuildLabels(events []FeedbackEvent, weakNegativeWeight float64) []Label {
	type state struct {
		thumbDown      bool
		thumbDownTime  time.Time
		reason         string
		thumbUp        bool
		thumbUpTime    time.Time
		strongNegative bool
		strongTime     time.Time
		seen           bool
		seenTime       time.Time
	}
	sorted := append([]FeedbackEvent(nil), events...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].CreatedAt.Before(sorted[j].CreatedAt) })

	states := make(map[int64]*state)
	order := make([]int64, 0)
	for _, event := range sorted {
		if event.EntryID == 0 {
			continue
		}
		s, ok := states[event.EntryID]
		if !ok {
			s = &state{}
			states[event.EntryID] = s
			order = append(order, event.EntryID)
		}
		switch event.Type {
		// 👍 and 👎 exclude each other: the latest one wins.
		case EventThumbDown:
			s.thumbDown, s.thumbDownTime, s.reason = true, event.CreatedAt, event.Reason
			s.thumbUp = false
		case EventThumbDownRevoked:
			s.thumbDown, s.reason = false, ""
		case EventThumbUp:
			s.thumbUp, s.thumbUpTime = true, event.CreatedAt
			s.thumbDown, s.reason = false, ""
		case EventThumbUpRevoked:
			s.thumbUp = false
		case EventOpened, EventStarred, EventUnfoldCorrection:
			s.strongNegative, s.strongTime = true, event.CreatedAt
		case EventSeenMarkedRead:
			// Folded entries marked read with the page were skimmed at
			// best; treating them as "accepted" taught the model to stop
			// folding junk. Only explicit feedback counts for them.
			if !event.Folded {
				s.seen, s.seenTime = true, event.CreatedAt
			}
		}
	}

	labels := make([]Label, 0, len(order))
	for _, entryID := range order {
		s := states[entryID]
		switch {
		case s.thumbDown && s.reason == ReasonDuplicate:
			// A duplicate says nothing about the article: its story may
			// be wanted. Treating it as rejected taught the model to
			// reject the topic, and as seen to accept it; neither holds.
			continue
		case s.thumbDown:
			labels = append(labels, Label{EntryID: entryID, Y: 1, Weight: 1, Time: s.thumbDownTime, Reason: s.reason})
		case s.thumbUp:
			labels = append(labels, Label{EntryID: entryID, Y: 0, Weight: 1, Time: s.thumbUpTime})
		case s.strongNegative:
			labels = append(labels, Label{EntryID: entryID, Y: 0, Weight: 1, Time: s.strongTime})
		case s.seen && weakNegativeWeight > 0:
			labels = append(labels, Label{EntryID: entryID, Y: 0, Weight: weakNegativeWeight, Time: s.seenTime})
		}
	}
	return labels
}

// DecayWeight halves the weight of a label every halfLifeDays.
func DecayWeight(labelTime, now time.Time, halfLifeDays int) float64 {
	if halfLifeDays <= 0 {
		return 1
	}
	ageDays := now.Sub(labelTime).Hours() / 24
	if ageDays <= 0 {
		return 1
	}
	return math.Pow(0.5, ageDays/float64(halfLifeDays))
}

// GlobalRejectRate returns the smoothed share of positives among labels.
// The prior keeps early estimates near 20 percent.
func GlobalRejectRate(labels []Label) float64 {
	rejects, total := 0.0, 0.0
	for _, label := range labels {
		total += label.Weight
		rejects += label.Weight * label.Y
	}
	return (rejects + 0.2*10) / (total + 10)
}
