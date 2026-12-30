// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/database"
	"miniflux.app/v2/internal/http/server/servertest"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

func briefingRound(t *testing.T, html string) int64 {
	t.Helper()
	match := regexp.MustCompile(`data-round="([0-9]+)"`).FindStringSubmatch(html)
	if len(match) != 2 {
		t.Fatal("missing briefing snapshot")
	}
	id, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil || id < 1 {
		t.Fatalf("invalid briefing round %v", match)
	}
	return id
}

func TestBriefingInlineSummaries(t *testing.T) {
	f := servertest.NewAIFixture(t)
	db, err := database.NewConnectionPool(os.Getenv("TEST_DATABASE_URL"), 1, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE users SET language='zh_CN', open_external_links_in_new_tab=false WHERE id=$1", f.User.ID); err != nil {
		t.Fatal(err)
	}
	summary := strings.Repeat("这份报告记录了完整的观测结果。", 12) + "最后一项数据仍待确认。"
	for i, title := range []string{"Normal one", "Normal two", "Frankfurt server sale"} {
		_, err := db.Exec(`UPDATE entry_ai_analysis SET rank_score=$1,
			analysis=analysis || jsonb_build_object('content_type','tutorial','topics',jsonb_build_array('research'),
			'summary',$2::text,'key_points',jsonb_build_array('补充说明'))
			WHERE entry_id=$3`, []float64{1, .15, .05}[i], summary+title, f.ID(title))
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.Exec(`WITH earlier AS (
		INSERT INTO entries(user_id,feed_id,title,url,hash,published_at,changed_at,author,content)
		SELECT $1,$2,'News '||n,'https://example.org/news/'||n,'news-'||n,now()-interval '30 hours',now(),'','新闻正文'
		FROM generate_series(1,67) AS n RETURNING id,user_id
	) INSERT INTO entry_ai_analysis(entry_id,user_id,analysis,analysis_schema_version)
	SELECT id,user_id,'{"summary":"早前报道","content_type":"news"}',1 FROM earlier`, f.User.ID, f.FeedID)
	if err != nil {
		t.Fatal(err)
	}
	c := login(t, f)
	if !strings.Contains(c.get("/ai-digest"), "item-meta-icons-ai-feedback") {
		t.Fatal("missing feedback buttons on the regular digest")
	}
	page := c.get("/ai-briefing?minutes=10")
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Find(".briefing-modes a[aria-current=page]").Text() != "10 分钟" || doc.Find("[data-briefing-action=minutes]").Length() != 0 ||
		doc.Find(".briefing-links .page-link").Length() != 3 || doc.Find(".briefing-finish .button-primary").Length() != 1 ||
		doc.Find(".briefing .items [data-save-briefing][data-read-eligible]").Length() != 74 {
		t.Fatal("unexpected reading controls, default duration or batch size")
	}
	confirmation := doc.Find(".briefing-confirm[hidden][aria-labelledby=briefing-confirm-question]")
	if doc.Find("[data-mark-briefing]:checked").Length() != 0 || doc.Find("[data-mark-briefing]").Length() != 1 ||
		!strings.Contains(confirmation.Find("#briefing-confirm-question").Text(), "收起") ||
		doc.Find(".briefing-finish [data-read-count]").Text() != "74" ||
		confirmation.Find("[data-briefing-action=read] [data-read-count]").Text() != "74" ||
		confirmation.Find("[data-briefing-action=cancel]").Text() != "取消" {
		t.Fatal("marking as read must be opt-in with a separate confirmation and cancel option")
	}
	for _, title := range []string{"Normal one", "Normal two", "Frankfurt server sale"} {
		row := doc.Find(fmt.Sprintf(`[data-briefing-id="%d"]`, f.ID(title)))
		titleID := fmt.Sprintf("entry-title-%d", f.ID(title))
		actions := row.ChildrenFiltered(".item-meta")
		if row.AttrOr("aria-labelledby", "") != titleID || row.AttrOr("tabindex", "") != "-1" ||
			row.Find(".item-header .item-title#"+titleID+" a").Text() != title ||
			actions.Find(".item-meta-info [data-feed-link]").AttrOr("href", "") != fmt.Sprintf("/feed/%d/entries", f.FeedID) ||
			actions.Find("time[datetime]").Text() == "" || actions.Find("[data-ai-original]").AttrOr("target", "") != "" ||
			actions.Find(`.item-meta-icons [aria-describedby="`+titleID+`"]`).Length() != 4 ||
			actions.Find(".item-meta-icons-ai-feedback button[data-label-active]").Length() != 2 {
			t.Fatalf("incorrect list controls or missing title association for %q", title)
		}
		if row.Length() != 1 || strings.TrimSpace(row.ChildrenFiltered(".briefing-summary").Text()) != summary+title ||
			row.ChildrenFiltered(".briefing-actions").Find("[data-ai-original]").Length() != 1 ||
			row.ChildrenFiltered("details").Find(".item-ai-key-points").Text() != "补充说明" {
			t.Fatalf("missing, duplicated or hidden summary or actions for %q", title)
		}
		if row.ParentsFiltered("details, [hidden]").Length() != 0 || row.Is("[hidden]") {
			t.Fatalf("reading the summary of %q must not require expanding a group", title)
		}
	}
	topic := doc.Find(".briefing-topic").Has(".category:contains('research')")
	if topic.Length() != 1 || topic.ChildrenFiltered(".briefing-article").Find(".briefing-title").Text() != "Normal two" ||
		topic.Find(".briefing-topic-heading small").Text() != "共 2 篇 · 重点 1 篇" ||
		topic.Find(".briefing-additional .briefing-title").Text() != "Frankfurt server sale" ||
		topic.Find(".briefing-highlight [data-readable]").Length() != 1 {
		t.Fatal("the lead and the lower-ranked article should both be readable, with only the lead highlighted")
	}
	if !strings.Contains(page, "较早发布的文章 (67)") || strings.Contains(page, "历史促销") || !strings.Contains(page, "不含 AI 折叠的文章") ||
		!strings.Contains(page, "折叠文章复查") || strings.Contains(page, "Junk buy now") {
		t.Fatal("incorrect label or folded content in the brief")
	}
	earlier := doc.Find("details.briefing-group").FilterFunction(func(_ int, group *goquery.Selection) bool {
		return group.ChildrenFiltered("summary").Text() == "Test feed (67)"
	})
	if earlier.Length() != 1 || earlier.ChildrenFiltered(".briefing-article").Length() != 67 ||
		earlier.Find("details").Length() != 0 || earlier.Find(".briefing-summary").Length() != 67 ||
		earlier.Find(".briefing-summary").Last().Find("span").Text() != "早前报道" {
		t.Fatal("older articles must be accessible with one expansion per feed")
	}
	if _, err := db.Exec("UPDATE users SET open_external_links_in_new_tab=true WHERE id=$1", f.User.ID); err != nil {
		t.Fatal(err)
	}
	short, err := goquery.NewDocumentFromReader(strings.NewReader(c.get("/ai-briefing?minutes=3")))
	if err != nil {
		t.Fatal(err)
	}
	if short.Find(".briefing-modes a[aria-current=page]").Text() != "3 分钟" || short.Find("[data-briefing-action=minutes]").Length() != 1 ||
		short.Find(`[data-ai-original][target="_blank"][rel~="noopener"]`).Length() != 74 {
		t.Fatal("non-default duration and original link preference should apply to all groups")
	}
}

func TestBriefingTopicHighlights(t *testing.T) {
	f := servertest.NewAIFixture(t)
	db, err := database.NewConnectionPool(os.Getenv("TEST_DATABASE_URL"), 1, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for title, rank := range map[string]float64{
		"Normal one": 1, "Normal two": .85, "Story A first": .6, "Story A copy": .5, "Frankfurt server sale": .05,
	} {
		if _, err := db.Exec("UPDATE entry_ai_analysis SET rank_score=$1 WHERE entry_id=$2", rank, f.ID(title)); err != nil {
			t.Fatal(err)
		}
	}
	// A tag unique to one article must not displace its primary subject.
	if _, err := db.Exec(`UPDATE entry_ai_analysis SET analysis=analysis || '{"topics":["testing","keyboards"]}'::jsonb
		WHERE entry_id=$1`, f.ID("Normal two")); err != nil {
		t.Fatal(err)
	}
	client := login(t, f)
	page := client.get("/ai-briefing?minutes=3")
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	topic := doc.Find(`.briefing-topic[aria-label="testing"]`)
	highlights := topic.ChildrenFiltered(".briefing-article")
	if topic.Length() != 1 || topic.Find(".category").Length() != 1 || highlights.Length() != 2 ||
		highlights.First().Find(".briefing-title").Text() != "Normal two" ||
		highlights.Last().ChildrenFiltered("header").Find(".briefing-title").Text() != "Story A first" {
		t.Fatalf("unexpected topic highlights: %s", highlights.Find(".briefing-title").Text())
	}
	additional := topic.Find(".briefing-additional > .briefing-article")
	if additional.Length() != 1 || additional.ParentsFiltered("details, [hidden]").Length() != 0 || additional.Is("[hidden]") ||
		additional.Find(".briefing-title").Text() != "Frankfurt server sale" ||
		strings.TrimSpace(additional.ChildrenFiltered(".briefing-summary").Text()) != "Summary of Frankfurt server sale" {
		t.Fatal("all independent stories need an inline title and summary even in the short brief")
	}
	if heading := topic.ChildrenFiltered(".briefing-topic-heading"); heading.Find(".category").Text() != "testing" ||
		heading.Find("small").Text() != "Total (3) · Highlights (2)" || topic.Find(".briefing-article .category").Length() != 0 {
		t.Fatal("the topic must label the whole group and count stories, not duplicate reports")
	}
	if filter := doc.Find("input[type=checkbox][data-topic-highlights]"); filter.Length() != 1 || filter.Is(":checked") {
		t.Fatal("showing only topic highlights must be opt-in for the whole page")
	}
	readable := topic.Find(".briefing-highlight [data-readable]")
	if readable.Length() != 2 || readable.First().Text() != "Summary of Normal two" ||
		readable.Last().Text() != "Two reports confirm a rate increase" {
		t.Fatalf("unexpected spoken highlights: %s", readable.Text())
	}
	sources := highlights.Last().ChildrenFiltered("details").Has(".briefing-article")
	if sources.Length() != 1 || sources.Is("[open]") || sources.Find(".briefing-title").Text() != "Story A copy" ||
		topic.Find(".briefing-article").Length() != 4 {
		t.Fatal("extra stories and alternate sources must stay separate and appear only once")
	}
	// Closed details can retain an offsetParent in Chromium. Keyboard
	// navigation relies on these rows having no layout box.
	const hiddenRows = ".briefing details:not([open])>.briefing-article"
	css := client.get(doc.Find("link[rel=stylesheet]").AttrOr("href", ""))
	if hidden := topic.Find(hiddenRows); hidden.Length() != 1 || hidden.Find(".briefing-title").Text() != "Story A copy" ||
		!strings.Contains(css, hiddenRows+"{display:none}") {
		t.Fatal("only alternate reports should be excluded from keyboard navigation")
	}
	sources.SetAttr("open", "")
	if topic.Find(hiddenRows).Length() != 0 {
		t.Fatal("expanding the sources should make all reports accessible")
	}
	citations := highlights.Last().Find(".briefing-citation")
	want := fmt.Sprintf("%d %d %s %s", f.ID("Normal one"), f.ID("Normal two"),
		citations.First().AttrOr("data-ai-open", ""), citations.Last().AttrOr("data-ai-open", ""))
	if got := strings.TrimSpace(doc.Find("[data-summarize]").AttrOr("data-summarize", "")); citations.Length() != 2 || got != want {
		t.Fatalf("synthesis sources %q, want %q", got, want)
	}

	// Even a story longer than the entire reading budget must remain
	// readable alongside lower-scoring stories in the same topic.
	longSummary := strings.Repeat("Full review. ", 70) + "Final finding."
	if _, err := db.Exec(`UPDATE entry_ai_analysis SET analysis=analysis || jsonb_build_object('summary',$1::text)
		WHERE entry_id=$2`, longSummary, f.ID("Normal two")); err != nil {
		t.Fatal(err)
	}
	doc, err = goquery.NewDocumentFromReader(strings.NewReader(client.get("/ai-briefing?minutes=3")))
	if err != nil {
		t.Fatal(err)
	}
	topic = doc.Find(`.briefing-topic[aria-label="testing"]`)
	additional = topic.Find(".briefing-additional > .briefing-article")
	if topic.Find(".briefing-topic-heading small").Text() != "Total (3) · Highlights (1)" ||
		additional.Length() != 2 || additional.ParentsFiltered("details, [hidden]").Length() != 0 || additional.Is("[hidden]") ||
		additional.First().Find(".briefing-title").Text() != "Normal two" ||
		strings.TrimSpace(additional.First().ChildrenFiltered(".briefing-summary").Text()) != longSummary ||
		additional.Last().Find(".briefing-title").Text() != "Frankfurt server sale" ||
		topic.Find(".briefing-highlight [data-readable]").Text() != "Two reports confirm a rate increase" {
		t.Fatal("the reading budget must limit narration without hiding or truncating other stories")
	}
}

func TestBriefingSnapshotAndUndo(t *testing.T) {
	f := servertest.NewAIFixture(t)
	c := login(t, f)
	digest := c.get("/ai-digest")
	if !strings.Contains(digest, "data-briefing-compare") || !strings.Contains(c.get("/unread"), "data-ai-track-opens") {
		t.Fatal("reader or tracking not enabled")
	}
	if strings.Contains(digest, "ai-generate-page-summary") || strings.Contains(digest, "ai-page-summary-url") || !regexp.MustCompile(`href="/ai-briefing"\s+data-page="ai-digest"`).MatchString(digest) {
		t.Fatal("expected a single reading entry point and no page generation")
	}
	before, err := f.Store.BriefingReport(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	page := c.get("/ai-briefing?minutes=3")
	afterLoad, err := f.Store.BriefingReport(f.User.ID)
	if err != nil || before.AnalysisCalls == 0 || before.AnalysisCalls != afterLoad.AnalysisCalls || before.AnalysisHits != afterLoad.AnalysisHits || afterLoad.Used != 0 || afterLoad.Requests != 0 {
		t.Fatalf("opening a brief must be local: before %+v after %+v err %v", before, afterLoad, err)
	}
	if strings.Count(page, "data-summarize=") != 1 || strings.Count(page, `class="briefing-citation"`) != 2 {
		t.Fatal("expected one synthesis action and two event sources")
	}
	for _, part := range []string{`data-minutes="3"`, "Normal one", "Story A copy", "VPS Tokyo offer", "data-summarize=", "data-read-briefing", "Two reports confirm a rate increase", "Article and event analysis", `href="/ai-digest"`, `href="/ai-folded"`, `href="/unread"`, `data-briefing-action="complete"`} {
		if !strings.Contains(page, part) {
			t.Errorf("missing %q", part)
		}
	}
	for _, part := range []string{"Junk buy now", "Broken article", "ZgotmplZ", "%!", "<no value>"} {
		if strings.Contains(page, part) {
			t.Errorf("unexpected %q", part)
		}
	}
	round := briefingRound(t, page)
	post := func(action string, entryID int64, want int) {
		t.Helper()
		status, body := c.postJSON("/ai-briefing", map[string]any{"action": action, "round_id": round, "entry_id": entryID})
		if status != want {
			t.Fatalf("%s: %d %s", action, status, body)
		}
	}
	check := func(title, status string) {
		t.Helper()
		e, err := f.Store.NewEntryQueryBuilder(f.User.ID).WithEntryIDs(f.ID(title)).GetEntry()
		if err != nil || e.Status != status {
			t.Fatalf("%s expected %s, got %v err %v", title, status, e, err)
		}
	}
	post("save", f.ID("Normal one"), 200)
	post("save", -1, 400)
	post("complete", 0, 200)
	post("complete", 0, 400)
	after := c.get("/ai-briefing")
	if !strings.Contains(after, "Normal one") || strings.Contains(after, "Normal two") || !strings.Contains(after, "VPS Tokyo offer") {
		t.Fatal("completion did not protect saved items and watches")
	}
	check("Normal two", model.EntryStatusUnread)
	post("undo", 0, 200)
	post("undo", 0, 400)
	round = briefingRound(t, c.get("/ai-briefing"))
	// Capture an older tab, save an item after capture and reclassify another.
	post("remove", f.ID("Normal one"), 200)
	f.FoldEntry(t, "Frankfurt server sale", .95)
	if err := f.Store.ToggleStarred(f.User.ID, f.ID("Story A first")); err != nil {
		t.Fatal(err)
	}
	post("read", 0, 200)
	for _, title := range []string{"Junk buy now", "Broken article", "Frankfurt server sale"} {
		check(title, model.EntryStatusUnread)
	}
	for _, title := range []string{"Normal one", "Normal two", "Story A first", "Story A copy", "VPS Tokyo offer", "Mega sale on hosting plans"} {
		check(title, model.EntryStatusRead)
	}
	if page := c.get("/ai-briefing"); strings.Contains(page, "data-briefing-id=") || strings.Contains(page, "data-mark-briefing") {
		t.Fatal("read recommendations or watch matches remained in the brief")
	}
	if err := f.Store.SetEntriesStatus(f.User.ID, []int64{f.ID("Normal two")}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	post("undo", 0, 200)
	check("Normal two", model.EntryStatusRead)
	for _, title := range []string{"Normal one", "Story A first", "Story A copy", "VPS Tokyo offer", "Mega sale on hosting plans"} {
		check(title, model.EntryStatusUnread)
	}
	events, err := f.Store.AIFeedbackEvents(f.User.ID, time.Time{})
	if err != nil || len(events) != 0 {
		t.Fatalf("briefing actions must not generate training events: %+v %v", events, err)
	}
	post("compare", 0, 200)
	post("compare", 0, 200)
	if needed, err := f.Store.NeedsBriefingComparison(f.User.ID); err != nil || needed {
		t.Fatalf("comparison missing %v", err)
	}
}

func TestBriefingReadSavedAndWatchedOnly(t *testing.T) {
	f := servertest.NewAIFixture(t)
	c := login(t, f)
	userID := f.User.ID
	kept, alreadyRead, watched := f.ID("Normal one"), f.ID("Normal two"), f.ID("VPS Tokyo offer")
	for _, id := range []int64{kept, alreadyRead, watched} {
		if err := f.Store.SaveBriefingArticle(userID, id, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Store.ToggleStarred(userID, kept); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetEntriesStatus(userID, []int64{alreadyRead}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	round := briefingRound(t, c.get("/ai-briefing"))
	if n, err := f.Store.CompleteBriefing(userID, round, false); err != nil || n != 3 {
		t.Fatalf("finish without reading changed %d ordinary entries: %v", n, err)
	}
	page := c.get("/ai-briefing")
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Find("[data-briefing-id]").Length() != 4 || doc.Find("[data-read-eligible]").Length() != 3 ||
		doc.Find("[data-briefing-action=read] [data-read-count]").Text() != "3" || doc.Find("[data-mark-briefing]").Length() != 0 {
		t.Fatal("only saved and watched items remain; offer a confirmed read for exactly the three unread rows")
	}
	round = briefingRound(t, page)
	if n, err := f.Store.CompleteBriefing(userID, round, true); err != nil || n != 3 {
		t.Fatalf("changed %d watched or saved entries: %v", n, err)
	}
	if _, err := f.Store.CompleteBriefing(userID, round, true); !errors.Is(err, storage.ErrBriefingExpired) {
		t.Fatalf("duplicate read was accepted: %v", err)
	}
	after, err := goquery.NewDocumentFromReader(strings.NewReader(c.get("/ai-briefing")))
	if err != nil {
		t.Fatal(err)
	}
	if after.Find("[data-briefing-id]").Length() != 3 || after.Find("details.briefing-group:not([open]) [data-save-briefing][aria-pressed=true]").Length() != 3 ||
		after.Find("[data-read-eligible], [data-briefing-action=read]").Length() != 0 {
		t.Fatal("read items must leave recommendations and remain only in the closed saved list")
	}
	starred, err := f.Store.NewEntryQueryBuilder(userID).WithEntryIDs(kept).GetEntry()
	if err != nil || starred == nil || !starred.Starred || starred.Status != model.EntryStatusRead {
		t.Fatalf("expected a read, still starred article, got %v %v", starred, err)
	}
	if err := f.Store.UndoBriefing(userID, round); err != nil {
		t.Fatal(err)
	}
	unread, err := f.Store.NewEntryQueryBuilder(userID).WithEntryIDs(kept, alreadyRead, watched, f.ID("Mega sale on hosting plans")).WithStatuses(model.EntryStatusUnread).GetEntryIDs()
	if err != nil || len(unread) != 3 {
		t.Fatalf("undo did not restore three changes: %v %v", unread, err)
	}
	for _, id := range unread {
		if id == alreadyRead {
			t.Fatal("undo touched an entry that was already read")
		}
	}
}

func TestBriefingReadRollbackAndRetry(t *testing.T) {
	f := servertest.NewAIFixture(t)
	userID := f.User.ID
	page := login(t, f).get("/ai-briefing")
	round := briefingRound(t, page)
	db, err := database.NewConnectionPool(os.Getenv("TEST_DATABASE_URL"), 1, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// A save in another tab changes retention, never the page's read set.
	if err := f.Store.SaveBriefingArticle(userID, f.ID("Normal one"), true); err != nil {
		t.Fatal(err)
	}
	// Fail after updating entries, while storing the IDs needed for undo.
	if _, err := db.Exec(fmt.Sprintf(`ALTER TABLE ai_briefing_rounds ADD CONSTRAINT test_briefing_read_undo_record
		CHECK (id <> %d OR cardinality(read_ids) = 0)`, round)); err != nil {
		t.Fatal(err)
	}
	_, readErr := f.Store.CompleteBriefing(userID, round, true)
	if _, err := db.Exec("ALTER TABLE ai_briefing_rounds DROP CONSTRAINT test_briefing_read_undo_record"); err != nil {
		t.Fatal(err)
	}
	if readErr == nil || !strings.Contains(readErr.Error(), "test_briefing_read_undo_record") {
		t.Fatalf("expected undo record failure, got %v", readErr)
	}
	check := func(want int) {
		t.Helper()
		var count int
		if err := db.QueryRow("SELECT count(*) FROM entries WHERE user_id=$1 AND status='read'", userID).Scan(&count); err != nil || count != want {
			t.Fatalf("read %d entries, want %d: %v", count, want, err)
		}
	}
	check(0)
	results := make(chan error, 2)
	for range 2 {
		go func() {
			n, err := f.Store.CompleteBriefing(userID, round, true)
			if err == nil && n != 7 {
				err = fmt.Errorf("retry changed %d entries, want 7", n)
			}
			results <- err
		}()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, storage.ErrBriefingExpired) {
		t.Fatalf("expected exactly one successful retry, got %v and %v", first, second)
	}
	check(7)
	if err := f.Store.UndoBriefing(userID, round); err != nil {
		t.Fatal(err)
	}
	check(0)
}

func TestBriefingProviderCacheAndIsolation(t *testing.T) {
	f := servertest.NewAIFixture(t)
	c := login(t, f)
	another := servertest.NewAIFixture(t)
	other := login(t, another)
	id := briefingRound(t, c.get("/ai-briefing"))
	for _, payload := range []map[string]any{
		{"action": "read", "round_id": id},
		{"action": "save", "entry_id": f.ID("Normal one")},
		{"action": "summarize", "entry_ids": []int64{f.ID("Normal one")}},
		{"action": "minutes", "minutes": 0},
		{"action": "complete", "entry_ids": []int64{f.ID("Normal two")}},
	} {
		if code, _ := other.postJSON("/ai-briefing", payload); code != 400 {
			t.Errorf("invalid operation succeeded %+v %d", payload, code)
		}
	}
	if code, _ := c.postJSON("/ai-briefing", map[string]any{"action": "minutes", "minutes": 3}); code != 200 || !strings.Contains(c.get("/ai-briefing"), `data-minutes="3"`) {
		t.Fatal("preference was not saved")
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Model     string
			MaxTokens int `json:"max_tokens"`
			Messages  []struct{ Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 || !strings.Contains(req.Messages[1].Content, "Summary of Normal one") {
			t.Error("model did not receive the expected summaries")
			http.Error(w, "invalid input", 400)
			return
		}
		n := 1
		if req.Model == "invalid" && req.MaxTokens == 800 {
			n = 99
		} else if req.Model != "valid" || req.MaxTokens != 400 {
			t.Errorf("unexpected deployment or limit: %s %d", req.Model, req.MaxTokens)
		}
		content, _ := json.Marshal(fmt.Sprintf(`{"points":[{"text":"Sourced finding","sources":[%d]}]}`, n))
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}],"usage":{"total_tokens":12}}`, content)
	}))
	defer server.Close()
	cfg, err := f.Store.Integration(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AIProviderURL = server.URL
	cfg.AIModels = []model.AIModel{{Name: "insufficient", ContextWindow: 32}, {Name: "invalid"}, {Name: "valid", MaxOutputTokens: 400}}
	if err = f.Store.UpdateIntegration(cfg); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"action": "summarize", "entry_ids": []int64{f.ID("Normal one"), f.ID("Normal two")}}
	if err := f.Store.SaveBriefingArticle(f.User.ID, f.ID("Normal one"), true); err != nil {
		t.Fatal(err)
	}
	for _, cached := range []bool{false, true} {
		code, body := c.postJSON("/ai-briefing", payload)
		if code != 200 || !strings.Contains(body, fmt.Sprintf(`"cached":%t`, cached)) || !strings.Contains(body, `"sources":[1]`) || !strings.Contains(body, "Sourced finding") {
			t.Fatalf("bad topic result %d %s", code, body)
		}
	}
	f.FoldEntry(t, "Normal one", .97)
	for _, ids := range [][]int64{nil, {f.ID("Normal one")}, {f.ID("Normal two"), f.ID("Normal two")}, {f.ID("VPS Tokyo offer")}} {
		if code, body := c.postJSON("/ai-briefing", map[string]any{"action": "summarize", "entry_ids": ids}); code != 400 {
			t.Errorf("invalid sources %v accepted %d %s", ids, code, body)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("expected two attempts including fallback, got %d", calls.Load())
	}
	report, err := f.Store.BriefingReport(f.User.ID)
	if err != nil || report.Requests != 2 || report.Tokens != 24 || report.CacheHits != 1 || report.Failures != 1 || report.Used != 2 {
		t.Fatalf("bad usage report %+v %v", report, err)
	}
	cfg.AIEnabled = false
	if err := f.Store.UpdateIntegration(cfg); err != nil {
		t.Fatal(err)
	}
	if code, _ := c.getStatus("/ai-briefing"); code != 404 {
		t.Fatalf("disabled reader returned %d", code)
	}
	if code, _ := c.postJSON("/ai-briefing", map[string]any{"action": "read", "round_id": id}); code != 400 {
		t.Fatalf("disabled action returned %d", code)
	}
}

func TestBriefingConcurrencyAndUsageLimit(t *testing.T) {
	f := servertest.NewAIFixture(t)
	userID := f.User.ID
	c := login(t, f)
	round := briefingRound(t, c.get("/ai-briefing"))
	const readers = 10
	type outcome struct {
		id  int64
		err error
	}
	claims := make(chan outcome, readers)
	completions := make(chan error, readers)
	for range readers {
		go func() {
			id, _, err := f.Store.ReserveBriefingGeneration(userID, "same-topic", "test")
			claims <- outcome{id, err}
		}()
		go func() {
			_, err := f.Store.CompleteBriefing(userID, round, false)
			completions <- err
		}()
	}
	reserved, completed := 0, 0
	for range readers {
		got := <-claims
		if got.id > 0 && got.err == nil {
			reserved++
		} else if !errors.Is(got.err, storage.ErrBriefingBusy) {
			t.Errorf("bad concurrent claim %+v", got)
		}
		if err := <-completions; err == nil {
			completed++
		} else if !errors.Is(err, storage.ErrBriefingExpired) {
			t.Errorf("bad concurrent completion %v", err)
		}
	}
	if reserved != 1 || completed != 1 {
		t.Fatalf("got %d claims, %d completions", reserved, completed)
	}
	for i := range readers {
		go func() {
			id, _, err := f.Store.ReserveBriefingGeneration(userID, fmt.Sprintf("topic-%d", i), "test")
			claims <- outcome{id, err}
		}()
	}
	for range readers {
		got := <-claims
		if got.id > 0 && got.err == nil {
			reserved++
		} else if !errors.Is(got.err, storage.ErrBriefingLimit) {
			t.Errorf("unexpected budget error %+v", got)
		}
	}
	if reserved != storage.BriefingRequestLimit {
		t.Fatalf("concurrent reservations %d", reserved)
	}
}

func TestBriefingPreviousCoverage(t *testing.T) {
	f := servertest.NewAIFixture(t)
	db, err := database.NewConnectionPool(os.Getenv("TEST_DATABASE_URL"), 1, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	agePrevious := func(days int) {
		t.Helper()
		_, err := db.Exec(`UPDATE entries SET published_at=(SELECT published_at FROM entries WHERE id=$1)-make_interval(days=>$2) WHERE id=$3 AND user_id=$4`, f.ID("Story A copy"), days, f.ID("Story A first"), f.User.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	agePrevious(7)
	if err := f.Store.SetEntriesStatus(f.User.ID, []int64{f.ID("Story A first")}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	list, _, err := f.Store.BriefingArticles(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, a := range list {
		if a.PreviousID != 0 {
			found++
			if a.ID != f.ID("Story A copy") || a.PreviousID != f.ID("Story A first") || a.Previous != "Summary of Story A first" {
				t.Fatalf("wrong previous coverage %+v", a)
			}
		}
	}
	if found != 1 {
		t.Fatalf("expected a single continuation, got %d", found)
	}
	agePrevious(8)
	list, _, err = f.Store.BriefingArticles(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) == 0 {
		t.Fatal("missing current coverage")
	}
	for _, a := range list {
		if a.PreviousID != 0 || a.Previous != "" {
			t.Fatalf("expired source included %+v", a)
		}
	}
}

func TestBriefingObservationWindows(t *testing.T) {
	f := servertest.NewAIFixture(t)
	db, err := database.NewConnectionPool(os.Getenv("TEST_DATABASE_URL"), 1, 2, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	userID := f.User.ID
	change := func(q string, args ...any) {
		t.Helper()
		result, err := db.Exec(q, args...)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("expected one change, got %d (%v)", n, err)
		}
	}
	a, b, c := f.ID("Normal one"), f.ID("Normal two"), f.ID("Story A first")
	brief := &airanking.Briefing{Minutes: 3, EntryIDs: []int64{a, b, c}, Selected: []int64{a, b}, Baseline: []int64{a, c}}
	shadow, err := f.Store.StartBriefing(userID, brief, true)
	if err != nil || shadow <= 0 {
		t.Fatalf("missing comparison %d %v", shadow, err)
	}
	if id, err := f.Store.StartBriefing(userID, brief, true); id != 0 || err != nil {
		t.Fatalf("duplicate comparison %d %v", id, err)
	}
	if _, err := f.Store.CompleteBriefing(userID, shadow, true); !errors.Is(err, storage.ErrBriefingExpired) {
		t.Fatalf("mutable comparison: %v", err)
	}
	if report, err := f.Store.BriefingReport(userID); err != nil || report.Samples != 0 {
		t.Fatalf("premature results %+v %v", report, err)
	}
	change(`UPDATE ai_briefing_rounds SET started_at=now()-interval '25 hours' WHERE id=$1 AND user_id=$2`, shadow, userID)
	if needed, err := f.Store.NeedsBriefingComparison(userID); err != nil || !needed {
		t.Fatalf("expired comparison %v %v", needed, err)
	}
	// Insert times relative to the snapshot. Opens before and at the end of
	// the 24-hour window, on other pages, and repeats must not inflate counts.
	for i, event := range []struct {
		entry int64
		page  string
		hours int
	}{
		{a, "ai-digest", 0}, {a, "ai-digest", 1}, {b, "ai-digest", 23}, {c, "ai-digest", -1}, {c, "ai-digest", 24}, {c, "briefing", 1},
	} {
		change(`INSERT INTO ai_feedback_events(user_id,entry_id,event_type,context,request_id,created_at)
   SELECT user_id,$1,'opened',jsonb_build_object('page',$2::text),$3,started_at+make_interval(hours=>$4)
   FROM ai_briefing_rounds WHERE id=$5 AND user_id=$6`, event.entry, event.page, fmt.Sprintf("comparison-%d", i), event.hours, shadow, userID)
	}
	report, err := f.Store.BriefingReport(userID)
	if err != nil || report.Samples != 2 || report.SelectedOpens != 2 || report.BaselineOpens != 1 || report.Overlap != 1 || report.Picks != 0 {
		t.Fatalf("wrong comparison %+v %v", report, err)
	}

	expired, err := f.Store.StartBriefing(userID, brief, false)
	if err != nil {
		t.Fatal(err)
	}
	change(`UPDATE ai_briefing_rounds SET started_at=now()-interval '24 hours' WHERE id=$1`, expired)
	if _, err := f.Store.CompleteBriefing(userID, expired, true); !errors.Is(err, storage.ErrBriefingExpired) {
		t.Fatalf("stale snapshot accepted %v", err)
	}
	id, err := f.Store.StartBriefing(userID, brief, false)
	if err != nil {
		t.Fatal(err)
	}
	events := []model.AIFeedbackEvent{}
	for i, entry := range []int64{a, a, c} {
		events = append(events, model.AIFeedbackEvent{EntryID: entry, Type: airanking.EventOpened, Context: map[string]any{"page": "briefing", "source": "detail"}, RequestID: fmt.Sprintf("reading-%d", i)})
	}
	if inserted, err := f.Store.InsertAIFeedbackEvents(userID, events); err != nil || len(inserted) != 3 {
		t.Fatalf("missing opens %v %v", inserted, err)
	}
	if changed, err := f.Store.CompleteBriefing(userID, id, false); err != nil || changed != 3 {
		t.Fatalf("completion %d %v", changed, err)
	}
	report, err = f.Store.BriefingReport(userID)
	if err != nil || report.UndoID != id || report.Completed != 1 || report.Picks != 2 || report.PickOpens != 1 {
		t.Fatalf("wrong completed report %+v %v", report, err)
	}
	change(`UPDATE ai_briefing_rounds SET completed_at=now()-interval '24 hours',started_at=now()-interval '25 hours' WHERE id=$1`, id)
	if err := f.Store.UndoBriefing(userID, id); !errors.Is(err, storage.ErrBriefingExpired) {
		t.Fatalf("stale undo accepted %v", err)
	}

	generation, _, err := f.Store.ReserveBriefingGeneration(userID, "news", "model")
	if err != nil {
		t.Fatal(err)
	}
	change(`UPDATE ai_briefing_generations SET started_at=now()-interval '90 seconds' WHERE id=$1`, generation)
	retry, _, err := f.Store.ReserveBriefingGeneration(userID, "news", "model")
	if err != nil || retry <= generation {
		t.Fatalf("stuck reservation %d %v", retry, err)
	}
	content := []byte(`[{"text":"news","sources":[1]}]`)
	if err := f.Store.FinishBriefingGeneration(userID, retry, content, 5); err != nil {
		t.Fatal(err)
	}
	change(`UPDATE ai_briefing_generations SET started_at=now()-interval '24 hours' WHERE id=$1`, retry)
	if used, err := f.Store.BriefingRequestCount(userID); err != nil || used != 1 {
		t.Fatalf("wrong rolling cost %d %v", used, err)
	}
	if claim, cached, err := f.Store.ReserveBriefingGeneration(userID, "news", "model"); err != nil || claim != 0 || !strings.Contains(string(cached), "news") {
		t.Fatalf("cache miss %d %s %v", claim, cached, err)
	}
	change(`UPDATE ai_briefing_generations SET started_at=now()-interval '7 days' WHERE id=$1`, retry)
	if claim, cached, err := f.Store.ReserveBriefingGeneration(userID, "news", "model"); err != nil || claim <= retry || cached != nil {
		t.Fatalf("expired cache %d %s %v", claim, cached, err)
	}
}

func TestBriefingBatchBoundariesAndRetention(t *testing.T) {
	f := servertest.NewAIFixture(t)
	userID := f.User.ID
	db, err := database.NewConnectionPool(os.Getenv("TEST_DATABASE_URL"), 1, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	saved, discard := f.ID("Normal one"), f.ID("Normal two")
	if err := f.Store.SaveBriefingArticle(userID, saved, true); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetEntriesStatus(userID, []int64{saved, discard}, model.EntryStatusRead); err != nil {
		t.Fatal(err)
	}
	if err := f.Store.FlushHistory(userID); err != nil {
		t.Fatal(err)
	}
	kept, err := f.Store.NewEntryQueryBuilder(userID).WithEntryIDs(saved, discard).GetEntries()
	if err != nil || len(kept) != 1 || kept[0].ID != saved {
		t.Fatalf("incorrect history retention %v %v", kept, err)
	}
	insert := func(count int, prefix string) {
		t.Helper()
		result, err := db.Exec(`WITH batch AS (
   INSERT INTO entries(user_id,feed_id,title,url,hash,published_at,changed_at)
   SELECT $1,$2,$3::text||n,'https://example.org/'||n,$3::text||n,now()-n*interval '1 second',now()
   FROM generate_series(1,$4::int) AS n RETURNING id,user_id
  ) INSERT INTO entry_ai_analysis(entry_id,user_id,analysis,analysis_schema_version)
    SELECT id,user_id,'{"summary":"Daily bulletin","content_type":"news","topics":["current"]}',1 FROM batch`, userID, f.FeedID, prefix, count)
		if err != nil {
			t.Fatal(err)
		}
		if changed, err := result.RowsAffected(); err != nil || int(changed) != count {
			t.Fatalf("inserted %d, expected %d, err %v", changed, count, err)
		}
	}
	insert(601, "backlog")
	page := login(t, f).get("/ai-briefing")
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	header := doc.Find("#page-header-title small").Text()
	count := doc.Find(".briefing-finish [data-read-count]").Text()
	if header != "This batch 602 of 606" || count != "602" {
		t.Fatalf("inconsistent unread counts in heading %q and action %q", header, count)
	}
	list, total, err := f.Store.BriefingArticles(userID)
	if err != nil {
		t.Fatal(err)
	}
	first := airanking.BuildBriefing(list, nil, time.Now(), 10)
	if total != 606 || len(first.EntryIDs) != 600 || len(first.Watches) != 2 || len(first.Later) != 1 || first.Later[0].ID != saved {
		t.Fatalf("unexpected batch total=%d entries=%d watched=%d saved=%d", total, len(first.EntryIDs), len(first.Watches), len(first.Later))
	}
	round := briefingRound(t, page)
	insert(1, "just arrived")
	if changed, err := f.Store.CompleteBriefing(userID, round, true); err != nil || changed != 602 {
		t.Fatalf("read %d err %v", changed, err)
	}
	remaining, total, err := f.Store.BriefingArticles(userID)
	if err != nil || total != 5 || len(remaining) != 6 {
		t.Fatalf("remaining %d total %d err %v", len(remaining), total, err)
	}
	for _, a := range remaining {
		if a.Title == "just arrived1" {
			return
		}
	}
	t.Fatal("new arrival marked read")
}

func TestFoldedReviewAnalyzeExcerpt(t *testing.T) {
	f := servertest.NewAIFixture(t)
	c := login(t, f)
	uid := f.User.ID
	cfg, err := f.Store.Integration(uid)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := f.Store.AISettings(uid)
	if err != nil {
		t.Fatal(err)
	}
	settings.EmbeddingURL = ""
	if err := f.Store.UpdateAISettings(settings); err != nil {
		t.Fatal(err)
	}
	var entries model.Entries
	for i := range 9 {
		e := model.NewEntry()
		e.Title, e.Content, e.Date = fmt.Sprintf("Brief note %d", i), "<p>Original text</p>", time.Now()
		e.Hash = fmt.Sprintf("review-note-%d", i)
		e.URL = "https://example.org/" + e.Hash
		if inserted, err := f.Store.InsertEntryForFeed(uid, f.FeedID, e); !inserted || err != nil {
			t.Fatalf("insert note %d: %v", i, err)
		}
		entries = append(entries, e)
	}
	integration.SummarizeEntries(f.Store, entries, cfg, "en_US")
	usage := func() storage.BriefingReport {
		t.Helper()
		report, err := f.Store.BriefingReport(uid)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	before := usage()
	path := fmt.Sprintf("/ai-folded/%d/analyze", entries[0].ID)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(c.get("/ai-folded")))
	if err != nil {
		t.Fatal(err)
	}
	row := doc.Find(fmt.Sprintf(`[data-ai-folded-id="%d"]`, entries[0].ID))
	if doc.Find("[data-ai-analyze-url]").Length() != 9 || row.Find("details summary").Text() != "Source excerpt" ||
		row.Find("details .ai-compact-summary").Text() != "Original text" ||
		row.Find("details button").AttrOr("data-ai-analyze-url", "") != path ||
		row.Find("details button").Text() != "Generate AI summary" ||
		!strings.Contains(row.Find(".ai-compact-meta").Text(), "AI screening of title and excerpt") ||
		row.Find("[data-ai-unfold]").Length() != 1 {
		t.Fatalf("incorrect review row: %s", row.Text())
	}
	if !strings.Contains(c.get("/ai-briefing"), "Screening included in totals · Requests 1 · Excerpts 9 · Spot checks 0 · Watch matches found 0") {
		t.Fatal("screening missing from the usage report")
	}
	other := login(t, servertest.NewAIFixture(t))
	if status, _ := other.postJSON(path, nil); status != http.StatusNotFound {
		t.Fatalf("cross-user access: %d", status)
	}
	for _, id := range []int64{0, -1, f.ID("Broken article")} {
		if status, _ := c.postJSON(fmt.Sprintf("/ai-folded/%d/analyze", id), nil); status != http.StatusNotFound {
			t.Fatalf("expected 404 for entry %d, got %d", id, status)
		}
	}
	if after := usage(); after.AnalysisCalls != before.AnalysisCalls || after.AnalysisHits != before.AnalysisHits || after.ScreenedExcerpts != 9 {
		t.Fatalf("review or invalid requests generated summaries: %+v", after)
	}
	// Two tabs request the same excerpt while the provider is answering.
	target, err := url.Parse(cfg.AIProviderURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			http.Error(w, "unexpected provider request", http.StatusInternalServerError)
			return
		}
		close(started)
		<-release
		proxy.ServeHTTP(w, r)
	}))
	defer server.Close()
	cfg.AIProviderURL = server.URL
	if err := f.Store.UpdateIntegration(cfg); err != nil {
		t.Fatal(err)
	}
	type result struct {
		status int
		body   string
	}
	generate := func() result {
		status, body := c.postJSON(path, map[string]any{})
		return result{status, body}
	}
	done := make(chan result, 1)
	go func() { done <- generate() }()
	select {
	case <-started:
	case reply := <-done:
		close(release)
		t.Fatalf("provider was not called: %+v", reply)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("provider timed out")
	}
	second := generate()
	close(release)
	first := <-done
	var summary struct{ Summary string }
	if second.status != http.StatusConflict || first.status != http.StatusOK || json.Unmarshal([]byte(first.body), &summary) != nil || summary.Summary != "Summary of Brief note 0" {
		t.Fatalf("concurrent responses: %+v %+v", first, second)
	}
	if retry := generate(); retry != first || calls.Load() != 1 {
		t.Fatalf("retry: %+v provider calls %d", retry, calls.Load())
	}
	if after := usage(); after.AnalysisCalls != before.AnalysisCalls+1 || after.AnalysisHits != before.AnalysisHits || after.ScreenedExcerpts != 8 {
		t.Fatalf("unexpected generation usage: %+v", after)
	}
	if page := c.get("/ai-folded"); strings.Contains(page, path) || strings.Count(page, "data-ai-analyze-url=") != 8 {
		t.Fatal("completed article still offers generation or another button was removed")
	}
	e, err := f.Store.NewEntryQueryBuilder(uid).WithEntryIDs(entries[0].ID).GetEntry()
	if err != nil || e == nil || e.Status != model.EntryStatusUnread || e.AISummary != summary.Summary {
		t.Fatalf("wrong read state or summary: %+v %v", e, err)
	}
	if events, err := f.Store.AIFeedbackEvents(uid, time.Time{}); err != nil || len(events) != 0 {
		t.Fatalf("review generated feedback: %+v %v", events, err)
	}
	next := fmt.Sprintf("/ai-folded/%d/analyze", entries[1].ID)
	if status, body := c.postJSON(next, nil); status != http.StatusBadGateway || strings.Contains(body, "unexpected provider request") || !strings.Contains(c.get("/ai-folded"), next) || usage().ScreenedExcerpts != 8 {
		t.Fatalf("failed upgrade lost excerpt or exposed provider error: %d %s", status, body)
	}
	cfg.AIEnabled = false
	if err := f.Store.UpdateIntegration(cfg); err != nil {
		t.Fatal(err)
	}
	if status, _ := c.postJSON(next, nil); status != http.StatusForbidden || calls.Load() != 2 {
		t.Fatalf("disabled AI accepted request: %d, calls %d", status, calls.Load())
	}
}
