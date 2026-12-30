// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// The briefing is a separate reader. Its weights never affect automatic folds.
type BriefingArticle struct {
	ID, FeedID, ClusterID               int64
	Title, Feed, URL                    string
	Published, Collected                time.Time
	Analysis                            Analysis
	AnalysisVersion                     int
	Rank                                float64
	Watch, Later, Explore, Read, Folded bool
	PreviousID                          int64
	Previous                            string
	Score                               float64
	Up, Down                            bool
	Related                             BriefingStack
	EventText                           string
	Citations                           []BriefingCitation
}

type BriefingCitation struct {
	Number int
	ID     int64
	Title  string
}

// Only the latest report may supply an update. A split, fold, removal,
// or change in reading history invalidates the original comparison.
func (a *BriefingArticle) attachEvent() {
	if a.ClusterID == 0 {
		return
	}
	latest := a
	visible := map[int64]*BriefingArticle{a.ID: a}
	for _, item := range a.Related {
		visible[item.ID] = item
		if item.Published.After(latest.Published) || (item.Published.Equal(latest.Published) && item.ID > latest.ID) {
			latest = item
		}
	}
	event := latest.Analysis.Event
	if event == nil || event.Text == "" || len(event.SourceIDs) == 0 || event.PreviousID != latest.PreviousID || event.PreviousID != a.PreviousID {
		return
	}
	var citations []BriefingCitation
	for _, id := range event.SourceIDs {
		item := visible[id]
		if item == nil || item.Folded || item.PreviousID != event.PreviousID {
			return
		}
		citations = append(citations, BriefingCitation{len(citations) + 1, id, item.Title})
		delete(visible, id)
	}
	a.EventText, a.Citations = event.Text, citations
}

type BriefingGroup struct {
	Topic                string
	Items                BriefingStack
	highlightCount, next int
}

// The reading budget selects highlights for synthesis and narration.
// Every independent story in a selected topic is available inline.
func (g BriefingGroup) Highlights() BriefingStack { return g.Items[:g.highlightCount] }
func (g BriefingGroup) Additional() BriefingStack { return g.Items[g.highlightCount:] }

type Briefing struct {
	Minutes                      int
	Watches, Picks, Explore      []*BriefingArticle
	Later, Older, Other          BriefingStack
	Groups                       []BriefingGroup
	EntryIDs, Baseline, Selected []int64
	Total                        int
}

// EntryIDs tracks ordinary progress. An explicit page read also covers
// watch matches and the unread part of the saved list, outside that budget.
func (b Briefing) UnreadIDs() []int64 {
	ids := slices.Clip(b.EntryIDs)
	for _, group := range []BriefingStack{b.Watches, b.Later} {
		for _, a := range group {
			if !a.Read {
				ids = append(ids, a.ID)
			}
		}
	}
	return ids
}

type topicInterest struct {
	recent, long float64
}
type BriefingInterests map[string]topicInterest

func openWeight(source string) float64 {
	switch source {
	case "original":
		return .8
	case "detail":
		return .7
	default:
		return .5
	}
}

// Keep the strongest open per article. A more recent weak open must not
// refresh the date of a stronger one or overrule an explicit decision.
func BriefingPreferences(events []FeedbackEvent, topics map[int64][]string, now time.Time) BriefingInterests {
	var past []FeedbackEvent
	opens := make(map[int64]FeedbackEvent)
	for _, e := range events {
		if e.EntryID <= 0 || e.CreatedAt.After(now) {
			continue
		}
		if e.Type != EventOpened {
			past = append(past, e)
		} else if prev, ok := opens[e.EntryID]; !ok || openWeight(e.OpenSource) > openWeight(prev.OpenSource) ||
			(openWeight(e.OpenSource) == openWeight(prev.OpenSource) && e.CreatedAt.Before(prev.CreatedAt)) {
			opens[e.EntryID] = e
		}
	}
	for _, e := range opens {
		past = append(past, e)
	}
	labels := BuildLabels(past, 0)
	// Keep occasional deliberate opens useful even for a reader who never
	// votes. Reduce their influence for habitual openers.
	openScale := math.Min(1, 20/math.Max(1, float64(len(opens))))
	interests := BriefingInterests{}
	for _, l := range labels {
		if !l.topicPreference() {
			continue
		}
		weight := l.Weight
		if l.Source == EventOpened {
			weight = openScale * openWeight(opens[l.EntryID].OpenSource)
		}
		if l.Y == 1 {
			weight = -weight
		}
		for _, topic := range topics[l.EntryID] {
			key := strings.ToLower(topic)
			score := interests[key]
			score.recent += weight * DecayWeight(l.Time, now, 3)
			score.long += weight * DecayWeight(l.Time, now, 60)
			interests[key] = score
		}
	}
	return interests
}

func (p BriefingInterests) adjustment(topics []string) float64 {
	var total float64
	for _, topic := range topics {
		score := p[strings.ToLower(topic)]
		total += .09*math.Tanh(score.recent/2) + .06*math.Tanh(score.long/4)
	}
	return total / float64(max(1, len(topics)))
}

// Account for the text visible before the reader opens extra points or sources.
func (a *BriefingArticle) readingCost() int {
	cost := utf8.RuneCountInString(a.Title) + utf8.RuneCountInString(a.Analysis.Summary) + 24
	if a.EventText != a.Analysis.Summary {
		cost += utf8.RuneCountInString(a.EventText)
	}
	if a.PreviousID != 0 {
		cost += utf8.RuneCountInString(a.Previous) + 12
	}
	return cost
}

func (a *BriefingArticle) priority(now time.Time, interests BriefingInterests) float64 {
	halfLife := 7
	switch a.Analysis.ContentType {
	case ContentTypeNews, ContentTypePromotion:
		halfLife = 1
	case ContentTypeTutorial, ContentTypeReview:
		halfLife = 30
	}
	score := .65*a.Rank + .20*a.Analysis.QualityScore() + .15*DecayWeight(a.Published, now, halfLife) + interests.adjustment(a.Analysis.Topics)
	if a.Previous != "" && a.Previous == a.Analysis.Summary {
		score -= .4
	}
	if a.Analysis.ContentType == ContentTypeQuestion && now.Sub(a.Published) < 3*time.Hour {
		score -= .15
	}
	return score
}

func (a *BriefingArticle) worthHighlighting() bool {
	return a.Score >= .45 && !a.Explore && a.Analysis.ContentType != ContentTypePromotion
}

func briefingTopic(a *BriefingArticle, counts map[string]int) string {
	// Since schema 2, the first label is the main subject. Its meaning
	// must stay stable when other articles enter or leave the batch.
	if a.AnalysisVersion >= 2 && len(a.Analysis.Topics) > 0 {
		return a.Analysis.Topics[0]
	}
	// Older analyses have unordered labels. Prefer a shared subtopic
	// over an umbrella label or an article-specific tag.
	var specific, shared string
	least, repeated, widest := math.MaxInt, math.MaxInt, 0
	for _, topic := range a.Analysis.Topics {
		n := counts[strings.ToLower(topic)]
		if n == 0 {
			continue
		}
		widest = max(widest, n)
		if n < least {
			specific, least = topic, n
		}
		if n > 1 && n < repeated {
			shared, repeated = topic, n
		}
	}
	if repeated < widest {
		return shared
	}
	return specific
}

// BuildBriefing partitions the complete snapshot. Watches and saved reading
// are independent of the reading budget.
func BuildBriefing(input []BriefingArticle, interests BriefingInterests, now time.Time, minutes int) Briefing {
	if minutes != 3 {
		minutes = 10
	}
	b := Briefing{Minutes: minutes}
	var pool []*BriefingArticle
	for i := range input {
		article := input[i]
		a := &article
		a.Related, a.Citations, a.EventText = nil, nil, ""
		if (a.Read && !a.Later) || (a.Folded && !a.Later && !a.Watch) {
			continue
		}
		if a.Later && (a.Read || !a.Watch) {
			b.Later = append(b.Later, a)
			continue
		}
		if a.Watch {
			b.Watches = append(b.Watches, a)
			continue
		}
		b.EntryIDs = append(b.EntryIDs, a.ID)
		a.Score = a.priority(now, interests)
		pool = append(pool, a)
	}
	sort.Slice(pool, func(i, j int) bool {
		if pool[i].Rank == pool[j].Rank {
			return pool[i].ID > pool[j].ID
		}
		return pool[i].Rank > pool[j].Rank
	})
	baseline := append([]*BriefingArticle(nil), pool...)
	sort.SliceStable(pool, func(i, j int) bool { return pool[i].Score > pool[j].Score })
	// Budget picks, topic highlights and exploration, including time to scan each row.
	// Additional stories, sources and a reader's watches are extra.
	budget := minutes * 260
	limit, perFeed, groupLimit := 5, 2, 12
	if minutes == 3 {
		limit, perFeed, groupLimit = 3, 1, 4
	}
	feeds := map[int64]int{}
	topics := map[string]int{}
	representatives := map[int64]*BriefingArticle{}
	var leads, rest []*BriefingArticle
	for _, a := range pool {
		news := a.Analysis.ContentType == ContentTypeNews
		if (news || a.Analysis.ContentType == ContentTypePromotion) && (a.Collected.Sub(a.Published) > 24*time.Hour || now.Sub(a.Published) > 72*time.Hour) {
			b.Older = append(b.Older, a)
			continue
		}
		// A topic may contain many distinct stories. Merge only actual
		// cluster members, leaving every source directly accessible.
		if a.ClusterID != 0 {
			if first := representatives[a.ClusterID]; first != nil {
				first.Related = append(first.Related, a)
				continue
			}
			representatives[a.ClusterID] = a
		}
		leads = append(leads, a)
	}
	// Count independent stories, not copies or archived reports.
	counts := map[string]int{}
	for _, a := range leads {
		for _, topic := range a.Analysis.Topics {
			counts[strings.ToLower(topic)]++
		}
		a.attachEvent()
		if a.EventText != "" {
			a.Score += .06
		}
	}
	sort.SliceStable(leads, func(i, j int) bool { return leads[i].Score > leads[j].Score })
	for _, a := range leads {
		cost := a.readingCost()
		if a.Explore && len(b.Explore) < min(2, minutes/3) && budget >= cost {
			b.Explore = append(b.Explore, a)
			budget -= cost
			continue
		}
		topic := strings.ToLower(briefingTopic(a, counts))
		if a.worthHighlighting() &&
			len(b.Picks) < limit && feeds[a.FeedID] < perFeed && (topic == "" || topics[topic] < perFeed) &&
			budget >= cost {
			b.Picks = append(b.Picks, a)
			b.Selected = append(b.Selected, a.ID)
			feeds[a.FeedID]++
			topics[topic]++
			budget -= cost
		} else {
			rest = append(rest, a)
		}
	}
	// Use equal-sized lists and avoid giving duplicate coverage extra votes.
	clusters := map[int64]bool{}
	for _, a := range baseline {
		if len(b.Baseline) >= len(b.Selected) {
			break
		}
		if a.ClusterID != 0 && clusters[a.ClusterID] {
			continue
		}
		b.Baseline = append(b.Baseline, a.ID)
		clusters[a.ClusterID] = true
	}
	b.organizeTopics(rest, counts, groupLimit, budget)
	return b
}

// Build groups before selecting the visible ones. A high-ranked individual
// article should not displace a whole developing story on every visit.
func (b *Briefing) organizeTopics(rest []*BriefingArticle, counts map[string]int, limit, budget int) {
	type groupKey struct {
		topic string
		news  bool
	}
	indices := map[groupKey]int{}
	var candidates []BriefingGroup
	for _, a := range rest {
		topic := briefingTopic(a, counts)
		if topic == "" {
			if a.EventText != "" || a.PreviousID != 0 {
				candidates = append(candidates, BriefingGroup{Items: BriefingStack{a}})
			} else {
				b.Other = append(b.Other, a)
			}
			continue
		}
		key := groupKey{strings.ToLower(topic), a.Analysis.ContentType == ContentTypeNews}
		idx, ok := indices[key]
		if !ok {
			idx = len(candidates)
			indices[key] = idx
			candidates = append(candidates, BriefingGroup{Topic: topic})
		}
		candidates[idx].Items = append(candidates[idx].Items, a)
	}
	priority := func(g BriefingGroup) float64 {
		// Bound the coverage bonus. Repeated reporting must not dominate.
		return g.Items[0].Score + .07*math.Log2(float64(min(len(g.Items), 8)))
	}
	sort.SliceStable(candidates, func(i, j int) bool { return priority(candidates[i]) > priority(candidates[j]) })
	for _, group := range candidates {
		if len(b.Groups) < limit {
			budget = b.expandTopics(budget, priority(group))
			if cost := group.nextStoryCost(budget); cost > 0 {
				group.highlightNext()
				b.Groups = append(b.Groups, group)
				budget -= cost
				continue
			}
		}
		b.Other = append(b.Other, group.Items...)
	}
	b.expandTopics(budget, math.Inf(-1))
}

// Let a strong story outrank a weaker new topic. When scores are close,
// prefer covering more topics before adding depth to any one of them.
func (b *Briefing) expandTopics(budget int, nextTopicScore float64) int {
	for budget > 0 {
		bestScore := nextTopicScore
		var best *BriefingGroup
		var bestCost int
		for i := range b.Groups {
			g := &b.Groups[i]
			cost := g.nextStoryCost(budget)
			if cost == 0 {
				continue
			}
			score := g.Items[g.next].Score - .07*math.Log2(float64(g.highlightCount+1))
			if score > bestScore {
				best, bestScore, bestCost = g, score, cost
			}
		}
		if best == nil {
			break
		}
		best.highlightNext()
		budget -= bestCost
	}
	return budget
}

// The budget only shrinks. Skip unaffordable stories once, even if several
// other topics get a turn before this one. Charge for the topic label once.
func (g *BriefingGroup) nextStoryCost(budget int) int {
	titleCost := 0
	if g.highlightCount == 0 {
		titleCost = utf8.RuneCountInString(g.Topic)
	}
	for ; g.next < len(g.Items); g.next++ {
		article := g.Items[g.next]
		if g.highlightCount > 0 && !article.worthHighlighting() {
			continue
		}
		cost := titleCost + article.readingCost()
		if cost <= budget {
			return cost
		}
	}
	return 0
}

// Keep additional stories in score order after the highlights.
func (g *BriefingGroup) highlightNext() {
	article := g.Items[g.next]
	copy(g.Items[g.highlightCount+1:g.next+1], g.Items[g.highlightCount:g.next])
	g.Items[g.highlightCount] = article
	g.highlightCount++
	g.next++
}

// HighlightIDs returns sources for picks and topic highlights in display order.
// Showing additional stories inline must not include them in synthesis.
func (b Briefing) HighlightIDs(limit int) []int64 {
	var ids []int64
	add := func(a *BriefingArticle) {
		if len(a.Citations) == 0 {
			ids = append(ids, a.ID)
			return
		}
		for _, citation := range a.Citations {
			ids = append(ids, citation.ID)
		}
	}
	for _, a := range b.Picks {
		add(a)
	}
	for _, group := range b.Groups {
		for _, a := range group.Highlights() {
			add(a)
		}
	}
	return ids[:min(max(0, limit), len(ids))]
}

type BriefingStack []*BriefingArticle

// Keep the first appearance of each feed and the ordering within each feed.
func (stack BriefingStack) ByFeed() []BriefingStack {
	var result []BriefingStack
	byFeed := make(map[int64]int)
	for _, a := range stack {
		index, ok := byFeed[a.FeedID]
		if !ok {
			index = len(result)
			byFeed[a.FeedID] = index
			result = append(result, nil)
		}
		result[index] = append(result[index], a)
	}
	return result
}
