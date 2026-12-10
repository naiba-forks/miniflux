// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"errors"
	"net/http"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/storage"
)

func (h *handler) toggleStarred(w http.ResponseWriter, r *http.Request) {
	entryID := request.RouteInt64Param(r, "entryID")
	userID := request.UserID(r)
	err := h.store.ToggleStarred(userID, entryID)
	if errors.Is(err, storage.ErrEntryNotFound) {
		response.JSONNotFound(w, r)
		return
	} else if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	h.recordAIStarFeedback(userID, entryID)

	response.JSON(w, r, "OK")
}
