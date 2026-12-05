// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration // import "miniflux.app/v2/internal/integration"

import (
	"time"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// Unread entries waiting longer than this mean the worker is stuck.
const aiPendingStaleAfter = 2 * time.Hour

// Health problem translation keys.
const (
	AIHealthProblemLastRunFailed   = "page.ai_digest.health_last_run_failed"
	AIHealthProblemRepeatedFailure = "page.ai_digest.health_repeated_failures"
	AIHealthProblemStalePending    = "page.ai_digest.health_stale_pending"
	AIHealthProblemCheckFailed     = "page.ai_digest.health_check_failed"
)

// EvaluateAIHealth decides whether AI processing works well enough to hide
// the Unread page. Any doubt keeps the Unread page visible so no article is
// hidden behind a broken pipeline.
func EvaluateAIHealth(store *storage.Storage, userID int64, now time.Time) model.AIHealth {
	userIntegrations, err := store.Integration(userID)
	if err != nil || !aiIntegrationComplete(userIntegrations) {
		return model.AIHealth{}
	}
	health := model.AIHealth{Configured: true}
	if state, ok := GetAIProcessingState(userID); ok && state.Status == AIProcessingStatusFailed {
		health.Problems = append(health.Problems, AIHealthProblemLastRunFailed)
	}
	snapshot, err := store.AIHealthSnapshot(userID)
	if err != nil {
		health.Problems = append(health.Problems, AIHealthProblemCheckFailed)
	} else {
		if snapshot.FailuresSinceOK >= model.MaxAISummaryFailures {
			health.Problems = append(health.Problems, AIHealthProblemRepeatedFailure)
		}
		if snapshot.OldestPendingAt != nil && now.Sub(*snapshot.OldestPendingAt) > aiPendingStaleAfter {
			health.Problems = append(health.Problems, AIHealthProblemStalePending)
		}
	}
	health.Healthy = len(health.Problems) == 0
	return health
}
