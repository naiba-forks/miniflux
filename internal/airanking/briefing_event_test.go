// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking

import (
	"math"
	"slices"
	"testing"
	"time"
)

func TestExcerptRequiresCorroboration(t *testing.T) {
	votes := make([]LabeledNeighbor, 3)
	for i := range votes {
		votes[i] = LabeledNeighbor{EntryID: int64(i + 1), Explicit: true, Y: 1, Reason: ReasonNotInterested, Similarity: .8, Weight: .5}
	}
	if !CanUseExcerpt(.9, .8, votes) || !CanUseExcerpt(1, 1, votes) {
		t.Fatal("threshold is inclusive")
	}
	if CanUseExcerpt(.899, .6, votes) || CanUseExcerpt(.91, .92, votes) || CanUseExcerpt(0, 0, nil) || CanUseExcerpt(1, .9, votes[:2]) || CanUseExcerpt(math.NaN(), .6, votes) || CanUseExcerpt(1.1, .7, votes) {
		t.Fatal("unsafe excerpt at threshold")
	}
	conflicting := votes[0]
	conflicting.EntryID, conflicting.Y, conflicting.Reason = 4, 0, ""
	if CanUseExcerpt(1, .8, append(votes, conflicting)) {
		t.Fatal("conflicting positive ignored")
	}
	for _, change := range []func(*LabeledNeighbor){
		func(n *LabeledNeighbor) { n.Weight = .499 },
		func(n *LabeledNeighbor) { n.Similarity = .799 },
		func(n *LabeledNeighbor) { n.Explicit = false },
		func(n *LabeledNeighbor) { n.Reason = ReasonLowQuality },
		func(n *LabeledNeighbor) { n.Reason = ReasonPromotional },
		func(n *LabeledNeighbor) { n.Reason = ReasonDuplicate },
		func(n *LabeledNeighbor) { n.EntryID = 1 },
	} {
		changed := slices.Clone(votes)
		change(&changed[2])
		if CanUseExcerpt(.99, .9, changed) {
			t.Errorf("weak or repeated vote %+v", changed[2])
		}
	}
	a := Analysis{Excerpt: true, ContentType: ContentTypePromotion, Clickbait: 3, RejectLikelihood: 100}
	x := BuildFeatures(FeatureInput{Analysis: &a, GlobalRejectRate: .2, ClusterSize: 1, IsRepresentative: true})
	if a.QualityScore() != .5 || !slices.Equal(x, PreAnalysisFeatures(x)) || x[featureIndex["bias"]] != 1 {
		t.Fatal("local excerpt has subjective features")
	}
}

func TestVisibleEventSourcesAndHistory(t *testing.T) {
	now := time.Now()
	first := BriefingArticle{ID: 10, ClusterID: 4, Published: now.Add(-time.Minute), Collected: now, Rank: 1, PreviousID: 8, Previous: "Before", Analysis: Analysis{Summary: "First"}}
	next := first
	next.ID, next.Rank, next.Published = 11, .3, now
	next.Analysis = Analysis{Summary: "Second", Event: &EventUpdate{Text: "Update", SourceIDs: []int64{11, 10}, PreviousID: 8}}
	build := func(a, b BriefingArticle) Briefing {
		return BuildBriefing([]BriefingArticle{b, a}, nil, now, 3)
	}
	b := build(first, next)
	if len(b.Picks) != 1 || b.Picks[0].ID != 10 || b.Picks[0].EventText != "Update" || b.Picks[0].Analysis.Summary != "First" || len(b.Picks[0].Citations) != 2 || !slices.Equal(b.HighlightIDs(12), []int64{11, 10}) || len(b.HighlightIDs(0)) != 0 || len(b.HighlightIDs(1)) != 1 {
		t.Fatalf("missing event on best-ranked source %+v", b)
	}
	for _, change := range []func(*BriefingArticle){
		func(a *BriefingArticle) { a.ClusterID = 5 },
		func(a *BriefingArticle) { a.Folded = true },
		func(a *BriefingArticle) { a.Watch = true },
		func(a *BriefingArticle) { a.Later = true },
		func(a *BriefingArticle) { a.PreviousID = 9 },
		func(a *BriefingArticle) { a.Published = first.Published.Add(-time.Second) },
		func(a *BriefingArticle) {
			a.Analysis.Event = &EventUpdate{Text: "Missing", SourceIDs: []int64{10, 12}, PreviousID: 8}
		},
	} {
		altered := next
		change(&altered)
		got := build(first, altered)
		if len(got.Picks) == 0 || got.Picks[0].EventText != "" || got.Picks[0].Analysis.Summary != "First" || len(got.Picks[0].Citations) != 0 {
			t.Errorf("stale event retained %+v", altered)
		}
	}
}
