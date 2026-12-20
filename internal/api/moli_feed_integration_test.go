// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build moli

package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"miniflux.app/v2/internal/http/server/servertest"
	"miniflux.app/v2/internal/model"
)

func TestMoliWebScraperSubscription(t *testing.T) {
	srv := servertest.Require(t)
	client, user := newRegularUser(t)
	var revision atomic.Int32
	revision.Store(1)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/news":
			http.Redirect(w, r, "/archive/index.html", http.StatusFound)
		case "/archive/index.html":
			fmt.Fprintf(w, `<!DOCTYPE html><html><body><section id="updates"></section><script>
setTimeout(() => document.querySelector('#updates').innerHTML = '<article><a href="article">Report %d</a></article>', 100)
</script></body></html>`, revision.Load())
		case "/archive/article":
			fmt.Fprintf(w, `<!DOCTYPE html><html><body><article></article><script>
document.querySelector('article').innerHTML = '<p>Observation %d from the university telescope. The researchers confirmed a meteor shower over the northern mountains during their survey.</p>'.repeat(5)
</script></body></html>`, revision.Load())
		default:
			http.NotFound(w, r)
		}
	}))
	defer source.Close()

	payload, err := json.Marshal(model.FeedCreationRequest{
		FeedURL: source.URL + "/news", FeedSourceType: "web_scraper", UseJSRender: true,
		WebScraperItemSelector: "article", WebScraperTitleSelector: "a", WebScraperLinkSelector: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/feeds", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.SetBasicAuth(user.Username, regularUserPassword)
	status, body := servertest.Send(t, request)
	var created struct {
		FeedID int64 `json:"feed_id"`
	}
	if status != http.StatusCreated || json.Unmarshal(body, &created) != nil || created.FeedID == 0 {
		t.Fatalf("create status=%d body=%s", status, body)
	}
	feed, err := srv.Store.FeedByID(user.ID, created.FeedID)
	if err != nil || feed == nil || !feed.UseJSRender {
		t.Fatalf("missing JS rendering setting: feed=%v err=%v", feed, err)
	}
	checkArticle := func(want int) int64 {
		t.Helper()
		results, err := client.FeedEntries(created.FeedID, nil)
		if err != nil || results.Total != 1 || len(results.Entries) != 1 {
			t.Fatalf("entries=%v err=%v", results, err)
		}
		entry := results.Entries[0]
		if entry.URL != source.URL+"/archive/article" || entry.Title != fmt.Sprintf("Report %d", want) || !strings.Contains(entry.Content, fmt.Sprintf("Observation %d", want)) || strings.Contains(entry.Content, "<script") {
			t.Fatalf("unexpected entry: %q %q %.250s", entry.URL, entry.Title, entry.Content)
		}
		return entry.ID
	}
	entryID := checkArticle(1)
	revision.Store(2)
	if err := client.ForceRefreshFeed(created.FeedID); err != nil {
		t.Fatal(err)
	}
	if got := checkArticle(2); got != entryID {
		t.Fatalf("entry ID changed on refresh: %d to %d", entryID, got)
	}
	revision.Store(3)
	content, err := client.FetchEntryOriginalContent(entryID)
	if err != nil || !strings.Contains(content, "Observation 3") || strings.Contains(content, "<script") {
		t.Fatalf("manual fetch: %.250s err=%v", content, err)
	}
}
