// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"testing"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/integration/ai"
	"miniflux.app/v2/internal/model"
)

func TestAnalysisPlannerSeparatesEventsAndRespectsSplits(t *testing.T) {
	makeSource := func(id int64, v ...float32) *analysisSource {
		return &analysisSource{entry: &model.Entry{ID: id, Date: time.Unix(id, 0)}, fact: airanking.EntryFacts{Vector: v}}
	}
	if len(packAnalysisGroups(groupRelatedSources(nil, .85))) != 0 {
		t.Fatal("empty input produced work")
	}
	a, b, c := makeSource(1, 1, 0), makeSource(2, .866, .5), makeSource(3, .5, .866)
	a.excerptDecision = &airanking.Decision{Folded: true}
	b.entry.Date = a.entry.Date
	detached := makeSource(4, 0, 1)
	detached.excluded = map[int64]bool{7: true}
	c.match = airanking.ClusterCandidate{ClusterID: 7, EntryID: 99}
	local := makeSource(5, -1, 0)
	local.excerptDecision = &airanking.Decision{Folded: true}
	sources := []*analysisSource{b, local, c, detached, a}
	for id := int64(6); id <= 13; id++ {
		sources = append(sources, makeSource(id))
	}
	groups := packAnalysisGroups(groupRelatedSources(sources, .85))
	if len(groups) != 6 || len(groups[0]) != 2 || groups[0][0] != a || groups[0][1] != b || a.excerptDecision != nil || len(groups[1]) != 1 || groups[1][0] != c || len(groups[2]) != 1 || groups[2][0] != local || local.excerptDecision == nil || groups[3][0] != detached {
		t.Fatalf("unsafe grouping %v", groups)
	}
	seen := map[int64]bool{}
	for _, group := range groups {
		if len(group) == 0 || len(group) > ai.MaxAnalysisSources {
			t.Fatalf("bad batch size %d", len(group))
		}
		for _, item := range group {
			if seen[item.entry.ID] {
				t.Fatalf("duplicate source %d", item.entry.ID)
			}
			seen[item.entry.ID] = true
		}
	}
	if len(seen) != len(sources) || sameStory(c, detached, .85) || sameStory(detached, c, .85) {
		t.Fatal("lost source or ignored split")
	}
}

func TestScreeningProtectsEventOverflowAndKnownReports(t *testing.T) {
	var sources []*analysisSource
	for i := range ai.MaxAnalysisSources + 1 {
		sources = append(sources, &analysisSource{
			entry: &model.Entry{ID: int64(i + 1)}, fact: airanking.EntryFacts{Vector: []float32{1, 0}},
			excerptDecision: &airanking.Decision{Folded: true},
		})
	}
	known := &analysisSource{entry: &model.Entry{ID: 18}, match: airanking.ClusterCandidate{EntryID: 9}, excerptDecision: &airanking.Decision{Folded: true}}
	sources = append(sources, known)
	groups, candidates := groupRelatedSources(sources, .85)
	if len(candidates) != 0 || len(groups) != 3 || len(groups[0]) != ai.MaxAnalysisSources || len(groups[1]) != 1 || groups[1][0] != sources[ai.MaxAnalysisSources] || len(groups[2]) != 1 || groups[2][0] != known {
		t.Fatalf("incorrect event partition %v %v", groups, candidates)
	}
	for _, s := range sources {
		if s.excerptDecision != nil {
			t.Fatal("an event would use an excerpt", s.entry.ID)
		}
	}
}

func TestScreeningDecisionBoundaries(t *testing.T) {
	for _, score := range []int{-1, 0, 89, 101} {
		if d := screeningDecision(score, .6); d != nil {
			t.Fatalf("unsafe score %d %+v", score, d)
		}
	}
	if screeningDecision(90, .91) != nil {
		t.Fatal("ignored higher user threshold")
	}
	for _, score := range []int{90, 100} {
		d := screeningDecision(score, .9)
		if d == nil || !d.Folded || d.Exploration || d.PReject != float64(score)/100 || len(d.Reasons) != 1 || d.Reasons[0].Feature != "screening" {
			t.Fatalf("unexpected decision at %d %+v", score, d)
		}
	}
	if hasPositiveNeighbor(nil) || hasPositiveNeighbor([]airanking.LabeledNeighbor{
		{Y: 1, Similarity: 1, Weight: 1, Explicit: true},
		{Similarity: .79, Weight: 1, Explicit: true},
		{Similarity: 1, Weight: .49, Explicit: true},
		{Similarity: 1, Weight: 1},
	}) || !hasPositiveNeighbor([]airanking.LabeledNeighbor{{Y: 0, Similarity: .8, Weight: .5, Explicit: true}}) {
		t.Fatal("incorrect positive-neighbor protection")
	}
	p := aiEntryProcessor{settings: model.DefaultAISettings(1), clusterCands: []airanking.ClusterCandidate{{EntryID: 1, Vector: []float32{1, 0}, WatchMatch: true}}}
	if match, near := p.closestReport(2, []float32{.8, .6}, nil); !near || match.EntryID != 0 {
		t.Fatalf("watch neighbor should be protected without joining an event %+v %v", match, near)
	}
	if _, near := p.closestReport(2, []float32{0, 1}, nil); near {
		t.Fatal("unrelated watch blocks screening")
	}
}

func TestScreeningCancellationAndExclusions(t *testing.T) {
	settings := model.DefaultAISettings(1)
	p := aiEntryProcessor{settings: settings}
	var sources []*analysisSource
	for i := range ai.MinScreeningSources {
		sources = append(sources, &analysisSource{entry: &model.Entry{ID: int64(i + 1)}, input: ai.AnalysisInput{Content: "Brief item"}})
	}
	stopped := func() bool { return true }
	if err := p.screenIndependent(sources, stopped); err != errAIProcessingStopped {
		t.Fatalf("cancellation did not precede generation %v", err)
	}
	p.unfreeze = true
	if err := p.screenIndependent(sources, stopped); err != nil {
		t.Fatal("force refresh attempted screening", err)
	}
	p.unfreeze = false
	settings.PushHighValueEnabled = true
	if err := p.screenIndependent(sources, stopped); err != nil {
		t.Fatal("high-value pushes attempted screening", err)
	}
	settings.PushHighValueEnabled = false
	sources[0].prioritizeFull = true
	if err := p.screenIndependent(sources, stopped); err != nil {
		t.Fatal("protected source counted toward batch", err)
	}
	sources[0].prioritizeFull = false
	sources[0].entry.Starred = true
	if err := p.screenIndependent(sources, stopped); err != nil {
		t.Fatal("starred source counted toward batch", err)
	}
}
