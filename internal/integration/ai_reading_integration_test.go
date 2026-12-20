// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration_test

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/database"
	"miniflux.app/v2/internal/http/server/servertest"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/integration/ai"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

func readingArticle(t *testing.T, f *servertest.AIFixture, title, body, slug string, published time.Time) *model.Entry {
	t.Helper()
	item := model.NewEntry()
	item.Title, item.Content, item.URL, item.Hash, item.Date = title, body, "https://example.org/"+slug, slug, published
	if inserted, err := f.Store.InsertEntryForFeed(f.User.ID, f.FeedID, item); err != nil || !inserted {
		t.Fatalf("insert %s: %v", slug, err)
	}
	return item
}

func readingUsage(t *testing.T, f *servertest.AIFixture) storage.BriefingReport {
	t.Helper()
	report, err := f.Store.BriefingReport(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestEventProgressAfterBriefing(t *testing.T) {
	f := servertest.NewAIFixture(t)
	cfg, err := f.Store.Integration(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	first, second := f.ID("Story A first"), f.ID("Story A copy")
	a := f.Analyses(t)
	event := a[second].Analysis.Event
	if event == nil || event.Text != "Two reports confirm a rate increase" || !slices.Equal(event.SourceIDs, []int64{first, second}) || event.PreviousID != 0 || a[first].Analysis.Event != nil {
		t.Fatalf("wrong initial report %+v", event)
	}
	initial, round, err := integration.PrepareBriefing(f.Store, f.User.ID, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := f.Store.CompleteBriefing(f.User.ID, round, false); err != nil || count != len(initial.EntryIDs) || count == 0 {
		t.Fatalf("completion %d %v", count, err)
	}
	unread, err := f.Store.NewEntryQueryBuilder(f.User.ID).WithEntryIDs(first, second).WithStatuses(model.EntryStatusUnread).GetEntryIDs()
	if err != nil || len(unread) != 2 {
		t.Fatalf("completion marked sources read %v %v", unread, err)
	}
	before := readingUsage(t, f)
	latest := readingArticle(t, f, "Story A update", f.Entries["Story A copy"].Content+" again", "rate-update", time.Now())
	integration.SummarizeEntries(f.Store, model.Entries{latest}, cfg, "en_US")
	result, err := f.Store.EntryAIAnalyses(f.User.ID, []int64{latest.ID})
	if err != nil || result[latest.ID] == nil {
		t.Fatalf("missing new analysis %v %v", result, err)
	}
	update := result[latest.ID].Analysis.Event
	if update == nil || update.Text != "Rates changed since the previous report" || update.PreviousID != second || !slices.Equal(update.SourceIDs, []int64{latest.ID}) {
		t.Fatalf("incorrect prior report %+v", update)
	}
	brief, _, err := integration.PrepareBriefing(f.Store, f.User.ID, 3, false)
	if err != nil || len(brief.Picks) != 1 || brief.Picks[0].EventText != update.Text || brief.Picks[0].Previous != "Summary of Story A copy" {
		t.Fatalf("missing change %+v %v", brief, err)
	}
	after := readingUsage(t, f)
	if after.AnalysisCalls != before.AnalysisCalls+1 || after.AnalysisTokens != before.AnalysisTokens+120 || after.Used != 0 {
		t.Fatalf("usage before %+v after %+v", before, after)
	}
	if err := f.Store.UndoBriefing(f.User.ID, round); err != nil {
		t.Fatal(err)
	}
	brief, _, err = integration.PrepareBriefing(f.Store, f.User.ID, 3, false)
	if err != nil || len(brief.Picks) == 0 || brief.Picks[0].EventText != "" || brief.Picks[0].PreviousID != 0 {
		t.Fatalf("stale comparison after undo %+v %v", brief, err)
	}
}

func TestBatchAnalysisAndCacheAccounting(t *testing.T) {
	f := servertest.NewAIFixture(t)
	cfg, err := f.Store.Integration(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := f.Store.AISettings(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	settings.EmbeddingURL = ""
	if err := f.Store.UpdateAISettings(settings); err != nil {
		t.Fatal(err)
	}
	before := readingUsage(t, f)
	now := time.Now()
	for run := range 2 {
		var items model.Entries
		for i := range 8 {
			article := readingArticle(t, f, fmt.Sprintf("Report %d", i), "News", fmt.Sprintf("publication-%d-%d", run, i), now.Add(time.Duration(i)*time.Second))
			items = append(items, article)
		}
		if run != 0 {
			slices.Reverse(items)
		}
		integration.SummarizeEntries(f.Store, items, cfg, "en_US")
		for _, item := range items {
			if item.AISummary != "Summary of "+item.Title {
				t.Fatalf("misaligned summary %+v", item)
			}
		}
	}
	after := readingUsage(t, f)
	if after.AnalysisCalls-before.AnalysisCalls != 2 || after.AnalysisHits-before.AnalysisHits != 2 || after.AnalyzedSources-before.AnalyzedSources != 16 || after.AnalysisTokens-before.AnalysisTokens != 240 || after.AnalysisFailures != before.AnalysisFailures || after.SavedCalls-before.SavedCalls != 14 || after.Used != 0 {
		t.Fatalf("expected two requests covering 16 articles, before %+v after %+v", before, after)
	}
}

func TestExcerptAvoidsChatAndAllowsCorrection(t *testing.T) {
	f := servertest.NewAIFixture(t)
	uid := f.User.ID
	cfg, err := f.Store.Integration(uid)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Store.UpdateAIWatchFlags(uid, f.WatchID, false, false); err != nil {
		t.Fatal(err)
	}
	const text = "Looking for a classic camera with a prime lens in mint condition for my collection"
	var historic model.Entries
	var feedback []model.AIFeedbackEvent
	for i := range 3 {
		slug := fmt.Sprintf("camera-request-%d", i)
		item := readingArticle(t, f, "Camera request", text, slug, time.Now().Add(-72*time.Hour))
		historic = append(historic, item)
		feedback = append(feedback, model.AIFeedbackEvent{EntryID: item.ID, Type: airanking.EventThumbDown, Reason: airanking.ReasonNotInterested, RequestID: slug})
	}
	integration.SummarizeEntries(f.Store, historic, cfg, "en_US")
	if inserted, err := f.Store.InsertAIFeedbackEvents(uid, feedback); err != nil || len(inserted) != 3 {
		t.Fatalf("feedback %v %v", inserted, err)
	}
	if _, err := integration.RetrainAIRankingModel(f.Store, uid, time.Now()); err != nil {
		t.Fatal(err)
	}
	fitted, err := f.Store.LatestAIRankingModel(uid)
	if err != nil || fitted.Model.PreAnalysis == nil {
		t.Fatalf("no pre-analysis model %v", err)
	}
	// Exercise the high-confidence branch independently of optimizer calibration.
	fitted.Model.PreAnalysis.Mean[0] = 10
	if _, err = f.Store.SaveAIRankingModel(uid, fitted.Model, 3, fitted.Metrics); err != nil {
		t.Fatal(err)
	}
	before := readingUsage(t, f)
	entry := readingArticle(t, f, "Camera request", "<p>"+text+"</p>", "current-request", time.Now())
	integration.SummarizeEntries(f.Store, model.Entries{entry}, cfg, "en_US")
	rows, err := f.Store.EntryAIAnalyses(uid, []int64{entry.ID})
	if err != nil || rows[entry.ID] == nil {
		t.Fatalf("missing result %v %v", rows, err)
	}
	a := rows[entry.ID]
	if !a.Folded || !a.Analysis.Excerpt || a.Analysis.Summary != text || a.PreAnalysisReject != nil || a.LLMModel != "" || a.PReject < .9 {
		t.Fatalf("expected a local excerpt %+v", a)
	}
	after := readingUsage(t, f)
	if after.AnalysisCalls != before.AnalysisCalls || after.AnalysisHits != before.AnalysisHits || after.LocalExcerpts != before.LocalExcerpts+1 || after.SavedCalls != before.SavedCalls+1 {
		t.Fatalf("incorrect local usage before %+v after %+v", before, after)
	}
	if _, err = integration.RecordAIFeedback(f.Store, uid, []model.AIFeedbackRequest{{EntryID: entry.ID, RequestID: "reconsider-camera", EventType: airanking.EventUnfoldCorrection}}); err != nil {
		t.Fatal(err)
	}
	rows, err = f.Store.EntryAIAnalyses(uid, []int64{entry.ID})
	if err != nil || rows[entry.ID] == nil || rows[entry.ID].Folded || rows[entry.ID].FrozenAt == nil {
		t.Fatalf("correction failed %v %v", rows, err)
	}
	frozen := *rows[entry.ID].FrozenAt
	// Background processing leaves the excerpt alone. Only an explicit
	// request should replace it, and subsequent requests must cost nothing.
	integration.SummarizeEntries(f.Store, model.Entries{entry}, cfg, "en_US")
	if result := readingUsage(t, f); result.AnalysisCalls != after.AnalysisCalls || result.AnalysisHits != after.AnalysisHits || entry.AISummary != "" {
		t.Fatalf("unexpected automatic analysis %+v %q", result, entry.AISummary)
	}
	for attempt := range 2 {
		entry.AISummary = ""
		if err := integration.AnalyzeEntryNow(f.Store, cfg, "en_US", entry); err != nil || entry.AISummary != "Summary of Camera request" {
			t.Fatalf("explicit request %d: %q %v", attempt, entry.AISummary, err)
		}
		if result := readingUsage(t, f); result.AnalysisCalls != after.AnalysisCalls+1 || result.AnalysisHits != after.AnalysisHits {
			t.Fatalf("unexpected usage on request %d: %+v", attempt, result)
		}
	}
	rows, err = f.Store.EntryAIAnalyses(uid, []int64{entry.ID})
	full := rows[entry.ID]
	if err != nil || full == nil || full.Analysis.Excerpt || full.Analysis.Summary != entry.AISummary || full.LLMModel == "" || full.Folded || full.FrozenAt == nil || !full.FrozenAt.Equal(frozen) {
		t.Fatalf("incorrect analysis after correction %+v %v", full, err)
	}
}

func TestGenerationLeaseAndExpiry(t *testing.T) {
	f := servertest.NewAIFixture(t)
	user := f.User.ID
	other := servertest.NewAIFixture(t)
	db, err := database.NewConnectionPool(os.Getenv("TEST_DATABASE_URL"), 1, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reserve := func(uid int64, force bool) (int64, []byte, error) {
		return f.Store.ReserveAIGeneration(uid, "shared", "provider", "batch", 2, force)
	}
	type claim struct {
		id  int64
		err error
	}
	claims := make(chan claim, 8)
	for range cap(claims) {
		go func() { id, _, err := reserve(user, false); claims <- claim{id, err} }()
	}
	var lease int64
	for range cap(claims) {
		c := <-claims
		if c.err == nil && c.id > 0 && lease == 0 {
			lease = c.id
		} else if !errors.Is(c.err, storage.ErrBriefingBusy) {
			t.Fatalf("unexpected claim %+v", c)
		}
	}
	if lease == 0 {
		t.Fatal("no lease granted")
	}
	if id, _, err := reserve(user, true); id != 0 || !errors.Is(err, storage.ErrBriefingBusy) {
		t.Fatalf("force bypassed an active lease %d %v", id, err)
	}
	if err = f.Store.FinishBriefingGeneration(user, lease, []byte(`{"ok":true}`), 100); err != nil {
		t.Fatal(err)
	}
	if id, data, err := reserve(user, false); id != 0 || len(data) == 0 || err != nil {
		t.Fatalf("missing cached result %d %s %v", id, data, err)
	}
	if id, data, err := reserve(other.User.ID, false); id == 0 || len(data) > 0 || err != nil {
		t.Fatalf("cache shared with another reader %d %s %v", id, data, err)
	}
	fresh, data, err := reserve(user, true)
	if err != nil || fresh == 0 || len(data) > 0 {
		t.Fatalf("refresh reused cache %d %s %v", fresh, data, err)
	}
	if err = f.Store.FinishBriefingGeneration(user, fresh, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE ai_briefing_generations SET started_at=now()-interval '8 days' WHERE id=$1", lease); err != nil {
		t.Fatal(err)
	}
	if id, data, err := reserve(user, false); id == 0 || len(data) != 0 || err != nil {
		t.Fatalf("stale result reused %d %s %v", id, data, err)
	}
	if r := readingUsage(t, f); r.Used != 0 || r.HasTokenEstimate {
		t.Fatalf("reservation or missing usage affected summary quota or estimate %+v", r)
	}
	if _, err = db.Exec("UPDATE ai_briefing_generations SET started_at=now()-interval '32 days' WHERE id=$1", lease); err != nil {
		t.Fatal(err)
	}
	if err = f.Store.PruneAIGenerations(user); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = db.QueryRow("SELECT count(*) FROM ai_briefing_generations WHERE id IN ($1,$2)", lease, fresh).Scan(&count); err != nil || count != 1 {
		t.Fatalf("retention %d %v", count, err)
	}
}

func TestReaderClientModelFallbackAndRefresh(t *testing.T) {
	f := servertest.NewAIFixture(t)
	cfg, err := f.Store.Integration(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AIModels = []model.AIModel{{Name: "too-small", ContextWindow: 1}, {Name: "working"}}
	input := ai.AnalysisInput{Title: "Cache validation", Language: "en_US"}
	before := readingUsage(t, f)
	for _, force := range []bool{false, false, true} {
		result, name, err := ai.NewReaderClient(f.Store, cfg, force).AnalyzeEntry(input)
		if err != nil || name != "working" || result.Summary != "Summary of "+input.Title {
			t.Fatalf("fallback %s %+v %v", name, result, err)
		}
	}
	after := readingUsage(t, f)
	if after.AnalysisCalls-before.AnalysisCalls != 2 || after.AnalysisHits-before.AnalysisHits != 1 || after.AnalysisTokens-before.AnalysisTokens != 240 || after.AnalysisFailures != before.AnalysisFailures {
		t.Fatalf("unexpected attempts before %+v after %+v", before, after)
	}
}
