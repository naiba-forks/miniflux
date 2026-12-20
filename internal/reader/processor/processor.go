// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package processor // import "miniflux.app/v2/internal/reader/processor"

import (
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/metric"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/proxyrotator"
	"miniflux.app/v2/internal/reader/fetcher"
	"miniflux.app/v2/internal/reader/filter"
	"miniflux.app/v2/internal/reader/headless"
	"miniflux.app/v2/internal/reader/readingtime"
	"miniflux.app/v2/internal/reader/rewrite"
	"miniflux.app/v2/internal/reader/sanitizer"
	"miniflux.app/v2/internal/reader/scraper"
	"miniflux.app/v2/internal/reader/urlcleaner"
	"miniflux.app/v2/internal/storage"
	"miniflux.app/v2/internal/urllib"
)

// ProcessFeedEntries downloads original web page for entries and apply filters.
func ProcessFeedEntries(store *storage.Storage, feed *model.Feed, userID int64, forceRefresh bool) {
	var filteredEntries model.Entries

	user, storeErr := store.UserByID(userID)
	if storeErr != nil {
		slog.Error("Database error", slog.Any("error", storeErr))
		return
	}

	// The errors are handled in RemoveTrackingParameters.
	parsedFeedURL, _ := url.Parse(feed.FeedURL)
	parsedSiteURL, _ := url.Parse(feed.SiteURL)

	blockRules := filter.ParseRules(user.BlockFilterEntryRules, feed.BlockFilterEntryRules)
	allowRules := filter.ParseRules(user.KeepFilterEntryRules, feed.KeepFilterEntryRules)
	slog.Debug("Filter rules",
		slog.String("user_block_filter_rules", user.BlockFilterEntryRules),
		slog.String("feed_block_filter_rules", feed.BlockFilterEntryRules),
		slog.String("user_keep_filter_rules", user.KeepFilterEntryRules),
		slog.String("feed_keep_filter_rules", feed.KeepFilterEntryRules),
		slog.Any("block_rules", blockRules),
		slog.Any("allow_rules", allowRules),
		slog.Int64("user_id", user.ID),
		slog.Int64("feed_id", feed.ID),
	)

	requestBuilder := articleRequestBuilder(feed)

	// Processing older entries first ensures that their creation timestamp is lower than newer entries.
	for _, entry := range slices.Backward(feed.Entries) {
		slog.Debug("Processing entry",
			slog.Int64("user_id", user.ID),
			slog.String("entry_url", entry.URL),
			slog.String("entry_hash", entry.Hash),
			slog.String("entry_title", entry.Title),
			slog.Int64("feed_id", feed.ID),
			slog.String("feed_url", urllib.RedactedURL(feed.FeedURL)),
		)

		if filter.IsBlockedEntry(blockRules, allowRules, feed, entry) {
			slog.Debug("Entry is blocked by filter rules",
				slog.Int64("user_id", user.ID),
				slog.String("entry_url", entry.URL),
				slog.String("entry_hash", entry.Hash),
				slog.String("entry_title", entry.Title),
				slog.Int64("feed_id", feed.ID),
				slog.String("feed_url", urllib.RedactedURL(feed.FeedURL)),
				slog.String("filter_stage", "before_scrape"),
			)
			continue
		}

		parsedInputUrl, _ := url.Parse(entry.URL)
		if cleanedURL, err := urlcleaner.RemoveTrackingParameters(parsedFeedURL, parsedSiteURL, parsedInputUrl); err == nil {
			entry.URL = cleanedURL
		}

		webpageBaseURL := ""
		entry.URL = rewrite.RewriteEntryURL(feed, entry)
		entryIsNew := store.IsNewEntry(feed.ID, entry.Hash)
		contentExtractedSuccessfully := false
		// For web_scraper feeds, UseJSRender also triggers full content fetching
		// via Moli, even when Crawler is not explicitly
		// enabled. The web scraper's listing page only provides summaries; JS
		// rendering each entry's detail page extracts the full article content.
		shouldFetchContent := feed.Crawler || (feed.FeedSourceType == "web_scraper" && feed.UseJSRender && config.Opts.MoliEnabled())
		if shouldFetchContent && (entryIsNew || forceRefresh) {
			slog.Debug("Scraping entry",
				slog.Int64("user_id", user.ID),
				slog.String("entry_url", entry.URL),
				slog.String("entry_hash", entry.Hash),
				slog.String("entry_title", entry.Title),
				slog.Int64("feed_id", feed.ID),
				slog.String("feed_url", urllib.RedactedURL(feed.FeedURL)),
				slog.Bool("entry_is_new", entryIsNew),
				slog.Bool("force_refresh", forceRefresh),
			)

			baseURL, content, err := fetchArticleContent(requestBuilder, feed, entry.URL)
			if err != nil {
				slog.Warn("Unable to scrape entry, keeping feed content", slog.Int64("user_id", user.ID), slog.Int64("feed_id", feed.ID), slog.String("entry_url", entry.URL), slog.Any("error", err))
			} else {
				webpageBaseURL = baseURL
				entry.Content = content
				contentExtractedSuccessfully = true
			}
		}

		rewrite.ApplyContentRewriteRules(entry, feed.RewriteRules)

		// Re-run filters only when extracted content replaced entry.Content.
		if contentExtractedSuccessfully && filter.IsBlockedEntry(blockRules, allowRules, feed, entry) {
			slog.Debug("Entry is blocked by filter rules",
				slog.Int64("user_id", user.ID),
				slog.String("entry_url", entry.URL),
				slog.String("entry_hash", entry.Hash),
				slog.String("entry_title", entry.Title),
				slog.Int64("feed_id", feed.ID),
				slog.String("feed_url", urllib.RedactedURL(feed.FeedURL)),
				slog.String("filter_stage", "after_scrape"),
			)
			continue
		}

		if webpageBaseURL == "" {
			webpageBaseURL = entry.URL
		}

		// The sanitizer should always run at the end of the process to make sure unsafe HTML is filtered out.
		entry.Content = sanitizer.SanitizeHTML(webpageBaseURL, entry.Content, &sanitizer.SanitizerOptions{OpenLinksInNewTab: user.OpenExternalLinksInNewTab})

		updateEntryReadingTime(store, feed, entry, entryIsNew, user)

		filteredEntries = append(filteredEntries, entry)
	}

	if user.ShowReadingTime && shouldFetchYouTubeWatchTimeInBulk() {
		fetchYouTubeWatchTimeInBulk(filteredEntries)
	}

	feed.Entries = filteredEntries
}

func articleRequestBuilder(feed *model.Feed) *fetcher.RequestBuilder {
	return fetcher.NewRequestBuilder().
		WithUserAgent(feed.UserAgent, config.Opts.HTTPClientUserAgent()).
		WithCookie(feed.Cookie, feed.FeedURL).
		WithTimeout(config.Opts.HTTPClientTimeout()).
		WithProxyRotator(proxyrotator.ProxyRotatorInstance).
		WithCustomFeedProxyURL(feed.ProxyURL).
		WithCustomApplicationProxyURL(config.Opts.HTTPClientProxyURL()).
		UseCustomApplicationProxyURL(feed.FetchViaProxy).
		IgnoreTLSErrors(feed.AllowSelfSignedCertificates).
		DisableHTTP2(feed.DisableHTTP2)
}

// Use one extraction path for automatic and manual fetches. A failed JS
// render never triggers another request via the HTTP scraper.
func fetchArticleContent(builder *fetcher.RequestBuilder, feed *model.Feed, pageURL string) (string, string, error) {
	start := time.Now()
	var baseURL, content string
	var err error
	if feed.UseJSRender && config.Opts.MoliEnabled() {
		baseURL, content, err = headless.RenderPage(pageURL, ResolveProxyURLForHeadless(feed))
		if err != nil {
			err = fmt.Errorf("headless JS rendering failed: %w", err)
		}
	} else {
		baseURL, content, err = scraper.ScrapeWebsite(builder, pageURL, feed.ScraperRules)
	}
	if err == nil {
		err = scraper.ValidateArticleContent(content)
	}
	if config.Opts.HasMetricsCollector() {
		status := metric.StatusSuccess
		if err != nil {
			status = metric.StatusError
		}
		metric.ScraperRequestDuration.WithLabelValues(status).Observe(time.Since(start).Seconds())
	}
	if err != nil {
		return "", "", err
	}
	return baseURL, minifyContent(content), nil
}

// ProcessEntryWebPage downloads the entry web page and apply rewrite rules.
func ProcessEntryWebPage(feed *model.Feed, entry *model.Entry, user *model.User) error {
	pageURL := rewrite.RewriteEntryURL(feed, entry)
	requestBuilder := articleRequestBuilder(feed)

	baseURL, content, err := fetchArticleContent(requestBuilder, feed, pageURL)
	if err != nil {
		return err
	}
	entry.URL, entry.Content = pageURL, content
	rewrite.ApplyContentRewriteRules(entry, feed.RewriteRules)
	entry.Content = sanitizer.SanitizeHTML(baseURL, entry.Content, &sanitizer.SanitizerOptions{OpenLinksInNewTab: user.OpenExternalLinksInNewTab})
	if user.ShowReadingTime {
		entry.ReadingTime = readingtime.EstimateReadingTime(entry.Content, user.DefaultReadingSpeed, user.CJKReadingSpeed)
	}

	return nil
}

// ResolveProxyURLForHeadless determines the proxy URL to use when rendering a
// page via Moli. The priority matches the fetcher's
// RequestBuilder logic (request_builder.go):
//   - feed-level proxy_url (highest)
//   - application-level HTTP_CLIENT_PROXY (when FetchViaProxy is enabled)
//   - proxy rotator pool
//   - no proxy (empty string)
func ResolveProxyURLForHeadless(feed *model.Feed) string {
	switch {
	case feed.ProxyURL != "":
		return feed.ProxyURL
	case feed.FetchViaProxy && config.Opts.HasHTTPClientProxyURLConfigured():
		return config.Opts.HTTPClientProxyURL().String()
	case proxyrotator.ProxyRotatorInstance != nil && proxyrotator.ProxyRotatorInstance.HasProxies():
		return proxyrotator.ProxyRotatorInstance.GetNextProxy().String()
	default:
		return ""
	}
}
