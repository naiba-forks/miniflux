// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"log/slog"
	"time"

	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// Size limits of the secondary sections rendered below a list.
const (
	// The list only previews the folded entries most likely to be wrong
	// folds; all of them are reviewed on the folded review page.
	aiFoldedPreviewLimit  = 5
	aiPendingSectionLimit = 50
)

// aiListView carries everything list templates need for AI features.
type aiListView struct {
	Active      bool
	Health      model.AIHealth
	Insights    map[int64]*model.EntryAIInsight
	Folded      model.Entries
	FoldedTotal int
	// FoldedReviewURL opens the review page of all folded entries of the
	// same scope as the list.
	FoldedReviewURL  string
	ClusterMemberIDs []int64
}

// aiHealth evaluates AI health. Personalized ranking applies as soon as AI
// is configured: lists also contain unprocessed entries, so nothing
// disappears when processing is broken.
func (h *handler) aiHealth(userID int64) model.AIHealth {
	return integration.EvaluateAIHealth(h.store, userID, time.Now())
}

// buildAIListView loads insights for the displayed entries and the folded
// section of the same scope, then freezes their ranking (first display).
func (h *handler) buildAIListView(user *model.User, entries model.Entries, scope func(*storage.EntryQueryBuilder), foldedReviewURL string) (*aiListView, error) {
	// Callers only build the view when AI is enabled; health is displayed
	// (and decides whether the Unread page is hidden) but never removes
	// entries from the lists.
	view := &aiListView{Active: true, Health: h.aiHealth(user.ID), FoldedReviewURL: foldedReviewURL}

	foldedBuilder := h.store.NewEntryQueryBuilder(user.ID).
		WithStatuses(model.EntryStatusUnread).
		WithAIFoldedList().
		WithoutContent().
		WithAIBorderlineFirstSorting().
		WithSorting("published_at", "DESC").
		WithLimit(aiFoldedPreviewLimit)
	scope(foldedBuilder)
	folded, foldedTotal, err := foldedBuilder.GetEntriesWithCount()
	if err != nil {
		return nil, err
	}
	view.Folded, view.FoldedTotal = folded, foldedTotal

	all := append(append(model.Entries{}, entries...), folded...)
	insights, memberIDs, err := h.buildAIInsights(user, all)
	if err != nil {
		return nil, err
	}
	view.Insights, view.ClusterMemberIDs = insights, memberIDs

	ids := make([]int64, 0, len(all))
	for _, entry := range all {
		ids = append(ids, entry.ID)
	}
	if err := h.store.FreezeEntryAIRanking(user.ID, ids); err != nil {
		slog.Warn("AI ranking: unable to freeze displayed entries", slog.Any("error", err))
	}
	return view, nil
}

// buildAIInsights assembles analyses, clusters, watch matches and 👎 state. It also
// returns the unread cluster members hidden inside cards, which "mark page
// as read" marks together with their representative.
func (h *handler) buildAIInsights(user *model.User, entries model.Entries) (map[int64]*model.EntryAIInsight, []int64, error) {
	insights := make(map[int64]*model.EntryAIInsight, len(entries))
	if len(entries) == 0 {
		return insights, nil, nil
	}
	ids := make([]int64, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	analyses, err := h.store.EntryAIAnalyses(user.ID, ids)
	if err != nil {
		return nil, nil, err
	}
	thumbs, err := h.store.AIThumbStates(user.ID, ids)
	if err != nil {
		return nil, nil, err
	}
	watchMatches, err := h.store.EntryAIWatchMatches(user.ID, ids)
	if err != nil {
		return nil, nil, err
	}

	clusterIDs := []int64{}
	for _, analysis := range analyses {
		if analysis.ClusterID != 0 {
			clusterIDs = append(clusterIDs, analysis.ClusterID)
		}
	}
	members, _, err := h.store.AIClusterMembers(user.ID, clusterIDs)
	if err != nil {
		return nil, nil, err
	}

	memberIDs := []int64{}
	unreadMembers, err := h.unreadEntryIDs(user.ID, clusterMemberIDs(members))
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		analysis, ok := analyses[entry.ID]
		if !ok {
			continue
		}
		insight := &model.EntryAIInsight{
			EntryID:     entry.ID,
			Analysis:    analysis.Analysis,
			PReject:     analysis.PReject,
			Folded:      analysis.Folded,
			Exploration: analysis.Exploration,
			Reasons:     analysis.FoldReasons,
			ClusterID:   analysis.ClusterID,
		}
		thumb := thumbs[entry.ID]
		insight.ThumbedDown, insight.ThumbReason, insight.ThumbedUp = thumb.Down, thumb.DownReason, thumb.Up
		for _, member := range members[analysis.ClusterID] {
			if member.EntryID == entry.ID {
				continue
			}
			insight.ClusterMembers = append(insight.ClusterMembers, member)
			if unreadMembers[member.EntryID] {
				memberIDs = append(memberIDs, member.EntryID)
			}
		}
		insight.WatchMatches = watchMatches[entry.ID]
		insights[entry.ID] = insight
	}
	return insights, memberIDs, nil
}

func clusterMemberIDs(members map[int64][]model.AIClusterMember) []int64 {
	ids := []int64{}
	for _, list := range members {
		for _, member := range list {
			ids = append(ids, member.EntryID)
		}
	}
	return ids
}

func (h *handler) unreadEntryIDs(userID int64, ids []int64) (map[int64]bool, error) {
	result := map[int64]bool{}
	if len(ids) == 0 {
		return result, nil
	}
	unread, err := h.store.NewEntryQueryBuilder(userID).WithEntryIDs(ids...).WithStatuses(model.EntryStatusUnread).GetEntryIDs()
	if err != nil {
		return nil, err
	}
	for _, id := range unread {
		result[id] = true
	}
	return result, nil
}
