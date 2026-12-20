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
	if len(planAnalysis(nil, .85)) != 0 {
		t.Fatal("empty input produced work")
	}
	a, b, c := makeSource(1, 1, 0), makeSource(2, .866, .5), makeSource(3, .5, .866)
	a.local = &airanking.Decision{Folded: true}
	b.entry.Date = a.entry.Date
	detached := makeSource(4, 0, 1)
	detached.excluded = map[int64]bool{7: true}
	c.match = airanking.ClusterCandidate{ClusterID: 7, EntryID: 99}
	local := makeSource(5, -1, 0)
	local.local = &airanking.Decision{Folded: true}
	sources := []*analysisSource{b, local, c, detached, a}
	for id := int64(6); id <= 13; id++ {
		sources = append(sources, makeSource(id))
	}
	groups := planAnalysis(sources, .85)
	if len(groups) != 6 || len(groups[0]) != 2 || groups[0][0] != a || groups[0][1] != b || a.local != nil || len(groups[1]) != 1 || groups[1][0] != c || len(groups[2]) != 1 || groups[2][0] != local || local.local == nil || groups[3][0] != detached {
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
