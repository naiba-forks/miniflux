// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/model"
)

// AISettings returns the stored settings or the defaults.
func (s *Storage) AISettings(userID int64) (*model.AISettings, error) {
	settings := model.DefaultAISettings(userID)
	var generatedAt sql.NullTime
	err := s.db.QueryRow(`
		SELECT embedding_url, embedding_model, embedding_api_key, fold_threshold, weak_negative_weight,
			decay_half_life_days, daily_exploration_limit, dedup_threshold, dedup_window_hours,
			auto_read_folded_days, base_currency, push_channels, push_daily_limit, push_high_value_enabled,
			push_quiet_start, push_quiet_end, interest_profile, interest_profile_generated_at, interest_profile_edited
		FROM ai_settings WHERE user_id=$1
	`, userID).Scan(
		&settings.EmbeddingURL, &settings.EmbeddingModel, &settings.EmbeddingAPIKey, &settings.FoldThreshold,
		&settings.WeakNegativeWeight, &settings.DecayHalfLifeDays, &settings.DailyExplorationLimit,
		&settings.DedupThreshold, &settings.DedupWindowHours, &settings.AutoReadFoldedDays, &settings.BaseCurrency,
		pq.Array(&settings.PushChannels), &settings.PushDailyLimit, &settings.PushHighValueEnabled,
		&settings.PushQuietStart, &settings.PushQuietEnd, &settings.InterestProfile, &generatedAt,
		&settings.InterestProfileEdited,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: unable to load AI settings: %v", err)
	}
	if generatedAt.Valid {
		settings.InterestProfileGeneratedAt = &generatedAt.Time
	}
	if settings.PushChannels == nil {
		settings.PushChannels = []string{}
	}
	return settings, nil
}

// UpdateAISettings inserts or replaces the settings row.
func (s *Storage) UpdateAISettings(settings *model.AISettings) error {
	_, err := s.db.Exec(`
		INSERT INTO ai_settings (user_id, embedding_url, embedding_model, embedding_api_key, fold_threshold,
			weak_negative_weight, decay_half_life_days, daily_exploration_limit, dedup_threshold, dedup_window_hours,
			auto_read_folded_days, base_currency, push_channels, push_daily_limit, push_high_value_enabled,
			push_quiet_start, push_quiet_end, interest_profile, interest_profile_generated_at, interest_profile_edited, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,now())
		ON CONFLICT (user_id) DO UPDATE SET
			embedding_url=EXCLUDED.embedding_url, embedding_model=EXCLUDED.embedding_model,
			embedding_api_key=EXCLUDED.embedding_api_key, fold_threshold=EXCLUDED.fold_threshold,
			weak_negative_weight=EXCLUDED.weak_negative_weight, decay_half_life_days=EXCLUDED.decay_half_life_days,
			daily_exploration_limit=EXCLUDED.daily_exploration_limit, dedup_threshold=EXCLUDED.dedup_threshold,
			dedup_window_hours=EXCLUDED.dedup_window_hours, auto_read_folded_days=EXCLUDED.auto_read_folded_days,
			base_currency=EXCLUDED.base_currency, push_channels=EXCLUDED.push_channels,
			push_daily_limit=EXCLUDED.push_daily_limit, push_high_value_enabled=EXCLUDED.push_high_value_enabled,
			push_quiet_start=EXCLUDED.push_quiet_start, push_quiet_end=EXCLUDED.push_quiet_end,
			interest_profile=EXCLUDED.interest_profile, interest_profile_generated_at=EXCLUDED.interest_profile_generated_at,
			interest_profile_edited=EXCLUDED.interest_profile_edited, updated_at=now()
	`, settings.UserID, settings.EmbeddingURL, settings.EmbeddingModel, settings.EmbeddingAPIKey, settings.FoldThreshold,
		settings.WeakNegativeWeight, settings.DecayHalfLifeDays, settings.DailyExplorationLimit, settings.DedupThreshold,
		settings.DedupWindowHours, settings.AutoReadFoldedDays, settings.BaseCurrency, pq.Array(settings.PushChannels),
		settings.PushDailyLimit, settings.PushHighValueEnabled, settings.PushQuietStart, settings.PushQuietEnd,
		settings.InterestProfile, settings.InterestProfileGeneratedAt, settings.InterestProfileEdited)
	if err != nil {
		return fmt.Errorf("store: unable to save AI settings: %v", err)
	}
	return nil
}

// AIDealObservationRow is a normalized deal stored with an analysis.
type AIDealObservationRow struct {
	// Unstructured marks a deal without extracted fields: price and
	// comparable price are stored as NULL.
	Unstructured       bool
	Observation        *airanking.DealObservation
	ComparableInBase   *float64
	ComparableCurrency string
	FXDate             *time.Time
	MatchedWatchIDs    []int64
}

// SaveEntryAIResult stores the analysis, ranking decision, legacy summary
// fields and the deal observation of an entry in one transaction. Frozen
// entries keep their folded state and rank (the list must not jump while
// the user reads it); only an explicit force refresh unfreezes them.
func (s *Storage) SaveEntryAIResult(entry *model.Entry, result *model.EntryAIAnalysis, legacyScore int, deal *AIDealObservationRow, unfreeze bool) error {
	analysisJSON, err := json.Marshal(result.Analysis)
	if err != nil {
		return fmt.Errorf("store: unable to encode AI analysis: %v", err)
	}
	reasonsJSON, err := json.Marshal(result.FoldReasons)
	if err != nil {
		return fmt.Errorf("store: unable to encode fold reasons: %v", err)
	}
	var embedding []byte
	if len(result.Embedding) > 0 {
		embedding = airanking.EncodeEmbedding(result.Embedding)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: unable to start transaction: %v", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`
		UPDATE entries SET ai_summary=$1, ai_score=$2, ai_summarized_at=now(),
			ai_failure_count=0, ai_last_error='', ai_last_attempted_at=NULL
		WHERE id=$3 AND user_id=$4
	`, result.Analysis.Summary, legacyScore, entry.ID, entry.UserID); err != nil {
		return fmt.Errorf("store: unable to update AI summary for entry #%d: %v", entry.ID, err)
	}

	if _, err := tx.Exec(`
		INSERT INTO entry_ai_analysis (entry_id, user_id, analysis, analysis_schema_version, llm_model, embedding,
			embedding_model, embedding_dims, cluster_id, p_reject, rank_score, folded, fold_reasons, exploration,
			model_version, analyzed_at, scored_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,0),$10,$11,$12,$13,$14,$15,now(),now())
		ON CONFLICT (entry_id) DO UPDATE SET
			analysis=EXCLUDED.analysis, analysis_schema_version=EXCLUDED.analysis_schema_version,
			llm_model=EXCLUDED.llm_model, embedding=EXCLUDED.embedding, embedding_model=EXCLUDED.embedding_model,
			embedding_dims=EXCLUDED.embedding_dims, cluster_id=EXCLUDED.cluster_id, analyzed_at=now(),
			p_reject=CASE WHEN entry_ai_analysis.frozen_at IS NULL OR $16 THEN EXCLUDED.p_reject ELSE entry_ai_analysis.p_reject END,
			rank_score=CASE WHEN entry_ai_analysis.frozen_at IS NULL OR $16 THEN EXCLUDED.rank_score ELSE entry_ai_analysis.rank_score END,
			folded=CASE WHEN entry_ai_analysis.frozen_at IS NULL OR $16 THEN EXCLUDED.folded ELSE entry_ai_analysis.folded END,
			fold_reasons=CASE WHEN entry_ai_analysis.frozen_at IS NULL OR $16 THEN EXCLUDED.fold_reasons ELSE entry_ai_analysis.fold_reasons END,
			exploration=CASE WHEN entry_ai_analysis.frozen_at IS NULL OR $16 THEN EXCLUDED.exploration ELSE entry_ai_analysis.exploration END,
			model_version=EXCLUDED.model_version, scored_at=now(),
			frozen_at=CASE WHEN $16 THEN NULL ELSE entry_ai_analysis.frozen_at END
	`, entry.ID, entry.UserID, analysisJSON, airanking.AnalysisSchemaVersion, result.LLMModel, embedding,
		result.EmbeddingModel, len(result.Embedding), result.ClusterID, result.PReject, result.RankScore, result.Folded,
		reasonsJSON, result.Exploration, result.ModelVersion, unfreeze); err != nil {
		return fmt.Errorf("store: unable to save AI analysis for entry #%d: %v", entry.ID, err)
	}

	if deal == nil {
		if _, err := tx.Exec(`DELETE FROM ai_deal_observations WHERE entry_id=$1`, entry.ID); err != nil {
			return fmt.Errorf("store: unable to clear deal observation: %v", err)
		}
	} else {
		// pq encodes a nil slice as NULL; a deal that matched no watch must
		// be stored as an empty array (the column is NOT NULL).
		matchedWatchIDs := deal.MatchedWatchIDs
		if matchedWatchIDs == nil {
			matchedWatchIDs = []int64{}
		}
		var price *float64
		if !deal.Unstructured {
			price = &deal.Observation.Price.Amount
		}
		fieldsJSON, err := json.Marshal(deal.Observation.Fields)
		if err != nil {
			return fmt.Errorf("store: unable to encode deal fields: %v", err)
		}
		if _, err := tx.Exec(`
			INSERT INTO ai_deal_observations (entry_id, user_id, category_key, category_version, fields, group_key,
				deal_key, price, currency, comparable_price, comparable_currency, fx_date, expires_at, matched_watch_ids, observed_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,now())
			ON CONFLICT (entry_id) DO UPDATE SET category_key=EXCLUDED.category_key,
				category_version=EXCLUDED.category_version, fields=EXCLUDED.fields, group_key=EXCLUDED.group_key,
				deal_key=EXCLUDED.deal_key, price=EXCLUDED.price, currency=EXCLUDED.currency,
				comparable_price=EXCLUDED.comparable_price, comparable_currency=EXCLUDED.comparable_currency,
				fx_date=EXCLUDED.fx_date, expires_at=EXCLUDED.expires_at, matched_watch_ids=EXCLUDED.matched_watch_ids
		`, entry.ID, entry.UserID, deal.Observation.CategoryKey, deal.Observation.CategoryVersion, fieldsJSON,
			deal.Observation.GroupKey, deal.Observation.DealKey, price, deal.Observation.Price.Currency,
			deal.ComparableInBase, deal.ComparableCurrency, deal.FXDate, deal.Observation.ExpiresAt, pq.Array(matchedWatchIDs)); err != nil {
			return fmt.Errorf("store: unable to save deal observation: %v", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: unable to commit AI result: %v", err)
	}
	return nil
}

// EntryAIAnalyses loads analysis rows for the given entries.
func (s *Storage) EntryAIAnalyses(userID int64, entryIDs []int64) (map[int64]*model.EntryAIAnalysis, error) {
	result := make(map[int64]*model.EntryAIAnalysis, len(entryIDs))
	if len(entryIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(`
		SELECT entry_id, analysis, llm_model, embedding_model, COALESCE(cluster_id, 0), p_reject, rank_score,
			folded, fold_reasons, exploration, model_version, analyzed_at, frozen_at
		FROM entry_ai_analysis WHERE user_id=$1 AND entry_id=ANY($2)
	`, userID, pq.Array(entryIDs))
	if err != nil {
		return nil, fmt.Errorf("store: unable to load AI analyses: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		row := &model.EntryAIAnalysis{UserID: userID}
		var analysisJSON, reasonsJSON []byte
		var frozenAt sql.NullTime
		if err := rows.Scan(&row.EntryID, &analysisJSON, &row.LLMModel, &row.EmbeddingModel, &row.ClusterID,
			&row.PReject, &row.RankScore, &row.Folded, &reasonsJSON, &row.Exploration, &row.ModelVersion,
			&row.AnalyzedAt, &frozenAt); err != nil {
			return nil, fmt.Errorf("store: unable to scan AI analysis: %v", err)
		}
		if err := json.Unmarshal(analysisJSON, &row.Analysis); err != nil {
			return nil, fmt.Errorf("store: invalid stored analysis for entry #%d: %v", row.EntryID, err)
		}
		_ = json.Unmarshal(reasonsJSON, &row.FoldReasons)
		if frozenAt.Valid {
			row.FrozenAt = &frozenAt.Time
		}
		result[row.EntryID] = row
	}
	return result, rows.Err()
}

// FreezeEntryAIRanking records the first display of entries so their fold
// state and position no longer change while they stay unread.
func (s *Storage) FreezeEntryAIRanking(userID int64, entryIDs []int64) error {
	if len(entryIDs) == 0 {
		return nil
	}
	_, err := s.db.Exec(`UPDATE entry_ai_analysis SET frozen_at=now() WHERE user_id=$1 AND entry_id=ANY($2) AND frozen_at IS NULL`, userID, pq.Array(entryIDs))
	if err != nil {
		return fmt.Errorf("store: unable to freeze AI ranking: %v", err)
	}
	return nil
}

// UnfrozenUnreadAIEntries returns unread analyzed entries never displayed,
// which may be rescored after a model update.
func (s *Storage) UnfrozenUnreadAIEntries(userID int64, limit int) ([]int64, error) {
	rows, err := s.db.Query(`
		SELECT a.entry_id FROM entry_ai_analysis a JOIN entries e ON e.id=a.entry_id
		WHERE a.user_id=$1 AND a.frozen_at IS NULL AND e.status='unread'
		ORDER BY a.analyzed_at DESC LIMIT $2
	`, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: unable to list unfrozen AI entries: %v", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// UpdateEntryAIDecision rewrites the ranking decision of an unfrozen entry.
func (s *Storage) UpdateEntryAIDecision(userID, entryID int64, decision airanking.Decision, modelVersion int64) error {
	reasonsJSON, err := json.Marshal(decision.Reasons)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`
		UPDATE entry_ai_analysis SET p_reject=$1, rank_score=$2, folded=$3, fold_reasons=$4, exploration=$5,
			model_version=$6, scored_at=now()
		WHERE user_id=$7 AND entry_id=$8 AND frozen_at IS NULL
	`, decision.PReject, decision.RankScore, decision.Folded, reasonsJSON, decision.Exploration, modelVersion, userID, entryID)
	if err != nil {
		return fmt.Errorf("store: unable to update AI decision for entry #%d: %v", entryID, err)
	}
	_, err = s.db.Exec(`UPDATE entries SET ai_score=$1 WHERE id=$2 AND user_id=$3`, airanking.LegacyScore(decision.PReject), entryID, userID)
	return err
}

// CountAIExplorationsSince counts exploration decisions made since t.
func (s *Storage) CountAIExplorationsSince(userID int64, since time.Time) (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT count(*) FROM entry_ai_analysis WHERE user_id=$1 AND exploration AND scored_at >= $2`, userID, since).Scan(&count)
	return count, err
}

// InsertAIFeedbackEvents stores events, ignoring duplicate request IDs, and
// returns only the newly inserted ones (retries do not apply twice).
func (s *Storage) InsertAIFeedbackEvents(userID int64, events []model.AIFeedbackEvent) ([]model.AIFeedbackEvent, error) {
	inserted := make([]model.AIFeedbackEvent, 0, len(events))
	for _, event := range events {
		contextJSON, err := json.Marshal(event.Context)
		if err != nil {
			return nil, err
		}
		if event.Context == nil {
			contextJSON = []byte("{}")
		}
		var id int64
		var createdAt time.Time
		err = s.db.QueryRow(`
			INSERT INTO ai_feedback_events (user_id, entry_id, event_type, reason, context, request_id)
			-- Explicit casts: PostgreSQL cannot infer one type for a parameter
			-- used both in the select list and in the subquery.
			SELECT $1::bigint, NULLIF($2::bigint, 0), $3, $4, $5, $6
			WHERE $2::bigint = 0 OR EXISTS (SELECT 1 FROM entries WHERE id=$2::bigint AND user_id=$1::bigint)
			ON CONFLICT (user_id, request_id) DO NOTHING
			RETURNING id, created_at
		`, userID, event.EntryID, event.Type, event.Reason, contextJSON, event.RequestID).Scan(&id, &createdAt)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("store: unable to insert AI feedback event: %v", err)
		}
		event.ID, event.UserID, event.CreatedAt = id, userID, createdAt
		inserted = append(inserted, event)
	}
	return inserted, nil
}

// AIFeedbackEvents returns events since a time, oldest first.
func (s *Storage) AIFeedbackEvents(userID int64, since time.Time) ([]model.AIFeedbackEvent, error) {
	rows, err := s.db.Query(`
		SELECT id, COALESCE(entry_id, 0), event_type, reason, context, request_id, created_at
		FROM ai_feedback_events WHERE user_id=$1 AND created_at >= $2 ORDER BY created_at, id
	`, userID, since)
	if err != nil {
		return nil, fmt.Errorf("store: unable to load AI feedback events: %v", err)
	}
	defer rows.Close()
	var events []model.AIFeedbackEvent
	for rows.Next() {
		event := model.AIFeedbackEvent{UserID: userID}
		var contextJSON []byte
		if err := rows.Scan(&event.ID, &event.EntryID, &event.Type, &event.Reason, &contextJSON, &event.RequestID, &event.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(contextJSON, &event.Context)
		events = append(events, event)
	}
	return events, rows.Err()
}

// ThumbDownStates returns the current 👎 state (reason) for entries.
func (s *Storage) ThumbDownStates(userID int64, entryIDs []int64) (map[int64]string, error) {
	result := make(map[int64]string)
	if len(entryIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(`
		SELECT DISTINCT ON (entry_id) entry_id, event_type, reason
		FROM ai_feedback_events
		WHERE user_id=$1 AND entry_id=ANY($2) AND event_type IN ($3, $4)
		ORDER BY entry_id, created_at DESC, id DESC
	`, userID, pq.Array(entryIDs), airanking.EventThumbDown, airanking.EventThumbDownRevoked)
	if err != nil {
		return nil, fmt.Errorf("store: unable to load thumb-down states: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var entryID int64
		var eventType, reason string
		if err := rows.Scan(&entryID, &eventType, &reason); err != nil {
			return nil, err
		}
		if eventType == airanking.EventThumbDown {
			result[entryID] = reason
		}
	}
	return result, rows.Err()
}

// AIEntryTrainingRow is the data of a labeled entry needed by training.
type AIEntryTrainingRow struct {
	EntryID        int64
	FeedID         int64
	Title          string
	ContentLength  int
	PublishedAt    time.Time
	Analysis       airanking.Analysis
	Embedding      []float32
	ClusterID      int64
	ClusterSize    int
	Representative bool
}

// AIEntryTrainingRows loads analysis, feed and vector data for entries.
// Vectors of another embedding model are not returned.
func (s *Storage) AIEntryTrainingRows(userID int64, entryIDs []int64, embeddingModel string) (map[int64]*AIEntryTrainingRow, error) {
	result := make(map[int64]*AIEntryTrainingRow, len(entryIDs))
	if len(entryIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(`
		SELECT a.entry_id, e.feed_id, e.title, char_length(e.content), e.published_at, a.analysis,
			CASE WHEN a.embedding_model=$3 THEN a.embedding END, COALESCE(a.cluster_id, 0),
			COALESCE((SELECT count(*) FROM entry_ai_analysis m WHERE m.cluster_id=a.cluster_id), 1),
			COALESCE((SELECT c.representative_entry_id=a.entry_id FROM entry_ai_clusters c WHERE c.id=a.cluster_id), true)
		FROM entry_ai_analysis a JOIN entries e ON e.id=a.entry_id
		WHERE a.user_id=$1 AND a.entry_id=ANY($2)
	`, userID, pq.Array(entryIDs), embeddingModel)
	if err != nil {
		return nil, fmt.Errorf("store: unable to load AI training rows: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		row := &AIEntryTrainingRow{}
		var analysisJSON, embedding []byte
		if err := rows.Scan(&row.EntryID, &row.FeedID, &row.Title, &row.ContentLength, &row.PublishedAt, &analysisJSON,
			&embedding, &row.ClusterID, &row.ClusterSize, &row.Representative); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(analysisJSON, &row.Analysis); err != nil {
			continue
		}
		if len(embedding) > 0 {
			row.Embedding, _ = airanking.DecodeEmbedding(embedding)
		}
		result[row.EntryID] = row
	}
	return result, rows.Err()
}

// AIClusterCandidates returns recent analyzed entries with vectors of the
// given model, used to find the event cluster of a new entry.
func (s *Storage) AIClusterCandidates(userID int64, embeddingModel string, since time.Time) ([]airanking.ClusterCandidate, error) {
	rows, err := s.db.Query(`
		SELECT a.entry_id, COALESCE(a.cluster_id, 0), a.embedding, e.published_at
		FROM entry_ai_analysis a JOIN entries e ON e.id=a.entry_id
		WHERE a.user_id=$1 AND a.embedding_model=$2 AND a.embedding IS NOT NULL AND e.published_at >= $3
	`, userID, embeddingModel, since)
	if err != nil {
		return nil, fmt.Errorf("store: unable to load cluster candidates: %v", err)
	}
	defer rows.Close()
	var candidates []airanking.ClusterCandidate
	for rows.Next() {
		var candidate airanking.ClusterCandidate
		var embedding []byte
		if err := rows.Scan(&candidate.EntryID, &candidate.ClusterID, &embedding, &candidate.PublishedAt); err != nil {
			return nil, err
		}
		if candidate.Vector, err = airanking.DecodeEmbedding(embedding); err != nil {
			continue
		}
		candidates = append(candidates, candidate)
	}
	return candidates, rows.Err()
}

// SplitClusterIDs returns clusters the entry was split out of by the user.
func (s *Storage) SplitClusterIDs(userID, entryID int64) (map[int64]bool, error) {
	rows, err := s.db.Query(`
		SELECT DISTINCT (context->>'cluster_id')::bigint FROM ai_feedback_events
		WHERE user_id=$1 AND entry_id=$2 AND event_type=$3 AND context ? 'cluster_id'
	`, userID, entryID, airanking.EventClusterSplit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			result[id] = true
		}
	}
	return result, rows.Err()
}

// EnsureAICluster returns the cluster of the matched entry, creating one
// when the matched entry is not clustered yet.
func (s *Storage) EnsureAICluster(userID, matchedEntryID int64) (int64, error) {
	var clusterID int64
	err := s.db.QueryRow(`SELECT COALESCE(cluster_id, 0) FROM entry_ai_analysis WHERE user_id=$1 AND entry_id=$2`, userID, matchedEntryID).Scan(&clusterID)
	if err != nil {
		return 0, fmt.Errorf("store: unable to load matched entry cluster: %v", err)
	}
	if clusterID != 0 {
		return clusterID, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := tx.QueryRow(`INSERT INTO entry_ai_clusters (user_id, representative_entry_id) VALUES ($1, $2) RETURNING id`, userID, matchedEntryID).Scan(&clusterID); err != nil {
		return 0, fmt.Errorf("store: unable to create cluster: %v", err)
	}
	if _, err := tx.Exec(`UPDATE entry_ai_analysis SET cluster_id=$1 WHERE user_id=$2 AND entry_id=$3`, clusterID, userID, matchedEntryID); err != nil {
		return 0, err
	}
	return clusterID, tx.Commit()
}

// RefreshAIClusterRepresentative recomputes the representative member.
func (s *Storage) RefreshAIClusterRepresentative(userID, clusterID int64) error {
	rows, err := s.db.Query(`
		SELECT a.entry_id, COALESCE((a.analysis->>'info_density')::int, 0), COALESCE((a.analysis->>'originality')::int, 0), e.published_at
		FROM entry_ai_analysis a JOIN entries e ON e.id=a.entry_id
		WHERE a.user_id=$1 AND a.cluster_id=$2
	`, userID, clusterID)
	if err != nil {
		return err
	}
	var members []airanking.RepresentativeCandidate
	for rows.Next() {
		var member airanking.RepresentativeCandidate
		if err := rows.Scan(&member.EntryID, &member.InfoDensity, &member.Originality, &member.PublishedAt); err != nil {
			rows.Close()
			return err
		}
		members = append(members, member)
	}
	rows.Close()
	if len(members) <= 1 {
		_, err = s.db.Exec(`UPDATE entry_ai_analysis SET cluster_id=NULL WHERE user_id=$1 AND cluster_id=$2`, userID, clusterID)
		if err == nil {
			_, err = s.db.Exec(`DELETE FROM entry_ai_clusters WHERE user_id=$1 AND id=$2`, userID, clusterID)
		}
		return err
	}
	representative := airanking.ChooseRepresentative(members)
	_, err = s.db.Exec(`UPDATE entry_ai_clusters SET representative_entry_id=$1, last_entry_at=now() WHERE user_id=$2 AND id=$3`, representative, userID, clusterID)
	return err
}

// RemoveEntryFromAICluster detaches an entry (after a user split).
func (s *Storage) RemoveEntryFromAICluster(userID, entryID int64) (int64, error) {
	var clusterID sql.NullInt64
	err := s.db.QueryRow(`
		UPDATE entry_ai_analysis a SET cluster_id=NULL
		FROM (SELECT cluster_id FROM entry_ai_analysis WHERE user_id=$1 AND entry_id=$2) old
		WHERE a.user_id=$1 AND a.entry_id=$2
		RETURNING old.cluster_id
	`, userID, entryID).Scan(&clusterID)
	if errors.Is(err, sql.ErrNoRows) || !clusterID.Valid {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return clusterID.Int64, s.RefreshAIClusterRepresentative(userID, clusterID.Int64)
}

// AIClusterMembers returns other members of the clusters, keyed by cluster.
func (s *Storage) AIClusterMembers(userID int64, clusterIDs []int64) (map[int64][]model.AIClusterMember, map[int64]int64, error) {
	members := make(map[int64][]model.AIClusterMember)
	representatives := make(map[int64]int64)
	if len(clusterIDs) == 0 {
		return members, representatives, nil
	}
	rows, err := s.db.Query(`
		SELECT a.cluster_id, a.entry_id, e.title, f.title, e.url, COALESCE(c.representative_entry_id, 0)
		FROM entry_ai_analysis a
		JOIN entries e ON e.id=a.entry_id
		JOIN feeds f ON f.id=e.feed_id
		JOIN entry_ai_clusters c ON c.id=a.cluster_id
		WHERE a.user_id=$1 AND a.cluster_id=ANY($2)
		ORDER BY e.published_at
	`, userID, pq.Array(clusterIDs))
	if err != nil {
		return nil, nil, fmt.Errorf("store: unable to load cluster members: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var clusterID, representative int64
		var member model.AIClusterMember
		if err := rows.Scan(&clusterID, &member.EntryID, &member.Title, &member.FeedTitle, &member.URL, &representative); err != nil {
			return nil, nil, err
		}
		members[clusterID] = append(members[clusterID], member)
		representatives[clusterID] = representative
	}
	return members, representatives, rows.Err()
}

// LatestAIRankingModel returns the newest model, or nil when none exists.
func (s *Storage) LatestAIRankingModel(userID int64) (*model.AIRankingModelRow, error) {
	var weightsJSON, metricsJSON []byte
	row := &model.AIRankingModelRow{}
	var version int64
	err := s.db.QueryRow(`
		SELECT version, weights, trained_at, training_events, metrics FROM ai_ranking_models
		WHERE user_id=$1 ORDER BY version DESC LIMIT 1
	`, userID).Scan(&version, &weightsJSON, &row.TrainedAt, &row.TrainingEvents, &metricsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: unable to load AI ranking model: %v", err)
	}
	var stored airanking.Model
	if err := json.Unmarshal(weightsJSON, &stored); err != nil {
		return nil, fmt.Errorf("store: invalid stored AI ranking model: %v", err)
	}
	stored.Version = version
	row.Model = stored.AlignToCurrentSchema()
	_ = json.Unmarshal(metricsJSON, &row.Metrics)
	return row, nil
}

// SaveAIRankingModel stores a new model version and keeps the last ten.
func (s *Storage) SaveAIRankingModel(userID int64, m *airanking.Model, trainingEvents int, metrics map[string]any) (int64, error) {
	weightsJSON, err := json.Marshal(m)
	if err != nil {
		return 0, err
	}
	if metrics == nil {
		metrics = map[string]any{}
	}
	metricsJSON, err := json.Marshal(metrics)
	if err != nil {
		return 0, err
	}
	var version int64
	err = s.db.QueryRow(`
		INSERT INTO ai_ranking_models (user_id, version, feature_schema_version, weights, training_events, metrics)
		SELECT $1, COALESCE(max(version), 0) + 1, $2, $3, $4, $5 FROM ai_ranking_models WHERE user_id=$1
		RETURNING version
	`, userID, airanking.FeatureSchemaVersion, weightsJSON, trainingEvents, metricsJSON).Scan(&version)
	if err != nil {
		return 0, fmt.Errorf("store: unable to save AI ranking model: %v", err)
	}
	_, err = s.db.Exec(`DELETE FROM ai_ranking_models WHERE user_id=$1 AND version <= $2`, userID, version-10)
	return version, err
}

// AIHealthSnapshot holds the database facts used to judge AI health.
type AIHealthSnapshot struct {
	LastSuccessAt   *time.Time
	LastFailureAt   *time.Time
	FailuresSinceOK int
	OldestPendingAt *time.Time
}

// AIHealthSnapshot reads processing facts for health evaluation.
func (s *Storage) AIHealthSnapshot(userID int64) (AIHealthSnapshot, error) {
	var snapshot AIHealthSnapshot
	var lastSuccess, lastFailure, oldestPending sql.NullTime
	err := s.db.QueryRow(`
		SELECT
			(SELECT max(analyzed_at) FROM entry_ai_analysis WHERE user_id=$1),
			(SELECT max(ai_last_attempted_at) FROM entries e WHERE e.user_id=$1 AND e.ai_last_error <> ''
				AND NOT EXISTS (SELECT 1 FROM entry_ai_analysis a WHERE a.entry_id=e.id)),
			(SELECT min(e.created_at) FROM entries e WHERE e.user_id=$1 AND e.status='unread'
				AND e.ai_failure_count < $2 AND NOT EXISTS (SELECT 1 FROM entry_ai_analysis a WHERE a.entry_id=e.id))
	`, userID, model.MaxAISummaryFailures).Scan(&lastSuccess, &lastFailure, &oldestPending)
	if err != nil {
		return snapshot, fmt.Errorf("store: unable to read AI health: %v", err)
	}
	if lastSuccess.Valid {
		snapshot.LastSuccessAt = &lastSuccess.Time
	}
	if lastFailure.Valid {
		snapshot.LastFailureAt = &lastFailure.Time
	}
	if oldestPending.Valid {
		snapshot.OldestPendingAt = &oldestPending.Time
	}
	since := time.Time{}
	if snapshot.LastSuccessAt != nil {
		since = *snapshot.LastSuccessAt
	}
	err = s.db.QueryRow(`
		SELECT count(*) FROM entries e WHERE e.user_id=$1 AND e.ai_last_error <> '' AND e.ai_last_attempted_at > $2
			AND NOT EXISTS (SELECT 1 FROM entry_ai_analysis a WHERE a.entry_id=e.id)
	`, userID, since).Scan(&snapshot.FailuresSinceOK)
	return snapshot, err
}

// EntryAIFailures returns the last AI error of entries.
func (s *Storage) EntryAIFailures(userID int64, entryIDs []int64) (map[int64]string, error) {
	result := map[int64]string{}
	if len(entryIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(`SELECT id, ai_last_error FROM entries WHERE user_id=$1 AND id=ANY($2)`, userID, pq.Array(entryIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var message string
		if err := rows.Scan(&id, &message); err != nil {
			return nil, err
		}
		result[id] = message
	}
	return result, rows.Err()
}

// ResetStaleAIFailures makes unread entries that hit the retry limit before
// the cutoff eligible again. Without this, a single outage left entries
// stuck in the failed section until a manual backfill. The last error is
// kept for diagnosis.
func (s *Storage) ResetStaleAIFailures(userID int64, before time.Time) (int64, error) {
	result, err := s.db.Exec(`
		UPDATE entries SET ai_failure_count=0
		WHERE user_id=$1 AND status='unread' AND ai_failure_count >= $2 AND ai_last_attempted_at < $3
		  AND NOT EXISTS (SELECT 1 FROM entry_ai_analysis a WHERE a.entry_id=entries.id)
	`, userID, model.MaxAISummaryFailures, before)
	if err != nil {
		return 0, fmt.Errorf("store: unable to reset stale AI failures: %v", err)
	}
	return result.RowsAffected()
}
