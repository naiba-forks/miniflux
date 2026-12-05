// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	json_parser "encoding/json"
	"log/slog"
	"net/http"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/validator"
)

func (h *handler) updateEntriesStatus(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		model.EntriesStatusUpdateRequest
		// AISeen is sent by AI-ranked lists. Only entries listed as
		// visible become "seen" feedback; folded (collapsed), failed and
		// cluster duplicate entries are only marked read.
		AISeen *model.AISeenContext `json:"ai_seen"`
	}
	if err := json_parser.NewDecoder(r.Body).Decode(&payload); err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	entriesStatusUpdateRequest := payload.EntriesStatusUpdateRequest

	if err := validator.ValidateEntriesStatusUpdateRequest(&entriesStatusUpdateRequest); err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}

	userID := request.UserID(r)
	count, err := h.store.SetEntriesStatusAndCountVisible(userID, entriesStatusUpdateRequest.EntryIDs, entriesStatusUpdateRequest.Status)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}

	if payload.AISeen != nil && entriesStatusUpdateRequest.Status == model.EntryStatusRead {
		if err := integration.RecordAISeenEntries(h.store, userID, payload.AISeen, aiVisibleEntryIDs(entriesStatusUpdateRequest.EntryIDs, payload.AISeen)); err != nil {
			slog.Warn("AI ranking: unable to record seen entries", slog.Int64("user_id", userID), slog.Any("error", err))
		}
	}

	response.JSON(w, r, count)
}

// aiVisibleEntryIDs removes folded, failed and cluster duplicate entries
// from the marked IDs: those were not judged by the user.
func aiVisibleEntryIDs(entryIDs []int64, seen *model.AISeenContext) []int64 {
	hidden := map[int64]bool{}
	for _, list := range [][]int64{seen.FoldedEntryIDs, seen.FailedEntryIDs, seen.ClusterMemberIDs} {
		for _, id := range list {
			hidden[id] = true
		}
	}
	visible := make([]int64, 0, len(entryIDs))
	for _, id := range entryIDs {
		if !hidden[id] {
			visible = append(visible, id)
		}
	}
	return visible
}
