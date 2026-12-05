// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration // import "miniflux.app/v2/internal/integration"

import (
	"log/slog"
	"time"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

const (
	// aiWorkerScanInterval is the pause between full user scans.
	aiWorkerScanInterval = 1 * time.Minute

	// aiWorkerBatchSize is the number of entries processed per user per cycle.
	// Smaller than backfill's 50 to spread API load evenly over time.
	aiWorkerBatchSize = 10

	// aiFailedRetryAfter is how long an entry stays in the failed section
	// before it is retried automatically (it is never marked read for the
	// user, so it must eventually be processed).
	aiFailedRetryAfter = 6 * time.Hour
)

// StartAISummaryWorker starts a background goroutine that continuously
// analyzes unread entries and runs the periodic AI jobs (model retraining,
// exchange rates, push retries, auto-read and interest profiles).
// The worker stops when the stop channel is closed.
func StartAISummaryWorker(store *storage.Storage, stop <-chan struct{}) {
	slog.Info("AI summary worker started")

	for {
		usersProcessed, entriesSummarized := runAISummaryCycle(store)

		if entriesSummarized > 0 {
			slog.Info("AI summary worker cycle completed",
				slog.Int("users_processed", usersProcessed),
				slog.Int("entries_summarized", entriesSummarized),
			)
		}

		select {
		case <-stop:
			slog.Info("AI summary worker stopped")
			return
		case <-time.After(aiWorkerScanInterval):
		}
	}
}

// runAISummaryCycle iterates over all users, analyzes pending unread
// entries and runs due periodic jobs. It returns how many users were
// processed and entries analyzed.
func runAISummaryCycle(store *storage.Storage) (int, int) {
	users, err := store.Users()
	if err != nil {
		slog.Error("AI summary worker: failed to fetch users",
			slog.Any("error", err),
		)
		return 0, 0
	}

	usersProcessed := 0
	totalEntriesSummarized := 0
	fxRefreshed := false

	for _, user := range users {
		integration, err := store.Integration(user.ID)
		if err != nil {
			slog.Warn("AI summary worker: failed to load integration config",
				slog.Int64("user_id", user.ID),
				slog.Any("error", err),
			)
			continue
		}

		if !aiIntegrationComplete(integration) {
			continue
		}

		// Exchange rates are global; refresh them at most once per cycle,
		// only when an AI user exists.
		if !fxRefreshed {
			fxRefreshed = true
			if err := RefreshAIFXRatesIfDue(store, time.Now()); err != nil {
				slog.Warn("AI summary worker: exchange rate refresh failed", slog.Any("error", err))
			}
		}

		// Manual backfills own the user's AI queue while they are running.
		if !IsBackfillRunning(user.ID) {
			summarized := processUserEntries(store, user, integration)
			totalEntriesSummarized += summarized
		}
		runPeriodicAIJobs(store, user, integration, time.Now())
		usersProcessed++
	}

	return usersProcessed, totalEntriesSummarized
}

// processUserEntries analyzes pending unread entries for a single user.
// Returns the number of entries successfully analyzed.
func processUserEntries(store *storage.Storage, user *model.User, integration *model.Integration) int {
	entryBuilder := store.NewEntryQueryBuilder(user.ID)
	entryBuilder.WithStatuses(model.EntryStatusUnread)
	entryBuilder.WithoutAISummary()
	entryBuilder.WithGloballyVisible()
	entryBuilder.WithSorting("published_at", "desc")
	entryBuilder.WithLimit(aiWorkerBatchSize)
	entries, err := entryBuilder.GetEntries()
	if err != nil {
		startAIProcessing(user.ID, AIProcessingModeAutomatic, 0)
		recordAIProcessingFailure(user.ID, err)
		finishAIProcessing(user.ID, AIProcessingStatusFailed, err)
		slog.Warn("AI summary worker: failed to query entries",
			slog.Int64("user_id", user.ID),
			slog.Any("error", err),
		)
		return 0
	}
	if len(entries) == 0 {
		return 0
	}

	if !tryStartAIProcessing(user.ID, AIProcessingModeAutomatic, len(entries)) {
		return 0
	}

	processor, err := newAIEntryProcessor(store, integration, user.Language, false)
	if err != nil {
		recordAIProcessingFailure(user.ID, err)
		finishAIProcessing(user.ID, AIProcessingStatusFailed, err)
		return 0
	}
	summarized, processErr := processAIEntries(store, processor, entries, nil)
	finishAIProcessingFromState(user.ID, processErr)
	return summarized
}

// runPeriodicAIJobs runs jobs that are due for a user. Each job logs its
// own errors; one failing job does not block the others.
func runPeriodicAIJobs(store *storage.Storage, user *model.User, integration *model.Integration, now time.Time) {
	if err := RetrainAIRankingModelIfDue(store, user.ID, now); err != nil {
		slog.Warn("AI ranking: nightly retraining failed", slog.Int64("user_id", user.ID), slog.Any("error", err))
	}
	RetryAIPushDeliveries(store, user, now)
	if _, err := store.ResetStaleAIFailures(user.ID, now.Add(-aiFailedRetryAfter)); err != nil {
		slog.Warn("AI ranking: unable to schedule failed entries for retry", slog.Int64("user_id", user.ID), slog.Any("error", err))
	}
	if err := autoReadFoldedEntries(store, user.ID, now); err != nil {
		slog.Warn("AI ranking: auto-read of folded entries failed", slog.Int64("user_id", user.ID), slog.Any("error", err))
	}
	if err := RefreshAIInterestProfileIfDue(store, user, integration, now); err != nil {
		slog.Warn("AI ranking: interest profile refresh failed", slog.Int64("user_id", user.ID), slog.Any("error", err))
	}
}

// autoReadFoldedEntries marks old folded entries as read when the user
// enabled it. It produces no feedback events: nobody saw these entries.
func autoReadFoldedEntries(store *storage.Storage, userID int64, now time.Time) error {
	settings, err := store.AISettings(userID)
	if err != nil || settings.AutoReadFoldedDays <= 0 {
		return err
	}
	ids, err := store.AIEntriesForAutoRead(userID, now.Add(-time.Duration(settings.AutoReadFoldedDays)*24*time.Hour))
	if err != nil || len(ids) == 0 {
		return err
	}
	_, err = store.SetEntriesStatusAndCountVisible(userID, ids, model.EntryStatusRead)
	return err
}
