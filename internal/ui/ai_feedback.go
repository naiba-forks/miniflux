// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	json_parser "encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"miniflux.app/v2/internal/airanking"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/model"
)

// Maximum number of events accepted in one feedback request.
const maxAIFeedbackBatch = 50

// recordAIFeedback stores 👎, corrections, splits and opened events sent by
// the list pages. Duplicate request IDs (retries) are ignored.
func (h *handler) recordAIFeedback(w http.ResponseWriter, r *http.Request) {
	var requests []model.AIFeedbackRequest
	if err := json_parser.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&requests); err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	if len(requests) == 0 || len(requests) > maxAIFeedbackBatch {
		response.JSONBadRequest(w, r, errors.New("invalid number of feedback events"))
		return
	}
	inserted, err := integration.RecordAIFeedback(h.store, request.UserID(r), requests)
	if err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	response.JSON(w, r, map[string]int{"inserted": len(inserted)})
}

// recordAIStarFeedback records starring as a strong "wanted" signal when
// AI is enabled. Errors are logged; starring itself already succeeded.
func (h *handler) recordAIStarFeedback(userID, entryID int64) {
	if !h.store.IsAIEnabled(userID) {
		return
	}
	entry, err := h.store.NewEntryQueryBuilder(userID).WithEntryIDs(entryID).WithoutContent().GetEntry()
	if err != nil || entry == nil {
		return
	}
	eventType := airanking.EventUnstarred
	if entry.Starred {
		eventType = airanking.EventStarred
	}
	requestID := fmt.Sprintf("star:%d:%d", entryID, time.Now().UnixNano())
	if _, err := integration.RecordAIFeedback(h.store, userID, []model.AIFeedbackRequest{{RequestID: requestID, EntryID: entryID, EventType: eventType}}); err != nil {
		slog.Warn("AI ranking: unable to record star feedback", slog.Int64("entry_id", entryID), slog.Any("error", err))
	}
}
