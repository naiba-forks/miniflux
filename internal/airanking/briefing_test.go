// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBriefingPreferenceStrengthAndRecency(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	topics := map[int64][]string{1: {"Go"}, 2: {"SQL"}, 3: {"web"}, 4: {"ops"}, 5: {"music"}, 6: {"cloud"}}
	events := []FeedbackEvent{
		{EntryID: 1, CreatedAt: now, Type: EventOpened, OpenSource: "detail"},
		{EntryID: 1, CreatedAt: now.AddDate(0, 0, -3), Type: EventOpened, OpenSource: "original"},
		{EntryID: 1, CreatedAt: now.AddDate(0, 0, -2), Type: EventOpened, OpenSource: "original"},
		{EntryID: 2, CreatedAt: now, Type: EventSeenMarkedRead, SingleRead: true},
		{EntryID: 3, CreatedAt: now, Type: EventOpened, OpenSource: "detail"},
		{EntryID: 4, CreatedAt: now.Add(-time.Hour), Type: EventThumbDown, Reason: ReasonNotInterested},
		{EntryID: 4, CreatedAt: now, Type: EventOpened, OpenSource: "original"},
		{EntryID: 5, CreatedAt: now.Add(time.Second), Type: EventThumbUp},
		{EntryID: 6, CreatedAt: now, Type: EventThumbDown, Reason: ReasonLowQuality},
	}
	p := BriefingPreferences(events, topics, now)
	if len(p) != 3 || math.Abs(p["go"].recent-.4) > 1e-6 || p["go"].long <= .7 || p["web"].recent != .7 || p["ops"].long > -.99 {
		t.Fatalf("bad interests %+v", p)
	}
	if p.adjustment(nil) != 0 || p.adjustment([]string{"Go"}) <= 0 || p.adjustment([]string{"ops"}) >= 0 {
		t.Fatalf("bad adjustment %+v", p)
	}
	events = append(events, FeedbackEvent{EntryID: 4, CreatedAt: now, Type: EventThumbDownRevoked})
	if again := BriefingPreferences(events, topics, now); again["ops"].recent != .8 {
		t.Fatalf("lost fallback %+v", again)
	}
	if stale := BriefingPreferences(events, topics, now.AddDate(0, 0, 60)); stale["web"].recent > .001 || stale["web"].long != .35 {
		t.Fatalf("bad decay %+v", stale)
	}
}

func TestBriefingPartitionAndBudget(t *testing.T) {
	now := time.Now()
	if b := BuildBriefing(nil, nil, now, 0); len(b.EntryIDs) != 0 || b.Minutes != 10 {
		t.Fatalf("empty brief %+v", b)
	}
	input := make([]BriefingArticle, 40)
	for i := range input {
		input[i] = BriefingArticle{ID: int64(i + 1), FeedID: int64(i%5 + 1), Rank: .95 - .01*float64(i), Title: "News", Published: now, Collected: now,
			Analysis: Analysis{Summary: strings.Repeat("闻", 100), ContentType: ContentTypeNews, Topics: []string{string(rune('a' + i%7))}, Originality: 3, InfoDensity: 3, WritingQuality: 3}}
	}
	input[0].Watch = true
	input[1].Later = true
	input[2].Published = now.Add(-24*time.Hour - time.Nanosecond)
	input[3].Explore = true
	input[4].ClusterID = 7
	input[5].ClusterID = 7
	input[6].Published = now.Add(-24 * time.Hour)
	input[7].Published = now.Add(-60 * 24 * time.Hour)
	input[7].Analysis.ContentType = ContentTypeTutorial
	short := BuildBriefing(input, nil, now, 3)
	full := BuildBriefing(input, nil, now, 10)
	if len(short.Picks) != 3 || len(full.Picks) != 5 || len(short.Groups) >= len(full.Groups) || len(short.Older) != 1 || short.Older[0].ID != 3 {
		t.Fatalf("unexpected budget %v %v, groups %d/%d, older %v", short.Selected, full.Selected, len(short.Groups), len(full.Groups), short.Older)
	}
	if len(short.Later) != 1 || len(short.Watches) != 1 || len(short.Explore) != 1 || len(short.Baseline) != len(short.Picks) || short.Baseline[0] != 3 || slices.Contains(short.Selected, int64(3)) {
		t.Fatal("protected and old entries not separated")
	}
	seen := map[int64]bool{}
	lists := [][]*BriefingArticle{short.Watches, short.Later, short.Explore, short.Picks, short.Other, short.Older}
	for _, g := range short.Groups {
		lists = append(lists, g.Items)
	}
	for _, list := range lists {
		for _, a := range list {
			if seen[a.ID] || a.Analysis.Summary != input[a.ID-1].Analysis.Summary {
				t.Fatalf("duplicate article or changed summary %d", a.ID)
			}
			seen[a.ID] = true
			for _, related := range a.Related {
				if seen[related.ID] || related.ClusterID == 0 || related.ClusterID != a.ClusterID {
					t.Fatalf("incorrect event merge %d", related.ID)
				}
				seen[related.ID] = true
			}
		}
	}
	if len(seen) != len(input) || len(short.EntryIDs) != 38 || slices.Contains(short.EntryIDs, int64(1)) || slices.Contains(short.EntryIDs, int64(2)) {
		t.Fatal("entry loss or unexpected ordinary progress list")
	}
	if ids := short.UnreadIDs(); len(ids) != len(input) || !slices.Contains(ids, int64(1)) || !slices.Contains(ids, int64(2)) {
		t.Fatal("the explicit page read must cover every unread section")
	}
	feeds := map[int64]bool{}
	clusters := map[int64]bool{}
	for _, a := range short.Picks {
		if feeds[a.FeedID] || (a.ClusterID != 0 && clusters[a.ClusterID]) {
			t.Fatal("diversity cap broken")
		}
		feeds[a.FeedID], clusters[a.ClusterID] = true, true
	}
}

func TestBriefingDoesNotForcePicks(t *testing.T) {
	now := time.Now()
	input := []BriefingArticle{
		{ID: 1, Published: now, Collected: now, Rank: 1, Analysis: Analysis{ContentType: ContentTypePromotion}},
		{ID: 2, Published: now, Collected: now, Rank: 0},
		{ID: 3, Published: now, Collected: now, Rank: .6, Previous: "same", Analysis: Analysis{Summary: "same", ContentType: ContentTypeNews}},
	}
	b := BuildBriefing(input, nil, now, 3)
	if len(b.Picks) != 0 || len(b.Baseline) != 0 || len(b.EntryIDs) != 3 {
		t.Fatalf("forced recommendation %+v", b)
	}
}

func TestBriefingOlderArticlesByFeed(t *testing.T) {
	var stack BriefingStack
	if len(stack.ByFeed()) != 0 {
		t.Fatal("empty list must not create source groups")
	}
	// Feed names may collide. Keep all 67 articles in the first feed together.
	for i := range 70 {
		feed := int64(42)
		if i%25 == 0 {
			feed = 7
		}
		stack = append(stack, &BriefingArticle{ID: int64(i + 1), FeedID: feed, Feed: "News"})
	}
	groups := stack.ByFeed()
	if len(groups) != 2 || len(groups[0]) != 3 || len(groups[1]) != 67 {
		t.Fatalf("incorrect source groups %v", groups)
	}
	for i, feed := range []int64{7, 42} {
		var want BriefingStack
		for _, item := range stack {
			if item.FeedID == feed {
				want = append(want, item)
			}
		}
		if !slices.Equal(groups[i], want) {
			t.Fatalf("incorrect order or missing item for %d", feed)
		}
	}
}

func TestBriefingOlderTimeBoundaries(t *testing.T) {
	now := time.Now()
	for _, kind := range []string{ContentTypeNews, ContentTypePromotion, ContentTypeTutorial} {
		for _, tc := range []struct {
			age, delay time.Duration
			stale      bool
		}{
			{72 * time.Hour, 24 * time.Hour, false},
			{72*time.Hour + time.Nanosecond, time.Hour, true},
			{30 * time.Hour, 24*time.Hour + time.Nanosecond, true},
			{96 * time.Hour, 48 * time.Hour, true},
		} {
			published := now.Add(-tc.age)
			article := BriefingArticle{ID: 11, Published: published, Collected: published.Add(tc.delay), Analysis: Analysis{ContentType: kind, Summary: "A report"}}
			b := BuildBriefing([]BriefingArticle{article}, nil, now, 10)
			wantOlder := tc.stale && kind != ContentTypeTutorial
			if (len(b.Older) == 1) != wantOlder || !slices.Equal(b.EntryIDs, []int64{11}) || len(b.Older)+len(b.Other) != 1 {
				t.Errorf("unexpected placement for %q age %v delay %v: %+v", kind, tc.age, tc.delay, b)
			}
		}
	}
}

func TestBriefingFullSummaryBudget(t *testing.T) {
	now := time.Now()
	// In a three-minute brief, a 300-character summary, one title character and
	// row overhead leave 455 characters for the topic heading and first article.
	first := BriefingArticle{ID: 1, FeedID: 1, Rank: 1, Title: "甲", Published: now, Collected: now, Analysis: Analysis{Summary: strings.Repeat("文", 300)}}
	topic := BriefingArticle{ID: 2, FeedID: 2, Title: "乙", Published: now, Collected: now, Analysis: Analysis{Summary: strings.Repeat("文", 428), Topics: []string{"云端"}}}
	b := BuildBriefing([]BriefingArticle{first, topic}, nil, now, 3)
	if !slices.Equal(b.Selected, []int64{1}) || len(b.Groups) != 1 || len(b.Other) != 0 || !slices.Equal(b.HighlightIDs(12), []int64{1, 2}) {
		t.Fatalf("exact budget must fit: %+v", b)
	}
	topic.Analysis.Summary += "长"
	short := BuildBriefing([]BriefingArticle{first, topic}, nil, now, 3)
	if len(short.Groups) != 0 || len(short.Other) != 1 || short.Other[0].Analysis.Summary != topic.Analysis.Summary || !slices.Equal(short.HighlightIDs(12), []int64{1}) {
		t.Fatalf("oversized article missing or truncated: %+v", short)
	}
	full := BuildBriefing([]BriefingArticle{first, topic}, nil, now, 10)
	if len(full.Groups) != 1 || full.Groups[0].Items[0].Analysis.Summary != topic.Analysis.Summary {
		t.Fatalf("missing full topic summary %+v", full)
	}
	first.Explore = true
	if explore := BuildBriefing([]BriefingArticle{first, topic}, nil, now, 3); len(explore.Explore) != 1 || len(explore.Groups) != 0 || len(explore.Other) != 1 {
		t.Fatalf("exploration ignored summary length %+v", explore)
	}
}

func TestBriefingEventReadingCost(t *testing.T) {
	a := BriefingArticle{Title: "更新", Analysis: Analysis{Summary: "最新摘要"}, EventText: "事件进展", PreviousID: 9, Previous: strings.Repeat("旧", 150)}
	if got := a.readingCost(); got != 24+2+4+4+12+150 {
		t.Fatalf("cost of complete update %d", got)
	}
	a.EventText = a.Analysis.Summary
	if got := a.readingCost(); got != 24+2+4+12+150 {
		t.Fatalf("duplicate summary charged twice: %d", got)
	}
}

func TestBriefingDoesNotConflateTopicsAndEvents(t *testing.T) {
	now := time.Now()
	input := make([]BriefingArticle, 5)
	for i := range input {
		input[i] = BriefingArticle{ID: int64(i + 1), Published: now, Collected: now, Analysis: Analysis{ContentType: ContentTypeNews, Topics: []string{"Earth"}}}
	}
	input[0].ClusterID, input[1].ClusterID = 14, 14
	input[3].Analysis.ContentType = ContentTypeTutorial
	input[4].Title = strings.Repeat("长", 1000)
	input[4].Explore = true
	b := BuildBriefing(input, nil, now, 3)
	if len(b.Explore) != 0 || len(b.Groups) != 2 || len(b.Groups[0].Items) != 3 || len(b.Groups[1].Items) != 1 || b.Groups[1].Items[0].ID != 4 {
		t.Fatalf("incorrect story groups %+v", b)
	}
	if b.Groups[0].Items[0].ID != 3 || b.Groups[0].Items[1].ID != 5 || !slices.Equal(b.HighlightIDs(12), []int64{3, 4}) {
		t.Fatal("only the fitting leads should be sent for synthesis")
	}
	if last := b.Groups[0].Items[2]; last.ID != 2 || len(last.Related) != 1 || last.Related[0].ID != 1 {
		t.Fatalf("wrong representative %#v", last)
	}
}

func TestBriefingHighlightsIndependentStoriesOnOneTopic(t *testing.T) {
	now := time.Now()
	var input []BriefingArticle
	for i, rank := range []float64{1, .95, .8, .75, .7, .1} {
		input = append(input, BriefingArticle{
			ID: int64(i + 1), FeedID: 1, Rank: rank, Published: now, Collected: now,
			Analysis: Analysis{ContentType: ContentTypeNews, Topics: []string{"Science"}},
		})
	}
	input[3].ClusterID, input[4].ClusterID = 8, 8
	input[4].Analysis.Event = &EventUpdate{Text: "New measurements", SourceIDs: []int64{5, 4}}
	b := BuildBriefing(input, nil, now, 10)
	if !slices.Equal(b.Selected, []int64{1, 2}) || len(b.Groups) != 1 || len(b.Groups[0].Items) != 3 {
		t.Fatalf("unexpected picks or story grouping: %+v", b)
	}
	if got := b.HighlightIDs(12); !slices.Equal(got, []int64{1, 2, 5, 4, 3}) {
		t.Fatalf("expected the update and the other independent story, got %v", got)
	}
	group := b.Groups[0]
	if len(group.Highlights()) != 2 || group.Highlights()[0].ID != 4 || group.Highlights()[1].ID != 3 ||
		len(group.Highlights()[0].Related) != 1 || group.Highlights()[0].Related[0].ID != 5 ||
		len(group.Additional()) != 1 || group.Additional()[0].ID != 6 {
		t.Fatalf("unexpected topic partition: %+v", group)
	}
	if !slices.Equal(b.HighlightIDs(4), []int64{1, 2, 5, 4}) || !slices.Equal(b.EntryIDs, []int64{1, 2, 3, 4, 5, 6}) {
		t.Fatal("source limit or completion snapshot changed")
	}
}

func TestBriefingPrimaryTopicSurvivesBatchChanges(t *testing.T) {
	a := &BriefingArticle{AnalysisVersion: AnalysisSchemaVersion}
	if got := briefingTopic(a, nil); got != "" {
		t.Fatalf("unexpected topic for an unlabelled article: %q", got)
	}
	a.Analysis.Topics = []string{"photo editing", "portraits", "desktop"}
	for _, counts := range []map[string]int{
		{"photo editing": 1, "portraits": 2, "desktop": 8},
		{"photo editing": 5, "portraits": 1, "desktop": 2},
	} {
		if got := briefingTopic(a, counts); got != "photo editing" {
			t.Fatalf("secondary tag %q displaced the project purpose with counts %v", got, counts)
		}
	}
}

func TestBriefingGroupsOlderAnalysesByProjectPurpose(t *testing.T) {
	now := time.Now()
	var input []BriefingArticle
	for i, topics := range [][]string{
		{"open source", "photo editing", "landscapes"},
		{"open source", "photo editing", "portraits"},
		{"open source", "backup"},
		{"open source", "feed reader"},
		{"open source"},
	} {
		input = append(input, BriefingArticle{ID: int64(i + 1), Published: now, Collected: now, AnalysisVersion: 1,
			Analysis: Analysis{Topics: topics, ContentType: ContentTypeReview}})
	}
	// Extra reports of one story must not make its tags more general.
	input[0].ClusterID, input[0].Rank = 1, .1
	for i := range 5 {
		copy := input[0]
		copy.ID = int64(6 + i)
		copy.Rank = 0
		copy.Analysis.Topics = []string{"photo editing"}
		input = append(input, copy)
	}
	b := BuildBriefing(input, nil, now, 10)
	groups := map[string]BriefingStack{}
	for _, group := range b.Groups {
		groups[group.Topic] = group.Items
	}
	if len(b.Groups) != 4 || len(groups["photo editing"]) != 2 || len(groups["backup"]) != 1 ||
		len(groups["feed reader"]) != 1 || len(groups["open source"]) != 1 || groups["open source"][0].ID != 5 {
		t.Fatalf("expected independent subjects under a common label, got %v", groups)
	}
	if len(groups["photo editing"][0].Related)+len(groups["photo editing"][1].Related) != 5 {
		t.Fatal("related sources should remain with their own story")
	}
}

func TestBriefingTopicStoryBudget(t *testing.T) {
	now := time.Now()
	// One pick, two topic stories and one topic heading cost exactly 780.
	var input []BriefingArticle
	for i, size := range []int{230, 230, 900, 246} {
		input = append(input, BriefingArticle{
			ID: int64(i + 1), FeedID: 1, Rank: 1 - .1*float64(i), Published: now, Collected: now,
			Analysis: Analysis{Summary: strings.Repeat("文", size), Topics: []string{"科技"}},
		})
	}
	short := BuildBriefing(input, nil, now, 3)
	if !slices.Equal(short.HighlightIDs(12), []int64{1, 2, 4}) || len(short.Groups) != 1 ||
		len(short.Groups[0].Additional()) != 1 || short.Groups[0].Additional()[0].ID != 3 {
		t.Fatalf("missing exact fit after a long story: %+v", short)
	}
	input[3].Analysis.Summary += "字"
	short = BuildBriefing(input, nil, now, 3)
	if !slices.Equal(short.HighlightIDs(12), []int64{1, 2}) || len(short.Groups) != 1 ||
		len(short.Groups[0].Additional()) != 2 || short.Groups[0].Additional()[0].ID != 3 || short.Groups[0].Additional()[1].ID != 4 {
		t.Fatalf("over budget or reordered additional stories: %+v", short)
	}
	full := BuildBriefing(input, nil, now, 10)
	if !slices.Equal(full.HighlightIDs(12), []int64{1, 2, 3, 4}) || len(full.Groups) != 1 ||
		len(full.Groups[0].Additional()) != 0 || len(full.Groups[0].Highlights()) != 2 || full.Groups[0].Highlights()[1].Analysis.Summary != input[3].Analysis.Summary {
		t.Fatalf("long brief omitted or truncated a story: %+v", full)
	}
}

func TestBriefingTopicCompetition(t *testing.T) {
	story := func(id int64, topic string, score float64) *BriefingArticle {
		return &BriefingArticle{ID: id, Score: score, Analysis: Analysis{Topics: []string{topic}}}
	}
	counts := map[string]int{"a": 2, "b": 1}
	for _, tc := range []struct {
		name          string
		limit, budget int
		otherScore    float64
		want          []int64
	}{
		{"empty budget", 2, 0, .8, nil},
		{"no groups", 0, 100, .8, nil},
		{"close scores favor coverage", 2, 50, .77, []int64{1, 3}},
		{"strong second story", 2, 50, .2, []int64{1, 2}},
		{"limit counts groups only", 1, 100, .77, []int64{1, 2}},
		{"display order follows topic", 2, 74, .77, []int64{1, 2, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b Briefing
			b.organizeTopics(BriefingStack{story(1, "A", .9), story(2, "A", .8), story(3, "B", tc.otherScore)}, counts, tc.limit, tc.budget)
			if got := b.HighlightIDs(12); !slices.Equal(got, tc.want) {
				t.Fatalf("highlighted %v, want %v", got, tc.want)
			}
			total := len(b.Other)
			for _, group := range b.Groups {
				total += len(group.Highlights()) + len(group.Additional())
			}
			if total != 3 || len(b.Groups) > tc.limit {
				t.Fatalf("unexpected topic partition: %+v", b)
			}
		})
	}
	// With four slots, a second story on B beats the similarly scored
	// third story on A. Another 24 characters are enough to show both.
	stories := BriefingStack{story(1, "A", .95), story(2, "B", .91), story(3, "A", .89), story(4, "A", .88), story(5, "B", .86)}
	for _, tc := range []struct {
		budget int
		want   []int64
	}{
		{98, []int64{1, 3, 2, 5}},
		{122, []int64{1, 3, 4, 2, 5}},
	} {
		var b Briefing
		b.organizeTopics(stories, map[string]int{"a": 3, "b": 2}, 2, tc.budget)
		if got := b.HighlightIDs(12); !slices.Equal(got, tc.want) {
			t.Fatalf("budget %d highlighted %v, want %v", tc.budget, got, tc.want)
		}
	}
	promotion, exploration := story(2, "A", .8), story(3, "A", .7)
	promotion.Analysis.ContentType, exploration.Explore = ContentTypePromotion, true
	var b Briefing
	b.organizeTopics(BriefingStack{story(1, "A", .9), promotion, exploration, story(4, "A", .45), story(5, "A", .449)}, counts, 1, 2600)
	if !slices.Equal(b.HighlightIDs(12), []int64{1, 4}) || len(b.Groups) != 1 || len(b.Groups[0].Additional()) != 3 {
		t.Fatalf("unexpected eligibility for additional stories: %+v", b)
	}
}

func TestBriefingHabitualOpensAndVotes(t *testing.T) {
	now := time.Now()
	var events []FeedbackEvent
	topics := map[int64][]string{}
	for i := int64(1); i <= 40; i++ {
		topics[i] = []string{"same"}
		events = append(events, FeedbackEvent{EntryID: i, Type: EventOpened, OpenSource: "original", CreatedAt: now})
	}
	topics[41] = []string{"vote"}
	events = append(events, FeedbackEvent{EntryID: 41, Type: EventThumbUp, CreatedAt: now})
	p := BriefingPreferences(events, topics, now)
	if math.Abs(p["same"].long-16) > .0001 || p["vote"].recent != 1 || p.adjustment([]string{"same"}) > .15 {
		t.Fatalf("unbounded implicit interest or weakened explicit vote: %+v", p)
	}
}
