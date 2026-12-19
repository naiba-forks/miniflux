// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"os"
	"testing"
	"time"
)

func TestRestoreEntryAISummaryMigration(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("PostgreSQL integration test requires TEST_DATABASE_URL")
	}
	db, err := NewConnectionPool(dsn, 1, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
		CREATE TEMP TABLE entries (id bigint PRIMARY KEY, user_id bigint, ai_summary text NOT NULL, ai_score smallint NOT NULL);
		CREATE TEMP TABLE entry_ai_analysis (entry_id bigint PRIMARY KEY, user_id bigint, analysis jsonb, rank_score real);
		INSERT INTO entries VALUES
			(1, 1, '', 0), (2, 1, 'Existing', 0), (3, 1, '', 8), (4, 1, 'Intact', 3),
			(5, 1, '', 0), (6, 1, '', 0), (7, 1, '', 0), (8, 1, '', 0), (9, 2, '', 0);
		INSERT INTO entry_ai_analysis VALUES
			(1, 1, '{"summary":"Restored"}', 0.5),
			(2, 1, '{"summary":"Other"}', 0),
			(3, 1, '{"summary":"Rescored"}', 0.2),
			(4, 1, '{"summary":"Other"}', 0.9),
			(5, 2, '{"summary":"Different user"}', 1),
			(6, 1, '{}', 0.3),
			(7, 1, '{"summary":[]}', 0.6),
			(9, 2, '{"summary":"Highest"}', 1);
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrations[147](tx); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		id      int
		summary string
		score   int
	}{
		{1, "Restored", 6}, {2, "Existing", 1}, {3, "Rescored", 8}, {4, "Intact", 3},
		{5, "", 0}, {6, "", 0}, {7, "", 0}, {8, "", 0}, {9, "Highest", 10},
	} {
		var summary string
		var score int
		if err := tx.QueryRow("SELECT ai_summary, ai_score FROM entries WHERE id=$1", want.id).Scan(&summary, &score); err != nil {
			t.Fatal(err)
		}
		if summary != want.summary || score != want.score {
			t.Errorf("entry %d: got %q/%d, want %q/%d", want.id, summary, score, want.summary, want.score)
		}
	}
}
