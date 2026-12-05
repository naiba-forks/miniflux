// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration // import "miniflux.app/v2/internal/integration"

import (
	"errors"
	"fmt"
	"log/slog"
	"time"
	"unicode/utf8"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/integration/ai"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// Window of labeled events used for training and statistics. Older events
// carry almost no weight after decay.
const aiRankingEventWindow = 365 * 24 * time.Hour

// Deal history window used for valuation.
const aiDealHistoryWindow = 90 * 24 * time.Hour

// aiEntryProcessor processes entries of one user. Context that does not
// change during a batch (settings, model, statistics, categories) is
// loaded once.
type aiEntryProcessor struct {
	store            *storage.Storage
	userID           int64
	language         string
	settings         *model.AISettings
	llm              *ai.Client
	llmModel         string
	embedder         *ai.EmbeddingClient
	ranking          *airanking.Model
	stats            *airanking.RankingStats
	categories       map[string]airanking.DealCategory
	enabledCategory  []airanking.DealCategory
	watches          []airanking.DealWatch
	fx               *airanking.FXRates
	clusterCands     []airanking.ClusterCandidate
	explorationsLeft int
	unfreeze         bool
	pushCandidates   []aiPushCandidate
}

func aiIntegrationComplete(userIntegrations *model.Integration) bool {
	return userIntegrations.AIEnabled && userIntegrations.AIProviderURL != "" && userIntegrations.AIAPIKey != "" && userIntegrations.AIModel != ""
}

// newAIEntryProcessor loads the per-user context. unfreeze is set by an
// explicit force refresh, which may re-decide entries already displayed.
func newAIEntryProcessor(store *storage.Storage, userIntegrations *model.Integration, language string, unfreeze bool) (*aiEntryProcessor, error) {
	if !aiIntegrationComplete(userIntegrations) {
		return nil, errors.New("AI integration is disabled or incomplete")
	}
	userID := userIntegrations.UserID
	settings, err := store.AISettings(userID)
	if err != nil {
		return nil, err
	}
	processor := &aiEntryProcessor{
		store:    store,
		userID:   userID,
		language: language,
		settings: settings,
		llm:      ai.NewClient(userIntegrations.AIProviderURL, userIntegrations.AIAPIKey, userIntegrations.AIModel),
		llmModel: userIntegrations.AIModel,
		unfreeze: unfreeze,
	}
	if settings.EmbeddingEnabled() {
		processor.embedder = ai.NewEmbeddingClient(settings.EmbeddingURL, settings.EmbeddingAPIKey, settings.EmbeddingModel)
	}

	state, err := loadAIRankingState(store, userID, settings)
	if err != nil {
		return nil, err
	}
	processor.ranking, processor.stats = state.model, state.stats

	categories, err := store.AIDealCategories(userID)
	if err != nil {
		return nil, err
	}
	processor.categories = make(map[string]airanking.DealCategory, len(categories))
	for _, category := range categories {
		processor.categories[category.Key] = category
		if category.Enabled {
			processor.enabledCategory = append(processor.enabledCategory, category)
		}
	}
	if processor.watches, err = store.AIDealWatches(userID); err != nil {
		return nil, err
	}
	if processor.fx, _, err = store.LatestAIFXRates(); err != nil {
		return nil, err
	}

	if processor.embedder != nil {
		since := time.Now().Add(-time.Duration(settings.DedupWindowHours) * time.Hour)
		if processor.clusterCands, err = store.AIClusterCandidates(userID, settings.EmbeddingModel, since); err != nil {
			return nil, err
		}
	}

	startOfDay := time.Now().Truncate(24 * time.Hour)
	explored, err := store.CountAIExplorationsSince(userID, startOfDay)
	if err != nil {
		return nil, err
	}
	processor.explorationsLeft = settings.DailyExplorationLimit - explored
	return processor, nil
}

// aiRankingState is the trained model plus statistics.
type aiRankingState struct {
	model  *airanking.Model
	stats  *airanking.RankingStats
	labels []airanking.Label
}

// loadAIRankingState builds labels and statistics from stored events and
// returns the latest model (or the cold start prior).
func loadAIRankingState(store *storage.Storage, userID int64, settings *model.AISettings) (*aiRankingState, error) {
	events, err := store.AIFeedbackEvents(userID, time.Now().Add(-aiRankingEventWindow))
	if err != nil {
		return nil, err
	}
	feedbackEvents := make([]airanking.FeedbackEvent, 0, len(events))
	for _, event := range events {
		feedbackEvents = append(feedbackEvents, toFeedbackEvent(event))
	}
	labels := airanking.BuildLabels(feedbackEvents, settings.WeakNegativeWeight)
	entryIDs := make([]int64, 0, len(labels))
	for _, label := range labels {
		entryIDs = append(entryIDs, label.EntryID)
	}
	rows, err := store.AIEntryTrainingRows(userID, entryIDs, settings.EmbeddingModel)
	if err != nil {
		return nil, err
	}
	facts := make(map[int64]airanking.EntryFacts, len(rows))
	for id, row := range rows {
		facts[id] = entryFactsFromRow(row)
	}

	state := &aiRankingState{stats: airanking.BuildRankingStats(labels, facts), labels: labels}
	stored, err := store.LatestAIRankingModel(userID)
	if err != nil {
		return nil, err
	}
	if stored != nil {
		state.model = stored.Model
	} else {
		state.model = airanking.NewColdStartModel()
	}
	return state, nil
}

// toFeedbackEvent converts a stored event for training, keeping whether
// the entry was folded when the event happened.
func toFeedbackEvent(event model.AIFeedbackEvent) airanking.FeedbackEvent {
	folded, _ := event.Context["folded"].(bool)
	return airanking.FeedbackEvent{EntryID: event.EntryID, Type: event.Type, Reason: event.Reason, CreatedAt: event.CreatedAt, Folded: folded}
}

func entryFactsFromRow(row *storage.AIEntryTrainingRow) airanking.EntryFacts {
	return airanking.EntryFacts{
		EntryID:          row.EntryID,
		FeedID:           row.FeedID,
		Title:            row.Title,
		Analysis:         row.Analysis,
		Vector:           row.Embedding,
		ContentLength:    row.ContentLength,
		ClusterSize:      row.ClusterSize,
		IsRepresentative: row.Representative,
	}
}

// process analyzes, clusters, values and ranks one entry, then stores the
// result atomically. Any error leaves the entry unprocessed so it is retried
// (and counted against the retry limit by the caller).
func (p *aiEntryProcessor) process(entry *model.Entry) error {
	var vector []float32
	if p.embedder != nil {
		var err error
		if vector, err = p.embedder.Embed(ai.EmbeddingInput(entry.Title, entry.Content)); err != nil {
			return err
		}
	}

	fact := airanking.EntryFacts{
		EntryID:          entry.ID,
		FeedID:           entry.FeedID,
		Title:            entry.Title,
		Vector:           vector,
		ContentLength:    utf8.RuneCountInString(entry.Content),
		ClusterSize:      1,
		IsRepresentative: true,
	}
	_, examples := p.stats.FeatureInputFor(fact)

	analysis, err := p.llm.AnalyzeEntry(ai.AnalysisInput{
		Title:           entry.Title,
		Content:         entry.Content,
		Language:        p.language,
		InterestProfile: p.settings.InterestProfile,
		Examples:        analysisExamples(examples),
		DealCategories:  p.enabledCategory,
	})
	if err != nil {
		return err
	}
	fact.Analysis = *analysis

	var clusterID int64
	if vector != nil {
		clusterID, fact.ClusterSize, fact.IsRepresentative, err = p.assignCluster(entry, vector, analysis)
		if err != nil {
			return err
		}
	}

	deal, matchedWatches := p.prepareDeal(entry, analysis)

	input, _ := p.stats.FeatureInputFor(fact)
	decision := airanking.Decide(p.ranking, airanking.DecisionInput{
		EntryID:            entry.ID,
		Features:           airanking.BuildFeatures(input),
		Quality:            analysis.QualityScore(),
		FoldThreshold:      p.settings.FoldThreshold,
		ExplorationAllowed: p.explorationsLeft > 0 && deal == nil,
	})
	if decision.Exploration {
		p.explorationsLeft--
	}
	if deal != nil {
		// Deals are routed by watches, not folded by the article model.
		decision.Folded, decision.Exploration = false, false
	}

	result := &model.EntryAIAnalysis{
		EntryID:        entry.ID,
		UserID:         p.userID,
		Analysis:       *analysis,
		LLMModel:       p.llmModel,
		Embedding:      vector,
		EmbeddingModel: p.settings.EmbeddingModel,
		ClusterID:      clusterID,
		PReject:        decision.PReject,
		RankScore:      decision.RankScore,
		Folded:         decision.Folded,
		FoldReasons:    decision.Reasons,
		Exploration:    decision.Exploration,
		ModelVersion:   p.ranking.Version,
	}
	if vector == nil {
		result.EmbeddingModel = ""
	}
	if err := p.store.SaveEntryAIResult(entry, result, airanking.LegacyScore(decision.PReject), deal, p.unfreeze); err != nil {
		return err
	}
	if clusterID != 0 {
		if err := p.store.RefreshAIClusterRepresentative(p.userID, clusterID); err != nil {
			slog.Warn("AI ranking: unable to refresh cluster representative", slog.Int64("cluster_id", clusterID), slog.Any("error", err))
		}
	}
	if vector != nil {
		p.clusterCands = append(p.clusterCands, airanking.ClusterCandidate{EntryID: entry.ID, ClusterID: clusterID, Vector: vector, PublishedAt: entry.Date})
	}

	entry.AISummary = analysis.Summary
	entry.AIScore = airanking.LegacyScore(decision.PReject)
	p.queuePush(entry, analysis, decision, deal, matchedWatches)
	return nil
}

func analysisExamples(neighbors []airanking.LabeledNeighbor) []ai.AnalysisExample {
	examples := make([]ai.AnalysisExample, 0, len(neighbors))
	for _, neighbor := range neighbors {
		examples = append(examples, ai.AnalysisExample{Title: neighbor.Title, Rejected: neighbor.Y >= 1, Reason: neighbor.Reason})
	}
	return examples
}

// assignCluster joins the most similar recent entry's event cluster.
func (p *aiEntryProcessor) assignCluster(entry *model.Entry, vector []float32, analysis *airanking.Analysis) (int64, int, bool, error) {
	excluded, err := p.store.SplitClusterIDs(p.userID, entry.ID)
	if err != nil {
		return 0, 1, true, err
	}
	candidates := make([]airanking.ClusterCandidate, 0, len(p.clusterCands))
	for _, candidate := range p.clusterCands {
		if candidate.EntryID != entry.ID {
			candidates = append(candidates, candidate)
		}
	}
	match, _, ok := airanking.FindCluster(vector, candidates, p.settings.DedupThreshold, excluded)
	if !ok {
		return 0, 1, true, nil
	}
	clusterID, err := p.store.EnsureAICluster(p.userID, match.EntryID)
	if err != nil {
		return 0, 1, true, err
	}
	for i := range p.clusterCands {
		if p.clusterCands[i].EntryID == match.EntryID {
			p.clusterCands[i].ClusterID = clusterID
		}
	}
	members, _, err := p.store.AIClusterMembers(p.userID, []int64{clusterID})
	if err != nil {
		return 0, 1, true, err
	}
	memberIDs := make([]int64, 0, len(members[clusterID]))
	for _, member := range members[clusterID] {
		if member.EntryID != entry.ID {
			memberIDs = append(memberIDs, member.EntryID)
		}
	}
	rows, err := p.store.AIEntryTrainingRows(p.userID, memberIDs, "")
	if err != nil {
		return 0, 1, true, err
	}
	candidatesForRepresentative := []airanking.RepresentativeCandidate{{EntryID: entry.ID, InfoDensity: analysis.InfoDensity, Originality: analysis.Originality, PublishedAt: entry.Date}}
	for _, row := range rows {
		candidatesForRepresentative = append(candidatesForRepresentative, airanking.RepresentativeCandidate{
			EntryID: row.EntryID, InfoDensity: row.Analysis.InfoDensity, Originality: row.Analysis.Originality, PublishedAt: row.PublishedAt,
		})
	}
	representative := airanking.ChooseRepresentative(candidatesForRepresentative)
	return clusterID, len(candidatesForRepresentative), representative == entry.ID, nil
}

// prepareDeal normalizes a deal, converts its comparable price to the base
// currency and matches watches. Invalid extractions are treated as regular
// articles (logged), never as a deal with guessed values.
func (p *aiEntryProcessor) prepareDeal(entry *model.Entry, analysis *airanking.Analysis) (*storage.AIDealObservationRow, []airanking.DealWatch) {
	if analysis.Deal == nil {
		return p.unstructuredDeal(entry, analysis, ""), nil
	}
	category, ok := p.categories[analysis.Deal.Category]
	if !ok || !category.Enabled {
		return p.unstructuredDeal(entry, analysis, ""), nil
	}
	observation, err := airanking.NormalizeDeal(&category, analysis.Deal)
	if err != nil {
		slog.Info("AI ranking: deal extraction incomplete, listed as an unstructured deal",
			slog.Int64("entry_id", entry.ID), slog.String("category", category.Key), slog.Any("error", err))
		return p.unstructuredDeal(entry, analysis, category.Key), nil
	}
	row := &storage.AIDealObservationRow{Observation: observation}
	base := p.settings.BaseCurrency
	if converted, ok := p.fx.Convert(observation.ComparablePrice, observation.Price.Currency, base); ok {
		row.ComparableInBase = &converted
		row.ComparableCurrency = base
		if observation.Price.Currency != base && p.fx != nil {
			date := p.fx.Date
			row.FXDate = &date
		}
	} else {
		// Without rates only same-currency comparison is possible.
		comparable := observation.ComparablePrice
		row.ComparableInBase = &comparable
		row.ComparableCurrency = observation.Price.Currency
	}

	var matched []airanking.DealWatch
	for _, watch := range p.watches {
		if watch.Matches(observation, p.fx.Convert) {
			matched = append(matched, watch)
			row.MatchedWatchIDs = append(row.MatchedWatchIDs, watch.ID)
		}
	}
	return row, matched
}

// unstructuredDeal keeps an article the model classified as a deal in the
// deals channel even when no structured fields could be extracted (e.g. a
// post listing dozens of plans). Without this, such posts were scored as
// advertorials and folded. They have no price: no valuation, no watch.
func (p *aiEntryProcessor) unstructuredDeal(entry *model.Entry, analysis *airanking.Analysis, categoryKey string) *storage.AIDealObservationRow {
	if analysis.ContentType != airanking.ContentTypeDeal {
		return nil
	}
	return &storage.AIDealObservationRow{
		Unstructured: true,
		Observation: &airanking.DealObservation{
			CategoryKey: categoryKey,
			Fields:      map[string]any{},
			// Unique keys: unstructured posts are neither grouped nor
			// counted as duplicates of each other.
			GroupKey: fmt.Sprintf("unstructured|%d", entry.ID),
			DealKey:  fmt.Sprintf("unstructured|%d", entry.ID),
		},
	}
}

// processAIEntries runs the processor over entries with the shared
// progress and failure accounting. It returns the number processed.
func processAIEntries(store *storage.Storage, processor *aiEntryProcessor, entries model.Entries, stop func() bool) (int, error) {
	// Pushes for entries processed before an abort are still sent.
	defer processor.dispatchPushes()
	processed := 0
	consecutiveErrors := 0
	for _, entry := range entries {
		if stop != nil && stop() {
			return processed, errAIProcessingStopped
		}
		setAIProcessingCurrentEntry(processor.userID, entry.ID, entry.Title)
		if err := processor.process(entry); err != nil {
			consecutiveErrors++
			recordEntryAISummaryFailure(store, processor.userID, entry.ID, err)
			slog.Warn("AI processing failed for entry",
				slog.Int64("user_id", processor.userID),
				slog.Int64("entry_id", entry.ID),
				slog.String("entry_url", entry.URL),
				slog.Int("consecutive_errors", consecutiveErrors),
				slog.Any("error", err),
			)
			if consecutiveErrors >= model.MaxAISummaryFailures {
				return processed, fmt.Errorf("aborted after %d consecutive errors: %w", consecutiveErrors, err)
			}
			continue
		}
		consecutiveErrors = 0
		processed++
		recordAIProcessingSuccess(processor.userID)
	}
	return processed, nil
}

var errAIProcessingStopped = errors.New("AI processing stopped by user request")

// AnalyzeEntryNow analyzes a single entry synchronously (API endpoint).
// An entry that already has an analysis is left unchanged.
func AnalyzeEntryNow(store *storage.Storage, userIntegrations *model.Integration, language string, entry *model.Entry) error {
	pending, err := entriesWithoutAIAnalysis(store, userIntegrations.UserID, model.Entries{entry})
	if err != nil || len(pending) == 0 {
		return err
	}
	processor, err := newAIEntryProcessor(store, userIntegrations, language, false)
	if err != nil {
		return err
	}
	defer processor.dispatchPushes()
	if err := processor.process(entry); err != nil {
		recordEntryAISummaryFailure(store, userIntegrations.UserID, entry.ID, err)
		return err
	}
	return nil
}
