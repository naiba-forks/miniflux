// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"net/http"
	"time"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
	"miniflux.app/v2/internal/ui/view"
)

// unreadPageHidden reports whether the Unread page is hidden: only while AI
// is configured and healthy. Any problem shows it again so articles never
// disappear behind a broken AI pipeline.
func unreadPageHidden(store *storage.Storage, userID int64) bool {
	health := integration.EvaluateAIHealth(store, userID, time.Now())
	return health.Configured && health.Healthy
}

// homePagePath returns the user's home page, replacing the hidden Unread
// page with the AI page. /unread itself stays reachable directly.
func homePagePath(store *storage.Storage, basePath string, user *model.User) string {
	if user.DefaultHomePage == "unread" && unreadPageHidden(store, user.ID) {
		return basePath + "/ai-briefing"
	}
	return basePath + "/" + user.DefaultHomePage
}

// installAINavigationDecorator makes every authenticated page know whether
// the Unread navigation entry is hidden, without each handler setting it.
func installAINavigationDecorator(store *storage.Storage) {
	view.SetNavigationDecorator(func(r *http.Request, params map[string]any) {
		if !request.IsAuthenticated(r) {
			return
		}
		params["hideUnreadNav"] = unreadPageHidden(store, request.UserID(r))
		// Templates shared with non-AI handlers (e.g. "all entries" pages)
		// read .ai; give them an inactive view instead of a nil value.
		if _, ok := params["ai"]; !ok {
			params["ai"] = &aiListView{}
		}
	})
}
