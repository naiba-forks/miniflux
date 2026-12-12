// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"testing"

	"miniflux.app/v2/internal/airanking"
)

func TestFoldReasonFeaturesKeepsTwoReasonsThatRaiseRejection(t *testing.T) {
	insight := &EntryAIInsight{Reasons: []airanking.Contribution{
		{Feature: "feed_rate", Value: -0.9},
		{Feature: "clickbait", Value: 0.7},
		{Feature: "promotional", Value: 0.4},
		{Feature: "topic_rate", Value: 0.2},
	}}
	got := insight.FoldReasonFeatures()
	if len(got) != 2 || got[0] != "clickbait" || got[1] != "promotional" {
		t.Fatalf("FoldReasonFeatures() = %q, want [clickbait promotional]", got)
	}
	if got := (&EntryAIInsight{Reasons: []airanking.Contribution{{Feature: "feed_rate", Value: -0.5}}}).FoldReasonFeatures(); len(got) != 0 {
		t.Fatalf("FoldReasonFeatures() without raising reasons = %q, want empty", got)
	}
}
