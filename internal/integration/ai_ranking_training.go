// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration // import "miniflux.app/v2/internal/integration"

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// Hour (user local time) after which the nightly retraining runs.
const aiNightlyRetrainHour = 3

// Maximum unread, never displayed entries rescored after a model update.
const aiRescoreLimit = 1000

// aiModelLocks serializes model updates per user so concurrent feedback
// and retraining cannot interleave versions.
var aiModelLocks sync.Map

func lockAIModel(userID int64) func() {
	value, _ := aiModelLocks.LoadOrStore(userID, &sync.Mutex{})
	mutex := value.(*sync.Mutex)
	mutex.Lock()
	return mutex.Unlock
}

// RetrainAIRankingModelIfDue keeps a separate local calendar marker. An
// online update after 03:00 must not suppress the nightly decay pass.
func RetrainAIRankingModelIfDue(store *storage.Storage, userID int64, now time.Time) error {
	user, err := store.UserByID(userID)
	if err != nil || user == nil {
		return err
	}
	local := now.In(userLocation(user.Timezone))
	if local.Hour() < aiNightlyRetrainHour {
		return nil
	}
	_, err = refitAIRanking(store, userID, local, "nightly")
	return err
}

func RetrainAIRankingModel(store *storage.Storage, userID int64, now time.Time) (*airanking.Model, error) {
	return refitAIRanking(store, userID, now, "manual")
}

// Use unaged labels so a read under an explicit vote cannot trigger a refit.
func aiLabelFingerprint(settings *model.AISettings, labels []airanking.Label) (string, error) {
	raw, err := json.Marshal([]any{
		airanking.FeatureSchemaVersion, settings.DecayHalfLifeDays,
		settings.EmbeddingModel, settings.FoldThreshold, settings.DailyExplorationLimit, labels,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

// Always rebuild from final judgments. Updating the previous posterior
// double-counted reason edits and could never subtract a withdrawn vote.
func refitAIRanking(store *storage.Storage, userID int64, now time.Time, kind string) (*airanking.Model, error) {
	unlock := lockAIModel(userID)
	defer unlock()
	if kind == "online" {
		now = time.Now()
		pendingFeedback.Delete(feedbackQueueKey{store, userID})
	}
	latest, err := store.LatestAIRankingModel(userID)
	if err != nil {
		return nil, err
	}
	var lastNightly string
	if latest != nil {
		lastNightly, _ = latest.Metrics["last_nightly"].(string)
		if kind == "nightly" && lastNightly == now.Format(time.DateOnly) && latest.StoredFeatureSchema == airanking.FeatureSchemaVersion {
			return latest.Model, nil
		}
	}
	settings, err := store.AISettings(userID)
	if err != nil {
		return nil, err
	}
	labels, err := aiTrainingLabels(store, userID, settings, now)
	if err != nil {
		return nil, err
	}
	fingerprint, err := aiLabelFingerprint(settings, labels)
	if err != nil {
		return nil, err
	}
	if (kind == "online" || kind == "catchup") && latest != nil && latest.Metrics["fingerprint"] == fingerprint {
		return latest.Model, nil
	}
	stats, err := loadAIStats(store, userID, settings, labels, now)
	if err != nil {
		return nil, err
	}
	// Save one cold prior when the final label disappears, even if the old
	// model was trained by an earlier schema.
	if stats.LabelCount() == 0 && latest == nil {
		return nil, nil
	}
	samples := stats.TrainingSamples()
	fitted, err := airanking.FitRanking(samples)
	if err != nil {
		return nil, err
	}
	if kind == "nightly" {
		lastNightly = now.Format(time.DateOnly)
	}
	metrics := map[string]any{"global_reject_rate": stats.GlobalRejectRate, "samples": len(samples), "kind": kind, "fingerprint": fingerprint, "last_nightly": lastNightly}
	version, err := store.SaveAIRankingModel(userID, fitted, len(samples), metrics)
	if err != nil {
		return nil, err
	}
	fitted.Version = version
	slog.Debug("AI ranking: model retrained", slog.Int64("user_id", userID), slog.Int64("version", version), slog.Int("samples", len(samples)), slog.String("kind", kind))
	if err := rescoreUnfrozenEntries(store, userID, settings, fitted, stats, now); err != nil {
		return fitted, fmt.Errorf("rescoring failed: %w", err)
	}
	return fitted, nil
}

// rescoreUnfrozenEntries re-decides unread entries never displayed.
// Displayed (frozen) entries keep their state so the list does not jump.
func rescoreUnfrozenEntries(store *storage.Storage, userID int64, settings *model.AISettings, m *airanking.Model, stats *airanking.RankingStats, now time.Time) error {
	ids, err := store.UnfrozenUnreadAIEntries(userID, aiRescoreLimit)
	if err != nil || len(ids) == 0 {
		return err
	}
	rows, err := store.AIEntryTrainingRows(userID, ids, settings.EmbeddingModel)
	if err != nil {
		return err
	}
	watchMatches, err := store.EntryAIWatchMatches(userID, ids)
	if err != nil {
		return err
	}
	user, err := store.UserByID(userID)
	if err != nil || user == nil {
		return errors.New("user not found")
	}
	explored, err := store.CountAIExplorationsSince(userID, startOfUserDay(now, user.Timezone))
	if err != nil {
		return err
	}
	explorationsLeft := settings.DailyExplorationLimit - explored
	decisions := make(map[int64]airanking.Decision, len(ids))
	for _, id := range ids {
		row, ok := rows[id]
		if !ok {
			continue
		}
		// Entries matching a watch are never folded, whatever the model says.
		if len(watchMatches[id]) > 0 {
			continue
		}
		input, examples := stats.FeatureInputFor(entryFactsFromRow(row))
		// A short screening has no full quality ratings to rescore. Keep
		// its decision unless the threshold or positive evidence changed.
		if row.Analysis.Excerpt && row.Analysis.ScreeningReject > 0 && !hasPositiveNeighbor(examples) {
			if d := screeningDecision(row.Analysis.ScreeningReject, settings.FoldThreshold); d != nil {
				decisions[id] = *d
				continue
			}
		}
		ranker, features := m, airanking.BuildFeatures(input)
		if row.Analysis.Excerpt && m.PreAnalysis != nil {
			ranker, features = m.PreAnalysis, airanking.PreAnalysisFeatures(features)
		}
		decision := airanking.Decide(ranker, airanking.DecisionInput{
			EntryID:            id,
			Features:           features,
			Quality:            row.Analysis.QualityScore(),
			FoldThreshold:      settings.FoldThreshold,
			ExplorationAllowed: explorationsLeft > 0,
		})
		if decision.Exploration {
			explorationsLeft--
		}
		decisions[id] = decision
	}
	return store.UpdateEntryAIDecisions(userID, m.Version, decisions)
}

// RecordAIFeedback validates and stores events from the web UI, handles
// cluster splits and applies label changes to the model in the background.
func RecordAIFeedback(store *storage.Storage, userID int64, requests []model.AIFeedbackRequest) ([]model.AIFeedbackEvent, error) {
	events := make([]model.AIFeedbackEvent, 0, len(requests))
	for _, request := range requests {
		if request.RequestID == "" || len(request.RequestID) > 128 {
			return nil, errors.New("invalid request_id")
		}
		if !airanking.ValidEventTypes[request.EventType] {
			return nil, fmt.Errorf("invalid event type %q", request.EventType)
		}
		if !airanking.IsValidReason(request.EventType, request.Reason) {
			return nil, fmt.Errorf("invalid reason %q for %s", request.Reason, request.EventType)
		}
		if request.EntryID <= 0 {
			return nil, errors.New("invalid entry_id")
		}
		context := sanitizeAIFeedbackContext(request.Context)
		if request.EventType == airanking.EventSeenMarkedRead && len(requests) > 1 {
			context["source"] = model.AISeenSourcePage
		}
		events = append(events, model.AIFeedbackEvent{
			EntryID: request.EntryID, Type: request.EventType, Reason: request.Reason,
			Context: context, RequestID: request.RequestID,
		})
	}

	for i, event := range events {
		if event.Type != airanking.EventClusterSplit {
			continue
		}
		// The split is recorded with the cluster it was taken out of, so
		// reprocessing never puts the entry back into it.
		clusterID, err := store.RemoveEntryFromAICluster(userID, event.EntryID)
		if err != nil {
			return nil, err
		}
		if events[i].Context == nil {
			events[i].Context = map[string]any{}
		}
		events[i].Context["cluster_id"] = clusterID
	}

	inserted, err := store.InsertAIFeedbackEvents(userID, events)
	if err != nil {
		return nil, err
	}
	scheduleAIFeedbackOnline(store, userID, inserted)
	return inserted, nil
}

// sanitizeAIFeedbackContext keeps only known scalar context keys.
func sanitizeAIFeedbackContext(context map[string]any) map[string]any {
	allowed := map[string]bool{"page": true, "folded": true, "exploration": true, "source": true}
	result := map[string]any{}
	for key, value := range context {
		if !allowed[key] {
			continue
		}
		switch value.(type) {
		case string, bool, float64:
			result[key] = value
		}
	}
	return result
}

type feedbackQueueKey struct {
	store  *storage.Storage
	userID int64
}

var pendingFeedback sync.Map

// Coalesce rapid clicks. One pending slot keeps a
// change that arrives during fitting without queuing an unbounded backlog.
func scheduleAIFeedbackOnline(store *storage.Storage, userID int64, events []model.AIFeedbackEvent) {
	for _, event := range events {
		switch event.Type {
		case airanking.EventSeenMarkedRead:
			if read := toFeedbackEvent(event); !read.SingleRead || read.Folded {
				continue
			}
		case airanking.EventThumbDown, airanking.EventThumbDownRevoked, airanking.EventThumbUp, airanking.EventThumbUpRevoked, airanking.EventOpened, airanking.EventStarred, airanking.EventUnstarred, airanking.EventUnfoldCorrection:
		default:
			continue
		}
		key := feedbackQueueKey{store, userID}
		if _, queued := pendingFeedback.LoadOrStore(key, true); queued {
			return
		}
		time.AfterFunc(350*time.Millisecond, func() {
			if _, err := refitAIRanking(store, userID, time.Now(), "online"); err != nil {
				slog.Warn("AI ranking: online update failed", slog.Int64("user_id", userID), slog.Any("error", err))
			}
		})
		return
	}
}

// RecordAISeenEntries records "seen and marked read" events for entries
// that were really displayed. Global "mark all as read", folded entries
// that stayed collapsed and auto-read never call this.
func RecordAISeenEntries(store *storage.Storage, userID int64, seen *model.AISeenContext, visibleEntryIDs []int64) error {
	if seen == nil || (seen.Source != model.AISeenSourcePage && seen.Source != model.AISeenSourceSingle) || seen.RequestID == "" || len(seen.RequestID) > 100 {
		return nil
	}
	exploration := map[int64]bool{}
	for _, id := range seen.ExplorationIDs {
		exploration[id] = true
	}
	ids := append([]int64(nil), visibleEntryIDs...)
	if seen.FoldedExpanded {
		ids = append(ids, seen.FoldedEntryIDs...)
	}
	folded := map[int64]bool{}
	for _, id := range seen.FoldedEntryIDs {
		folded[id] = true
	}
	// A batch must never masquerade as a single read, even if a client
	// sends the wrong source. Preserve the exposure for the weekly report.
	source := seen.Source
	if len(ids) != 1 {
		source = model.AISeenSourcePage
	}
	events := make([]model.AIFeedbackEvent, 0, len(ids))
	for _, id := range ids {
		events = append(events, model.AIFeedbackEvent{
			EntryID:   id,
			Type:      airanking.EventSeenMarkedRead,
			RequestID: fmt.Sprintf("%s:%d", seen.RequestID, id),
			Context:   map[string]any{"source": source, "page": seen.PageName, "folded": folded[id] || seen.PageName == "ai-folded", "exploration": exploration[id]},
		})
	}
	inserted, err := store.InsertAIFeedbackEvents(userID, events)
	if err != nil {
		return err
	}
	scheduleAIFeedbackOnline(store, userID, inserted)
	return nil
}
