// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"errors"
	"log/slog"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/integration/ai"
	"miniflux.app/v2/internal/storage"
)

func hasPositiveNeighbor(neighbors []airanking.LabeledNeighbor) bool {
	for _, n := range neighbors {
		if n.Explicit && n.Y == 0 && n.Weight >= .5 && n.Similarity >= .80 {
			return true
		}
	}
	return false
}

func screeningDecision(reject int, threshold float64) *airanking.Decision {
	score := float64(reject) / 100
	if !(score >= max(.90, threshold) && score <= 1) {
		return nil
	}
	return &airanking.Decision{
		PReject: score, RankScore: (1 - score) * .75, Folded: true,
		Reasons: []airanking.Contribution{{Feature: "screening", Value: score}},
	}
}

// Screen only independent articles left after local ranking and event
// grouping. Any uncertain or missing decision keeps the full analysis path.
func (p *aiEntryProcessor) screenIndependent(sources []*analysisSource, stop func() bool) error {
	if p.unfreeze || p.settings.PushHighValueEnabled || len(sources) < ai.MinScreeningSources {
		return nil
	}
	var candidates []*analysisSource
	var inputs []ai.ScreeningSource
	for _, s := range sources {
		if s.entry.Starred || s.prioritizeFull {
			continue
		}
		if input, ok := ai.ScreeningCandidate(s.input); ok {
			candidates = append(candidates, s)
			inputs = append(inputs, input)
		}
	}
	for len(inputs) >= ai.MinScreeningSources {
		if stop != nil && stop() {
			return errAIProcessingStopped
		}
		scores, name, err := p.llm.ScreenSources(candidates[0].input, inputs)
		if errors.Is(err, storage.ErrBriefingBusy) {
			return err
		}
		if err != nil {
			slog.Warn("AI screening unavailable, continuing with full analysis", slog.Int64("user_id", p.userID), slog.Any("error", err))
			return nil
		}
		if len(scores) == 0 {
			return nil
		}
		for i, score := range scores {
			decision := screeningDecision(score, p.settings.FoldThreshold)
			if decision == nil {
				continue
			}
			s := candidates[i]
			s.screeningReject = score
			// Audit about one in twenty proposed folds. Stable across
			// retries, independent of ordering. Full ranking still decides
			// visibility and applies the normal exploration budget.
			if p.explorationsLeft > 0 && airanking.ExplorationSeed(s.entry.ID, p.userID)%20 == 0 {
				continue
			}
			s.excerptDecision = decision
			s.screeningModel = name
		}
		inputs = inputs[len(scores):]
		candidates = candidates[len(scores):]
	}
	return nil
}
