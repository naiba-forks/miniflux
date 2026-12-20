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

// aiEntryProcessor processes entries of one user. Context that does not
// change during a batch (settings, model, statistics, watches) is
// loaded once.
type aiEntryProcessor struct {
	store            *storage.Storage
	userID           int64
	language         string
	settings         *model.AISettings
	llm              *ai.Client
	embedder         *ai.EmbeddingClient
	ranking          *airanking.Model
	stats            *airanking.RankingStats
	watches          []model.AIWatch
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
		unfreeze: unfreeze,
	}
	if settings.EmbeddingEnabled() {
		processor.embedder = ai.NewEmbeddingClient(settings.EmbeddingURL, settings.EmbeddingAPIKey, settings.EmbeddingModel)
	}

	now := time.Now()
	latest, err := store.LatestAIRankingModel(userID)
	if err != nil {
		return nil, err
	}
	labels, err := aiTrainingLabels(store, userID, settings, now)
	if err != nil {
		return nil, err
	}
	fingerprint, err := aiLabelFingerprint(settings, labels)
	if err != nil {
		return nil, err
	}
	// Restarting can lose the pending timer, but never the saved events.
	// Check the fingerprint here as well as when upgrading older weights.
	if latest != nil && latest.Metrics["fingerprint"] == fingerprint {
		processor.ranking = latest.Model
	} else if latest != nil || len(labels) > 0 {
		processor.ranking, err = refitAIRanking(store, userID, now, "catchup")
		if err != nil {
			return nil, err
		}
	}
	if processor.ranking == nil {
		processor.ranking = airanking.NewColdStartModel()
	}
	facts, err := store.AIPredictionFacts(userID, labels, settings.EmbeddingModel)
	if err != nil {
		return nil, err
	}

	processor.stats = airanking.BuildRankingStats(labels, facts, now, settings.DecayHalfLifeDays)
	watches, err := store.AIWatches(userID)
	if err != nil {
		return nil, err
	}
	for _, watch := range watches {
		if watch.Enabled {
			processor.watches = append(processor.watches, watch)
		}
	}

	if processor.embedder != nil {
		since := time.Now().Add(-time.Duration(settings.DedupWindowHours) * time.Hour)
		if processor.clusterCands, err = store.AIClusterCandidates(userID, settings.EmbeddingModel, since); err != nil {
			return nil, err
		}
	}

	user, err := store.UserByID(userID)
	if err != nil || user == nil {
		return nil, errors.New("user not found")
	}
	startOfDay := startOfUserDay(now, user.Timezone)
	explored, err := store.CountAIExplorationsSince(userID, startOfDay)
	if err != nil {
		return nil, err
	}
	processor.explorationsLeft = settings.DailyExplorationLimit - explored
	return processor, nil
}

func aiTrainingLabels(store *storage.Storage, userID int64, settings *model.AISettings, now time.Time) ([]airanking.Label, error) {
	events, err := store.AIFeedbackEvents(userID, now.Add(-aiRankingEventWindow))
	if err != nil {
		return nil, err
	}
	feedbackEvents := make([]airanking.FeedbackEvent, 0, len(events))
	for _, event := range events {
		feedbackEvents = append(feedbackEvents, toFeedbackEvent(event))
	}
	labels := airanking.BuildLabels(feedbackEvents, settings.WeakNegativeWeight)
	for _, label := range labels {
		if label.Explicit() {
			return labels, nil
		}
	}
	// No implicit budget yet. Avoid loading vectors and refitting each batch.
	return nil, nil
}

func loadAIStats(store *storage.Storage, userID int64, settings *model.AISettings, labels []airanking.Label, now time.Time) (*airanking.RankingStats, error) {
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

	return airanking.BuildRankingStats(labels, facts, now, settings.DecayHalfLifeDays), nil
}

// toFeedbackEvent converts a stored event for training, keeping whether
// the entry was folded when the event happened.
func toFeedbackEvent(event model.AIFeedbackEvent) airanking.FeedbackEvent {
	folded, _ := event.Context["folded"].(bool)
	// Legacy single reads on the folded page were saved with folded=false.
	folded = folded || event.Context["page"] == "ai-folded"
	exploration, _ := event.Context["exploration"].(bool)
	source, _ := event.Context["source"].(string)
	return airanking.FeedbackEvent{OpenSource: source, SingleRead: event.Context["source"] == model.AISeenSourceSingle, Exploration: exploration, EntryID: event.EntryID, Type: event.Type, Reason: event.Reason, CreatedAt: event.CreatedAt, Folded: folded}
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
	before, examples := p.stats.FeatureInputFor(fact)
	// Observe the cheap prediction before the LLM. A high score cannot suppress
	// a watch, a summary or a push while this policy is being evaluated.
	var preReject *float64
	if pre := p.ranking.PreAnalysis; pre != nil {
		score := pre.Predict(airanking.PreAnalysisFeatures(airanking.BuildFeatures(before)))
		preReject = &score
	}

	analysis, llmModel, err := p.llm.AnalyzeEntry(ai.AnalysisInput{
		Title:                  entry.Title,
		Content:                entry.Content,
		Language:               p.language,
		InterestProfile:        p.settings.InterestProfile,
		LearnedInterestProfile: activeLearnedProfile(p.settings, time.Now()),
		Examples:               analysisExamples(examples),
		Watches:                p.analysisWatches(),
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

	matches := p.watchMatches(analysis)

	input := p.stats.FeatureInputWithNeighbors(fact, before.Neighbors)
	decision := airanking.Decide(p.ranking, airanking.DecisionInput{
		EntryID:            entry.ID,
		Features:           airanking.BuildFeatures(input),
		Quality:            analysis.QualityScore(),
		FoldThreshold:      p.settings.FoldThreshold,
		ExplorationAllowed: p.explorationsLeft > 0 && len(matches) == 0,
	})
	if decision.Exploration {
		p.explorationsLeft--
	}
	if len(matches) > 0 {
		// The user asked to see these articles: never fold them.
		decision.Folded, decision.Exploration = false, false
	}

	result := &model.EntryAIAnalysis{
		EntryID:           entry.ID,
		UserID:            p.userID,
		Analysis:          *analysis,
		LLMModel:          llmModel,
		Embedding:         vector,
		EmbeddingModel:    p.settings.EmbeddingModel,
		ClusterID:         clusterID,
		PReject:           decision.PReject,
		PreAnalysisReject: preReject, WatchesEnabled: len(p.watches) > 0,
		RankScore:    decision.RankScore,
		Folded:       decision.Folded,
		FoldReasons:  decision.Reasons,
		Exploration:  decision.Exploration,
		ModelVersion: p.ranking.Version,
	}
	if vector == nil {
		result.EmbeddingModel = ""
	}
	if err := p.store.SaveEntryAIResult(entry, result, decision.DisplayScore(), matches, p.unfreeze); err != nil {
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
	entry.AIScore = decision.DisplayScore()
	p.queuePush(entry, analysis, decision, matches)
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

// analysisWatches lists the enabled watches for the prompt.
func (p *aiEntryProcessor) analysisWatches() []ai.AnalysisWatch {
	watches := make([]ai.AnalysisWatch, 0, len(p.watches))
	for _, watch := range p.watches {
		watches = append(watches, ai.AnalysisWatch{ID: watch.ID, Condition: watch.Condition})
	}
	return watches
}

// watchMatches keeps the model's matches on enabled watches only; the model
// may return IDs that do not exist.
func (p *aiEntryProcessor) watchMatches(analysis *airanking.Analysis) []model.AIWatchMatch {
	byID := make(map[int64]model.AIWatch, len(p.watches))
	known := make(map[int64]bool, len(p.watches))
	for _, watch := range p.watches {
		byID[watch.ID] = watch
		known[watch.ID] = true
	}
	analysis.KeepWatchMatches(known)
	matches := make([]model.AIWatchMatch, 0, len(analysis.WatchMatches))
	for _, match := range analysis.WatchMatches {
		matches = append(matches, model.AIWatchMatch{WatchID: match.WatchID, Condition: byID[match.WatchID].Condition, Reason: match.Reason})
	}
	return matches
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
