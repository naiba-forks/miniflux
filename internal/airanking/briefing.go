// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking

import (
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// The briefing is a separate reader. Its weights never affect automatic folds.
type BriefingArticle struct {
	ID, FeedID, ClusterID                  int64
	Title, Feed, URL                       string
	Published, Collected                   time.Time
	Analysis                               Analysis
	Rank                                   float64
	Watch, Later, Explore, Starred, Folded bool
	PreviousID                             int64
	Previous                               string
	Score                                  float64
	Preview                                string
	Up, Down                               bool
	Related                                BriefingStack
	EventText                              string
	Citations                              []BriefingCitation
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
	a.Preview = briefingText(event.Text, 90)
}

type BriefingGroup struct {
	Topic string
	Items BriefingStack
	Lead  string
}

type Briefing struct {
	Minutes                      int
	Watches, Picks, Explore      []*BriefingArticle
	Later, Older, Other          BriefingStack
	Groups                       []BriefingGroup
	EntryIDs, Baseline, Selected []int64
	Total                        int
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

func briefingText(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit-1]) + "…"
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

func briefingTopic(a *BriefingArticle, counts map[string]int) string {
	best := ""
	for _, v := range a.Analysis.Topics {
		if counts[strings.ToLower(v)] > counts[strings.ToLower(best)] {
			best = v
		}
	}
	return best
}

// BuildBriefing partitions the complete snapshot. Watches and saved reading
// are independent of the reading budget and never enter the bulk action.
func BuildBriefing(input []BriefingArticle, interests BriefingInterests, now time.Time, minutes int) Briefing {
	if minutes != 3 {
		minutes = 10
	}
	b := Briefing{Minutes: minutes}
	var pool []*BriefingArticle
	counts := map[string]int{}
	for i := range input {
		article := input[i]
		a := &article
		a.Related, a.Citations, a.EventText = nil, nil, ""
		a.Preview = briefingText(a.Analysis.Summary, 90)
		if a.Folded && !a.Later && !a.Watch {
			continue
		}
		if a.Later && !a.Watch {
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
		for _, topic := range a.Analysis.Topics {
			counts[strings.ToLower(topic)]++
		}
	}
	sort.Slice(pool, func(i, j int) bool {
		if pool[i].Rank == pool[j].Rank {
			return pool[i].ID > pool[j].ID
		}
		return pool[i].Rank > pool[j].Rank
	})
	baseline := append([]*BriefingArticle(nil), pool...)
	sort.SliceStable(pool, func(i, j int) bool { return pool[i].Score > pool[j].Score })
	// Budget the visible text, including a small scanning cost per row.
	// Details, source articles and a reader's watches are extra.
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
	for _, a := range leads {
		a.attachEvent()
		if a.EventText != "" {
			a.Score += .06
		}
	}
	sort.SliceStable(leads, func(i, j int) bool { return leads[i].Score > leads[j].Score })
	for _, a := range leads {
		if a.Explore && len(b.Explore) < min(2, minutes/3) && budget >= utf8.RuneCountInString(a.Title)+20 {
			b.Explore = append(b.Explore, a)
			budget -= utf8.RuneCountInString(a.Title) + 20
			continue
		}
		topic := strings.ToLower(briefingTopic(a, counts))
		cost := utf8.RuneCountInString(a.Title) + utf8.RuneCountInString(a.Preview) + 24
		if a.PreviousID != 0 {
			cost += min(80, utf8.RuneCountInString(a.Previous)) + 12
		}
		if a.Score >= .45 && !a.Explore && a.Analysis.ContentType != ContentTypePromotion &&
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
	b.organizeTopics(rest, counts, min(groupLimit, max(0, budget/140)))
	return b
}

// Build groups before selecting the visible ones. A high-ranked individual
// article should not displace a whole developing story on every visit.
func (b *Briefing) organizeTopics(rest []*BriefingArticle, counts map[string]int, limit int) {
	type groupKey struct {
		topic string
		news  bool
	}
	indices := map[groupKey]int{}
	var candidates []BriefingGroup
	for _, a := range rest {
		topic := briefingTopic(a, counts)
		if topic == "" && (a.EventText != "" || a.PreviousID != 0) {
			topic = briefingText(a.Title, 60)
		}
		if topic == "" {
			b.Other = append(b.Other, a)
			continue
		}
		key := groupKey{strings.ToLower(topic), a.Analysis.ContentType == ContentTypeNews}
		idx, ok := indices[key]
		if !ok {
			idx = len(candidates)
			indices[key] = idx
			lead := briefingText(a.Title, 80)
			if key.news || a.EventText != "" || a.PreviousID != 0 {
				lead = a.Preview
			}
			candidates = append(candidates, BriefingGroup{Topic: topic, Lead: lead})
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
			b.Groups = append(b.Groups, group)
		} else {
			b.Other = append(b.Other, group.Items...)
		}
	}
}

// HighlightIDs returns only the sources of visible highlights in display
// order. Never send collapsed groups, watches or saved items by accident.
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
		add(group.Items[0])
	}
	return ids[:min(max(0, limit), len(ids))]
}

func (a BriefingArticle) PreviousPreview() string {
	return briefingText(a.Previous, 80)
}

// Subdivide a long collapsed list without losing or reordering articles
// from the same source.
type BriefingStack []*BriefingArticle
type BriefingBatch struct {
	Feed       string
	Start, End int
	Items      BriefingStack
}

func (stack BriefingStack) Batches() []BriefingBatch {
	const size = 20
	var result []BriefingBatch
	var order []int64
	byFeed := map[int64]BriefingStack{}
	for _, a := range stack {
		if len(byFeed[a.FeedID]) == 0 {
			order = append(order, a.FeedID)
		}
		byFeed[a.FeedID] = append(byFeed[a.FeedID], a)
	}
	for _, feed := range order {
		items := byFeed[feed]
		for start := 0; start < len(items); start += size {
			end := min(start+size, len(items))
			result = append(result, BriefingBatch{Feed: items[0].Feed, Start: start + 1, End: end, Items: items[start:end]})
		}
	}
	return result
}
