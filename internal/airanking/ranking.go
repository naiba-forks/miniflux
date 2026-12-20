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

// Reasons distinguish topic preferences from quality judgments.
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
	EntryID    int64
	Type       string
	Reason     string
	CreatedAt  time.Time
	SingleRead bool
	OpenSource string
	// Folded is true when the entry was in the folded section when the
	// event happened (recorded by the web UI).
	Folded      bool
	Exploration bool
}

// Source survives weighting so even a full-weight read is never an endorsement.
type Label struct {
	EntryID        int64
	Y, Weight      float64
	Time           time.Time
	Reason, Source string
}

func (l Label) Explicit() bool {
	switch l.Source {
	case EventThumbUp, EventThumbDown, EventStarred, EventUnfoldCorrection:
		return true
	}
	return false
}

func (l Label) topicPreference() bool {
	return l.Reason != ReasonLowQuality && l.Reason != ReasonPromotional
}

// Keep fallback signals separate. Unstarring must not erase an open or
// correction, and a reason edit must never create an extra observation.
type feedbackState struct {
	thumb, star, correction, opened, seen FeedbackEvent
	visible, reviewed, exploration        bool
}

func resolveFeedback(events []FeedbackEvent) ([]int64, map[int64]*feedbackState) {
	ordered := append([]FeedbackEvent(nil), events...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].CreatedAt.Before(ordered[j].CreatedAt) })
	states := make(map[int64]*feedbackState)
	var ids []int64
	for _, e := range ordered {
		if e.EntryID <= 0 {
			continue
		}
		s := states[e.EntryID]
		if s == nil {
			s = &feedbackState{}
			states[e.EntryID] = s
			ids = append(ids, e.EntryID)
		}
		switch e.Type {
		case EventThumbDown, EventThumbUp:
			s.thumb = e
		case EventThumbDownRevoked, EventThumbUpRevoked:
			if e.Type == s.thumb.Type+"_revoked" {
				s.thumb = FeedbackEvent{}
			}
			continue
		case EventStarred:
			s.star = e
			continue
		case EventUnstarred:
			s.star = FeedbackEvent{}
			continue
		case EventOpened:
			s.opened = e
		case EventUnfoldCorrection:
			s.correction = e
			e.Folded = true
		case EventSeenMarkedRead:
			// Page clears used to overwhelm explicit votes. Only a known
			// single action outside folded review can express weak interest.
			if e.SingleRead && !e.Folded {
				s.seen = e
			}
		default:
			continue
		}
		if e.Folded {
			s.reviewed = true
		} else {
			s.visible = true
			s.exploration = s.exploration || e.Exploration
		}
	}
	return ids, states
}

func (s *feedbackState) label(weakWeight float64) Label {
	e, weight := s.thumb, 1.0
	switch {
	case e.Type == EventThumbDown && e.Reason == ReasonDuplicate:
		return Label{}
	case e.Type != "":
	case s.correction.Type != "":
		e = s.correction
	case s.star.Type != "":
		e, weight = s.star, 0.9
	case s.opened.Type != "":
		e, weight = s.opened, 0.5
	case s.seen.Type != "":
		e, weight = s.seen, weakWeight
	default:
		return Label{}
	}
	l := Label{EntryID: e.EntryID, Source: e.Type, Reason: e.Reason, Time: e.CreatedAt, Weight: weight}
	if e.Type == EventThumbDown {
		l.Y = 1
	}
	return l
}

// BuildLabels returns at most one effective observation per article.
func BuildLabels(events []FeedbackEvent, weakNegativeWeight float64) []Label {
	ids, states := resolveFeedback(events)
	labels := make([]Label, 0, len(ids))
	for _, id := range ids {
		if l := states[id].label(weakNegativeWeight); l.Weight > 0 {
			labels = append(labels, l)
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

// CanUseExcerpt requires corroborating topic votes. Quality complaints,
// isolated dislikes and conflicting evidence never qualify.
func CanUseExcerpt(score, foldThreshold float64, examples []LabeledNeighbor) bool {
	if !(score >= max(.90, foldThreshold) && score <= 1) {
		return false
	}
	rejects := map[int64]bool{}
	for _, n := range examples {
		if n.EntryID <= 0 || !n.Explicit || !(n.Weight >= .5 && n.Similarity >= .80) {
			continue
		}
		if n.Y != 1 {
			return false
		}
		if n.Reason == ReasonNotInterested || n.Reason == "" {
			rejects[n.EntryID] = true
		}
	}
	return len(rejects) >= 3
}
