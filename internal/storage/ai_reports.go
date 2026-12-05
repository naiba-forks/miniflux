// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"fmt"
	"time"

	"github.com/lib/pq"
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
