// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"os"
	"testing"
	"time"
)

func TestMigrateAIModelPriorities(t *testing.T) {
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
	_, err = tx.Exec(`CREATE TEMP TABLE integrations(user_id bigint PRIMARY KEY, ai_model text NOT NULL DEFAULT '');
 INSERT INTO integrations VALUES(1, E' wb/main, ,wb-ai/fallback , wb/main, \tlast\n'),(2, ''),(3,',,  '),(4,'single');`)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrations[149](tx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO integrations(user_id) VALUES(5)"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]string{1: `[{"name":"wb/main"},{"name":"wb-ai/fallback"},{"name":"last"}]`, 2: "[]", 3: "[]", 4: `[{"name":"single"}]`, 5: "[]"} {
		var matches bool
		if err := tx.QueryRow("SELECT ai_models = $1::jsonb FROM integrations WHERE user_id=$2", want, id).Scan(&matches); err != nil || !matches {
			t.Errorf("user %d: expected %s, err=%v", id, want, err)
		}
	}
}
