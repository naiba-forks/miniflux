// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"errors"
	"fmt"
	"net/http"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
	"miniflux.app/v2/internal/ui/view"
)

// Sort orders of the folded review page.
const (
	aiFoldedSortBorderline = "borderline"
	aiFoldedSortNewest     = "newest"
)

// showAIFoldedReviewPage lists every unread folded entry of the whole
// reader, a feed or a category, so the user can review all of them. The
// default order shows the most likely wrong folds first.
func (h *handler) showAIFoldedReviewPage(w http.ResponseWriter, r *http.Request) {
	user, err := h.store.UserByID(request.UserID(r))
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	scopeTitle := ""
	scopePath := "/ai-folded"
	backPath := "/ai-digest"
	scope := func(builder *storage.EntryQueryBuilder) { builder.WithGloballyVisible() }
	if feedID := request.RouteInt64Param(r, "feedID"); feedID > 0 {
		feed, err := h.store.FeedByID(user.ID, feedID)
		if err != nil {
			response.HTMLServerError(w, r, err)
			return
		}
		if feed == nil {
			response.HTMLNotFound(w, r)
			return
		}
		scopeTitle = feed.Title
		scopePath = fmt.Sprintf("/feed/%d/ai-folded", feed.ID)
		backPath = fmt.Sprintf("/feed/%d/entries", feed.ID)
		scope = func(builder *storage.EntryQueryBuilder) { builder.WithFeedID(feed.ID) }
	} else if categoryID := request.RouteInt64Param(r, "categoryID"); categoryID > 0 {
		category, err := h.store.Category(user.ID, categoryID)
		if err != nil {
			response.HTMLServerError(w, r, err)
			return
		}
		if category == nil {
			response.HTMLNotFound(w, r)
			return
		}
		scopeTitle = category.Title
		scopePath = fmt.Sprintf("/category/%d/ai-folded", category.ID)
		backPath = fmt.Sprintf("/category/%d/entries", category.ID)
		scope = func(builder *storage.EntryQueryBuilder) { builder.WithCategoryID(category.ID) }
	}

	sortOrder := r.PathValue("sort")
	if sortOrder != aiFoldedSortNewest {
		sortOrder = aiFoldedSortBorderline
	}
	pagePath := scopePath
	if sortOrder == aiFoldedSortNewest {
		pagePath += "/" + aiFoldedSortNewest
	}

	offset := request.QueryIntParam(r, "offset", 0)
	foldedPage := func(offset int) (model.Entries, int, error) {
		builder := h.store.NewEntryQueryBuilder(user.ID).
			WithStatuses(model.EntryStatusUnread).
			WithAIFoldedList().
			WithoutContent().
			WithOffset(offset).
			WithLimit(user.EntriesPerPage)
		scope(builder)
		if sortOrder == aiFoldedSortBorderline {
			builder.WithAIBorderlineFirstSorting()
		}
		builder.WithSorting("published_at", "DESC").WithSorting("id", "DESC")
		return builder.GetEntriesWithCount()
	}
	entries, total, err := foldedPage(offset)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	// Marking a reviewed page read shrinks the list; go back to a page
	// that still has entries.
	if offset >= total && total > 0 {
		offset = 0
		if entries, total, err = foldedPage(offset); err != nil {
			response.HTMLServerError(w, r, err)
			return
		}
	}

	insights, _, err := h.buildAIInsights(user, entries)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	view := view.New(h.tpl, r)
	view.Set("entries", entries)
	view.Set("total", total)
	view.Set("scopeTitle", scopeTitle)
	view.Set("scopePath", scopePath)
	view.Set("backPath", backPath)
	view.Set("sortOrder", sortOrder)
	view.Set("ai", &aiListView{Active: true, Insights: insights})
	view.Set("pagination", getPagination(h.routePath("%s", pagePath), total, offset, user.EntriesPerPage))
	view.Set("menu", "ai-digest")
	view.Set("user", user)
	navMetadata, _ := h.store.GetNavMetadata(user.ID)
	view.Set("countUnread", navMetadata.CountUnread)
	view.Set("countErrorFeeds", navMetadata.CountErrorFeeds)
	view.Set("showAIDigest", navMetadata.ShowAIDigest)
	view.Set("countAIDigest", navMetadata.CountAIDigest)
	view.Set("hasSaveEntry", navMetadata.HasSaveEntry)
	view.HTML(w, r, "ai_folded_review")
}

// analyzeAIExcerpt upgrades an existing excerpt without recording a read or
// a preference. Retrying after a successful generation reuses its summary.
func (h *handler) analyzeAIExcerpt(w http.ResponseWriter, r *http.Request) {
	userID := request.UserID(r)
	entryID := request.RouteInt64Param(r, "entryID")
	if entryID <= 0 {
		response.JSONNotFound(w, r)
		return
	}
	cfg, err := h.store.Integration(userID)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	if !cfg.AIConfigured() {
		response.JSONForbidden(w, r)
		return
	}
	rows, err := h.store.EntryAIAnalyses(userID, []int64{entryID})
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	row := rows[entryID]
	if row == nil {
		response.JSONNotFound(w, r)
		return
	}
	if !row.Analysis.Excerpt {
		response.JSON(w, r, map[string]string{"summary": row.Analysis.Summary})
		return
	}
	entry, err := h.store.NewEntryQueryBuilder(userID).WithEntryIDs(entryID).GetEntry()
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	if entry == nil {
		response.JSONNotFound(w, r)
		return
	}
	user, err := h.store.UserByID(userID)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	err = integration.AnalyzeEntryNow(h.store, cfg, user.Language, entry)
	switch {
	case errors.Is(err, storage.ErrBriefingBusy):
		http.Error(w, "busy", http.StatusConflict)
	case err != nil:
		http.Error(w, "unavailable", http.StatusBadGateway)
	default:
		response.JSON(w, r, map[string]string{"summary": entry.AISummary})
	}
}
