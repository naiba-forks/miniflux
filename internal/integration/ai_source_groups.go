// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"errors"
	"sort"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/integration/ai"
	"miniflux.app/v2/internal/model"
)

type analysisSource struct {
	entry     *model.Entry
	input     ai.AnalysisInput
	fact      airanking.EntryFacts
	before    airanking.FeatureInput
	preReject *float64
	local     *airanking.Decision
	match     airanking.ClusterCandidate
	excluded  map[int64]bool
}

func sameStory(a, b *analysisSource, threshold float64) bool {
	if len(a.fact.Vector) == 0 || len(b.fact.Vector) == 0 ||
		a.excluded[b.match.ClusterID] || b.excluded[a.match.ClusterID] {
		return false
	}
	if a.match.ClusterID != 0 && b.match.ClusterID != 0 && a.match.ClusterID != b.match.ClusterID {
		return false
	}
	return airanking.Similarity(a.fact.Vector, b.fact.Vector) >= threshold
}

// Form event groups before packing unrelated articles. Never chain a
// sequence of weak similarities into a single story.
func planAnalysis(sources []*analysisSource, threshold float64) [][]*analysisSource {
	sort.SliceStable(sources, func(i, j int) bool {
		a, b := sources[i].entry, sources[j].entry
		if a.Date.Equal(b.Date) {
			return a.ID < b.ID
		}
		return a.Date.Before(b.Date)
	})
	var groups, events [][]*analysisSource
	var independent []*analysisSource
	for _, s := range sources {
		found := false
		for i, group := range events {
			if len(group) >= ai.MaxAnalysisSources {
				continue
			}
			compatible := true
			for _, member := range group {
				if !sameStory(member, s, threshold) {
					compatible = false
					break
				}
			}
			if compatible {
				events[i] = append(group, s)
				found = true
				break
			}
		}
		if !found {
			events = append(events, []*analysisSource{s})
		}
	}
	for _, group := range events {
		s := group[0]
		if len(group) > 1 || s.match.EntryID != 0 || s.local != nil {
			if len(group) > 1 {
				for _, item := range group {
					item.local = nil
				}
			}
			groups = append(groups, group)
		} else {
			independent = append(independent, s)
		}
	}
	for len(independent) > 0 {
		n := min(ai.MaxAnalysisSources, len(independent))
		groups = append(groups, independent[:n])
		independent = independent[n:]
	}
	return groups
}

func (p *aiEntryProcessor) processGroup(group []*analysisSource, stop func() bool, finish func(*model.Entry, error) error) error {
	first := group[0]
	setAIProcessingCurrentEntry(p.userID, first.entry.ID, first.entry.Title)
	if first.local != nil {
		a := &airanking.Analysis{Excerpt: true, Summary: ai.SourceExcerpt(first.input.Title, first.input.Content), ContentType: airanking.ContentTypeOther}
		return finish(first.entry, p.persist(first, a, ""))
	}
	inputs := make([]ai.AnalysisInput, len(group))
	for i, s := range group {
		inputs[i] = s.input
	}
	event := len(group) > 1 && sameStory(first, group[1], p.settings.DedupThreshold)
	var previousID int64
	var previous string
	var err error
	for _, s := range group {
		if s.match.EntryID == 0 {
			continue
		}
		previousID, previous, err = p.store.PreviousAIReport(p.userID, s.match.EntryID, first.entry.Date, first.entry.ID)
		break
	}
	var result ai.SourceAnalysis
	var name string
	if err == nil {
		result, name, err = p.llm.AnalyzeSources(inputs, event || previous != "", previous)
	}
	if errors.Is(err, ai.ErrSplitSources) {
		// An incompatible model or small window must not drop a source.
		for _, s := range group {
			if stop != nil && stop() {
				return errAIProcessingStopped
			}
			a, modelName, sourceErr := p.llm.AnalyzeEntry(s.input)
			if sourceErr == nil {
				sourceErr = p.persist(s, a, modelName)
			}
			if abort := finish(s.entry, sourceErr); abort != nil {
				return abort
			}
		}
		return nil
	}
	if err == nil && result.Event.Text != "" {
		update := &airanking.EventUpdate{Text: result.Event.Text, PreviousID: previousID}
		for _, n := range result.Event.Sources {
			update.SourceIDs = append(update.SourceIDs, group[n-1].entry.ID)
		}
		result.Articles[len(group)-1].Event = update
	}
	var aborted error
	for i, s := range group {
		sourceErr := err
		if sourceErr == nil {
			sourceErr = p.persist(s, result.Articles[i], name)
		}
		if failure := finish(s.entry, sourceErr); failure != nil && aborted == nil {
			aborted = failure
		}
	}
	return aborted
}
