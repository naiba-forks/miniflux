// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// Size limits of the secondary sections rendered below a list.
const (
	aiFoldedSectionLimit  = 100
	aiPendingSectionLimit = 50
)

// aiListView carries everything list templates need for AI features.
type aiListView struct {
	Active           bool
	Health           model.AIHealth
	Insights         map[int64]*model.EntryAIInsight
	Folded           model.Entries
	FoldedTotal      int
	ClusterMemberIDs []int64
}

// aiHealth evaluates AI health. Personalized ranking applies as soon as AI
// is configured: lists also contain unprocessed entries, so nothing
// disappears when processing is broken.
func (h *handler) aiHealth(userID int64) model.AIHealth {
	return integration.EvaluateAIHealth(h.store, userID, time.Now())
}

// buildAIListView loads insights for the displayed entries and the folded
// section of the same scope, then freezes their ranking (first display).
func (h *handler) buildAIListView(user *model.User, entries model.Entries, scope func(*storage.EntryQueryBuilder)) (*aiListView, error) {
	// Callers only build the view when AI is enabled; health is displayed
	// (and decides whether the Unread page is hidden) but never removes
	// entries from the lists.
	view := &aiListView{Active: true, Health: h.aiHealth(user.ID)}

	foldedBuilder := h.store.NewEntryQueryBuilder(user.ID).
		WithStatuses(model.EntryStatusUnread).
		WithAIFoldedList().
		WithoutContent().
		WithSorting("published_at", "DESC").
		WithLimit(aiFoldedSectionLimit)
	scope(foldedBuilder)
	folded, foldedTotal, err := foldedBuilder.GetEntriesWithCount()
	if err != nil {
		return nil, err
	}
	view.Folded, view.FoldedTotal = folded, foldedTotal

	all := append(append(model.Entries{}, entries...), folded...)
	insights, memberIDs, err := h.buildAIInsights(user, all)
	if err != nil {
		return nil, err
	}
	view.Insights, view.ClusterMemberIDs = insights, memberIDs

	ids := make([]int64, 0, len(all))
	for _, entry := range all {
		ids = append(ids, entry.ID)
	}
	if err := h.store.FreezeEntryAIRanking(user.ID, ids); err != nil {
		slog.Warn("AI ranking: unable to freeze displayed entries", slog.Any("error", err))
	}
	return view, nil
}

// buildAIInsights assembles analyses, clusters, deals and 👎 state. It also
// returns the unread cluster members hidden inside cards, which "mark page
// as read" marks together with their representative.
func (h *handler) buildAIInsights(user *model.User, entries model.Entries) (map[int64]*model.EntryAIInsight, []int64, error) {
	insights := make(map[int64]*model.EntryAIInsight, len(entries))
	if len(entries) == 0 {
		return insights, nil, nil
	}
	ids := make([]int64, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	analyses, err := h.store.EntryAIAnalyses(user.ID, ids)
	if err != nil {
		return nil, nil, err
	}
	thumbs, err := h.store.ThumbDownStates(user.ID, ids)
	if err != nil {
		return nil, nil, err
	}
	deals, err := h.store.AIDealRows(user.ID, ids)
	if err != nil {
		return nil, nil, err
	}

	clusterIDs := []int64{}
	for _, analysis := range analyses {
		if analysis.ClusterID != 0 {
			clusterIDs = append(clusterIDs, analysis.ClusterID)
		}
	}
	members, _, err := h.store.AIClusterMembers(user.ID, clusterIDs)
	if err != nil {
		return nil, nil, err
	}

	var categories map[string]airanking.DealCategory
	var watches map[int64]string
	if len(deals) > 0 {
		list, err := h.store.AIDealCategories(user.ID)
		if err != nil {
			return nil, nil, err
		}
		categories = make(map[string]airanking.DealCategory, len(list))
		for _, category := range list {
			categories[category.Key] = category
		}
		watchList, err := h.store.AIDealWatches(user.ID)
		if err != nil {
			return nil, nil, err
		}
		watches = make(map[int64]string, len(watchList))
		for _, watch := range watchList {
			watches[watch.ID] = watch.Description
		}
	}

	settings, err := h.store.AISettings(user.ID)
	if err != nil {
		return nil, nil, err
	}
	printer := locale.NewPrinter(user.Language)
	memberIDs := []int64{}
	unreadMembers, err := h.unreadEntryIDs(user.ID, clusterMemberIDs(members))
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		analysis, ok := analyses[entry.ID]
		if !ok {
			continue
		}
		insight := &model.EntryAIInsight{
			EntryID:     entry.ID,
			Analysis:    analysis.Analysis,
			PReject:     analysis.PReject,
			Folded:      analysis.Folded,
			Exploration: analysis.Exploration,
			Reasons:     analysis.FoldReasons,
			ClusterID:   analysis.ClusterID,
		}
		if reason, thumbed := thumbs[entry.ID]; thumbed {
			insight.ThumbedDown, insight.ThumbReason = true, reason
		}
		for _, member := range members[analysis.ClusterID] {
			if member.EntryID == entry.ID {
				continue
			}
			insight.ClusterMembers = append(insight.ClusterMembers, member)
			if unreadMembers[member.EntryID] {
				memberIDs = append(memberIDs, member.EntryID)
			}
		}
		if deal, isDeal := deals[entry.ID]; isDeal {
			insight.IsDeal = true
			insight.Deal = h.buildDealInsight(user, settings, printer, deal, categories, watches)
		}
		insights[entry.ID] = insight
	}
	return insights, memberIDs, nil
}

func clusterMemberIDs(members map[int64][]model.AIClusterMember) []int64 {
	ids := []int64{}
	for _, list := range members {
		for _, member := range list {
			ids = append(ids, member.EntryID)
		}
	}
	return ids
}

func (h *handler) unreadEntryIDs(userID int64, ids []int64) (map[int64]bool, error) {
	result := map[int64]bool{}
	if len(ids) == 0 {
		return result, nil
	}
	unread, err := h.store.NewEntryQueryBuilder(userID).WithEntryIDs(ids...).WithStatuses(model.EntryStatusUnread).GetEntryIDs()
	if err != nil {
		return nil, err
	}
	for _, id := range unread {
		result[id] = true
	}
	return result, nil
}

func (h *handler) buildDealInsight(user *model.User, settings *model.AISettings, printer *locale.Printer, deal *storage.AIDealRow, categories map[string]airanking.DealCategory, watches map[int64]string) *model.AIDealInsight {
	insight := &model.AIDealInsight{
		CategoryKey:    deal.CategoryKey,
		Unstructured:   deal.Price == nil,
		BaseCurrency:   deal.ComparableCurrency,
		FXDate:         deal.FXDate,
		ExpiresAt:      deal.ExpiresAt,
		DuplicateCount: deal.DuplicateCount,
	}
	if deal.Price != nil {
		insight.Price = airanking.Money{Amount: *deal.Price, Currency: deal.Currency}
	}
	if deal.ExpiresAt != nil && deal.ExpiresAt.Before(time.Now()) {
		insight.Expired = true
	}
	if deal.ComparablePrice != nil {
		insight.ComparablePrice = *deal.ComparablePrice
		insight.ComparableInBase = deal.ComparablePrice
	}
	for _, id := range deal.MatchedWatchIDs {
		if description, ok := watches[id]; ok {
			insight.MatchedWatches = append(insight.MatchedWatches, description)
		}
	}
	category, ok := categories[deal.CategoryKey]
	insight.CategoryName = deal.CategoryKey
	if deal.CategoryKey == "" {
		insight.CategoryName = printer.Print("ai.deal_category_unknown")
	}
	if ok {
		insight.CategoryName = category.Name
		for _, field := range category.Fields {
			value, present := deal.Fields[field.Key]
			// The compared price is already shown in the card header.
			if !present || field.Key == category.Compare.PriceField {
				continue
			}
			label := printer.Print("ai.deal_field." + field.Key)
			if label == "ai.deal_field."+field.Key {
				label = field.Label
			}
			insight.Fields = append(insight.Fields, model.AIDealField{Label: label, Value: formatDealFieldValue(printer, field, value)})
		}
	}
	if deal.ComparablePrice != nil {
		history, err := h.store.AIDealHistory(user.ID, deal.CategoryKey, deal.GroupKey, deal.ComparableCurrency, time.Now().Add(-90*24*time.Hour), deal.EntryID, deal.DealKey)
		if err == nil {
			insight.Valuation = airanking.ValueDeal(*deal.ComparablePrice, history)
		}
	}
	return insight
}

// formatDealFieldValue renders a stored (JSON-decoded) deal field.
func formatDealFieldValue(printer *locale.Printer, field airanking.DealField, value any) string {
	switch typed := value.(type) {
	case map[string]any:
		amount, _ := typed["amount"].(float64)
		currency, _ := typed["currency"].(string)
		if amount == 0 {
			amount, _ = typed["Amount"].(float64)
			currency, _ = typed["Currency"].(string)
		}
		return formatMoney(amount, currency)
	case float64:
		text := strconv.FormatFloat(typed, 'f', -1, 64)
		if field.Key == "traffic" && typed < 0 {
			return "∞"
		}
		if field.Unit != "" {
			text += " " + field.Unit
		}
		return text
	case bool:
		if typed {
			return "✓"
		}
		return "✗"
	case string:
		if parsed, err := time.Parse(time.RFC3339, typed); err == nil && field.Type == airanking.DealFieldDatetime {
			return parsed.Format("2006-01-02")
		}
		if field.Type == airanking.DealFieldEnum {
			if label := printer.Print("ai.deal_value." + typed); label != "ai.deal_value."+typed {
				return label
			}
		}
		return typed
	}
	return fmt.Sprint(value)
}

func formatMoney(amount float64, currency string) string {
	if math.Abs(amount-math.Round(amount)) < 0.005 {
		return fmt.Sprintf("%.0f %s", amount, currency)
	}
	return fmt.Sprintf("%.2f %s", amount, currency)
}

// aiOverview is the summary line on top of the AI page.
type aiOverview struct {
	Unread       int
	Visible      int
	DealsMatched int
	Folded       int
	Pending      int
	Failed       int
	Minutes      int
}

// Reading time estimate of one summary.
const aiSecondsPerSummary = 12

func (h *handler) buildAIOverview(userID int64, visible, folded, pending, failed int) (*aiOverview, error) {
	unread, err := h.store.NewEntryQueryBuilder(userID).WithStatuses(model.EntryStatusUnread).WithGloballyVisible().CountEntries()
	if err != nil {
		return nil, err
	}
	matched, err := h.store.NewEntryQueryBuilder(userID).WithStatuses(model.EntryStatusUnread).WithGloballyVisible().WithAIDeals(true).WithAIMainList(true).CountEntries()
	if err != nil {
		return nil, err
	}
	minutes := int(math.Ceil(float64(visible*aiSecondsPerSummary) / 60))
	return &aiOverview{Unread: unread, Visible: visible, DealsMatched: matched, Folded: folded, Pending: pending, Failed: failed, Minutes: minutes}, nil
}
