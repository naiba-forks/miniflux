// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage // import "miniflux.app/v2/internal/storage"

import (
	"fmt"
	"time"
)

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
