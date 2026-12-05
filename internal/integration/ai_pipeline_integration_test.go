// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/http/server/servertest"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/model"
)

func TestMain(m *testing.M) {
	servertest.Main(m, nil)
}

func TestAIPipelineEndToEnd(t *testing.T) {
	f := servertest.NewAIFixture(t)
	analyses := f.Analyses(t)

	if len(analyses) != 8 {
		t.Fatalf("expected 8 analyzed entries (all but the broken one), got %d", len(analyses))
	}
	mega, vps, frankfurt := f.ID("Mega sale on hosting plans"), f.ID("VPS Tokyo offer"), f.ID("Frankfurt server sale")
	if analyses[mega].Folded {
		t.Fatal("an entry matching a watch must never be folded, even when it looks like junk")
	}
	matches, err := f.Store.EntryAIWatchMatches(f.User.ID, []int64{mega, vps, frankfurt})
	if err != nil {
		t.Fatal(err)
	}
	if got := matches[vps]; len(got) != 1 || got[0].WatchID != f.WatchID || got[0].Reason != "A Japan VPS under 30 USD" || got[0].Condition != "Cheap hosting or VPS offers" {
		t.Fatalf("watch match not stored with its condition and reason: %+v", got)
	}
	if len(matches[frankfurt]) != 0 {
		t.Fatalf("a watch ID invented by the model must be dropped: %+v", matches[frankfurt])
	}
	if _, ok := analyses[f.ID("Broken article")]; ok {
		t.Fatal("an invalid model response must not produce an analysis")
	}
	failures, err := f.Store.EntryAIFailures(f.User.ID, []int64{f.ID("Broken article")})
	if err != nil || !strings.Contains(failures[f.ID("Broken article")], "unable to parse analysis") {
		t.Fatalf("the failure must be recorded with its cause, got %q (%v)", failures[f.ID("Broken article")], err)
	}

	junk := analyses[f.ID("Junk buy now")]
	if !junk.Folded || len(junk.FoldReasons) == 0 {
		t.Fatalf("junk must be folded with reasons, got folded=%v reasons=%v", junk.Folded, junk.FoldReasons)
	}
	if normal := analyses[f.ID("Normal one")]; normal.Folded || normal.Analysis.Summary != "Summary of Normal one" {
		t.Fatalf("normal article must stay visible with its summary: %+v", normal)
	}
	if len(analyses[f.ID("Normal one")].Embedding) != 0 {
		// Embeddings are not loaded by EntryAIAnalyses; the model name proves one was stored.
		t.Fatal("unexpected embedding payload")
	}
	if analyses[f.ID("Normal one")].EmbeddingModel != "fake-embedding" {
		t.Fatal("the embedding model must be stored with the vector")
	}

	first, copy := analyses[f.ID("Story A first")], analyses[f.ID("Story A copy")]
	if first.ClusterID == 0 || first.ClusterID != copy.ClusterID {
		t.Fatalf("near-identical stories must share a cluster: %d vs %d", first.ClusterID, copy.ClusterID)
	}
	if analyses[f.ID("Normal one")].ClusterID != 0 {
		t.Fatal("unrelated articles must not be clustered")
	}

	mainIDs, err := f.Store.NewEntryQueryBuilder(f.User.ID).WithStatuses(model.EntryStatusUnread).
		WithAIMainList(true).WithAIPinnedWatchesFirst().WithAIRankSorting().GetEntryIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(mainIDs) < 2 || !((mainIDs[0] == vps && mainIDs[1] == mega) || (mainIDs[0] == mega && mainIDs[1] == vps)) {
		t.Fatalf("entries matching a watch must be pinned first, got %v", mainIDs)
	}
	inMain := map[int64]bool{}
	for _, id := range mainIDs {
		inMain[id] = true
	}
	if inMain[f.ID("Junk buy now")] || inMain[f.ID("Broken article")] {
		t.Fatal("folded and unprocessed entries must not be in the AI main list")
	}
	if inMain[f.ID("Story A first")] == inMain[f.ID("Story A copy")] {
		t.Fatal("exactly one member of the cluster (its representative) must be listed")
	}

	// Category/feed pages keep unprocessed entries so nothing disappears.
	feedIDs, err := f.Store.NewEntryQueryBuilder(f.User.ID).WithStatuses(model.EntryStatusUnread).WithAIMainList(false).GetEntryIDs()
	if err != nil {
		t.Fatal(err)
	}
	foundBroken := false
	for _, id := range feedIDs {
		foundBroken = foundBroken || id == f.ID("Broken article")
	}
	if !foundBroken {
		t.Fatal("unprocessed entries must stay visible on category and feed pages")
	}

	messages := f.Gotify.All()
	if len(messages) != 1 || !strings.Contains(messages[0], "Cheap hosting or VPS offers") || !strings.Contains(messages[0], "VPS Tokyo offer") || !strings.Contains(messages[0], "Mega sale on hosting plans") {
		t.Fatalf("expected one batched push for both watch matches, got %q", messages)
	}
	deliveries, err := f.Store.RecentAIPushDeliveries(f.User.ID, 10)
	if err != nil || len(deliveries) != 2 || deliveries[0].Status != "sent" || deliveries[1].Status != "sent" {
		t.Fatalf("delivery must be recorded as sent: %+v (%v)", deliveries, err)
	}

	// A forced re-analysis must not push the same match again.
	userIntegrations, _ := f.Store.Integration(f.User.ID)
	integration.ForceBackfillAISummaries(f.Store, f.User.ID, userIntegrations, "en_US")
	if again := f.Gotify.All(); len(again) != 1 {
		t.Fatalf("a match must never be pushed twice, got %d messages", len(again))
	}

	health := integration.EvaluateAIHealth(f.Store, f.User.ID, time.Now())
	if !health.Configured || !health.Healthy {
		t.Fatalf("one failed entry below the retry limit must not mark AI unhealthy: %+v", health)
	}
}

func TestAIFeedbackTrainsTheModel(t *testing.T) {
	f := servertest.NewAIFixture(t)

	// Page marked read: Normal one was visible, the junk stayed folded and
	// collapsed, so only Normal one becomes a "seen" event.
	seen := &model.AISeenContext{Source: model.AISeenSourcePage, RequestID: "page-1", PageName: "ai-digest", FoldedEntryIDs: []int64{f.ID("Junk buy now")}}
	if err := integration.RecordAISeenEntries(f.Store, f.User.ID, seen, []int64{f.ID("Normal one")}); err != nil {
		t.Fatal(err)
	}
	if err := integration.RecordAISeenEntries(f.Store, f.User.ID, seen, []int64{f.ID("Normal one")}); err != nil {
		t.Fatal(err)
	}

	inserted, err := integration.RecordAIFeedback(f.Store, f.User.ID, []model.AIFeedbackRequest{
		{RequestID: "td-1", EntryID: f.ID("Normal two"), EventType: airanking.EventThumbDown, Reason: "not_interested", Context: map[string]any{"folded": false, "page": "ai-digest", "evil": "dropped"}},
	})
	if err != nil || len(inserted) != 1 {
		t.Fatalf("thumb-down not recorded: %v %v", inserted, err)
	}
	if inserted[0].Context["evil"] != nil {
		t.Fatal("unknown context keys must be dropped")
	}
	retry, err := integration.RecordAIFeedback(f.Store, f.User.ID, []model.AIFeedbackRequest{{RequestID: "td-1", EntryID: f.ID("Normal two"), EventType: airanking.EventThumbDown, Reason: "not_interested"}})
	if err != nil || len(retry) != 0 {
		t.Fatalf("a retried request must not be stored twice: %v %v", retry, err)
	}
	if _, err := integration.RecordAIFeedback(f.Store, f.User.ID, []model.AIFeedbackRequest{{RequestID: "bad", EntryID: f.ID("Normal two"), EventType: airanking.EventThumbDown, Reason: "not_worth"}}); err == nil {
		t.Fatal("unknown reasons are not valid for thumb-downs")
	}

	events, err := f.Store.AIFeedbackEvents(f.User.ID, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]int{}
	for _, event := range events {
		types[event.Type]++
		if event.EntryID == f.ID("Junk buy now") {
			t.Fatal("a folded entry that stayed collapsed must not become a seen event")
		}
	}
	if types[airanking.EventSeenMarkedRead] != 1 || types[airanking.EventThumbDown] != 1 {
		t.Fatalf("unexpected events %v", types)
	}

	// The online update runs in the background.
	deadline := time.Now().Add(10 * time.Second)
	var latest *model.AIRankingModelRow
	for time.Now().Before(deadline) {
		latest, err = f.Store.LatestAIRankingModel(f.User.ID)
		if err != nil {
			t.Fatal(err)
		}
		if latest != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if latest == nil {
		t.Fatal("feedback must create an online model version")
	}

	retrained, err := integration.RetrainAIRankingModel(f.Store, f.User.ID, time.Now())
	if err != nil || retrained == nil || retrained.Version <= latest.Model.Version {
		t.Fatalf("retraining must create a newer version: %+v %v", retrained, err)
	}

	report, err := integration.BuildAIWeeklyReport(f.Store, f.User.ID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.VisibleSeen != 2 || report.Metrics.VisibleRejected != 1 || report.Metrics.ThumbDownReasons["not_interested"] != 1 {
		t.Fatalf("unexpected weekly metrics %+v", report.Metrics)
	}
	if len(report.Feeds) != 1 || report.Feeds[0].Seen != 2 {
		t.Fatalf("unexpected feed report %+v", report.Feeds)
	}
}

func TestAIClusterSplitDetachesEntry(t *testing.T) {
	f := servertest.NewAIFixture(t)
	analyses := f.Analyses(t)
	clusterID := analyses[f.ID("Story A copy")].ClusterID
	if clusterID == 0 {
		t.Fatal("test setup: stories must be clustered")
	}
	if _, err := integration.RecordAIFeedback(f.Store, f.User.ID, []model.AIFeedbackRequest{{RequestID: "split-1", EntryID: f.ID("Story A copy"), EventType: airanking.EventClusterSplit}}); err != nil {
		t.Fatal(err)
	}
	analyses = f.Analyses(t)
	if analyses[f.ID("Story A copy")].ClusterID != 0 || analyses[f.ID("Story A first")].ClusterID != 0 {
		t.Fatal("a two-member cluster must dissolve after a split")
	}
	split, err := f.Store.SplitClusterIDs(f.User.ID, f.ID("Story A copy"))
	if err != nil || !split[clusterID] {
		t.Fatalf("the split must remember the cluster so reprocessing never rejoins it: %v %v", split, err)
	}
}

// A failed entry stays unread and is retried automatically after a while,
// so one network outage does not leave it stuck as "failed" forever.
func TestAIFailedEntriesAreRetriedLater(t *testing.T) {
	f := servertest.NewAIFixture(t)
	broken := f.ID("Broken article")
	for i := 0; i < 2; i++ {
		if _, err := f.Store.RecordEntryAISummaryFailure(f.User.ID, broken, fmt.Errorf("upstream timeout")); err != nil {
			t.Fatal(err)
		}
	}
	failed, err := f.Store.NewEntryQueryBuilder(f.User.ID).WithAIFailed().GetEntryIDs()
	if err != nil || len(failed) != 1 || failed[0] != broken {
		t.Fatalf("test setup: the entry must have reached the retry limit, got %v (%v)", failed, err)
	}

	if reset, err := f.Store.ResetStaleAIFailures(f.User.ID, time.Now().Add(-time.Hour)); err != nil || reset != 0 {
		t.Fatalf("a recent failure must not be retried yet: reset=%d err=%v", reset, err)
	}
	if reset, err := f.Store.ResetStaleAIFailures(f.User.ID, time.Now().Add(time.Minute)); err != nil || reset != 1 {
		t.Fatalf("an old failure must be reset for retry: reset=%d err=%v", reset, err)
	}
	pending, err := f.Store.NewEntryQueryBuilder(f.User.ID).WithStatuses(model.EntryStatusUnread).WithoutAISummary().GetEntryIDs()
	if err != nil || len(pending) != 1 || pending[0] != broken {
		t.Fatalf("the reset entry must be pending again, got %v (%v)", pending, err)
	}
	failures, _ := f.Store.EntryAIFailures(f.User.ID, []int64{broken})
	if failures[broken] == "" {
		t.Fatal("the last error is kept for diagnosis")
	}
}
