// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"testing"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/model"
)

func TestLearnedProfileExcludesManualAndExpiredPreferences(t *testing.T) {
	now := time.Now()
	settings := model.DefaultAISettings(1)
	settings.InterestProfile = "- Go"
	settings.InterestProfileGeneratedAt = &now
	settings.LearnedInterestProfile = learnedProfileLines(settings.InterestProfile, []string{"- Go", "- Books", "- Books"})
	if activeLearnedProfile(settings, now) != "- Books" || activeLearnedProfile(settings, now.Add(30*24*time.Hour)) != "" || settings.InterestProfile != "- Go" {
		t.Fatalf("profile separation failed: %+v", settings)
	}
}

func TestProfileRequiresFreshExplicitFeedback(t *testing.T) {
	last := time.Now()
	now := last.Add(time.Hour)
	events := []airanking.FeedbackEvent{{EntryID: 1, Type: airanking.EventThumbDown, CreatedAt: last}, {EntryID: 2, Type: airanking.EventOpened, CreatedAt: now}, {EntryID: 3, Type: airanking.EventSeenMarkedRead, CreatedAt: now}, {EntryID: 4, Type: airanking.EventStarred, CreatedAt: now}, {EntryID: 5, Type: airanking.EventThumbDown, Reason: airanking.ReasonDuplicate, CreatedAt: now}}
	if len(explicitProfileLabels(events, &last, 2)) != 0 {
		t.Fatal("only one fresh explicit vote")
	}
	events = append(events, airanking.FeedbackEvent{EntryID: 6, Type: airanking.EventThumbUp, CreatedAt: now})
	got := explicitProfileLabels(events, &last, 2)
	if len(got) != 3 || got[0].EntryID != 1 || got[1].EntryID != 4 || got[2].EntryID != 6 {
		t.Fatalf("unexpected profile labels: %+v", got)
	}
}
