// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/http/server/servertest"
	"miniflux.app/v2/internal/model"
)

func TestMain(m *testing.M) {
	servertest.Main(m, nil)
}

var (
	csrfInputPattern = regexp.MustCompile(`name="csrf" value="([^"]+)"`)
	csrfBodyPattern  = regexp.MustCompile(`data-csrf-token="([^"]+)"`)
)

// webClient is a logged-in browser session against the test server.
type webClient struct {
	t      *testing.T
	base   string
	client *http.Client
	csrf   string
}

func login(t *testing.T, fixture *servertest.AIFixture) *webClient {
	t.Helper()
	srv := servertest.Require(t)
	jar, _ := cookiejar.New(nil)
	client := &webClient{t: t, base: srv.URL, client: &http.Client{Jar: jar}}
	page := client.get("/")
	match := csrfInputPattern.FindStringSubmatch(page)
	if match == nil {
		t.Fatal("no CSRF token on the login page")
	}
	form := url.Values{"csrf": {match[1]}, "username": {fixture.User.Username}, "password": {fixture.Password}}
	response, err := client.client.PostForm(srv.URL+"/login", form)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	body := client.get("/settings")
	tokens := csrfBodyPattern.FindStringSubmatch(body)
	if tokens == nil {
		t.Fatal("login failed: no session CSRF token")
	}
	client.csrf = tokens[1]
	return client
}

func (c *webClient) get(path string) string {
	c.t.Helper()
	response, err := c.client.Get(c.base + path)
	if err != nil {
		c.t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		c.t.Fatalf("GET %s: status %d: %s", path, response.StatusCode, body)
	}
	return string(body)
}

func (c *webClient) getStatus(path string) (int, string) {
	c.t.Helper()
	response, err := c.client.Get(c.base + path)
	if err != nil {
		c.t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

func (c *webClient) postJSON(path string, payload any) (int, string) {
	c.t.Helper()
	encoded, _ := json.Marshal(payload)
	request, _ := http.NewRequest(http.MethodPost, c.base+path, bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Csrf-Token", c.csrf)
	response, err := c.client.Do(request)
	if err != nil {
		c.t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

func (c *webClient) postForm(path string, values url.Values) (int, string) {
	c.t.Helper()
	values.Set("csrf", c.csrf)
	response, err := c.client.PostForm(c.base+path, values)
	if err != nil {
		c.t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

func TestAIPagesRenderPersonalizedLists(t *testing.T) {
	fixture := servertest.NewAIFixture(t)
	client := login(t, fixture)

	digest := client.get("/ai-digest")
	for _, expected := range []string{
		`data-ai-page="ai-digest"`,
		fmt.Sprintf(`data-ai-thumb-down="%d"`, fixture.ID("Normal one")),
		"Summary of Normal one",
		`data-ai-folded-preview`,
		fmt.Sprintf(`data-ai-unfold="%d"`, fixture.ID("Junk buy now")),
		fmt.Sprintf(`data-ai-failed-id="%d"`, fixture.ID("Broken article")),
		`class="item-ai-watches"`,
		"Cheap hosting or VPS offers",
		`title="A Japan VPS under 30 USD"`,
		`data-ai-cluster-split=`,
	} {
		if !strings.Contains(digest, expected) {
			t.Errorf("AI page is missing %q", expected)
		}
	}
	if strings.Contains(digest, fmt.Sprintf(`data-id="%d"`, fixture.ID("Junk buy now"))) {
		t.Error("folded entries must not be listed as regular items")
	}
	// AI is configured and healthy: the Unread entry is hidden.
	if !regexp.MustCompile(`<li class="[^"]*initially-hidden"[^>]*>\s*<a href="[^"]*/unread"`).MatchString(digest) {
		t.Error("the Unread navigation entry must be hidden while AI works")
	}

	feed := client.get(fmt.Sprintf("/feed/%d/entries", fixture.FeedID))
	if !strings.Contains(feed, `data-ai-page="feed"`) || !strings.Contains(feed, fmt.Sprintf(`data-id="%d"`, fixture.ID("Broken article"))) {
		t.Error("feed page must be ranked and keep unprocessed entries")
	}
	if !strings.Contains(feed, fmt.Sprintf(`data-ai-unfold="%d"`, fixture.ID("Junk buy now"))) || !strings.Contains(feed, fmt.Sprintf(`href="/feed/%d/ai-folded"`, fixture.FeedID)) {
		t.Error("feed page must preview folded entries and link to their review page")
	}
	category, err := fixture.Store.FirstCategory(fixture.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if page := client.get(fmt.Sprintf("/category/%d/entries", category.ID)); !strings.Contains(page, `data-ai-page="category"`) {
		t.Error("category page must be ranked")
	}
	// Shared templates without AI data still render.
	client.get(fmt.Sprintf("/feed/%d/entries/all", fixture.FeedID))

	if strings.Contains(digest, "deal") || strings.Contains(digest, "Deal") {
		t.Error("the AI page must not contain the removed deals feature")
	}

	watchPage := client.get(fmt.Sprintf("/ai-watches/%d/entries", fixture.WatchID))
	for _, id := range []int64{fixture.ID("VPS Tokyo offer"), fixture.ID("Mega sale on hosting plans")} {
		if !strings.Contains(watchPage, fmt.Sprintf(`data-id="%d"`, id)) {
			t.Errorf("watch page must list matched entry %d", id)
		}
	}
	if strings.Contains(watchPage, fmt.Sprintf(`data-id="%d"`, fixture.ID("Normal one"))) {
		t.Error("watch page must list only matched entries")
	}
	other := servertest.NewAIFixture(t)
	if status, _ := client.getStatus(fmt.Sprintf("/ai-watches/%d/entries", other.WatchID)); status != http.StatusNotFound {
		t.Errorf("another user's watch must not be visible, got %d", status)
	}

	settings := client.get("/ai-settings")
	for _, expected := range []string{`name="ai_provider_url"`, `name="embedding_url"`, `name="push_channel_gotify" value="1" checked`, "Cheap hosting or VPS offers", fmt.Sprintf(`/ai-watches/%d/entries`, fixture.WatchID), `id="ai-retrain"`} {
		if !strings.Contains(settings, expected) {
			t.Errorf("settings page is missing %q", expected)
		}
	}
}

func TestAIMarkPageReadRecordsOnlyVisibleEntriesAsSeen(t *testing.T) {
	fixture := servertest.NewAIFixture(t)
	client := login(t, fixture)

	visible := fixture.ID("Normal one")
	folded := fixture.ID("Junk buy now")
	failed := fixture.ID("Broken article")
	status, body := client.postJSON("/entry/status", map[string]any{
		"entry_ids": []int64{visible, folded, failed},
		"status":    "read",
		"ai_seen": map[string]any{
			"source": "page", "request_id": "page-req-1", "page": "ai-digest",
			"folded_entry_ids": []int64{folded}, "folded_expanded": false, "failed_entry_ids": []int64{failed},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("status update failed: %d %s", status, body)
	}
	read, err := fixture.Store.NewEntryQueryBuilder(fixture.User.ID).WithEntryIDs(visible, folded, failed).WithStatuses(model.EntryStatusRead).GetEntryIDs()
	if err != nil || len(read) != 2 || slices.Contains(read, failed) {
		t.Fatalf("visible and folded entries are marked read, got %v (%v)", read, err)
	}
	// An entry whose AI processing failed was never judged: marking the
	// page as read must not hide it, even if a client sends its ID.
	unread, err := fixture.Store.NewEntryQueryBuilder(fixture.User.ID).WithEntryIDs(failed).WithStatuses(model.EntryStatusUnread).GetEntryIDs()
	if err != nil || len(unread) != 1 {
		t.Fatalf("the failed entry must stay unread, got %v (%v)", unread, err)
	}
	events, err := fixture.Store.AIFeedbackEvents(fixture.User.ID, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].EntryID != visible || events[0].Type != airanking.EventSeenMarkedRead {
		t.Fatalf("only the visible entry is a seen event, got %+v", events)
	}

	// Global "mark all as read" never produces seen events.
	if status, _ := client.postForm("/mark-all-as-read", url.Values{}); status >= 400 {
		t.Fatalf("mark all as read failed: %d", status)
	}
	events, _ = fixture.Store.AIFeedbackEvents(fixture.User.ID, time.Now().Add(-time.Hour))
	if len(events) != 1 {
		t.Fatalf("mark all as read must not add feedback events, got %d", len(events))
	}
}

func TestAIFeedbackEndpointValidatesEvents(t *testing.T) {
	fixture := servertest.NewAIFixture(t)
	client := login(t, fixture)

	status, body := client.postJSON("/ai-feedback", []map[string]any{{"request_id": "r1", "entry_id": fixture.ID("Normal two"), "event_type": "thumb_down", "reason": "low_quality"}})
	if status != http.StatusOK || !strings.Contains(body, `"inserted":1`) {
		t.Fatalf("thumb-down rejected: %d %s", status, body)
	}
	status, body = client.postJSON("/ai-feedback", []map[string]any{{"request_id": "r1", "entry_id": fixture.ID("Normal two"), "event_type": "thumb_down", "reason": "low_quality"}})
	if status != http.StatusOK || !strings.Contains(body, `"inserted":0`) {
		t.Fatalf("retry must be deduplicated: %d %s", status, body)
	}
	if status, _ := client.postJSON("/ai-feedback", []map[string]any{{"request_id": "r2", "entry_id": fixture.ID("Normal two"), "event_type": "delete_everything"}}); status != http.StatusBadRequest {
		t.Fatalf("unknown event types must be rejected, got %d", status)
	}
	// Reasons merged into "low quality" and "not interested" are rejected.
	if status, _ := client.postJSON("/ai-feedback", []map[string]any{{"request_id": "r2b", "entry_id": fixture.ID("Normal two"), "event_type": "thumb_down", "reason": "unanswered_question"}}); status != http.StatusBadRequest {
		t.Fatalf("removed reasons must be rejected, got %d", status)
	}
	status, body = client.postJSON("/ai-feedback", []map[string]any{{"request_id": "r4", "entry_id": fixture.ID("Normal one"), "event_type": "thumb_up"}})
	if status != http.StatusOK || !strings.Contains(body, `"inserted":1`) {
		t.Fatalf("thumb-up rejected: %d %s", status, body)
	}
	other := servertest.NewAIFixture(t)
	status, body = client.postJSON("/ai-feedback", []map[string]any{{"request_id": "r3", "entry_id": other.ID("Normal two"), "event_type": "thumb_down"}})
	if status != http.StatusOK || !strings.Contains(body, `"inserted":0`) {
		t.Fatalf("feedback on another user's entry must be ignored: %d %s", status, body)
	}

	for _, path := range []string{"/ai-digest", "/ai-briefing"} {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(client.get(path)))
		if err != nil {
			t.Fatal(err)
		}
		for _, vote := range []struct {
			title, direction, pressed, label string
		}{
			{"Normal one", "up", "true", "Undo"},
			{"Normal one", "down", "false", "Not for me"},
			{"Normal two", "up", "false", "Want more"},
			{"Normal two", "down", "true", "Undo"},
		} {
			button := doc.Find(fmt.Sprintf(`button[data-ai-thumb-%s="%d"]`, vote.direction, fixture.ID(vote.title)))
			if button.Length() != 1 || button.AttrOr("aria-pressed", "") != vote.pressed || button.Find(".icon-label").Text() != vote.label {
				t.Errorf("%s %q thumb-%s: expected one button with aria-pressed=%s and label %q, got %d with %q and %q",
					path, vote.title, vote.direction, vote.pressed, vote.label, button.Length(), button.AttrOr("aria-pressed", ""), button.Find(".icon-label").Text())
			}
			if vote.direction == "down" && button.AttrOr("data-ai-event", "") != "thumb_down" {
				t.Errorf("%s %q thumb-down has incorrect event", path, vote.title)
			}
		}
		for _, reason := range []string{"not_interested", "low_quality", "promotional", "duplicate"} {
			if doc.Find(`button[data-ai-reason="`+reason+`"]`).Length() == 0 {
				t.Errorf("%s reason picker is missing %q", path, reason)
			}
		}
		if doc.Find(`[data-ai-reason="clickbait"]`).Length() > 0 {
			t.Errorf("%s reason picker must not offer merged reasons", path)
		}
	}
}

func TestAISettingsSaveAndPushTest(t *testing.T) {
	fixture := servertest.NewAIFixture(t)
	client := login(t, fixture)

	values := url.Values{
		"embedding_url": {"http://embedding.example/v1"}, "embedding_model": {"qwen3-embedding"},
		"fold_threshold": {"0.7"}, "weak_negative_weight": {"0.2"}, "decay_half_life_days": {"30"},
		"daily_exploration_limit": {"3"}, "dedup_threshold": {"0.9"}, "dedup_window_hours": {"24"},
		"auto_read_folded_days": {"0"}, "push_daily_limit": {"5"}, "push_quiet_start": {"23"}, "push_quiet_end": {"7"},
		"push_channel_gotify": {"1"}, "interest_profile": {"Go and databases"}, "learned_interest_profile": {"Release notes"},
		"ai_enabled": {"1"}, "ai_provider_url": {"http://llm.example/v1"}, "ai_model": {"other-model", "backup"}, "ai_api_key": {"updated-key"},
		"ai_context_window": {"1000000", "65536"}, "ai_max_input_tokens": {"", "32768"}, "ai_max_output_tokens": {"128000", "4096"},
	}
	if status, _ := client.postForm("/ai-settings", values); status >= 400 {
		t.Fatalf("saving settings failed: %d", status)
	}
	settings, err := fixture.Store.AISettings(fixture.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if settings.FoldThreshold < 0.69 || settings.FoldThreshold > 0.71 || settings.InterestProfile != "Go and databases" || settings.LearnedInterestProfile != "Release notes" || settings.InterestProfileGeneratedAt == nil || !settings.InterestProfileEdited || settings.PushQuietStart != 23 || settings.DecayHalfLifeDays != 30 {
		t.Fatalf("settings not saved: %+v", settings)
	}

	provider, _ := fixture.Store.Integration(fixture.User.ID)
	if provider.AIProviderURL != "http://llm.example/v1" || !slices.Equal(provider.AIModels, []model.AIModel{{Name: "other-model", ContextWindow: 1000000, MaxOutputTokens: 128000}, {Name: "backup", ContextWindow: 65536, MaxInputTokens: 32768, MaxOutputTokens: 4096}}) || provider.AIAPIKey != "updated-key" {
		t.Fatalf("provider or deployment order/limits were not saved: %q %+v", provider.AIProviderURL, provider.AIModels)
	}

	page := client.get("/ai-settings")
	if !strings.Contains(page, `id="ai-learned-profile"`) || !strings.Contains(page, "Release notes") || strings.Contains(page, "%!") || !strings.Contains(page, "Pre-analysis comparison") || !strings.Contains(page, "at most 20% of training weight") || !strings.Contains(page, "Full model scores reached the threshold") {
		t.Error("missing or malformed profile/comparison")
	}
	values.Set("ai_api_key", "")
	values.Set("learned_interest_profile", "")
	if status, _ := client.postForm("/ai-settings", values); status >= 400 {
		t.Fatal(status)
	}
	retained, err := fixture.Store.Integration(fixture.User.ID)
	if err != nil || retained.AIAPIKey != "updated-key" || !slices.Equal(retained.AIModels, provider.AIModels) {
		t.Fatal("failed to retain saved key or models", err)
	}
	after, err := fixture.Store.AISettings(fixture.User.ID)
	if err != nil || after.LearnedInterestProfile != "" || after.InterestProfile != "Go and databases" {
		t.Fatal("deleting generated profile affected manual text", err)
	}
	values.Set("fold_threshold", "5")
	client.postForm("/ai-settings", values)
	settings, _ = fixture.Store.AISettings(fixture.User.ID)
	if settings.FoldThreshold > 0.71 {
		t.Fatal("an out-of-range value must be rejected, not saved or clamped")
	}

	// Test notification with the integration form as shown (unsaved token).
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	userIntegrations, _ := fixture.Store.Integration(fixture.User.ID)
	writer.WriteField("csrf", client.csrf)
	writer.WriteField("gotify_enabled", "1")
	writer.WriteField("gotify_url", userIntegrations.GotifyURL)
	writer.WriteField("gotify_token", "unsaved-token")
	writer.WriteField("ai_push_test_channel", "gotify")
	writer.Close()
	request, _ := http.NewRequest(http.MethodPost, client.base+"/ai-push-test", &form)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("X-Csrf-Token", client.csrf)
	response, err := client.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("push test failed: %d %s", response.StatusCode, body)
	}
	messages := fixture.Gotify.All()
	if len(messages) != 2 || !strings.Contains(messages[1], "test") {
		t.Fatalf("expected the test notification after the watch push, got %q", messages)
	}
	stored, _ := fixture.Store.Integration(fixture.User.ID)
	if stored.GotifyToken == "unsaved-token" {
		t.Fatal("testing must not save the form")
	}
	deliveries, _ := fixture.Store.RecentAIPushDeliveries(fixture.User.ID, 10)
	// Two entries matched the watch during the fixture backfill.
	if len(deliveries) != 2 {
		t.Fatalf("test notifications must not be recorded as deliveries, got %d", len(deliveries))
	}
}

// The AI provider moved to the AI settings page. Saving the Integrations
// page must not clear it, because that form no longer has its fields.
func TestIntegrationsSaveKeepsAIProvider(t *testing.T) {
	fixture := servertest.NewAIFixture(t)
	client := login(t, fixture)
	before, err := fixture.Store.Integration(fixture.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status, body := client.postForm("/integration", url.Values{"gotify_enabled": {"1"}, "gotify_url": {before.GotifyURL}, "gotify_token": {"token"}}); status >= 400 {
		t.Fatalf("saving integrations failed: %d %s", status, body)
	}
	after, err := fixture.Store.Integration(fixture.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.AIEnabled || after.AIProviderURL != before.AIProviderURL || after.AIAPIKey != before.AIAPIKey || !slices.Equal(after.AIModels, before.AIModels) {
		t.Fatalf("integrations save changed the AI provider: before %q %+v, after enabled=%v %q %+v", before.AIProviderURL, before.AIModels, after.AIEnabled, after.AIProviderURL, after.AIModels)
	}
	if !after.GotifyEnabled {
		t.Fatal("the integration form itself must still be saved")
	}
}

func TestAIFoldedReviewListsEveryFoldedEntryBorderlineFirst(t *testing.T) {
	fixture := servertest.NewAIFixture(t)
	fixture.FoldEntry(t, "Junk buy now", 0.95)
	fixture.FoldEntry(t, "Normal two", 0.61)
	fixture.FoldEntry(t, "Frankfurt server sale", 0.8)
	client := login(t, fixture)

	// The list only previews folded entries; they are not items of the
	// page, so "mark page as read" leaves them for the review page.
	digest := client.get("/ai-digest")
	if !strings.Contains(digest, `data-ai-folded-preview`) || !strings.Contains(digest, `href="/ai-folded"`) {
		t.Error("the AI page must preview folded entries and link to the review page")
	}
	if strings.Contains(digest, `data-ai-folded-id=`) {
		t.Error("previewed folded entries must not be marked read with the page")
	}

	review := client.get("/ai-folded")
	positions := make([]int, 0, 3)
	for _, title := range []string{"Normal two", "Frankfurt server sale", "Junk buy now"} {
		position := strings.Index(review, fmt.Sprintf(`data-ai-folded-id="%d"`, fixture.ID(title)))
		if position < 0 {
			t.Fatalf("review page is missing folded entry %q", title)
		}
		positions = append(positions, position)
	}
	if !slices.IsSorted(positions) {
		t.Errorf("folded entries must be sorted by probability of rejection, lowest first: %v", positions)
	}
	for _, expected := range []string{`data-ai-page="ai-folded"`, `data-ai-folded-section`, `data-action="markPageAsRead"`, fmt.Sprintf(`data-ai-unfold="%d"`, fixture.ID("Normal two")), fmt.Sprintf(`data-ai-thumb-down="%d"`, fixture.ID("Normal two"))} {
		if !strings.Contains(review, expected) {
			t.Errorf("review page is missing %q", expected)
		}
	}
	if strings.Contains(review, fmt.Sprintf(`data-ai-folded-id="%d"`, fixture.ID("Normal one"))) {
		t.Error("the review page must list folded entries only")
	}

	newest := client.get("/ai-folded/newest")
	if strings.Index(newest, fmt.Sprintf(`data-id="%d"`, fixture.ID("Frankfurt server sale"))) > strings.Index(newest, fmt.Sprintf(`data-id="%d"`, fixture.ID("Normal two"))) {
		t.Error("the newest order must list the latest published entry first")
	}

	feedReview := client.get(fmt.Sprintf("/feed/%d/ai-folded", fixture.FeedID))
	if !strings.Contains(feedReview, fmt.Sprintf(`data-ai-folded-id="%d"`, fixture.ID("Junk buy now"))) {
		t.Error("the feed review page must list the folded entries of the feed")
	}
	other := servertest.NewAIFixture(t)
	if status, _ := client.getStatus(fmt.Sprintf("/feed/%d/ai-folded", other.FeedID)); status != http.StatusNotFound {
		t.Errorf("another user's feed must not be reviewable, got %d", status)
	}

	// Reviewed folded entries are marked read and recorded as seen folded
	// entries, which never become training labels.
	reviewed := fixture.ID("Normal two")
	status, body := client.postJSON("/entry/status", map[string]any{
		"entry_ids": []int64{reviewed},
		"status":    "read",
		"ai_seen": map[string]any{
			"source": "page", "request_id": "review-req-1", "page": "ai-folded",
			"folded_entry_ids": []int64{reviewed}, "folded_expanded": true,
		},
	})
	if status != http.StatusOK {
		t.Fatalf("status update failed: %d %s", status, body)
	}
	events, err := fixture.Store.AIFeedbackEvents(fixture.User.ID, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].EntryID != reviewed || events[0].Context["folded"] != true {
		t.Fatalf("the reviewed entry must be one seen folded event, got %+v", events)
	}
}

func TestFoldedReviewSingleReadIsNotTrainingFeedback(t *testing.T) {
	f := servertest.NewAIFixture(t)
	id := f.ID("Junk buy now")
	f.FoldEntry(t, "Junk buy now", 0.95)
	c := login(t, f)
	c.get("/ai-folded")
	code, body := c.postJSON("/entry/status", map[string]any{"entry_ids": []int64{id}, "status": "read", "ai_seen": map[string]any{"source": "single", "request_id": "review-single", "page": "ai-folded", "folded_entry_ids": []int64{}, "folded_expanded": false}})
	if code != 200 {
		t.Fatal(code, body)
	}
	ev, err := f.Store.AIFeedbackEvents(f.User.ID, time.Now().Add(-time.Hour))
	if err != nil || len(ev) != 1 || ev[0].EntryID != id || ev[0].Context["folded"] != true {
		t.Fatal(err, ev)
	}
}
