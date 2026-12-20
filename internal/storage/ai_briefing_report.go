// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"database/sql"
	"errors"
	"time"
)

const BriefingRequestLimit = 6

var (
	ErrBriefingBusy  = errors.New("generation in progress")
	ErrBriefingLimit = errors.New("briefing budget exhausted")
)

func (s *Storage) BriefingRequestCount(userID int64) (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT count(*) FROM ai_briefing_generations WHERE user_id=$1 AND started_at>now()-interval '24 hours'`, userID).Scan(&count)
	return count, err
}

// Reserve actual outbound attempts, including failures and model fallback.
// The 90-second lease outlives the 30-second provider timeout.
func (s *Storage) ReserveBriefingGeneration(userID int64, key, model string) (int64, []byte, error) {
	tx, err := s.lockBriefing(userID)
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	var id int64
	var result []byte
	err = tx.QueryRow(`SELECT id,result FROM ai_briefing_generations WHERE user_id=$1 AND cache_key=$2
        AND ((result IS NOT NULL AND started_at>now()-interval '7 days')
        OR (finished_at IS NULL AND started_at>now()-interval '90 seconds'))
        ORDER BY started_at DESC LIMIT 1`, userID, key).Scan(&id, &result)
	if err == nil {
		if len(result) == 0 {
			return 0, nil, ErrBriefingBusy
		}
		if _, err := tx.Exec("UPDATE ai_briefing_generations SET hits=hits+1 WHERE id=$1", id); err != nil {
			return 0, nil, err
		}
		return 0, result, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, nil, err
	}
	err = tx.QueryRow(`INSERT INTO ai_briefing_generations(user_id,cache_key,model)
        SELECT $1::bigint,$2,$3 WHERE (SELECT count(*) FROM ai_briefing_generations
            WHERE user_id=$1 AND started_at>now()-interval '24 hours')<$4 RETURNING id`, userID, key, model, BriefingRequestLimit).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, ErrBriefingLimit
	}
	if err != nil {
		return 0, nil, err
	}
	return id, nil, tx.Commit()
}

func (s *Storage) FinishBriefingGeneration(userID, id int64, result []byte, tokens int) error {
	_, err := s.db.Exec(`UPDATE ai_briefing_generations SET result=$3,tokens=$4,finished_at=clock_timestamp()
        WHERE user_id=$1 AND id=$2 AND finished_at IS NULL`, userID, id, result, tokens)
	return err
}

type BriefingReport struct {
	UndoID                                                                        int64
	Last                                                                          time.Time
	Completed, AverageSeconds, Requests, Failures, CacheHits, Tokens, Used, Limit int
	Samples, SelectedOpens, BaselineOpens, Overlap                                int
	Folded, Corrections, Picks, PickOpens                                         int
}

// Compare both shortlists over the same 24-hour window. Start one shadow
// snapshot on the first visit to the original digest. Exclude partial days
// and avoid comparing observations collected on the new reader itself.
func (s *Storage) BriefingReport(userID int64) (BriefingReport, error) {
	report := BriefingReport{Limit: BriefingRequestLimit}
	var last sql.NullTime
	err := s.db.QueryRow(`SELECT count(*),max(completed_at),
        COALESCE((array_agg(id ORDER BY completed_at DESC) FILTER (WHERE completed_at>now()-interval '24 hours'))[1],0),
        COALESCE(round(avg(extract(epoch FROM completed_at-started_at)) FILTER
            (WHERE completed_at-started_at BETWEEN interval '1 second' AND interval '30 minutes')),0)
        FROM ai_briefing_rounds WHERE user_id=$1 AND completed_at>now()-interval '14 days' AND undone_at IS NULL`, userID).
		Scan(&report.Completed, &last, &report.UndoID, &report.AverageSeconds)
	if err != nil {
		return report, err
	}
	report.Last = last.Time
	err = s.db.QueryRow(`SELECT count(*),count(*) FILTER (WHERE EXISTS (
		SELECT 1 FROM ai_feedback_events f WHERE f.user_id=r.user_id AND f.entry_id=x.article
		AND f.event_type='opened' AND f.context->>'page'='briefing'
		AND f.created_at BETWEEN r.started_at AND r.completed_at))
		FROM ai_briefing_rounds r CROSS JOIN LATERAL unnest(r.selected_ids) x(article)
		WHERE r.user_id=$1 AND NOT r.shadow AND r.undone_at IS NULL AND r.completed_at>now()-interval '14 days'`, userID).
		Scan(&report.Picks, &report.PickOpens)
	if err != nil {
		return report, err
	}
	err = s.db.QueryRow(`SELECT count(*),count(*) FILTER (WHERE finished_at IS NOT NULL AND result IS NULL),
        COALESCE(sum(hits),0),COALESCE(sum(tokens),0),count(*) FILTER(WHERE started_at>now()-interval '24 hours')
        FROM ai_briefing_generations WHERE user_id=$1 AND started_at>now()-interval '14 days'`, userID).
		Scan(&report.Requests, &report.Failures, &report.CacheHits, &report.Tokens, &report.Used)
	if err != nil {
		return report, err
	}
	err = s.db.QueryRow(`WITH comparisons AS (
        SELECT r.id, x.article, x.article=ANY(r.selected_ids) AS chosen, x.article=ANY(r.baseline_ids) AS baseline,
            EXISTS(SELECT 1 FROM ai_feedback_events f WHERE f.user_id=r.user_id AND f.entry_id=x.article
            AND f.event_type='opened' AND f.context->>'page'='ai-digest' AND f.created_at>=r.started_at
            AND f.created_at<r.started_at+interval '24 hours') AS opened
        FROM ai_briefing_rounds r CROSS JOIN LATERAL (SELECT DISTINCT unnest(r.selected_ids||r.baseline_ids) AS article) x
        WHERE r.user_id=$1 AND r.shadow AND r.started_at BETWEEN now()-interval '14 days' AND now()-interval '24 hours'
    ) SELECT count(*) FILTER(WHERE chosen), count(*) FILTER(WHERE chosen AND opened),
        count(*) FILTER(WHERE baseline AND opened), count(*) FILTER(WHERE baseline AND chosen) FROM comparisons`, userID).
		Scan(&report.Samples, &report.SelectedOpens, &report.BaselineOpens, &report.Overlap)
	if err != nil {
		return report, err
	}
	err = s.db.QueryRow(`SELECT count(*) FILTER(WHERE a.folded),
        count(*) FILTER(WHERE EXISTS(SELECT 1 FROM ai_feedback_events f WHERE f.user_id=a.user_id AND f.entry_id=a.entry_id
            AND f.event_type='unfold_correction' AND f.created_at>=a.analyzed_at))
        FROM entry_ai_analysis a WHERE a.user_id=$1 AND a.analyzed_at>now()-interval '14 days'`, userID).
		Scan(&report.Folded, &report.Corrections)
	return report, err
}
