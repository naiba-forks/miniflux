// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package processor

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/reader/scraper"
)

func TestManualArticleFetchPreservesOriginalOnChallenge(t *testing.T) {
	t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "1")
	options, err := config.NewConfigParser().ParseEnvironmentVariables()
	if err != nil {
		t.Fatal(err)
	}
	previous := config.Opts
	config.Opts = options
	t.Cleanup(func() { config.Opts = previous })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/blocked":
			io.WriteString(w, "<article>Performing security verification. This website protects against malicious bots.</article>")
		case "/empty":
			io.WriteString(w, "<article></article>")
		case "/success":
			io.WriteString(w, `<article><p>正文</p><a href="/source">出处</a></article>`)
		default:
			http.Error(w, "unavailable", http.StatusBadGateway)
		}
	}))
	defer server.Close()
	feed := &model.Feed{ScraperRules: "article", FeedURL: server.URL + "/feed"}
	for path, want := range map[string]error{"/blocked": scraper.ErrVerificationPage, "/empty": scraper.ErrEmptyArticle, "/error": nil} {
		entry := &model.Entry{URL: server.URL + path, Content: "RSS", ReadingTime: 7}
		err := ProcessEntryWebPage(feed, entry, &model.User{})
		if err == nil || (want != nil && !errors.Is(err, want)) || entry.Content != "RSS" || entry.URL != server.URL+path || entry.ReadingTime != 7 {
			t.Errorf("%s: unexpected update %+v err=%v", path, entry, err)
		}
	}
	entry := &model.Entry{URL: server.URL + "/success", Content: "RSS"}
	if err := ProcessEntryWebPage(feed, entry, &model.User{}); err != nil || !strings.Contains(entry.Content, "正文") || !strings.Contains(entry.Content, server.URL+"/source") {
		t.Errorf("article was not applied: %s err=%v", entry.Content, err)
	}
}
