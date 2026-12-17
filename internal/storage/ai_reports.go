// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"fmt"
	"time"

	"github.com/lib/pq"

	"miniflux.app/v2/internal/airanking"
)

// AIEntriesForAutoRead returns unread folded entries older than the cutoff.
func (s *Storage) AIEntriesForAutoRead(userID int64, before time.Time) ([]int64, error) {
	rows, err := s.db.Query(`
		SELECT a.entry_id FROM entry_ai_analysis a JOIN entries e ON e.id=a.entry_id
		WHERE a.user_id=$1 AND a.folded AND e.status='unread' AND a.analyzed_at < $2
		  AND NOT EXISTS (SELECT 1 FROM entry_ai_watch_matches m WHERE m.entry_id=a.entry_id)
	`, userID, before)
	if err != nil {
		return nil, err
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

// AIFeedActivity counts analyzed entries per feed since t and how many of
// them were non-representative members of an event cluster.
type AIFeedActivity struct {
	FeedID        int64
	FeedTitle     string
	Analyzed      int
	DuplicateOnly int
}

// AIFeedActivitySince returns per-feed analysis counts.
func (s *Storage) AIFeedActivitySince(userID int64, since time.Time) (map[int64]*AIFeedActivity, error) {
	rows, err := s.db.Query(`
		SELECT f.id, f.title, count(*),
			count(*) FILTER (WHERE a.cluster_id IS NOT NULL AND c.representative_entry_id <> a.entry_id)
		FROM entry_ai_analysis a
		JOIN entries e ON e.id=a.entry_id
		JOIN feeds f ON f.id=e.feed_id
		LEFT JOIN entry_ai_clusters c ON c.id=a.cluster_id
		WHERE a.user_id=$1 AND a.analyzed_at >= $2
		GROUP BY f.id, f.title
	`, userID, since)
	if err != nil {
		return nil, fmt.Errorf("store: unable to load feed activity: %v", err)
	}
	defer rows.Close()
	result := map[int64]*AIFeedActivity{}
	for rows.Next() {
		activity := &AIFeedActivity{}
		if err := rows.Scan(&activity.FeedID, &activity.FeedTitle, &activity.Analyzed, &activity.DuplicateOnly); err != nil {
			return nil, err
		}
		result[activity.FeedID] = activity
	}
	return result, rows.Err()
}

// AIEntryFeeds maps entry IDs to feed IDs for reports.
func (s *Storage) AIEntryFeeds(userID int64, entryIDs []int64) (map[int64]int64, error) {
	result := map[int64]int64{}
	if len(entryIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(`SELECT id, feed_id FROM entries WHERE user_id=$1 AND id=ANY($2)`, userID, pq.Array(entryIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var entryID, feedID int64
		if err := rows.Scan(&entryID, &feedID); err != nil {
			return nil, err
		}
		result[entryID] = feedID
	}
	return result, rows.Err()
}

// InitialAIPredictions excludes legacy entries and ignores later rescoring.
func (s *Storage) InitialAIPredictions(userID int64, since, until time.Time) ([]airanking.PredictionPair, error) {
	// Earlier feedback may fall outside the weekly reporting window.
	rows, err := s.db.Query(`
		SELECT entry_id, initial_scored_at, pre_analysis_reject, initial_reject,
			initial_watches_enabled, initial_watch_match
		FROM entry_ai_analysis a
		WHERE a.user_id=$1 AND pre_analysis_reject IS NOT NULL
			AND initial_scored_at >= $2 AND initial_scored_at < $3
			AND NOT EXISTS (
				SELECT 1 FROM ai_feedback_events f
				WHERE f.user_id=a.user_id AND f.entry_id=a.entry_id AND f.created_at <= a.initial_scored_at
			)
	`, userID, since, until)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []airanking.PredictionPair
	for rows.Next() {
		var pair airanking.PredictionPair
		if err := rows.Scan(&pair.EntryID, &pair.ScoredAt, &pair.PreAnalysis, &pair.Full, &pair.WatchesEnabled, &pair.WatchMatch); err != nil {
			return nil, err
		}
		result = append(result, pair)
	}
	return result, rows.Err()
}

func (s *Storage) AIAnalyzedIDsSince(userID int64, since time.Time) ([]int64, error) {
	rows, err := s.db.Query(`SELECT entry_id FROM entry_ai_analysis WHERE user_id=$1 AND analyzed_at >= $2 ORDER BY analyzed_at,entry_id`, userID, since)
	if err != nil {
		return nil, err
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

// AIProfileArticles reads only the analyzed titles and topics needed for the digest.
func (s *Storage) AIProfileArticles(userID int64, ids []int64) (map[int64]airanking.EntryFacts, error) {
	rows, err := s.db.Query(`
		SELECT a.entry_id, e.title, ARRAY(SELECT jsonb_array_elements_text(NULLIF(a.analysis->'topics','null'::jsonb)))
		FROM entry_ai_analysis a JOIN entries e ON e.id=a.entry_id
		WHERE a.user_id=$1 AND a.entry_id=ANY($2)
	`, userID, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	articles := make(map[int64]airanking.EntryFacts, len(ids))
	for rows.Next() {
		var article airanking.EntryFacts
		if err := rows.Scan(&article.EntryID, &article.Title, pq.Array(&article.Analysis.Topics)); err != nil {
			return nil, err
		}
		articles[article.EntryID] = article
	}
	return articles, rows.Err()
}
