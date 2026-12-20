// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"miniflux.app/v2/internal/http/server/servertest"
)

func TestRSSSubscriptionRetainsRenderingPreference(t *testing.T) {
	srv := servertest.Require(t)
	const password = "reader-password"
	user := srv.NewUser(t, password)
	client := login(t, &servertest.AIFixture{User: user, Password: password})
	category, err := srv.Store.FirstCategory(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"direct", "discovered", "choice"} {
		t.Run(mode, func(t *testing.T) {
			feed := servertest.NewFeedFixture(t)
			source := feed.FeedURL
			if mode == "discovered" {
				source = feed.WebsiteURL
			}
			if mode == "choice" {
				page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/html")
					fmt.Fprintf(w, `<html><head><link type="application/rss+xml" href="%s"><link type="application/rss+xml" href="/other.xml"></head><body></body></html>`, feed.FeedURL)
				}))
				defer page.Close()
				source = page.URL
			}
			values := url.Values{"url": {source}, "category_id": {strconv.FormatInt(category.ID, 10)}, "use_js_render": {"1"}}
			status, body := client.postForm("/subscribe", values)
			if mode == "choice" {
				if status != http.StatusOK || !strings.Contains(body, `type="hidden" name="use_js_render" value="1"`) || !strings.Contains(body, feed.FeedURL) {
					t.Fatalf("missing rendering preference or feed on choice page: %d", status)
				}
				values.Set("url", feed.FeedURL)
				status, _ = client.postForm("/subscriptions", values)
			}
			if status != http.StatusOK {
				t.Fatalf("subscription status %d", status)
			}
			feeds, err := srv.Store.Feeds(user.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, saved := range feeds {
				if saved.FeedURL == feed.FeedURL {
					if !saved.UseJSRender || saved.Crawler {
						t.Fatalf("got rendering=%v crawler=%v", saved.UseJSRender, saved.Crawler)
					}
					return
				}
			}
			t.Fatal("subscription was not saved")
		})
	}
}
