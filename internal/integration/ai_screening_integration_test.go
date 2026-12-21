// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/http/server/servertest"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/integration/ai"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

func screeningFixture(t *testing.T, exploration int) (*servertest.AIFixture, *model.Integration) {
	t.Helper()
	f := servertest.NewAIFixture(t)
	cfg, err := f.Store.Integration(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := f.Store.AISettings(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A reader with watches but no training or embedding service.
	settings.EmbeddingURL = ""
	settings.DailyExplorationLimit = exploration
	if err := f.Store.UpdateAISettings(settings); err != nil {
		t.Fatal(err)
	}
	return f, cfg
}

func TestScreeningWithWatchesAndNoTraining(t *testing.T) {
	f, cfg := screeningFixture(t, 0)
	uid := f.User.ID
	now := time.Now()
	before := readingUsage(t, f)
	var excerpt *model.Entry
	for round := range 2 {
		var entries model.Entries
		var ids []int64
		for i := range 16 {
			title, body := fmt.Sprintf("Brief note %d", i), "<p>Original text</p>"
			switch i {
			case 2:
				title = "VPS watch candidate"
			case 5:
				title = "Detailed report"
			case 8:
				body = strings.Repeat("字", 240) + "tail"
			}
			item := readingArticle(t, f, title, body, fmt.Sprintf("independent-note-%d-%d", round, i), now.Add(time.Duration(i)*time.Second))
			item.Starred = i == 12
			entries = append(entries, item)
			ids = append(ids, item.ID)
		}
		if round == 1 {
			slices.Reverse(entries)
		}
		integration.SummarizeEntries(f.Store, entries, cfg, "en_US")
		rows, err := f.Store.EntryAIAnalyses(uid, ids)
		if err != nil || len(rows) != len(ids) {
			t.Fatalf("missing articles %d %v", len(rows), err)
		}
		for i, id := range ids {
			a := rows[id]
			if a == nil || a.LLMModel != "test-model" || !a.WatchesEnabled {
				t.Fatalf("missing analysis for %d: %+v", i, a)
			}
			switch i {
			case 2, 5, 8, 12:
				if a.Analysis.Excerpt || a.Folded || a.Analysis.ScreeningReject != 0 || !strings.HasPrefix(a.Analysis.Summary, "Summary of ") {
					t.Fatalf("protected article %d: %+v", i, a)
				}
			default:
				if !a.Analysis.Excerpt || !a.Folded || a.Exploration || a.Analysis.ScreeningReject != 95 || a.PreAnalysisReject != nil || a.Analysis.Summary != "Original text" || len(a.FoldReasons) != 1 || a.FoldReasons[0].Feature != "screening" {
					t.Fatalf("wrong screening decision %d: %+v", i, a)
				}
			}
		}
		matches, err := f.Store.EntryAIWatchMatches(uid, ids)
		if err != nil || len(matches) != 1 || len(matches[ids[2]]) != 1 || matches[ids[2]][0].WatchID != f.WatchID {
			t.Fatalf("watch lost after repacking %+v %v", matches, err)
		}
		unread, err := f.Store.NewEntryQueryBuilder(uid).WithEntryIDs(ids...).WithStatuses(model.EntryStatusUnread).GetEntryIDs()
		if err != nil || len(unread) != len(ids) {
			t.Fatalf("screening changed read status %v %v", unread, err)
		}
		if round == 0 {
			excerpt = entries[0]
		}
	}
	after := readingUsage(t, f)
	if after.AnalysisCalls-before.AnalysisCalls != 2 || after.ScreeningCalls-before.ScreeningCalls != 1 || after.AnalysisTokens-before.AnalysisTokens != 240 || after.AnalysisHits-before.AnalysisHits != 2 || after.AnalyzedSources-before.AnalyzedSources != 8 || after.ScreenedExcerpts-before.ScreenedExcerpts != 24 || after.LocalExcerpts != before.LocalExcerpts || after.SavedCalls-before.SavedCalls != 30 || after.ScreeningAudits != 0 || after.AnalysisFailures != before.AnalysisFailures || after.Used != 0 {
		t.Fatalf("screening billing before %+v after %+v", before, after)
	}
	if events, err := f.Store.AIFeedbackEvents(uid, now); err != nil || len(events) != 0 {
		t.Fatalf("automatic decisions produced labels %+v %v", events, err)
	}
	if _, err := f.Store.InsertAIFeedbackEvents(uid, []model.AIFeedbackEvent{{EntryID: f.ID("Normal one"), Type: airanking.EventThumbUp, RequestID: "positive-reading"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := integration.RetrainAIRankingModel(f.Store, uid, time.Now()); err != nil {
		t.Fatal(err)
	}
	rows, err := f.Store.EntryAIAnalyses(uid, []int64{excerpt.ID})
	if err != nil || rows[excerpt.ID] == nil || !rows[excerpt.ID].Folded || rows[excerpt.ID].ModelVersion == 0 {
		t.Fatalf("retraining erased screening %+v %v", rows, err)
	}
	if _, err := integration.RecordAIFeedback(f.Store, uid, []model.AIFeedbackRequest{{EntryID: excerpt.ID, RequestID: "restore-note", EventType: airanking.EventUnfoldCorrection}}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := integration.AnalyzeEntryNow(f.Store, cfg, "en_US", excerpt); err != nil || excerpt.AISummary != "Summary of Brief note 0" {
			t.Fatalf("manual analysis %q %v", excerpt.AISummary, err)
		}
	}
	upgraded, err := f.Store.EntryAIAnalyses(uid, []int64{excerpt.ID})
	if err != nil || upgraded[excerpt.ID] == nil || upgraded[excerpt.ID].Folded || upgraded[excerpt.ID].FrozenAt == nil || upgraded[excerpt.ID].Analysis.Excerpt || upgraded[excerpt.ID].Analysis.ScreeningReject != 0 {
		t.Fatalf("correction lost %+v %v", upgraded, err)
	}
	usage := readingUsage(t, f)
	if usage.AnalysisCalls != after.AnalysisCalls+1 || usage.ScreenedExcerpts != after.ScreenedExcerpts-1 || usage.ScreeningAudits != 0 || usage.AnalysisHits != after.AnalysisHits {
		t.Fatalf("manual upgrade double counted %+v", usage)
	}
}

func TestIncompleteScreeningFallsBackAsOneBatch(t *testing.T) {
	f, cfg := screeningFixture(t, 0)
	before := readingUsage(t, f)
	var entries model.Entries
	for i := range 10 {
		title := fmt.Sprintf("Short update %d", i)
		if i == 7 {
			title = "Omitted decision"
		}
		entries = append(entries, readingArticle(t, f, title, "Body", fmt.Sprintf("short-update-%d", i), time.Now()))
	}
	integration.SummarizeEntries(f.Store, entries, cfg, "en_US")
	for _, e := range entries {
		if e.AISummary != "Summary of "+e.Title {
			t.Fatalf("missing full fallback for %q", e.Title)
		}
	}
	after := readingUsage(t, f)
	if after.AnalysisFailures != before.AnalysisFailures+1 || after.ScreeningCalls != before.ScreeningCalls+1 || after.AnalysisCalls != before.AnalysisCalls+4 || after.ScreenedExcerpts != 0 || after.AnalyzedSources != before.AnalyzedSources+10 || after.AnalysisTokens != before.AnalysisTokens+480 {
		t.Fatalf("fallback usage before %+v after %+v", before, after)
	}
}

func TestScreeningAuditFindsWatchAndLateExcerptCannotReplaceIt(t *testing.T) {
	f, cfg := screeningFixture(t, 5)
	uid := f.User.ID
	var entries model.Entries
	var sampled, folded *model.Entry
	for i := 0; i < 300 && len(entries) < 10; i++ {
		e := readingArticle(t, f, fmt.Sprintf("Mega sale %d", i), "Short offer", fmt.Sprintf("audit-offer-%d", i), time.Now())
		if airanking.ExplorationSeed(e.ID, uid)%20 == 0 {
			if sampled != nil {
				continue
			}
			sampled = e
		} else {
			if len(entries) == 9 && sampled == nil {
				continue
			}
			folded = e
		}
		entries = append(entries, e)
	}
	if sampled == nil || folded == nil || len(entries) != 10 {
		t.Fatal("missing deterministic audit sample")
	}
	integration.SummarizeEntries(f.Store, entries, cfg, "en_US")
	ids := []int64{sampled.ID, folded.ID}
	rows, err := f.Store.EntryAIAnalyses(uid, ids)
	if err != nil || rows[sampled.ID] == nil || rows[folded.ID] == nil {
		t.Fatalf("missing rows %+v %v", rows, err)
	}
	audit := rows[sampled.ID]
	if audit.Analysis.ScreeningReject != 95 || audit.Analysis.Excerpt || audit.Folded || len(audit.Analysis.WatchMatches) != 1 || !rows[folded.ID].Folded {
		t.Fatalf("audit result %+v, excerpt %+v", audit, rows[folded.ID])
	}
	usage := readingUsage(t, f)
	if usage.ScreeningAudits != 1 || usage.AuditWatchMatches != 1 || usage.ScreenedExcerpts != 9 {
		t.Fatalf("incorrect audit counts %+v", usage)
	}
	if err := f.Store.FreezeEntryAIRanking(uid, ids); err != nil {
		t.Fatal(err)
	}
	stale := rows[folded.ID]
	if err := integration.AnalyzeEntryNow(f.Store, cfg, "en_US", folded); err != nil {
		t.Fatal(err)
	}
	// A worker still finishing the same excerpt after a manual upgrade
	// must preserve the watch, visible state and legacy summary as a unit.
	if err := f.Store.SaveEntryAIResult(folded, stale, 0, nil, false); err != nil {
		t.Fatal(err)
	}
	rows, err = f.Store.EntryAIAnalyses(uid, ids)
	if err != nil || rows[folded.ID] == nil || rows[folded.ID].Folded || rows[folded.ID].Analysis.Excerpt || rows[folded.ID].FrozenAt == nil {
		t.Fatalf("manual watch upgrade lost %+v %v", rows, err)
	}
	matches, err := f.Store.EntryAIWatchMatches(uid, ids)
	if err != nil || len(matches[folded.ID]) != 1 || matches[folded.ID][0].WatchID != f.WatchID {
		t.Fatalf("stale result cleared watch %+v %v", matches, err)
	}
	stored, err := f.Store.NewEntryQueryBuilder(uid).WithEntryIDs(folded.ID).GetEntry()
	if err != nil || stored == nil || stored.AISummary != "Summary of "+folded.Title {
		t.Fatalf("stale result cleared summary %+v %v", stored, err)
	}
}

func TestConcurrentScreeningSharesGeneration(t *testing.T) {
	f, cfg := screeningFixture(t, 0)
	target, err := url.Parse(cfg.AIProviderURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var requested atomic.Bool
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requested.CompareAndSwap(false, true) {
			http.Error(w, "duplicate screening", http.StatusConflict)
			return
		}
		close(started)
		<-release
		proxy.ServeHTTP(w, r)
	}))
	defer server.Close()
	cfg.AIProviderURL = server.URL
	client := ai.NewReaderClient(f.Store, cfg, false)
	sources := make([]ai.ScreeningSource, ai.MinScreeningSources)
	for i := range sources {
		sources[i] = ai.ScreeningSource{Title: fmt.Sprintf("Note %d", i), Excerpt: "Brief content"}
	}
	before := readingUsage(t, f)
	screen := func() error {
		scores, name, err := client.ScreenSources(ai.AnalysisInput{}, sources)
		if err != nil {
			return err
		}
		if name != "test-model" || len(scores) != len(sources) || slices.ContainsFunc(scores, func(score int) bool { return score != 95 }) {
			return fmt.Errorf("unexpected scores %v from %q", scores, name)
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- screen() }()
	select {
	case <-started:
	case err := <-done:
		close(release)
		t.Fatalf("first screening ended before provider call %v", err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("screening never reached provider")
	}
	second := screen()
	close(release)
	if err := <-done; err != nil || !errors.Is(second, storage.ErrBriefingBusy) {
		t.Fatalf("expected a single active screening request %v %v", err, second)
	}
	if err := screen(); err != nil {
		t.Fatal("cached screening failed", err)
	}
	after := readingUsage(t, f)
	if after.ScreeningCalls != before.ScreeningCalls+1 || after.AnalysisHits != before.AnalysisHits+1 || after.AnalysisTokens != before.AnalysisTokens+120 || after.AnalyzedSources != before.AnalyzedSources || sources[0].Number != 0 {
		t.Fatalf("cache accounting or input mutation before %+v after %+v first source %+v", before, after, sources[0])
	}
}
