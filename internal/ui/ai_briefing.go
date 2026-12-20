// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/integration/ai"
	"miniflux.app/v2/internal/storage"
	"miniflux.app/v2/internal/ui/view"
)

func (h *handler) showBriefing(w http.ResponseWriter, r *http.Request) {
	userID := request.UserID(r)
	if !h.store.IsAIEnabled(userID) {
		response.HTMLNotFound(w, r)
		return
	}
	user, err := h.store.UserByID(userID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	defaultMinutes, err := h.store.BriefingMinutes(userID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	minutes := request.QueryIntParam(r, "minutes", defaultMinutes)
	if minutes != 3 && minutes != 10 {
		minutes = defaultMinutes
	}
	briefing, id, err := integration.PrepareBriefing(h.store, userID, minutes, false)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	report, err := h.store.BriefingReport(userID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	nav, err := h.store.GetNavMetadata(userID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	v := view.New(h.tpl, r)
	v.Set("user", user).Set("menu", "ai-digest").Set("briefing", briefing).Set("roundID", id).Set("report", report)
	v.Set("defaultMinutes", defaultMinutes)
	v.Set("highlightIDs", briefing.HighlightIDs(ai.MaxBriefingSources))
	v.Set("health", integration.EvaluateAIHealth(h.store, userID, time.Now()))
	v.Set("countUnread", nav.CountUnread).Set("countErrorFeeds", nav.CountErrorFeeds)
	v.Set("showAIDigest", nav.ShowAIDigest).Set("countAIDigest", nav.CountAIDigest)
	v.HTML(w, r, "ai_briefing")
}

type briefingAction struct {
	Action  string  `json:"action"`
	RoundID int64   `json:"round_id"`
	EntryID int64   `json:"entry_id"`
	IDs     []int64 `json:"entry_ids"`
	Minutes int     `json:"minutes"`
}

func (h *handler) updateBriefing(w http.ResponseWriter, r *http.Request) {
	userID := request.UserID(r)
	var body briefingAction
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF || !h.store.IsAIEnabled(userID) {
		response.JSONBadRequest(w, r, errors.New("invalid briefing request"))
		return
	}
	var err error
	var changed int
	switch body.Action {
	case "compare":
		var needed bool
		needed, err = h.store.NeedsBriefingComparison(userID)
		if needed && err == nil {
			_, _, err = integration.PrepareBriefing(h.store, userID, 0, true)
		}
	case "minutes":
		if body.Minutes != 3 && body.Minutes != 10 {
			response.JSONBadRequest(w, r, errors.New("invalid reading budget"))
			return
		}
		err = h.store.SetBriefingMinutes(userID, body.Minutes)
	case "save", "remove":
		err = h.store.SaveBriefingArticle(userID, body.EntryID, body.Action == "save")
	case "complete", "read":
		changed, err = h.store.CompleteBriefing(userID, body.RoundID, body.Action == "read")
	case "undo":
		err = h.store.UndoBriefing(userID, body.RoundID)
	case "summarize":
		var result integration.TopicResult
		result, err = integration.SummarizeBriefing(r.Context(), h.store, userID, body.IDs)
		if used, countErr := h.store.BriefingRequestCount(userID); countErr == nil {
			w.Header().Set("X-Briefing-Requests", strconv.Itoa(used))
		}
		if err == nil {
			response.JSON(w, r, result)
			return
		}
	default:
		response.JSONBadRequest(w, r, errors.New("unknown briefing action"))
		return
	}
	switch {
	case err == nil:
		response.JSON(w, r, map[string]int{"changed": changed})
	case errors.Is(err, storage.ErrBriefingExpired):
		response.JSONBadRequest(w, r, err)
	case errors.Is(err, storage.ErrBriefingLimit):
		http.Error(w, "budget", http.StatusTooManyRequests)
	case errors.Is(err, storage.ErrBriefingBusy):
		http.Error(w, "busy", http.StatusConflict)
	case errors.Is(err, integration.ErrBriefingProvider):
		http.Error(w, "unavailable", http.StatusBadGateway)
	default:
		response.JSONServerError(w, r, err)
	}
}
