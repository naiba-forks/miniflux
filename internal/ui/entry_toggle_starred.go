// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"net/http"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
)

func (h *handler) toggleStarred(w http.ResponseWriter, r *http.Request) {
	entryID := request.RouteInt64Param(r, "entryID")
	userID := request.UserID(r)
	if err := h.store.ToggleStarred(userID, entryID); err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	h.recordAIStarFeedback(userID, entryID)

	response.JSON(w, r, "OK")
}
