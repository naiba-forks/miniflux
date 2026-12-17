// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"os"
	"testing"
	"time"
)

func TestSeparateLearnedProfileMigration(t *testing.T) {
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
	// Temporary tables shadow any real tables and rollback removes the schema changes.
	_, err = tx.Exec(`CREATE TEMP TABLE ai_settings(user_id bigint,interest_profile text,interest_profile_added text,interest_profile_edited boolean,interest_profile_generated_at timestamptz);
 CREATE TEMP TABLE entry_ai_analysis(user_id bigint);
 INSERT INTO ai_settings VALUES (1,'automatic','',false,now()),(2,E'手写\n- 自动','- 自动',true,now()),(3,'edited','ambiguous',true,now()),(4,'manual','',true,NULL),(5,'','',false,NULL);`)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrations[146](tx); err != nil {
		t.Fatal(err)
	}
	for i, want := range [][2]string{{"", "automatic"}, {"手写", "- 自动"}, {"edited", ""}, {"manual", ""}, {"", ""}} {
		var got [2]string
		if err := tx.QueryRow(`SELECT interest_profile,learned_interest_profile FROM ai_settings WHERE user_id=$1`, i+1).Scan(&got[0], &got[1]); err != nil || got != want {
			t.Errorf("row %d: got %q want %q, err=%v", i+1, got, want, err)
		}
	}
}
