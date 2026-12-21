// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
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

func TestFeedRefreshPreservesAIResults(t *testing.T) {
	f := servertest.NewAIFixture(t)
	id := f.ID("Normal one")
	loadEntry := func() *model.Entry {
		t.Helper()
		entry, err := f.Store.NewEntryQueryBuilder(f.User.ID).WithEntryIDs(id).GetEntry()
		if err != nil || entry == nil {
			t.Fatalf("load analyzed entry: %v", err)
		}
		return entry
	}
	before := loadEntry()
	if before.AISummary != "Summary of Normal one" || before.AIScore == 0 || before.AISummarizedAt == nil {
		t.Fatalf("missing initial AI result: %q, %d, %v", before.AISummary, before.AIScore, before.AISummarizedAt)
	}

	// The feed parser has no access to the result saved by the AI worker.
	parsed := model.NewEntry()
	parsed.Hash, parsed.URL = before.Hash, before.URL
	parsed.Title, parsed.Content, parsed.Language = "Updated release notes", "Corrected benchmarks", "en"
	refresh := func() {
		t.Helper()
		added, err := f.Store.RefreshFeedEntries(f.User.ID, f.FeedID, model.Entries{parsed}, true)
		if err != nil || len(added) != 0 || parsed.ID != id {
			t.Errorf("refresh entry: added=%d, id=%d, err=%v", len(added), parsed.ID, err)
		}
	}
	checkResult := func(score int) {
		t.Helper()
		got := loadEntry()
		if got.Title != parsed.Title || got.Content != parsed.Content || got.Language != parsed.Language {
			t.Errorf("feed changes were lost: %q, %q, %q", got.Title, got.Content, got.Language)
		}
		if got.AISummary != before.AISummary || got.AIScore != score || got.AISummarizedAt == nil || !got.AISummarizedAt.Equal(*before.AISummarizedAt) {
			t.Errorf("AI result after refresh: got %q, %d, %v, want %q, %d, %v",
				got.AISummary, got.AIScore, got.AISummarizedAt, before.AISummary, score, before.AISummarizedAt)
		}
	}
	refresh()
	checkResult(before.AIScore)

	// A stale feed snapshot must not win a race with a new ranking decision.
	parsed.AISummary, parsed.AIScore = "Stale summary", 1
	decision := airanking.Decision{RankScore: 1}
	rescored := make(chan error, 1)
	go func() {
		rescored <- f.Store.UpdateEntryAIDecisions(f.User.ID, 1, map[int64]airanking.Decision{id: decision})
	}()
	refresh()
	if err := <-rescored; err != nil {
		t.Fatal(err)
	}
	checkResult(decision.DisplayScore())
	result := f.Analyses(t)[id]
	if result == nil || result.RankScore != decision.RankScore || result.Analysis.Summary != before.AISummary || !result.AnalyzedAt.Equal(*before.AISummarizedAt) {
		t.Fatalf("structured analysis inconsistent with the refreshed entry: %+v", result)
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
	if latest == nil || latest.TrainingEvents != 1 {
		t.Fatal("only the explicit vote should train the model")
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

func TestRankingResetsAfterLastLabelRemoved(t *testing.T) {
	f := servertest.NewAIFixture(t)
	id := f.ID("Normal one")
	for i, reason := range []string{"", airanking.ReasonDuplicate} {
		inserted, err := f.Store.InsertAIFeedbackEvents(f.User.ID, []model.AIFeedbackEvent{{EntryID: id, RequestID: fmt.Sprintf("feedback-%d", i), Type: airanking.EventThumbDown, Reason: reason}})
		if err != nil || len(inserted) != 1 {
			t.Fatal(err)
		}
		m, err := integration.RetrainAIRankingModel(f.Store, f.User.ID, time.Now())
		if err != nil || m == nil {
			t.Fatalf("expected persisted model for reason %q: %v", reason, err)
		}
		if (m.Precision[0] == airanking.NewColdStartModel().Precision[0]) != (i == 1) {
			t.Fatalf("wrong precision %v", m.Precision[0])
		}
	}
}

func TestAIOnlineFeedbackReplacesPreviousObservation(t *testing.T) {
	f := servertest.NewAIFixture(t)
	userID := f.User.ID
	id := f.ID("Normal one")
	record := func(key, kind, reason string) {
		t.Helper()
		events, err := integration.RecordAIFeedback(f.Store, userID, []model.AIFeedbackRequest{{RequestID: key, EntryID: id, EventType: kind, Reason: reason}})
		if err != nil || len(events) != 1 {
			t.Fatalf("feedback %s: %v, %v", key, events, err)
		}
	}
	version := func(want int64) *model.AIRankingModelRow {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			row, err := f.Store.LatestAIRankingModel(userID)
			if err != nil {
				t.Fatal(err)
			}
			if row != nil && row.Model.Version >= want {
				if row.Model.Version != want {
					t.Fatalf("version %d, want %d", row.Model.Version, want)
				}
				return row
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("missing version %d", want)
		return nil
	}
	record("reject", airanking.EventThumbDown, "")
	first := version(1)
	if first.Model.PreAnalysis == nil || first.TrainingEvents != 1 || first.Metrics["kind"] != "online" {
		t.Fatalf("first model: %+v", first)
	}
	record("reason", airanking.EventThumbDown, airanking.ReasonLowQuality)
	corrected := version(2)
	prior := airanking.NewColdStartModel()
	if corrected.TrainingEvents != 1 || corrected.Model.Precision[0] > prior.Precision[0]+.25 || corrected.Model.Precision[0] <= prior.Precision[0] {
		t.Fatal("reason was counted more than once")
	}
	record("read", airanking.EventSeenMarkedRead, "")
	// Wait through a full coalescing window. A read under a thumb is inert.
	time.Sleep(700 * time.Millisecond)
	version(2)
	record("reverse", airanking.EventThumbUp, "")
	record("withdraw", airanking.EventThumbUpRevoked, "")
	fallback := version(3)
	if fallback.TrainingEvents != 0 || fallback.Model.PreAnalysis != nil || !slices.Equal(fallback.Model.Mean, prior.Mean) || !slices.Equal(fallback.Model.Precision, prior.Precision) {
		t.Fatalf("unattributed read survived withdrawal: %+v", fallback)
	}
	record("star", airanking.EventStarred, "")
	version(4)
	record("unstar", airanking.EventUnstarred, "")
	restored := version(5)
	if restored.TrainingEvents != 0 || !slices.Equal(restored.Model.Mean, prior.Mean) || !slices.Equal(restored.Model.Precision, prior.Precision) {
		t.Fatal("unstar did not restore the prior")
	}
	// A previous-day due time falls before the just-created online model.
	loc, err := time.LoadLocation(f.User.Timezone)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(loc)
	due := time.Date(now.Year(), now.Month(), now.Day()-1, 4, 0, 0, 0, loc)
	if err := integration.RetrainAIRankingModelIfDue(f.Store, userID, due); err != nil {
		t.Fatal(err)
	}
	if got := version(6); got.Metrics["kind"] != "nightly" || got.Metrics["last_nightly"] != due.Format(time.DateOnly) {
		t.Fatal("online model suppressed nightly fitting")
	}
	record("replace", airanking.EventThumbUp, "")
	version(7)
	if err := integration.RetrainAIRankingModelIfDue(f.Store, userID, due.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	version(7)
}

func TestAIPreAnalysisIsPairedAndProtectsWatches(t *testing.T) {
	f := servertest.NewAIFixture(t)
	userID := f.User.ID
	if _, err := f.Store.InsertAIFeedbackEvents(userID, []model.AIFeedbackEvent{{EntryID: f.ID("Normal one"), Type: airanking.EventThumbDown, RequestID: "train"}}); err != nil {
		t.Fatal(err)
	}
	trained, err := integration.RetrainAIRankingModel(f.Store, userID, time.Now())
	if err != nil || trained == nil || trained.PreAnalysis == nil {
		t.Fatal("no paired model", err)
	}
	entry := model.NewEntry()
	entry.Title = "Mega sale new watch match"
	entry.Content = "new sale"
	entry.URL = "https://example.org/new-match"
	entry.Hash = "new-watch-match"
	entry.Date = time.Now()
	if inserted, err := f.Store.InsertEntryForFeed(userID, f.FeedID, entry); err != nil || !inserted {
		t.Fatal("insert failed", err)
	}
	provider, err := f.Store.Integration(userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := integration.AnalyzeEntryNow(f.Store, provider, "en_US", entry); err != nil {
		t.Fatal(err)
	}
	pairs := func() []airanking.PredictionPair {
		t.Helper()
		pairs, err := f.Store.InitialAIPredictions(userID, time.Now().Add(-time.Hour), time.Now())
		if err != nil || len(pairs) != 1 {
			t.Fatalf("pairs %+v %v", pairs, err)
		}
		return pairs
	}
	original := pairs()[0]
	if original.EntryID != entry.ID || !original.WatchesEnabled || !original.WatchMatch || original.Full < 0.6 || original.PreAnalysis <= 0 || original.PreAnalysis >= 1 {
		t.Fatalf("invalid pair: %+v", original)
	}
	analyses, err := f.Store.EntryAIAnalyses(userID, []int64{entry.ID})
	if err != nil || analyses[entry.ID] == nil || analyses[entry.ID].Folded || analyses[entry.ID].PreAnalysisReject == nil {
		t.Fatalf("watch protection failed: %+v %v", analyses, err)
	}
	if _, err := f.Store.InsertAIFeedbackEvents(userID, []model.AIFeedbackEvent{{EntryID: entry.ID, Type: airanking.EventThumbUp, RequestID: "want"}}); err != nil {
		t.Fatal(err)
	}
	integration.ForceBackfillAISummaries(f.Store, userID, provider, "en_US")
	if got := pairs()[0]; got != original {
		t.Fatalf("original decision overwritten: %+v vs %+v", got, original)
	}
	beforeEvaluation, err := f.Store.LatestAIRankingModel(userID)
	if err != nil || beforeEvaluation == nil || beforeEvaluation.Model.Version != trained.Version+1 || beforeEvaluation.TrainingEvents != 2 {
		t.Fatalf("analysis did not recover persisted feedback after a missed online update: %+v %v", beforeEvaluation, err)
	}
	report, err := integration.BuildAIWeeklyReport(f.Store, userID, time.Now())
	if err != nil || report.Comparison.ExplicitWanted != 1 || report.Comparison.Scored != 1 || report.Comparison.Eligible != 0 {
		t.Fatalf("weekly report: %+v %v", report, err)
	}
	evaluation, err := integration.EvaluateAIRanking(f.Store, f.User, time.Now())
	if err != nil || evaluation.Observed != report.Comparison {
		t.Fatalf("evaluation: %+v %v", evaluation, err)
	}
	latest, err := f.Store.LatestAIRankingModel(userID)
	if err != nil || latest == nil || latest.Model.Version != beforeEvaluation.Model.Version {
		t.Fatal("evaluation changed model", err)
	}
}

func TestGeneratedProfileNeverOverwritesManualPreferences(t *testing.T) {
	f := servertest.NewAIFixture(t)
	userID := f.User.ID
	now := time.Now()
	settings, err := f.Store.AISettings(userID)
	if err != nil {
		t.Fatal(err)
	}
	settings.InterestProfile = "- Databases"
	settings.InterestProfileEdited = true
	settings.WeakNegativeWeight = 1
	if err := f.Store.UpdateAISettings(settings); err != nil {
		t.Fatal(err)
	}
	_, err = f.Store.InsertAIFeedbackEvents(userID, []model.AIFeedbackEvent{{EntryID: f.ID("Normal one"), Type: airanking.EventThumbUp, RequestID: "want"}, {EntryID: f.ID("Normal two"), Type: airanking.EventSeenMarkedRead, RequestID: "read"}, {EntryID: f.ID("Story A copy"), Type: airanking.EventOpened, RequestID: "open"}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(body), "Normal one") || strings.Contains(string(body), "Normal two") || strings.Contains(string(body), "Story A copy") {
			t.Errorf("incorrect explicit examples: %s %v", body, err)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"- Databases\n- Go"}}]}`)
	}))
	defer server.Close()
	provider, err := f.Store.Integration(userID)
	if err != nil {
		t.Fatal(err)
	}
	provider.AIProviderURL = server.URL
	if err := integration.RefreshAIInterestProfileIfDue(f.Store, f.User, provider, now); err != nil {
		t.Fatal(err)
	}
	claimed, err := f.Store.ClaimAIProfileRefresh(userID, now.Add(time.Minute))
	if err != nil || claimed {
		t.Fatal("profile refresh was not throttled", err)
	}
	profile, err := integration.GenerateAIInterestProfile(f.Store, f.User, provider, settings, now, true)
	if err != nil || profile != "- Go" {
		t.Fatal(profile, err)
	}
	if err := f.Store.SaveLearnedInterestProfile(settings, "- stale", now.Add(time.Minute)); err == nil {
		t.Fatal("stale generation overwrote newer profile")
	}
	after, err := f.Store.AISettings(userID)
	if err != nil || after.InterestProfile != "- Databases" || after.LearnedInterestProfile != "- Go" || after.InterestProfileGeneratedAt == nil {
		t.Fatalf("wrong profile: %v %v", after, err)
	}
}

func TestBatchRescorePreservesFrozenAndWatchedScores(t *testing.T) {
	f := servertest.NewAIFixture(t)
	userID := f.User.ID
	frozen, watched, mutable := f.ID("Normal one"), f.ID("VPS Tokyo offer"), f.ID("Normal two")
	if err := f.Store.FreezeEntryAIRanking(userID, []int64{frozen}); err != nil {
		t.Fatal(err)
	}
	before := f.Analyses(t)
	score := func(id int64) int {
		t.Helper()
		e, err := f.Store.NewEntryQueryBuilder(userID).WithEntryIDs(id).GetEntry()
		if err != nil || e == nil {
			t.Fatal("missing entry", err)
		}
		return e.AIScore
	}
	frozenScore, watchedScore := score(frozen), score(watched)
	originalScore := score(mutable)
	stale := airanking.Decision{PReject: .95, Folded: true, Reasons: []airanking.Contribution{{Feature: "screening", Value: .95}}}
	if err := f.Store.UpdateEntryAIDecisions(userID, 9, map[int64]airanking.Decision{mutable: stale}); err != nil {
		t.Fatal(err)
	}
	if full := f.Analyses(t)[mutable]; full.Folded || full.ModelVersion != before[mutable].ModelVersion || score(mutable) != originalScore {
		t.Fatalf("stale screening overwrote full analysis: %+v", full)
	}
	decision := airanking.Decision{PReject: 1, RankScore: 0, Folded: true}
	if err := f.Store.UpdateEntryAIDecisions(userID, 9, map[int64]airanking.Decision{frozen: decision, watched: decision, mutable: decision}); err != nil {
		t.Fatal(err)
	}
	after := f.Analyses(t)
	for _, id := range []int64{frozen, watched} {
		if after[id].PReject != before[id].PReject || after[id].Folded || after[id].ModelVersion != before[id].ModelVersion {
			t.Fatalf("protected entry changed: %+v", after[id])
		}
	}
	if score(frozen) != frozenScore || score(watched) != watchedScore || score(mutable) != 1 || after[mutable].ModelVersion != 9 || !after[mutable].Folded {
		t.Fatal("legacy or ranking score out of sync")
	}
}

func TestInitialAIPredictionsExcludeEntriesWithEarlierFeedback(t *testing.T) {
	f := servertest.NewAIFixture(t)
	userID := f.User.ID
	entry := model.NewEntry()
	entry.Title, entry.Content = "Delayed analysis", "Received feedback before processing"
	entry.URL, entry.Hash = "https://example.org/delayed", "delayed-analysis"
	entry.Date = time.Now()
	if inserted, err := f.Store.InsertEntryForFeed(userID, f.FeedID, entry); err != nil || !inserted {
		t.Fatal("insert failed", err)
	}
	if _, err := f.Store.InsertAIFeedbackEvents(userID, []model.AIFeedbackEvent{
		{EntryID: f.ID("Normal one"), Type: airanking.EventThumbDown, RequestID: "initial-training"},
		{EntryID: entry.ID, Type: airanking.EventStarred, RequestID: "before-analysis"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := integration.RetrainAIRankingModel(f.Store, userID, time.Now()); err != nil {
		t.Fatal(err)
	}
	provider, err := f.Store.Integration(userID)
	if err != nil {
		t.Fatal(err)
	}
	since := time.Now()
	if err := integration.AnalyzeEntryNow(f.Store, provider, "en_US", entry); err != nil {
		t.Fatal(err)
	}
	analyses, err := f.Store.EntryAIAnalyses(userID, []int64{entry.ID})
	if err != nil || analyses[entry.ID] == nil || analyses[entry.ID].PreAnalysisReject == nil {
		t.Fatal("missing prediction", err)
	}
	pairs, err := f.Store.InitialAIPredictions(userID, since, time.Now())
	if err != nil || len(pairs) != 0 {
		t.Fatalf("earlier feedback was outside report period: %+v %v", pairs, err)
	}
}

func TestWeeklyProfileNeedsEnoughAnalyzedFeedback(t *testing.T) {
	f := servertest.NewAIFixture(t)
	userID := f.User.ID
	votes := []model.AIFeedbackEvent{{EntryID: f.ID("Normal two"), Type: airanking.EventThumbUp, RequestID: "analyzed"}}
	for i := 1; i < 20; i++ {
		entry := model.NewEntry()
		entry.Title = fmt.Sprintf("Awaiting analysis %d", i)
		entry.URL = fmt.Sprintf("https://example.org/pending/%d", i)
		entry.Hash = entry.URL
		entry.Date = time.Now()
		if ok, err := f.Store.InsertEntryForFeed(userID, f.FeedID, entry); err != nil || !ok {
			t.Fatal("insert failed", err)
		}
		votes = append(votes, model.AIFeedbackEvent{EntryID: entry.ID, Type: airanking.EventThumbUp, RequestID: entry.URL})
	}
	if events, err := f.Store.InsertAIFeedbackEvents(userID, votes); err != nil || len(events) != 20 {
		t.Fatal("missing events", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("profile generation requested with only one usable observation")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"NONE"}}]}`)
	}))
	defer server.Close()
	provider, err := f.Store.Integration(userID)
	if err != nil {
		t.Fatal(err)
	}
	provider.AIProviderURL = server.URL
	if err := integration.RefreshAIInterestProfileIfDue(f.Store, f.User, provider, time.Now()); err != nil {
		t.Fatal(err)
	}
	settings, err := f.Store.AISettings(userID)
	if err != nil || settings.InterestProfileGeneratedAt != nil || settings.ProfileCheckedAt == nil {
		t.Fatal("unexpected generation state", err)
	}
}

func TestAIPageReadsAreExposureOnly(t *testing.T) {
	f := servertest.NewAIFixture(t)
	userID := f.User.ID
	ids := []int64{f.ID("Normal one"), f.ID("Normal two")}
	seen := &model.AISeenContext{Source: model.AISeenSourcePage, RequestID: "digest-page", PageName: "ai-digest"}
	if err := integration.RecordAISeenEntries(f.Store, userID, seen, ids); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	if row, err := f.Store.LatestAIRankingModel(userID); err != nil || row != nil {
		t.Fatal("page queued training", row, err)
	}
	if m, err := integration.RetrainAIRankingModel(f.Store, userID, time.Now()); err != nil || m != nil {
		t.Fatal("page entered historical training", m, err)
	}
	report, err := integration.BuildAIWeeklyReport(f.Store, userID, time.Now())
	if err != nil || report.Metrics.VisibleSeen != 2 || len(report.Feeds) != 1 || report.Feeds[0].Seen != 2 || report.Feeds[0].EngageRate != 0 {
		t.Fatalf("missing exposure: %+v %v", report, err)
	}
}

func TestRankingUpgradeRebuildsSameDayWithSingleReadsOnly(t *testing.T) {
	f := servertest.NewAIFixture(t)
	userID := f.User.ID
	location, err := time.LoadLocation(f.User.Timezone)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(location).AddDate(0, 0, 1)
	due := time.Date(now.Year(), now.Month(), now.Day(), 4, 0, 0, 0, location)
	old := airanking.NewColdStartModel()
	old.FeatureSchemaVersion--
	old.Mean[0] = 10
	version, err := f.Store.SaveAIRankingModel(userID, old, 100, map[string]any{"last_nightly": due.Format(time.DateOnly)})
	if err != nil {
		t.Fatal(err)
	}
	cleared := []int64{f.ID("Story A first"), f.ID("Story A copy")}
	if err := integration.RecordAISeenEntries(f.Store, userID, &model.AISeenContext{Source: model.AISeenSourceSingle, RequestID: "mislabeled-batch"}, cleared); err != nil {
		t.Fatal(err)
	}
	var batch []model.AIFeedbackRequest
	for _, id := range cleared {
		batch = append(batch, model.AIFeedbackRequest{EntryID: id, RequestID: fmt.Sprintf("read-%d", id), EventType: airanking.EventSeenMarkedRead, Context: map[string]any{"source": model.AISeenSourceSingle}})
	}
	if events, err := integration.RecordAIFeedback(f.Store, userID, batch); err != nil || len(events) != 2 || events[0].Context["source"] != model.AISeenSourcePage || events[1].Context["source"] != model.AISeenSourcePage {
		t.Fatal(events, err)
	}
	events, err := f.Store.InsertAIFeedbackEvents(userID, []model.AIFeedbackEvent{
		{EntryID: f.ID("Normal one"), RequestID: "single", Type: airanking.EventSeenMarkedRead, Context: map[string]any{"source": model.AISeenSourceSingle}},
		{EntryID: f.ID("Normal two"), RequestID: "vote", Type: airanking.EventThumbUp},
		{EntryID: f.ID("Junk buy now"), RequestID: "review", Type: airanking.EventSeenMarkedRead, Context: map[string]any{"source": model.AISeenSourceSingle, "page": "ai-folded"}},
	})
	if err != nil || len(events) != 3 {
		t.Fatal(events, err)
	}
	for _, at := range []time.Time{due, due.Add(time.Hour)} {
		if err := integration.RetrainAIRankingModelIfDue(f.Store, userID, at); err != nil {
			t.Fatal(err)
		}
		latest, err := f.Store.LatestAIRankingModel(userID)
		if err != nil || latest == nil || latest.StoredFeatureSchema != airanking.FeatureSchemaVersion || latest.Model.Version != version+1 || latest.TrainingEvents != 2 || latest.Model.Mean[0] >= 0 || latest.Model.PreAnalysis == nil {
			t.Fatalf("upgrade retrain: %+v %v", latest, err)
		}
	}
}

func TestAIAnalysisExcludesStoredChallengeFromBothRequests(t *testing.T) {
	f := servertest.NewAIFixture(t)
	cfg, err := f.Store.Integration(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := f.Store.AISettings(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	const title = "Major release published"
	const challenge = "Performing security verification. This website uses a security service to protect against malicious bots."
	entry := model.NewEntry()
	entry.Title, entry.Content, entry.Date, entry.Hash, entry.URL = title, challenge, time.Now(), "stored-challenge", "https://example.org/release"
	if created, err := f.Store.InsertEntryForFeed(f.User.ID, f.FeedID, entry); err != nil || !created {
		t.Fatalf("could not create article: %v", err)
	}
	// Inspect the actual HTTP bodies and forward them to the fixture services.
	var embeddingCalls, chatCalls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dest := cfg.AIProviderURL
		data, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(data), title) || strings.Contains(string(data), "security verification") {
			t.Error("article title missing or challenge leaked to provider")
		}
		if r.URL.Path == "/embeddings" {
			dest = settings.EmbeddingURL
			embeddingCalls.Add(1)
		} else if r.URL.Path == "/chat/completions" {
			chatCalls.Add(1)
		} else {
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(400)
			return
		}
		resp, err := http.Post(dest+r.URL.Path, "application/json", bytes.NewReader(data))
		if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	defer proxy.Close()
	updated := *settings
	updated.EmbeddingURL = proxy.URL
	if err := f.Store.UpdateAISettings(&updated); err != nil {
		t.Fatal(err)
	}
	provider := *cfg
	provider.AIProviderURL = proxy.URL
	for range 2 {
		if err := integration.AnalyzeEntryNow(f.Store, &provider, "en_US", entry); err != nil {
			t.Fatal(err)
		}
	}
	if embeddingCalls.Load() != 1 || chatCalls.Load() != 1 || entry.AISummary != "Summary of "+title || entry.Content != challenge {
		t.Errorf("expected one analysis from title, unchanged original: embedding=%d chat=%d summary=%q", embeddingCalls.Load(), chatCalls.Load(), entry.AISummary)
	}
}
