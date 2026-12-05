// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package servertest // import "miniflux.app/v2/internal/http/server/servertest"

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// fakeLLMAnalysis returns a deterministic analysis based on the title, so
// the pipeline can be checked end to end without a real model.
func fakeLLMAnalysis(title string) string {
	analysis := map[string]any{
		"reason": "test", "summary": "Summary of " + title, "key_points": []string{}, "content_type": "news",
		"topics": []string{"testing"}, "clickbait": 0, "info_density": 2, "promotional": 0, "originality": 2,
		"writing_quality": 2, "reject_likelihood": 10, "deal": nil,
	}
	switch {
	case strings.Contains(title, "Broken"):
		return "this is not JSON at all"
	case strings.Contains(title, "Junk"):
		analysis["content_type"], analysis["clickbait"], analysis["promotional"], analysis["info_density"] = "promotion", 3, 3, 0
		analysis["originality"], analysis["reject_likelihood"], analysis["topics"] = 0, 90, []string{"ads"}
	case strings.Contains(title, "Mega sale"):
		// The model sees a deal but cannot extract structured fields (a
		// post listing many plans): it must go to the deals channel, not be
		// folded as an advertorial.
		analysis["content_type"], analysis["promotional"], analysis["clickbait"] = "deal", 3, 2
		analysis["info_density"], analysis["reject_likelihood"] = 1, 70
	case strings.Contains(title, "Frankfurt"):
		// A deal no watch matches: it must still be stored (regression:
		// an empty watch list was written as NULL and the save failed).
		analysis["content_type"] = "deal"
		analysis["deal"] = map[string]any{
			"category": "vps",
			"fields": map[string]any{
				"memory": 4, "price": map[string]any{"amount": 3, "currency": "EUR"},
				"billing_cycle": "month", "location": "Germany, Frankfurt",
			},
		}
	case strings.Contains(title, "VPS"):
		analysis["content_type"] = "deal"
		analysis["deal"] = map[string]any{
			"category": "vps",
			"fields": map[string]any{
				"memory": 2, "price": map[string]any{"amount": 10, "currency": "USD"},
				"billing_cycle": "year", "location": "Japan, Tokyo", "merchant": "ExampleHost",
			},
			"expires_at": time.Now().Add(72 * time.Hour).Format("2006-01-02"),
		}
	}
	encoded, _ := json.Marshal(analysis)
	return string(encoded)
}

func newFakeLLM(t *testing.T) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) < 2 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		title := strings.SplitN(request.Messages[1].Content, "\n", 2)[0]
		content, _ := json.Marshal(fakeLLMAnalysis(title))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}]}`, content)
	}))
	t.Cleanup(server.Close)
	return server
}

// newFakeEmbedding hashes words into buckets: texts sharing most words get
// a high cosine similarity, unrelated texts a low one.
func newFakeEmbedding(t *testing.T) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		vector := make([]float32, 1024)
		for _, word := range strings.Fields(strings.ToLower(request.Input[0])) {
			h := fnv.New32a()
			h.Write([]byte(word))
			vector[h.Sum32()%airanking.StoredEmbeddingDims]++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"embedding": vector}}})
	}))
	t.Cleanup(server.Close)
	return server
}

type GotifyRecorder struct {
	mu       sync.Mutex
	messages []string
}

func newFakeGotify(t *testing.T, recorder *GotifyRecorder) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Title   string `json:"title"`
			Message string `json:"message"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		recorder.mu.Lock()
		recorder.messages = append(recorder.messages, body.Title+"\n"+body.Message)
		recorder.mu.Unlock()
		w.Write([]byte(`{"id":1}`))
	}))
	t.Cleanup(server.Close)
	return server
}

func (r *GotifyRecorder) All() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.messages...)
}

// AIFixture is a user with a feed of representative articles, fake LLM,
// embedding and Gotify services, a deal watch, and the AI backfill already
// run. It exercises the personalized ranking end to end.
type AIFixture struct {
	Store    *storage.Storage
	User     *model.User
	Entries  map[string]*model.Entry
	WatchID  int64
	Gotify   *GotifyRecorder
	FeedID   int64
	Password string
}

func NewAIFixture(t *testing.T) *AIFixture {
	t.Helper()
	srv := Require(t)
	store := srv.Store
	const password = "test123"
	user := srv.NewUser(t, password)

	category, err := store.FirstCategory(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	feed := &model.Feed{UserID: user.ID, Category: category, Title: "Test feed", FeedURL: "https://example.org/feed-" + fmt.Sprint(user.ID), SiteURL: "https://example.org"}
	if err := store.CreateFeed(feed); err != nil {
		t.Fatal(err)
	}

	story := "Central bank raises interest rates by half a point to fight inflation markets react strongly today"
	articles := []struct{ title, content string }{
		{"Normal one", "A detailed explanation of the new Go release with benchmarks and migration notes for developers."},
		{"Normal two", "A long review of a mechanical keyboard covering switches, firmware and typing comfort over months."},
		{"Junk buy now", "Buy now amazing deal click here best product ever limited offer subscribe."},
		{"Story A first", story + " analysts say"},
		{"Story A copy", story + " experts say"},
		{"VPS Tokyo offer", "Tokyo VPS 2GB memory only 10 USD per year with coupon."},
		{"Frankfurt server sale", "Frankfurt server 4GB memory for 3 EUR monthly."},
		{"Mega sale on hosting plans", "Dozens of hosting plans discounted this weekend, see the table."},
		{"Broken article", "This one makes the fake model return invalid output."},
	}
	entries := make(model.Entries, 0, len(articles))
	for i, article := range articles {
		entry := model.NewEntry()
		entry.Title, entry.Content = article.title, article.content
		entry.URL = fmt.Sprintf("https://example.org/%d/%d", user.ID, i)
		entry.Hash = fmt.Sprintf("hash-%d-%d", user.ID, i)
		entry.Date = time.Now().Add(-time.Duration(len(articles)-i) * time.Minute)
		entries = append(entries, entry)
	}
	if _, err := store.RefreshFeedEntries(user.ID, feed.ID, entries, false); err != nil {
		t.Fatal(err)
	}
	stored, err := store.NewEntryQueryBuilder(user.ID).WithFeedID(feed.ID).GetEntries()
	if err != nil {
		t.Fatal(err)
	}
	byTitle := map[string]*model.Entry{}
	for _, entry := range stored {
		byTitle[entry.Title] = entry
	}

	llm := newFakeLLM(t)
	embedding := newFakeEmbedding(t)
	recorder := &GotifyRecorder{}
	gotify := newFakeGotify(t, recorder)

	userIntegrations, err := store.Integration(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	userIntegrations.AIEnabled, userIntegrations.AIProviderURL = true, llm.URL
	userIntegrations.AIAPIKey, userIntegrations.AIModel = "test-key", "test-model"
	userIntegrations.GotifyEnabled, userIntegrations.GotifyURL, userIntegrations.GotifyToken = true, gotify.URL, "token"
	if err := store.UpdateIntegration(userIntegrations); err != nil {
		t.Fatal(err)
	}

	settings := model.DefaultAISettings(user.ID)
	settings.EmbeddingURL, settings.EmbeddingModel = embedding.URL, "fake-embedding"
	settings.PushChannels = []string{integration.AIPushChannelGotify}
	// Keep the test deterministic: no random exploration.
	settings.DailyExplorationLimit = 0
	if err := store.UpdateAISettings(settings); err != nil {
		t.Fatal(err)
	}

	watch := &airanking.DealWatch{Description: "Japan VPS under 30 USD", CategoryKey: "vps", Enabled: true, Conditions: []airanking.WatchCondition{
		{Field: "location", Op: "contains", Value: "japan"},
		{Field: "memory", Op: "gte", Value: 2.0},
		{Field: airanking.ComparablePriceField, Op: "lte", Value: 30.0, Currency: "USD"},
	}}
	if _, err := store.AIDealCategories(user.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAIDealWatch(user.ID, watch); err != nil {
		t.Fatal(err)
	}

	integration.BackfillAISummaries(store, user.ID, userIntegrations, "en_US")
	return &AIFixture{Store: store, User: user, Entries: byTitle, WatchID: watch.ID, Gotify: recorder, FeedID: feed.ID, Password: password}
}

func (f *AIFixture) ID(title string) int64 {
	return f.Entries[title].ID
}

func (f *AIFixture) Analyses(t *testing.T) map[int64]*model.EntryAIAnalysis {
	t.Helper()
	ids := make([]int64, 0, len(f.Entries))
	for _, entry := range f.Entries {
		ids = append(ids, entry.ID)
	}
	analyses, err := f.Store.EntryAIAnalyses(f.User.ID, ids)
	if err != nil {
		t.Fatal(err)
	}
	return analyses
}
