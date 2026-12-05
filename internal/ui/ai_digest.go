// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"net/http"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
	"miniflux.app/v2/internal/ui/view"
)

// showAIDigestPage renders the personalized list. Because the Unread page
// is hidden while AI works, this page must cover every unread entry: the
// ranked list, the folded section and the pending and failed sections.
func (h *handler) showAIDigestPage(w http.ResponseWriter, r *http.Request) {
	user, err := h.store.UserByID(request.UserID(r))
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	offset := request.QueryIntParam(r, "offset", 0)
	mainList := func(offset int) (model.Entries, int, error) {
		return h.store.NewEntryQueryBuilder(user.ID).
			WithStatuses(model.EntryStatusUnread).
			WithGloballyVisible().
			WithAIMainList(true).
			WithAIPinnedDealsFirst().
			WithAIRankSorting().
			WithSorting("id", "DESC").
			WithoutContent().
			WithOffset(offset).
			WithLimit(user.EntriesPerPage).
			GetEntriesWithCount()
	}
	entries, total, err := mainList(offset)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	if offset >= total && total > 0 {
		offset = 0
		if entries, total, err = mainList(offset); err != nil {
			response.HTMLServerError(w, r, err)
			return
		}
	}

	globalScope := func(builder *storage.EntryQueryBuilder) { builder.WithGloballyVisible() }
	aiView, err := h.buildAIListView(user, entries, globalScope)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	pending, pendingTotal, err := h.store.NewEntryQueryBuilder(user.ID).
		WithStatuses(model.EntryStatusUnread).WithGloballyVisible().WithoutAISummary().WithoutContent().
		WithSorting("published_at", "DESC").WithLimit(aiPendingSectionLimit).GetEntriesWithCount()
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	failed, failedTotal, err := h.store.NewEntryQueryBuilder(user.ID).
		WithStatuses(model.EntryStatusUnread).WithGloballyVisible().WithAIFailed().WithoutContent().
		WithSorting("published_at", "DESC").WithLimit(aiPendingSectionLimit).GetEntriesWithCount()
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	failures, err := h.store.EntryAIFailures(user.ID, entryIDs(failed))
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	overview, err := h.buildAIOverview(user.ID, total, aiView.FoldedTotal, pendingTotal, failedTotal)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	view := view.New(h.tpl, r)
	view.Set("entries", entries)
	view.Set("total", total)
	view.Set("ai", aiView)
	view.Set("overview", overview)
	view.Set("pendingEntries", pending)
	view.Set("pendingTotal", pendingTotal)
	view.Set("failedEntries", failed)
	view.Set("failedTotal", failedTotal)
	view.Set("failures", failures)
	view.Set("pagination", getPagination(h.routePath("/ai-digest"), total, offset, user.EntriesPerPage))
	view.Set("menu", "ai-digest")
	view.Set("user", user)
	navMetadata, _ := h.store.GetNavMetadata(user.ID)
	view.Set("countUnread", navMetadata.CountUnread)
	view.Set("countErrorFeeds", navMetadata.CountErrorFeeds)
	view.Set("showAIDigest", navMetadata.ShowAIDigest)
	view.Set("countAIDigest", total)
	view.Set("hasSaveEntry", navMetadata.HasSaveEntry)

	view.HTML(w, r, "ai_digest")
}

// showAIDealsPage lists deals: watch matches first, then active offers;
// expired offers are folded.
func (h *handler) showAIDealsPage(w http.ResponseWriter, r *http.Request) {
	user, err := h.store.UserByID(request.UserID(r))
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	offset := request.QueryIntParam(r, "offset", 0)
	entries, total, err := h.store.NewEntryQueryBuilder(user.ID).
		WithStatuses(model.EntryStatusUnread).WithGloballyVisible().WithAIDeals(true).
		WithAIPinnedDealsFirst().WithSorting("published_at", "DESC").WithoutContent().
		WithOffset(offset).WithLimit(user.EntriesPerPage).GetEntriesWithCount()
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	expired, expiredTotal, err := h.store.NewEntryQueryBuilder(user.ID).
		WithStatuses(model.EntryStatusUnread).WithGloballyVisible().WithAIDeals(false).
		WithSorting("published_at", "DESC").WithoutContent().WithLimit(aiFoldedSectionLimit).GetEntriesWithCount()
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	insights, _, err := h.buildAIInsights(user, append(append(model.Entries{}, entries...), expired...))
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	watches, err := h.store.AIDealWatches(user.ID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	view := view.New(h.tpl, r)
	view.Set("entries", entries)
	view.Set("total", total)
	view.Set("expiredEntries", expired)
	view.Set("expiredTotal", expiredTotal)
	view.Set("insights", insights)
	view.Set("watches", watches)
	view.Set("pagination", getPagination(h.routePath("/ai-deals"), total, offset, user.EntriesPerPage))
	view.Set("menu", "ai-digest")
	view.Set("user", user)
	navMetadata, _ := h.store.GetNavMetadata(user.ID)
	view.Set("countUnread", navMetadata.CountUnread)
	view.Set("countErrorFeeds", navMetadata.CountErrorFeeds)
	view.Set("showAIDigest", navMetadata.ShowAIDigest)
	view.Set("countAIDigest", navMetadata.CountAIDigest)
	view.Set("hasSaveEntry", navMetadata.HasSaveEntry)
	view.HTML(w, r, "ai_deals")
}

func entryIDs(entries model.Entries) []int64 {
	ids := make([]int64, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	return ids
}
