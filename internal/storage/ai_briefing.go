// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lib/pq"
	"miniflux.app/v2/internal/airanking"
)

const briefingBatchSize = 600

func (s *Storage) BriefingMinutes(userID int64) (int, error) {
	var minutes int
	err := s.db.QueryRow(`SELECT COALESCE((SELECT briefing_minutes FROM ai_settings WHERE user_id=$1),10)`, userID).Scan(&minutes)
	return minutes, err
}

func (s *Storage) SetBriefingMinutes(userID int64, minutes int) error {
	_, err := s.db.Exec(`INSERT INTO ai_settings(user_id,briefing_minutes) VALUES($1,$2)
        ON CONFLICT(user_id) DO UPDATE SET briefing_minutes=EXCLUDED.briefing_minutes`, userID, minutes)
	return err
}

// No bodies or embeddings on this path. Apply the limit only to ordinary
// candidates, never to a watch or to something the reader set aside.
// The total covers all unread candidates before applying that limit.
// Match sibling IDs before joining historical entries. Otherwise stale
// table statistics can trigger repeated scans of an entire user's history.
func (s *Storage) BriefingArticles(userID int64) ([]airanking.BriefingArticle, int, error) {
	rows, err := s.db.Query(`
        WITH candidates AS MATERIALIZED (
            SELECT e.id, a.cluster_id, `+aiWatchMatched+` AS watched,p.saved_at IS NOT NULL AS saved,
                e.published_at,e.status='read' AS already_read
            FROM entries e JOIN feeds f ON f.id=e.feed_id JOIN categories c ON c.id=f.category_id
            JOIN entry_ai_analysis a ON a.entry_id=e.id AND a.user_id=e.user_id
            LEFT JOIN ai_briefing_progress p ON p.entry_id=e.id AND p.user_id=e.user_id
            WHERE e.user_id=$1 AND NOT f.hide_globally AND NOT c.hide_globally
            AND ((e.status='unread' AND ((p.completed_at IS NULL AND NOT a.folded) OR `+aiWatchMatched+`))
                OR (p.saved_at IS NOT NULL AND e.status IN ('read','unread')))
        ), numbered AS (
            SELECT *,row_number() OVER (PARTITION BY watched OR saved ORDER BY published_at DESC,id DESC) AS pos,
                count(*) FILTER (WHERE NOT already_read) OVER () AS total FROM candidates
        ), batch AS MATERIALIZED (
            SELECT * FROM numbered WHERE watched OR saved OR pos<=$2
        ), siblings AS MATERIALIZED (
            SELECT b.id,b.published_at,old.entry_id
            FROM batch b JOIN entry_ai_analysis old ON old.cluster_id=b.cluster_id
            WHERE b.cluster_id IS NOT NULL AND old.user_id=$1 AND NOT old.folded AND old.entry_id<>b.id
        ), previous AS (
            SELECT DISTINCT ON (s.id) s.id,past.id AS entry_id
            FROM siblings s JOIN entries past ON past.id=s.entry_id
            JOIN feeds pf ON pf.id=past.feed_id JOIN categories pc ON pc.id=pf.category_id
            LEFT JOIN ai_briefing_progress progress ON progress.entry_id=past.id
            WHERE past.user_id=$1 AND NOT pf.hide_globally AND NOT pc.hide_globally
              AND (past.status='read' OR (past.status='unread' AND progress.completed_at IS NOT NULL))
              AND past.published_at>=s.published_at-interval '7 days'
              AND (past.published_at,past.id)<(s.published_at,s.id)
            ORDER BY s.id,past.published_at DESC,past.id DESC
        )
        SELECT e.id,e.feed_id,e.title,f.title,e.url,e.published_at,e.created_at,b.already_read,
            COALESCE(a.cluster_id,0),a.analysis,a.analysis_schema_version,a.rank_score,a.exploration,a.folded,b.watched,b.saved,b.total,
            COALESCE(previous.entry_id,0),COALESCE(history.analysis->>'summary','')
        FROM batch b JOIN entries e ON e.id=b.id JOIN feeds f ON f.id=e.feed_id
        JOIN entry_ai_analysis a ON a.entry_id=e.id
        LEFT JOIN previous ON previous.id=b.id
        LEFT JOIN entry_ai_analysis history ON history.entry_id=previous.entry_id
        ORDER BY e.published_at DESC,e.id DESC`, userID, briefingBatchSize)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var result []airanking.BriefingArticle
	var total int
	for rows.Next() {
		var a airanking.BriefingArticle
		var analysis []byte
		if err := rows.Scan(&a.ID, &a.FeedID, &a.Title, &a.Feed, &a.URL, &a.Published, &a.Collected, &a.Read,
			&a.ClusterID, &analysis, &a.AnalysisVersion, &a.Rank, &a.Explore, &a.Folded, &a.Watch, &a.Later, &total,
			&a.PreviousID, &a.Previous); err != nil {
			return nil, 0, err
		}
		if err := json.Unmarshal(analysis, &a.Analysis); err != nil {
			return nil, 0, err
		}
		result = append(result, a)
	}
	return result, total, rows.Err()
}

func (s *Storage) BriefingInterests(userID int64, now time.Time) (airanking.BriefingInterests, error) {
	rows, err := s.db.Query(`SELECT f.entry_id,f.event_type,f.reason,COALESCE(f.context->>'source',''),f.created_at,a.analysis->'topics'
        FROM ai_feedback_events f JOIN entry_ai_analysis a ON a.entry_id=f.entry_id AND a.user_id=f.user_id
        WHERE f.user_id=$1 AND f.created_at BETWEEN $2 AND $3 AND f.event_type NOT IN ('seen_marked_read','cluster_split','folded_expanded')
        ORDER BY f.created_at,f.id`, userID, now.Add(-180*24*time.Hour), now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []airanking.FeedbackEvent
	topics := map[int64][]string{}
	for rows.Next() {
		var e airanking.FeedbackEvent
		var raw []byte
		if err := rows.Scan(&e.EntryID, &e.Type, &e.Reason, &e.OpenSource, &e.CreatedAt, &raw); err != nil {
			return nil, err
		}
		if _, ok := topics[e.EntryID]; !ok && len(raw) > 0 {
			var tags []string
			if err := json.Unmarshal(raw, &tags); err != nil {
				return nil, err
			}
			topics[e.EntryID] = tags
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return airanking.BriefingPreferences(events, topics, now), nil
}

// Serialize snapshot, save and completion changes per reader across replicas.
// Each transaction is short. Provider requests never hold a database lock.
func (s *Storage) lockBriefing(userID int64) (*sql.Tx, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	var id int64
	if err := tx.QueryRow("SELECT id FROM users WHERE id=$1 FOR NO KEY UPDATE", userID).Scan(&id); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (s *Storage) NeedsBriefingComparison(userID int64) (bool, error) {
	var needed bool
	err := s.db.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM ai_briefing_rounds WHERE user_id=$1 AND shadow AND started_at>now()-interval '24 hours')`, userID).Scan(&needed)
	return needed, err
}

func (s *Storage) StartBriefing(userID int64, b *airanking.Briefing, shadow bool) (int64, error) {
	ids := b.EntryIDs
	if !shadow {
		ids = b.UnreadIDs()
	}
	if len(ids) == 0 || (shadow && len(b.Selected) == 0) {
		return 0, nil
	}
	tx, err := s.lockBriefing(userID)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`DELETE FROM ai_briefing_rounds WHERE user_id=$1 AND
        (started_at<now()-interval '31 days' OR (NOT shadow AND completed_at IS NULL AND started_at<now()-interval '1 day'))`, userID); err != nil {
		return 0, err
	}

	var id int64
	err = tx.QueryRow(`INSERT INTO ai_briefing_rounds(user_id,minutes,shadow,entry_ids,selected_ids,baseline_ids)
        SELECT $1::bigint,$2,$3::boolean,$4,COALESCE($5::bigint[],'{}'),COALESCE($6::bigint[],'{}')
        WHERE NOT $3 OR NOT EXISTS (SELECT 1 FROM ai_briefing_rounds WHERE user_id=$1 AND shadow AND started_at>now()-interval '24 hours') RETURNING id`,
		userID, b.Minutes, shadow, pq.Array(ids), pq.Array(b.Selected), pq.Array(b.Baseline)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

var ErrBriefingExpired = errors.New("briefing is unavailable or already handled")

func (s *Storage) SaveBriefingArticle(userID, entryID int64, keep bool) error {
	tx, err := s.lockBriefing(userID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`INSERT INTO ai_briefing_progress(user_id,entry_id,saved_at)
        SELECT e.user_id,e.id,CASE WHEN $3 THEN clock_timestamp() END FROM entries e
        JOIN feeds f ON f.id=e.feed_id JOIN categories c ON c.id=f.category_id
        JOIN entry_ai_analysis a ON a.entry_id=e.id
        WHERE e.user_id=$1 AND e.id=$2 AND e.status IN ('read','unread') AND NOT f.hide_globally AND NOT c.hide_globally
        ON CONFLICT(entry_id) DO UPDATE SET saved_at=EXCLUDED.saved_at`, userID, entryID, keep)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrBriefingExpired
	}
	return tx.Commit()
}

// Completion always refers to server-side IDs. Recheck visibility at
// action time, including changes made in another tab.
func (s *Storage) CompleteBriefing(userID, roundID int64, markRead bool) (int, error) {
	tx, err := s.lockBriefing(userID)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var ids pq.Int64Array
	var at time.Time
	err = tx.QueryRow(`UPDATE ai_briefing_rounds SET completed_at=clock_timestamp()
        WHERE user_id=$1 AND id=$2 AND NOT shadow AND completed_at IS NULL AND started_at>now()-interval '24 hours'
        RETURNING entry_ids,completed_at`, userID, roundID).Scan(&ids, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrBriefingExpired
	}
	if err != nil {
		return 0, err
	}
	if markRead {
		// Reading is independent of progress. A saved or watched article
		// can be visible even when it already has a completion timestamp.
		var changed int
		err = tx.QueryRow(`WITH visible AS (
            SELECT e.id FROM entries e JOIN feeds f ON f.id=e.feed_id JOIN categories c ON c.id=f.category_id
            JOIN entry_ai_analysis a ON a.entry_id=e.id AND a.user_id=e.user_id
            LEFT JOIN ai_briefing_progress p ON p.entry_id=e.id AND p.user_id=e.user_id
            WHERE e.user_id=$1 AND e.id=ANY($2) AND e.status='unread'
              AND NOT f.hide_globally AND NOT c.hide_globally
              AND (NOT a.folded OR p.saved_at IS NOT NULL OR `+aiWatchMatched+`)
            ORDER BY e.id FOR UPDATE OF e
        ), marked AS (
            UPDATE entries e SET status='read',changed_at=$3 FROM visible
            WHERE e.id=visible.id AND e.user_id=$1 AND e.status='unread' RETURNING e.id
        ) UPDATE ai_briefing_rounds SET read_ids=ARRAY(SELECT id FROM marked)
            WHERE id=$4 AND user_id=$1 RETURNING cardinality(read_ids)`, userID, ids, at, roundID).Scan(&changed)
		if err != nil {
			return 0, err
		}
		return changed, tx.Commit()
	}
	result, err := tx.Exec(`
        INSERT INTO ai_briefing_progress AS p (user_id,entry_id,completed_at)
        SELECT e.user_id,e.id,$3 FROM entries e JOIN feeds f ON f.id=e.feed_id JOIN categories c ON c.id=f.category_id
        JOIN entry_ai_analysis a ON a.entry_id=e.id AND a.user_id=e.user_id
        WHERE e.user_id=$1 AND e.id=ANY($2) AND e.status='unread'
          AND NOT a.folded AND NOT f.hide_globally AND NOT c.hide_globally AND NOT `+aiWatchMatched+`
        ORDER BY e.id FOR UPDATE OF e
        ON CONFLICT(entry_id) DO UPDATE SET completed_at=EXCLUDED.completed_at
        WHERE p.saved_at IS NULL AND p.completed_at IS NULL`, userID, ids, at)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}

func (s *Storage) UndoBriefing(userID, roundID int64) error {
	tx, err := s.lockBriefing(userID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var at time.Time
	var ids, read pq.Int64Array
	err = tx.QueryRow(`UPDATE ai_briefing_rounds SET undone_at=clock_timestamp()
        WHERE id=$2 AND user_id=$1 AND NOT shadow AND undone_at IS NULL AND completed_at>now()-interval '24 hours'
        RETURNING entry_ids,read_ids,completed_at`, userID, roundID).Scan(&ids, &read, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrBriefingExpired
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE ai_briefing_progress SET completed_at=NULL WHERE user_id=$1 AND entry_id=ANY($2) AND completed_at=$3`, userID, ids, at); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE entries SET status='unread',changed_at=clock_timestamp() WHERE user_id=$1 AND id=ANY($2)
        AND status='read' AND changed_at=$3`, userID, read, at); err != nil {
		return err
	}
	return tx.Commit()
}

// PreviousAIReport uses the same visibility and time boundary as the
// reader. A newly matched report may not have a cluster ID yet.
func (s *Storage) PreviousAIReport(userID, matchID int64, published time.Time, entryID int64) (int64, string, error) {
	var id int64
	var summary string
	err := s.db.QueryRow(`SELECT e.id,a.analysis->>'summary'
		FROM entry_ai_analysis anchor JOIN entry_ai_analysis a
			ON (a.entry_id=anchor.entry_id OR a.cluster_id=anchor.cluster_id)
		JOIN entries e ON e.id=a.entry_id JOIN feeds f ON f.id=e.feed_id JOIN categories c ON c.id=f.category_id
		LEFT JOIN ai_briefing_progress p ON p.entry_id=e.id AND p.user_id=e.user_id
		WHERE anchor.user_id=$1 AND anchor.entry_id=$2 AND a.user_id=$1 AND e.user_id=$1
		AND NOT a.folded AND NOT f.hide_globally AND NOT c.hide_globally
		AND (e.status='read' OR (e.status='unread' AND p.completed_at IS NOT NULL))
		AND e.published_at >= $3::timestamptz-interval '7 days' AND (e.published_at,e.id)<($3,$4)
		ORDER BY e.published_at DESC,e.id DESC LIMIT 1`, userID, matchID, published, entryID).Scan(&id, &summary)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	return id, summary, err
}
