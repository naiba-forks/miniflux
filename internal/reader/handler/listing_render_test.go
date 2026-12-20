// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/reader/fetcher"
	"miniflux.app/v2/internal/reader/processor"
)

func TestListingRenderingSelection(t *testing.T) {
	var requests atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<article><a href="/from-http">HTTP</a></article>`)
	}))
	defer source.Close()

	for _, tt := range []struct {
		name, enabled       string
		render              bool
		script              string
		wantHTTP, wantError bool
	}{
		{"HTTP feed", "1", false, "exit 1", true, false},
		{"rendering disabled", "0", true, "exit 1", true, false},
		{"browser failure", "1", true, "exit 1", false, true},
		{"empty browser output", "1", true, "exit 0", false, true},
		{"no matching items", "1", true, `echo '{"status":200,"final_url":"https://example.org/news","html":"<main>No new items</main>"}'`, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), "moli")
			if err := os.WriteFile(binary, []byte("#!/bin/sh\n"+tt.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("MOLI_ENABLED", tt.enabled)
			t.Setenv("MOLI_BINARY_PATH", binary)
			t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "1")
			opts, err := config.NewConfigParser().ParseEnvironmentVariables()
			if err != nil {
				t.Fatal(err)
			}
			prev := config.Opts
			config.Opts = opts
			t.Cleanup(func() { config.Opts = prev })

			feed := &model.Feed{FeedURL: source.URL, UseJSRender: tt.render, WebScraperItemSelector: "article", WebScraperTitleSelector: "a", WebScraperLinkSelector: "a"}
			requests.Store(0)
			items, err := scrapeFeedListing(fetcher.NewRequestBuilder(), feed)
			if (err != nil) != tt.wantError {
				t.Fatalf("unexpected listing error: %v", err)
			}
			if tt.wantHTTP {
				if requests.Load() != 1 || len(items) != 1 || items[0].Title != "HTTP" || items[0].Link != source.URL+"/from-http" {
					t.Fatalf("unexpected HTTP result: %v, requests=%d", items, requests.Load())
				}
				return
			}
			if len(items) != 0 || requests.Load() != 0 {
				t.Fatalf("unexpected fallback: %v, requests=%d", items, requests.Load())
			}
			if tt.wantError {
				entry := &model.Entry{URL: source.URL, Content: "RSS content", ReadingTime: 3}
				err := processor.ProcessEntryWebPage(feed, entry, &model.User{})
				if err == nil || !strings.Contains(err.Error(), "moli:") || requests.Load() != 0 || entry.Content != "RSS content" || entry.ReadingTime != 3 || entry.URL != source.URL {
					t.Fatalf("render failure changed article: %v, requests=%d, err=%v", entry, requests.Load(), err)
				}
			}
		})
	}
}
