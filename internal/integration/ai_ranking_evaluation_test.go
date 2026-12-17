// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"testing"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

func TestReplayCutsOffEventsAndAnalysesBeforeResolvingVotes(t *testing.T) {
	day := startOfUserDay(time.Now(), "Asia/Shanghai")
	hour := time.Hour
	rows := map[int64]*storage.AIEntryTrainingRow{1: {EntryID: 1, AnalyzedAt: day.Add(hour)}, 2: {EntryID: 2, AnalyzedAt: day.Add(25 * hour)}, 3: {EntryID: 3, AnalyzedAt: day.Add(26 * hour)}, 4: {EntryID: 4, AnalyzedAt: day.Add(49 * hour)}}
	events := []airanking.FeedbackEvent{{EntryID: 1, Type: airanking.EventThumbDown, CreatedAt: day.Add(2 * hour)}, {EntryID: 1, Type: airanking.EventThumbDownRevoked, CreatedAt: day.Add(27 * hour)}, {EntryID: 3, Type: airanking.EventThumbUp, CreatedAt: day.Add(3 * hour)}, {EntryID: 3, Type: airanking.EventThumbUpRevoked, CreatedAt: day.Add(28 * hour)}}
	report, err := replayRanking(model.DefaultAISettings(1), rows, events, day, day.Add(72*hour), false)
	if err != nil || report.DaysFitted != 1 || report.SkippedColdStart != 2 || report.Replay.Scored != 1 || report.Replay.Unknown != 1 {
		t.Fatalf("bad time cutoff: %+v %v", report, err)
	}
}

func TestReplayExcludesFeedbackPredatingStoredAnalysis(t *testing.T) {
	day := startOfUserDay(time.Now(), "Asia/Shanghai")
	rows := map[int64]*storage.AIEntryTrainingRow{
		1: {EntryID: 1, AnalyzedAt: day.Add(2 * time.Hour)},
		2: {EntryID: 2, AnalyzedAt: day.Add(25 * time.Hour)},
	}
	events := []airanking.FeedbackEvent{{EntryID: 1, Type: airanking.EventThumbDown, CreatedAt: day.Add(time.Hour)}}
	report, err := replayRanking(model.DefaultAISettings(1), rows, events, day, day.Add(48*time.Hour), false)
	if err != nil || report.DaysFitted != 0 || report.SkippedColdStart != 2 || report.Replay.Scored != 0 {
		t.Fatalf("refreshed analysis leaked into training: %+v %v", report, err)
	}
}
