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
)

// AIDealCategories returns the latest version of every category of the
// user. Built-in categories are created on first use so they are versioned
// like user categories.
func (s *Storage) AIDealCategories(userID int64) ([]airanking.DealCategory, error) {
	if err := s.seedBuiltinDealCategories(userID); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`
		SELECT DISTINCT ON (category_key) definition, version, enabled
		FROM ai_deal_categories WHERE user_id=$1
		ORDER BY category_key, version DESC
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: unable to load deal categories: %v", err)
	}
	defer rows.Close()
	var categories []airanking.DealCategory
	for rows.Next() {
		var definition []byte
		var category airanking.DealCategory
		var version int
		var enabled bool
		if err := rows.Scan(&definition, &version, &enabled); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(definition, &category); err != nil {
			return nil, fmt.Errorf("store: invalid deal category definition: %v", err)
		}
		category.Version, category.Enabled = version, enabled
		categories = append(categories, category)
	}
	return categories, rows.Err()
}

func (s *Storage) seedBuiltinDealCategories(userID int64) error {
	for _, category := range airanking.BuiltinDealCategories() {
		definition, err := json.Marshal(category)
		if err != nil {
			return err
		}
		if _, err := s.db.Exec(`
			INSERT INTO ai_deal_categories (user_id, category_key, version, definition, enabled)
			SELECT $1, $2, $3, $4, true
			WHERE NOT EXISTS (SELECT 1 FROM ai_deal_categories WHERE user_id=$1 AND category_key=$2)
			ON CONFLICT DO NOTHING
		`, userID, category.Key, category.Version, definition); err != nil {
			return fmt.Errorf("store: unable to seed deal categories: %v", err)
		}
	}
	return nil
}

// SaveAIDealCategory stores a new version of a category (definitions are
// immutable; observations keep the version they were extracted with).
func (s *Storage) SaveAIDealCategory(userID int64, category *airanking.DealCategory) (int, error) {
	if err := category.Validate(); err != nil {
		return 0, err
	}
	var version int
	err := s.db.QueryRow(`SELECT COALESCE(max(version), 0) + 1 FROM ai_deal_categories WHERE user_id=$1 AND category_key=$2`, userID, category.Key).Scan(&version)
	if err != nil {
		return 0, err
	}
	category.Version = version
	definition, err := json.Marshal(category)
	if err != nil {
		return 0, err
	}
	if _, err := s.db.Exec(`INSERT INTO ai_deal_categories (user_id, category_key, version, definition, enabled) VALUES ($1,$2,$3,$4,$5)`,
		userID, category.Key, version, definition, category.Enabled); err != nil {
		return 0, fmt.Errorf("store: unable to save deal category: %v", err)
	}
	return version, nil
}

// SetAIDealCategoryEnabled toggles the latest version of a category.
func (s *Storage) SetAIDealCategoryEnabled(userID int64, key string, enabled bool) error {
	_, err := s.db.Exec(`
		UPDATE ai_deal_categories SET enabled=$3
		WHERE user_id=$1 AND category_key=$2 AND version=(SELECT max(version) FROM ai_deal_categories WHERE user_id=$1 AND category_key=$2)
	`, userID, key, enabled)
	return err
}

// AIDealWatches returns all watches of the user.
func (s *Storage) AIDealWatches(userID int64) ([]airanking.DealWatch, error) {
	rows, err := s.db.Query(`SELECT id, description, category_key, conditions, enabled FROM ai_deal_watches WHERE user_id=$1 ORDER BY id`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: unable to load deal watches: %v", err)
	}
	defer rows.Close()
	var watches []airanking.DealWatch
	for rows.Next() {
		var watch airanking.DealWatch
		var conditions []byte
		if err := rows.Scan(&watch.ID, &watch.Description, &watch.CategoryKey, &conditions, &watch.Enabled); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(conditions, &watch.Conditions); err != nil {
			return nil, fmt.Errorf("store: invalid watch conditions: %v", err)
		}
		watches = append(watches, watch)
	}
	return watches, rows.Err()
}

// CreateAIDealWatch stores a confirmed watch.
func (s *Storage) CreateAIDealWatch(userID int64, watch *airanking.DealWatch) error {
	conditions, err := json.Marshal(watch.Conditions)
	if err != nil {
		return err
	}
	return s.db.QueryRow(`INSERT INTO ai_deal_watches (user_id, description, category_key, conditions, enabled) VALUES ($1,$2,$3,$4,$5) RETURNING id`,
		userID, watch.Description, watch.CategoryKey, conditions, watch.Enabled).Scan(&watch.ID)
}

// SetAIDealWatchEnabled toggles a watch.
func (s *Storage) SetAIDealWatchEnabled(userID, watchID int64, enabled bool) error {
	_, err := s.db.Exec(`UPDATE ai_deal_watches SET enabled=$3 WHERE user_id=$1 AND id=$2`, userID, watchID, enabled)
	return err
}

// DeleteAIDealWatch removes a watch.
func (s *Storage) DeleteAIDealWatch(userID, watchID int64) error {
	_, err := s.db.Exec(`DELETE FROM ai_deal_watches WHERE user_id=$1 AND id=$2`, userID, watchID)
	return err
}

// AIDealHistory returns comparable prices (in currency) of the group over
// the window, excluding the given entry and duplicate posts of the same
// offer, which would otherwise count one price several times.
func (s *Storage) AIDealHistory(userID int64, categoryKey, groupKey, currency string, since time.Time, excludeEntryID int64, excludeDealKey string) ([]float64, error) {
	rows, err := s.db.Query(`
		SELECT DISTINCT ON (deal_key) comparable_price
		FROM ai_deal_observations
		WHERE user_id=$1 AND category_key=$2 AND group_key=$3 AND comparable_currency=$4 AND observed_at >= $5
		  AND entry_id <> $6 AND deal_key <> $7 AND comparable_price IS NOT NULL
		ORDER BY deal_key, observed_at DESC
	`, userID, categoryKey, groupKey, currency, since, excludeEntryID, excludeDealKey)
	if err != nil {
		return nil, fmt.Errorf("store: unable to load deal history: %v", err)
	}
	defer rows.Close()
	var prices []float64
	for rows.Next() {
		var price float64
		if err := rows.Scan(&price); err != nil {
			return nil, err
		}
		prices = append(prices, price)
	}
	return prices, rows.Err()
}

// AIDealRow is a stored deal observation joined for display.
type AIDealRow struct {
	EntryID            int64
	CategoryKey        string
	Fields             map[string]any
	GroupKey           string
	DealKey            string
	Price              *float64
	Currency           string
	ComparablePrice    *float64
	ComparableCurrency string
	FXDate             *time.Time
	ExpiresAt          *time.Time
	MatchedWatchIDs    []int64
	ObservedAt         time.Time
	DuplicateCount     int
}

// AIDealRows loads observations for entries.
func (s *Storage) AIDealRows(userID int64, entryIDs []int64) (map[int64]*AIDealRow, error) {
	result := make(map[int64]*AIDealRow)
	if len(entryIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(`
		SELECT d.entry_id, d.category_key, d.fields, d.group_key, d.deal_key, d.price, d.currency, d.comparable_price,
			d.comparable_currency, d.fx_date, d.expires_at, d.matched_watch_ids, d.observed_at,
			(SELECT count(*) FROM ai_deal_observations o WHERE o.user_id=d.user_id AND o.deal_key=d.deal_key AND o.entry_id <> d.entry_id)
		FROM ai_deal_observations d WHERE d.user_id=$1 AND d.entry_id=ANY($2)
	`, userID, pq.Array(entryIDs))
	if err != nil {
		return nil, fmt.Errorf("store: unable to load deals: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		row := &AIDealRow{}
		var fields []byte
		var comparable, price sql.NullFloat64
		var fxDate, expiresAt sql.NullTime
		var watchIDs pq.Int64Array
		if err := rows.Scan(&row.EntryID, &row.CategoryKey, &fields, &row.GroupKey, &row.DealKey, &price, &row.Currency,
			&comparable, &row.ComparableCurrency, &fxDate, &expiresAt, &watchIDs, &row.ObservedAt, &row.DuplicateCount); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(fields, &row.Fields)
		if comparable.Valid {
			row.ComparablePrice = &comparable.Float64
		}
		if price.Valid {
			row.Price = &price.Float64
		}
		if fxDate.Valid {
			row.FXDate = &fxDate.Time
		}
		if expiresAt.Valid {
			row.ExpiresAt = &expiresAt.Time
		}
		row.MatchedWatchIDs = watchIDs
		result[row.EntryID] = row
	}
	return result, rows.Err()
}

// SaveAIFXRates stores rates of one date (EUR based).
func (s *Storage) SaveAIFXRates(rates *airanking.FXRates, source string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for currency, rate := range rates.PerEUR {
		if _, err := tx.Exec(`
			INSERT INTO ai_fx_rates (rate_date, base, quote, rate, source, fetched_at) VALUES ($1, 'EUR', $2, $3, $4, now())
			ON CONFLICT (rate_date, base, quote) DO UPDATE SET rate=EXCLUDED.rate, source=EXCLUDED.source, fetched_at=now()
		`, rates.Date, currency, rate, source); err != nil {
			return fmt.Errorf("store: unable to save FX rate: %v", err)
		}
	}
	return tx.Commit()
}

// LatestAIFXRates returns the most recent stored rates, or nil.
func (s *Storage) LatestAIFXRates() (*airanking.FXRates, *time.Time, error) {
	var date time.Time
	var fetchedAt time.Time
	err := s.db.QueryRow(`SELECT rate_date, max(fetched_at) FROM ai_fx_rates WHERE base='EUR' GROUP BY rate_date ORDER BY rate_date DESC LIMIT 1`).Scan(&date, &fetchedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("store: unable to load FX date: %v", err)
	}
	rows, err := s.db.Query(`SELECT quote, rate FROM ai_fx_rates WHERE base='EUR' AND rate_date=$1`, date)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	rates := &airanking.FXRates{Date: date, PerEUR: map[string]float64{}}
	for rows.Next() {
		var quote string
		var rate float64
		if err := rows.Scan(&quote, &rate); err != nil {
			return nil, nil, err
		}
		rates.PerEUR[quote] = rate
	}
	return rates, &fetchedAt, rows.Err()
}

// ClaimAIPushDelivery records a delivery before sending. It returns false
// when the target was already handled for this channel, so a notification
// is never sent twice. status is "claimed" (about to send) or "deferred"
// (quiet hours). Definitely failed deliveries can be reclaimed up to
// maxAttempts and deferred ones once; uncertain ones never are.
func (s *Storage) ClaimAIPushDelivery(userID int64, targetType string, targetID int64, channel, trigger, title string, maxAttempts int, status string) (bool, error) {
	attempts := 0
	if status == "claimed" {
		attempts = 1
	}
	result, err := s.db.Exec(`
		INSERT INTO ai_push_deliveries (user_id, target_type, target_id, channel, trigger, status, attempts, title)
		VALUES ($1,$2,$3,$4,$5,$8,$9,$6)
		ON CONFLICT (user_id, target_type, target_id, channel) DO UPDATE
			SET status=$8, attempts=ai_push_deliveries.attempts+$9, updated_at=now()
			WHERE (ai_push_deliveries.status='failed' AND ai_push_deliveries.attempts < $7)
			   OR (ai_push_deliveries.status='deferred' AND $8='claimed')
	`, userID, targetType, targetID, channel, trigger, title, maxAttempts, status, attempts)
	if err != nil {
		return false, fmt.Errorf("store: unable to claim push delivery: %v", err)
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

// FinishAIPushDelivery records the outcome of a claimed delivery.
func (s *Storage) FinishAIPushDelivery(userID int64, targetType string, targetID int64, channel, status, lastError string) error {
	_, err := s.db.Exec(`
		UPDATE ai_push_deliveries SET status=$5, last_error=$6, updated_at=now()
		WHERE user_id=$1 AND target_type=$2 AND target_id=$3 AND channel=$4
	`, userID, targetType, targetID, channel, status, lastError)
	return err
}

// CountAIPushDeliveriesSince counts delivered or pending pushes since t,
// used for the daily limit.
func (s *Storage) CountAIPushDeliveriesSince(userID int64, since time.Time) (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT count(DISTINCT (target_type, target_id)) FROM ai_push_deliveries WHERE user_id=$1 AND created_at >= $2 AND status IN ('claimed', 'sent', 'uncertain', 'deferred')`, userID, since).Scan(&count)
	return count, err
}

// AIPushDelivery is one row of ai_push_deliveries.
type AIPushDelivery struct {
	TargetType string
	TargetID   int64
	Channel    string
	Trigger    string
	Status     string
	Attempts   int
	LastError  string
	Title      string
	UpdatedAt  time.Time
}

// RecentAIPushDeliveries returns the latest deliveries.
func (s *Storage) RecentAIPushDeliveries(userID int64, limit int) ([]AIPushDelivery, error) {
	rows, err := s.db.Query(`
		SELECT target_type, target_id, channel, trigger, status, attempts, last_error, title, updated_at
		FROM ai_push_deliveries WHERE user_id=$1 ORDER BY updated_at DESC LIMIT $2
	`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deliveries []AIPushDelivery
	for rows.Next() {
		var delivery AIPushDelivery
		if err := rows.Scan(&delivery.TargetType, &delivery.TargetID, &delivery.Channel, &delivery.Trigger, &delivery.Status,
			&delivery.Attempts, &delivery.LastError, &delivery.Title, &delivery.UpdatedAt); err != nil {
			return nil, err
		}
		deliveries = append(deliveries, delivery)
	}
	return deliveries, rows.Err()
}

// RetryableAIPushDeliveries returns deferred deliveries and definitely
// failed ones that may be retried.
func (s *Storage) RetryableAIPushDeliveries(userID int64, maxAttempts int) ([]AIPushDelivery, error) {
	rows, err := s.db.Query(`
		SELECT target_type, target_id, channel, trigger, status, attempts, last_error, title, updated_at
		FROM ai_push_deliveries
		WHERE user_id=$1 AND (status='deferred' OR (status='failed' AND attempts < $2))
		ORDER BY updated_at LIMIT 50
	`, userID, maxAttempts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deliveries []AIPushDelivery
	for rows.Next() {
		var delivery AIPushDelivery
		if err := rows.Scan(&delivery.TargetType, &delivery.TargetID, &delivery.Channel, &delivery.Trigger, &delivery.Status,
			&delivery.Attempts, &delivery.LastError, &delivery.Title, &delivery.UpdatedAt); err != nil {
			return nil, err
		}
		deliveries = append(deliveries, delivery)
	}
	return deliveries, rows.Err()
}

// AIEntriesForAutoRead returns unread folded entries older than the cutoff.
func (s *Storage) AIEntriesForAutoRead(userID int64, before time.Time) ([]int64, error) {
	rows, err := s.db.Query(`
		SELECT a.entry_id FROM entry_ai_analysis a JOIN entries e ON e.id=a.entry_id
		WHERE a.user_id=$1 AND a.folded AND e.status='unread' AND a.analyzed_at < $2
		  AND NOT EXISTS (SELECT 1 FROM ai_deal_observations d WHERE d.entry_id=a.entry_id)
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
