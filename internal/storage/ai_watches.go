// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"fmt"
	"time"

	"github.com/lib/pq"

	"miniflux.app/v2/internal/model"
)

// AIWatches returns the watches of the user, oldest first.
func (s *Storage) AIWatches(userID int64) ([]model.AIWatch, error) {
	rows, err := s.db.Query(`
		SELECT w.id, w.condition, w.enabled, w.push_enabled, w.created_at,
			(SELECT count(*) FROM entry_ai_watch_matches m WHERE m.watch_id=w.id)
		FROM ai_watches w WHERE w.user_id=$1 ORDER BY w.id
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: unable to load watches: %v", err)
	}
	defer rows.Close()
	var watches []model.AIWatch
	for rows.Next() {
		watch := model.AIWatch{UserID: userID}
		if err := rows.Scan(&watch.ID, &watch.Condition, &watch.Enabled, &watch.PushEnabled, &watch.CreatedAt, &watch.MatchCount); err != nil {
			return nil, err
		}
		watches = append(watches, watch)
	}
	return watches, rows.Err()
}

// CreateAIWatch stores a new watch.
func (s *Storage) CreateAIWatch(userID int64, condition string, pushEnabled bool) (int64, error) {
	var id int64
	err := s.db.QueryRow(`INSERT INTO ai_watches (user_id, condition, push_enabled) VALUES ($1, $2, $3) RETURNING id`, userID, condition, pushEnabled).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("store: unable to create watch: %v", err)
	}
	return id, nil
}

// UpdateAIWatchFlags changes whether a watch is checked and pushed.
func (s *Storage) UpdateAIWatchFlags(userID, watchID int64, enabled, pushEnabled bool) error {
	_, err := s.db.Exec(`UPDATE ai_watches SET enabled=$3, push_enabled=$4 WHERE user_id=$1 AND id=$2`, userID, watchID, enabled, pushEnabled)
	return err
}

// DeleteAIWatch removes a watch and its matches.
func (s *Storage) DeleteAIWatch(userID, watchID int64) error {
	_, err := s.db.Exec(`DELETE FROM ai_watches WHERE user_id=$1 AND id=$2`, userID, watchID)
	return err
}

// EntryAIWatchMatches returns the matches of entries, keyed by entry.
func (s *Storage) EntryAIWatchMatches(userID int64, entryIDs []int64) (map[int64][]model.AIWatchMatch, error) {
	result := map[int64][]model.AIWatchMatch{}
	if len(entryIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(`
		SELECT m.entry_id, m.watch_id, w.condition, m.reason, m.matched_at
		FROM entry_ai_watch_matches m JOIN ai_watches w ON w.id=m.watch_id
		WHERE m.user_id=$1 AND m.entry_id=ANY($2) ORDER BY m.watch_id
	`, userID, pq.Array(entryIDs))
	if err != nil {
		return nil, fmt.Errorf("store: unable to load watch matches: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var entryID int64
		var match model.AIWatchMatch
		var matchedAt time.Time
		if err := rows.Scan(&entryID, &match.WatchID, &match.Condition, &match.Reason, &matchedAt); err != nil {
			return nil, err
		}
		result[entryID] = append(result[entryID], match)
	}
	return result, rows.Err()
}
