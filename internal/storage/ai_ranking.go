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
			auto_read_folded_days, push_channels, push_daily_limit, push_high_value_enabled,
			push_quiet_start, push_quiet_end, interest_profile, interest_profile_generated_at, interest_profile_edited,
			learned_interest_profile, profile_checked_at
		FROM ai_settings WHERE user_id=$1
	`, userID).Scan(
		&settings.EmbeddingURL, &settings.EmbeddingModel, &settings.EmbeddingAPIKey, &settings.FoldThreshold,
		&settings.WeakNegativeWeight, &settings.DecayHalfLifeDays, &settings.DailyExplorationLimit,
		&settings.DedupThreshold, &settings.DedupWindowHours, &settings.AutoReadFoldedDays,
		pq.Array(&settings.PushChannels), &settings.PushDailyLimit, &settings.PushHighValueEnabled,
		&settings.PushQuietStart, &settings.PushQuietEnd, &settings.InterestProfile, &generatedAt,
		&settings.InterestProfileEdited, &settings.LearnedInterestProfile, &settings.ProfileCheckedAt,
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
			auto_read_folded_days, push_channels, push_daily_limit, push_high_value_enabled,
			push_quiet_start, push_quiet_end, interest_profile, interest_profile_generated_at, interest_profile_edited,
			learned_interest_profile, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,now())
		ON CONFLICT (user_id) DO UPDATE SET
			embedding_url=EXCLUDED.embedding_url, embedding_model=EXCLUDED.embedding_model,
			embedding_api_key=EXCLUDED.embedding_api_key, fold_threshold=EXCLUDED.fold_threshold,
			weak_negative_weight=EXCLUDED.weak_negative_weight, decay_half_life_days=EXCLUDED.decay_half_life_days,
			daily_exploration_limit=EXCLUDED.daily_exploration_limit, dedup_threshold=EXCLUDED.dedup_threshold,
			dedup_window_hours=EXCLUDED.dedup_window_hours, auto_read_folded_days=EXCLUDED.auto_read_folded_days,
			push_channels=EXCLUDED.push_channels,
			push_daily_limit=EXCLUDED.push_daily_limit, push_high_value_enabled=EXCLUDED.push_high_value_enabled,
			push_quiet_start=EXCLUDED.push_quiet_start, push_quiet_end=EXCLUDED.push_quiet_end,
			interest_profile=EXCLUDED.interest_profile, interest_profile_generated_at=EXCLUDED.interest_profile_generated_at,
			interest_profile_edited=EXCLUDED.interest_profile_edited,
			learned_interest_profile=EXCLUDED.learned_interest_profile, updated_at=now()
	`, settings.UserID, settings.EmbeddingURL, settings.EmbeddingModel, settings.EmbeddingAPIKey, settings.FoldThreshold,
		settings.WeakNegativeWeight, settings.DecayHalfLifeDays, settings.DailyExplorationLimit, settings.DedupThreshold,
		settings.DedupWindowHours, settings.AutoReadFoldedDays, pq.Array(settings.PushChannels),
		settings.PushDailyLimit, settings.PushHighValueEnabled, settings.PushQuietStart, settings.PushQuietEnd,
		settings.InterestProfile, settings.InterestProfileGeneratedAt, settings.InterestProfileEdited,
		settings.LearnedInterestProfile)
	if err != nil {
		return fmt.Errorf("store: unable to save AI settings: %v", err)
	}
	return nil
}

// ClaimAIProfileRefresh avoids retrying a failed provider every worker tick.
func (s *Storage) ClaimAIProfileRefresh(userID int64, now time.Time) (bool, error) {
	result, err := s.db.Exec(`
		INSERT INTO ai_settings(user_id,profile_checked_at) VALUES ($1,$2)
		ON CONFLICT(user_id) DO UPDATE SET profile_checked_at=EXCLUDED.profile_checked_at
		WHERE ai_settings.profile_checked_at IS NULL OR ai_settings.profile_checked_at < $3`, userID, now, now.Add(-time.Hour))
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// SaveLearnedInterestProfile cannot overwrite edits made while the model was running.
func (s *Storage) SaveLearnedInterestProfile(settings *model.AISettings, profile string, now time.Time) error {
	result, err := s.db.Exec(`
		INSERT INTO ai_settings(user_id,learned_interest_profile,interest_profile_generated_at) VALUES($1,$2,$3)
		ON CONFLICT(user_id) DO UPDATE SET learned_interest_profile=$2,interest_profile_generated_at=$3,updated_at=now()
		WHERE ai_settings.interest_profile=$4 AND ai_settings.learned_interest_profile=$5
			AND ai_settings.interest_profile_generated_at IS NOT DISTINCT FROM $6
	`, settings.UserID, profile, now, settings.InterestProfile, settings.LearnedInterestProfile, settings.InterestProfileGeneratedAt)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("profile changed during generation")
	}
	return nil
}

// SaveEntryAIResult stores the analysis, ranking decision, legacy summary
// fields and the watch matches of an entry in one transaction. Frozen
// entries keep their folded state and rank (the list must not jump while
// the user reads it); a new watch match takes precedence without unfreezing them.
func (s *Storage) SaveEntryAIResult(entry *model.Entry, result *model.EntryAIAnalysis, legacyScore int, watchMatches []model.AIWatchMatch, unfreeze bool) error {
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

	// Legacy clients display ai_summary as model-generated prose.
	summary := result.Analysis.Summary
	if result.Analysis.Excerpt {
		summary = ""
	}
	if _, err := tx.Exec(`
		UPDATE entries SET ai_summary=$1, ai_score=$2, ai_summarized_at=now(),
			ai_failure_count=0, ai_last_error='', ai_last_attempted_at=NULL
		WHERE id=$3 AND user_id=$4
	`, summary, legacyScore, entry.ID, entry.UserID); err != nil {
		return fmt.Errorf("store: unable to update AI summary for entry #%d: %v", entry.ID, err)
	}

	saved, err := tx.Exec(`
		INSERT INTO entry_ai_analysis (entry_id, user_id, analysis, analysis_schema_version, llm_model, embedding,
			embedding_model, embedding_dims, cluster_id, p_reject, rank_score, folded, fold_reasons, exploration,
			model_version, analyzed_at, scored_at, pre_analysis_reject, initial_reject, initial_scored_at,
			initial_watch_match, initial_watches_enabled)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,0),$10,$11,$12,$13,$14,$15,now(),now(),$17,$10,now(),$18,$19)
		-- Never rewrite the original comparison after feedback or a force refresh.
		ON CONFLICT (entry_id) DO UPDATE SET
			analysis=EXCLUDED.analysis, analysis_schema_version=EXCLUDED.analysis_schema_version,
			llm_model=EXCLUDED.llm_model, embedding=EXCLUDED.embedding, embedding_model=EXCLUDED.embedding_model,
			embedding_dims=EXCLUDED.embedding_dims, cluster_id=EXCLUDED.cluster_id, analyzed_at=now(),
			p_reject=CASE WHEN entry_ai_analysis.frozen_at IS NULL OR $16 OR $18 THEN EXCLUDED.p_reject ELSE entry_ai_analysis.p_reject END,
			rank_score=CASE WHEN entry_ai_analysis.frozen_at IS NULL OR $16 OR $18 THEN EXCLUDED.rank_score ELSE entry_ai_analysis.rank_score END,
			folded=CASE WHEN entry_ai_analysis.frozen_at IS NULL OR $16 OR $18 THEN EXCLUDED.folded ELSE entry_ai_analysis.folded END,
			fold_reasons=CASE WHEN entry_ai_analysis.frozen_at IS NULL OR $16 OR $18 THEN EXCLUDED.fold_reasons ELSE entry_ai_analysis.fold_reasons END,
			exploration=CASE WHEN entry_ai_analysis.frozen_at IS NULL OR $16 OR $18 THEN EXCLUDED.exploration ELSE entry_ai_analysis.exploration END,
			model_version=EXCLUDED.model_version, scored_at=now(),
			frozen_at=CASE WHEN $16 THEN NULL ELSE entry_ai_analysis.frozen_at END
		-- An excerpt never replaces an existing result, including a
		-- concurrent manual analysis that completed during screening.
		WHERE EXCLUDED.analysis->>'excerpt' IS DISTINCT FROM 'true'
	`, entry.ID, entry.UserID, analysisJSON, airanking.AnalysisSchemaVersion, result.LLMModel, embedding,
		result.EmbeddingModel, len(result.Embedding), result.ClusterID, result.PReject, result.RankScore, result.Folded,
		reasonsJSON, result.Exploration, result.ModelVersion, unfreeze, result.PreAnalysisReject, len(watchMatches) > 0, result.WatchesEnabled)
	if err != nil {
		return fmt.Errorf("store: unable to save AI analysis for entry #%d: %v", entry.ID, err)
	}

	if n, err := saved.RowsAffected(); err != nil || n == 0 {
		// The deferred rollback also preserves the existing legacy summary.
		return err
	}

	// A re-analysis replaces the previous matches of the entry.
	if _, err := tx.Exec(`DELETE FROM entry_ai_watch_matches WHERE user_id=$1 AND entry_id=$2`, entry.UserID, entry.ID); err != nil {
		return fmt.Errorf("store: unable to clear watch matches: %v", err)
	}
	for _, match := range watchMatches {
		if _, err := tx.Exec(`
			INSERT INTO entry_ai_watch_matches (entry_id, watch_id, user_id, reason)
			SELECT $1, id, user_id, $3 FROM ai_watches WHERE id=$2 AND user_id=$4
		`, entry.ID, match.WatchID, match.Reason, entry.UserID); err != nil {
			return fmt.Errorf("store: unable to save watch match: %v", err)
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
			folded, fold_reasons, exploration, model_version, analyzed_at, frozen_at, pre_analysis_reject, COALESCE(initial_watches_enabled, false)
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
			&row.AnalyzedAt, &frozenAt, &row.PreAnalysisReject, &row.WatchesEnabled); err != nil {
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

// UpdateEntryAIDecisions updates both scores in one statement. A display
// between selection and this write must freeze the legacy score too.
func (s *Storage) UpdateEntryAIDecisions(userID, modelVersion int64, decisions map[int64]airanking.Decision) error {
	if len(decisions) == 0 {
		return nil
	}
	type scoredEntry struct {
		EntryID     int64                    `json:"entry_id"`
		Reject      float64                  `json:"p_reject"`
		Rank        float64                  `json:"rank_score"`
		Folded      bool                     `json:"folded"`
		Exploration bool                     `json:"exploration"`
		Reasons     []airanking.Contribution `json:"reasons"`
		Score       int                      `json:"score"`
	}
	batch := make([]scoredEntry, 0, len(decisions))
	for id, d := range decisions {
		batch = append(batch, scoredEntry{id, d.PReject, d.RankScore, d.Folded, d.Exploration, d.Reasons, d.DisplayScore()})
	}
	data, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`
		WITH decisions AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS d(entry_id bigint, p_reject real, rank_score real,
				folded boolean, exploration boolean, reasons jsonb, score int)
		), rescored AS (
			UPDATE entry_ai_analysis a SET p_reject=d.p_reject, rank_score=d.rank_score, folded=d.folded,
				fold_reasons=COALESCE(d.reasons,'[]'::jsonb), exploration=d.exploration, model_version=$2, scored_at=now()
			FROM decisions d WHERE a.user_id=$3 AND a.entry_id=d.entry_id AND a.frozen_at IS NULL
				AND a.model_version <= $2
				-- A manual upgrade can finish while a rescore is pending.
				AND (d.reasons->0->>'feature' IS DISTINCT FROM 'screening' OR a.analysis->>'excerpt'='true')
				AND NOT EXISTS (SELECT 1 FROM entry_ai_watch_matches m WHERE m.entry_id=a.entry_id)
			RETURNING a.entry_id, d.score
		)
		UPDATE entries e SET ai_score=r.score FROM rescored r
		WHERE e.id=r.entry_id AND e.user_id=$3 AND e.ai_score IS DISTINCT FROM r.score
	`, data, modelVersion, userID)
	if err != nil {
		return fmt.Errorf("store: unable to rescore AI entries: %w", err)
	}
	return nil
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
		// The explicit correction and the visible decision must be atomic.
		// Freeze it against a concurrent rescore. Replayed request IDs do nothing.
		err = s.db.QueryRow(`
			WITH recorded AS (
			INSERT INTO ai_feedback_events (user_id, entry_id, event_type, reason, context, request_id)
			-- Explicit casts: PostgreSQL cannot infer one type for a parameter
			-- used both in the select list and in the subquery.
			SELECT $1::bigint, NULLIF($2::bigint, 0), $3, $4, $5, $6
			WHERE $2::bigint = 0 OR EXISTS (SELECT 1 FROM entries WHERE id=$2::bigint AND user_id=$1::bigint)
			ON CONFLICT (user_id, request_id) DO NOTHING
			RETURNING id, created_at, user_id, entry_id, event_type
			), restored AS (
				UPDATE entry_ai_analysis a SET folded=false, frozen_at=COALESCE(a.frozen_at,now())
				FROM recorded r WHERE r.event_type='unfold_correction' AND a.user_id=r.user_id
					AND a.entry_id=r.entry_id AND a.folded
			)
			SELECT id, created_at FROM recorded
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

// AIThumbState is the current 👍/👎 state of an entry.
type AIThumbState struct {
	Up         bool
	Down       bool
	DownReason string
}

// AIThumbStates returns the 👍/👎 state of entries. The latest of these
// events wins because 👍 and 👎 exclude each other.
func (s *Storage) AIThumbStates(userID int64, entryIDs []int64) (map[int64]AIThumbState, error) {
	result := make(map[int64]AIThumbState)
	if len(entryIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(`
		SELECT DISTINCT ON (entry_id) entry_id, event_type, reason
		FROM ai_feedback_events
		WHERE user_id=$1 AND entry_id=ANY($2) AND event_type IN ($3, $4, $5, $6)
		ORDER BY entry_id, created_at DESC, id DESC
	`, userID, pq.Array(entryIDs), airanking.EventThumbDown, airanking.EventThumbDownRevoked, airanking.EventThumbUp, airanking.EventThumbUpRevoked)
	if err != nil {
		return nil, fmt.Errorf("store: unable to load thumb states: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var entryID int64
		var eventType, reason string
		if err := rows.Scan(&entryID, &eventType, &reason); err != nil {
			return nil, err
		}
		switch eventType {
		case airanking.EventThumbDown:
			result[entryID] = AIThumbState{Down: true, DownReason: reason}
		case airanking.EventThumbUp:
			result[entryID] = AIThumbState{Up: true}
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
	AnalyzedAt     time.Time
	Analysis       airanking.Analysis
	Embedding      []float32
	ClusterID      int64
	ClusterSize    int
	Representative bool
}

// AIPredictionFacts reads only topic and feed evidence plus a bounded
// set of reference embeddings. No article bodies or cluster counts are needed.
func (s *Storage) AIPredictionFacts(userID int64, labels []airanking.Label, embeddingModel string) (map[int64]airanking.EntryFacts, error) {
	facts := make(map[int64]airanking.EntryFacts, len(labels))
	if len(labels) == 0 {
		return facts, nil
	}
	ids := make([]int64, len(labels))
	for i, l := range labels {
		ids[i] = l.EntryID
	}
	rows, err := s.db.Query(`
		SELECT a.entry_id, e.feed_id, a.analysis->'topics', a.embedding_model=$3 AND a.embedding IS NOT NULL
		FROM entry_ai_analysis a JOIN entries e ON e.id=a.entry_id
		WHERE a.user_id=$1 AND a.entry_id=ANY($2)
	`, userID, pq.Array(ids), embeddingModel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	available := make(map[int64]bool)
	for rows.Next() {
		var f airanking.EntryFacts
		var topics []byte
		var hasVector bool
		if err := rows.Scan(&f.EntryID, &f.FeedID, &topics, &hasVector); err != nil {
			return nil, err
		}
		if len(topics) > 0 {
			if err := json.Unmarshal(topics, &f.Analysis.Topics); err != nil {
				return nil, err
			}
		}
		facts[f.EntryID] = f
		if hasVector {
			available[f.EntryID] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(available) == 0 {
		return facts, nil
	}
	references := airanking.PredictionReferenceIDs(labels, available)
	vectors, err := s.db.Query(`
		SELECT a.entry_id,e.title,a.embedding FROM entry_ai_analysis a JOIN entries e ON e.id=a.entry_id
		WHERE a.user_id=$1 AND a.entry_id=ANY($2) AND a.embedding_model=$3
	`, userID, pq.Array(references), embeddingModel)
	if err != nil {
		return nil, err
	}
	defer vectors.Close()
	for vectors.Next() {
		var id int64
		var title string
		var vector []byte
		if err := vectors.Scan(&id, &title, &vector); err != nil {
			return nil, err
		}
		f := facts[id]
		f.Title = title
		f.Vector, err = airanking.DecodeEmbedding(vector)
		if err != nil {
			return nil, err
		}
		facts[id] = f
	}
	return facts, vectors.Err()
}

// AIEntryTrainingRows loads analysis, feed and vector data for entries.
// Vectors of another embedding model are not returned.
func (s *Storage) AIEntryTrainingRows(userID int64, entryIDs []int64, embeddingModel string) (map[int64]*AIEntryTrainingRow, error) {
	result := make(map[int64]*AIEntryTrainingRow, len(entryIDs))
	if len(entryIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(`
		SELECT a.entry_id, e.feed_id, e.title, char_length(e.content), e.published_at, a.analyzed_at, a.analysis,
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
		if err := rows.Scan(&row.EntryID, &row.FeedID, &row.Title, &row.ContentLength, &row.PublishedAt, &row.AnalyzedAt, &analysisJSON,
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
		SELECT a.entry_id, COALESCE(a.cluster_id, 0), a.embedding, e.published_at,
			EXISTS (SELECT 1 FROM entry_ai_watch_matches m JOIN ai_watches w ON w.id=m.watch_id
				WHERE m.entry_id=a.entry_id AND m.user_id=a.user_id AND w.enabled)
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
		if err := rows.Scan(&candidate.EntryID, &candidate.ClusterID, &embedding, &candidate.PublishedAt, &candidate.WatchMatch); err != nil {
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
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var clusterID int64
	err = tx.QueryRow(`SELECT COALESCE(cluster_id, 0) FROM entry_ai_analysis WHERE user_id=$1 AND entry_id=$2 FOR UPDATE`, userID, matchedEntryID).Scan(&clusterID)
	if err != nil {
		return 0, fmt.Errorf("store: unable to load matched entry cluster: %v", err)
	}
	if clusterID != 0 {
		return clusterID, nil
	}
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
		SELECT version, feature_schema_version, weights, trained_at, training_events, metrics FROM ai_ranking_models
		WHERE user_id=$1 ORDER BY version DESC LIMIT 1
	`, userID).Scan(&version, &row.StoredFeatureSchema, &weightsJSON, &row.TrainedAt, &row.TrainingEvents, &metricsJSON)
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
	`, userID, m.FeatureSchemaVersion, weightsJSON, trainingEvents, metricsJSON).Scan(&version)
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
