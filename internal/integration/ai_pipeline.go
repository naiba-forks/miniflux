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
	"miniflux.app/v2/internal/reader/scraper"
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

// newAIEntryProcessor loads the per-user context. unfreeze is set by an
// explicit force refresh, which may re-decide entries already displayed.
func newAIEntryProcessor(store *storage.Storage, userIntegrations *model.Integration, language string, unfreeze bool) (*aiEntryProcessor, error) {
	if !userIntegrations.AIConfigured() {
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
		llm:      ai.NewReaderClient(store, userIntegrations, unfreeze),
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

// prepare resolves inexpensive features and prior event membership first.
func (p *aiEntryProcessor) prepare(entry *model.Entry) (*analysisSource, error) {
	// Older entries may contain a challenge page. Keep their real titles
	// available for watches, but never embed or summarize the challenge.
	content := entry.Content
	if errors.Is(scraper.ValidateArticleContent(content), scraper.ErrVerificationPage) {
		content = ""
	}
	var vector []float32
	if p.embedder != nil {
		var err error
		if vector, err = p.embedder.Embed(ai.EmbeddingInput(entry.Title, content)); err != nil {
			return nil, err
		}
	}

	fact := airanking.EntryFacts{
		EntryID:          entry.ID,
		FeedID:           entry.FeedID,
		Title:            entry.Title,
		Vector:           vector,
		ContentLength:    utf8.RuneCountInString(content),
		ClusterSize:      1,
		IsRepresentative: true,
	}
	before, examples := p.stats.FeatureInputFor(fact)
	var preReject *float64
	if pre := p.ranking.PreAnalysis; pre != nil {
		score := pre.Predict(airanking.PreAnalysisFeatures(airanking.BuildFeatures(before)))
		preReject = &score
	}

	source := &analysisSource{
		entry: entry, fact: fact, before: before, preReject: preReject,
		prioritizeFull: hasPositiveNeighbor(examples) || (preReject != nil && *preReject <= aiHighValueMaxReject),
		input: ai.AnalysisInput{
			Title:                  entry.Title,
			Content:                content,
			Language:               p.language,
			InterestProfile:        p.settings.InterestProfile,
			LearnedInterestProfile: activeLearnedProfile(p.settings, time.Now()),
			Examples:               analysisExamples(examples),
			Watches:                p.analysisWatches(),
		},
	}
	if len(vector) > 0 {
		excluded, err := p.store.SplitClusterIDs(p.userID, entry.ID)
		if err != nil {
			return nil, err
		}
		source.excluded = excluded
		var nearWatch bool
		source.match, nearWatch = p.closestReport(entry.ID, vector, excluded)
		source.prioritizeFull = source.prioritizeFull || nearWatch
	}
	if preReject != nil && !source.prioritizeFull && !p.unfreeze && !entry.Starred && !p.settings.PushHighValueEnabled && len(p.watches) == 0 &&
		source.match.EntryID == 0 && airanking.CanUseExcerpt(*preReject, p.settings.FoldThreshold, examples) {
		features := airanking.PreAnalysisFeatures(airanking.BuildFeatures(before))
		decision := airanking.Decide(p.ranking.PreAnalysis, airanking.DecisionInput{EntryID: entry.ID, Features: features, Quality: .5, FoldThreshold: p.settings.FoldThreshold, ExplorationAllowed: p.explorationsLeft > 0})
		if decision.Exploration {
			source.prioritizeFull = true
		} else if decision.Folded && ai.SourceExcerpt(entry.Title, content) != "" {
			source.excerptDecision = &decision
		}
	}
	return source, nil
}

// persist records each source separately for ranking, watches, and feedback.
func (p *aiEntryProcessor) persist(source *analysisSource, analysis *airanking.Analysis, llmModel string) error {
	entry, fact, before, preReject := source.entry, source.fact, source.before, source.preReject
	vector := fact.Vector
	var err error
	analysis.ScreeningReject = source.screeningReject
	fact.Analysis = *analysis

	var clusterID int64
	if vector != nil {
		clusterID, fact.ClusterSize, fact.IsRepresentative, err = p.assignCluster(source, analysis)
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
	if source.excerptDecision != nil {
		decision = *source.excerptDecision
		// Only a full analysis has paired predictions.
		preReject = nil
	}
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
		p.clusterCands = append(p.clusterCands, airanking.ClusterCandidate{EntryID: entry.ID, ClusterID: clusterID, Vector: vector, PublishedAt: entry.Date, WatchMatch: len(matches) > 0})
	}

	entry.AISummary = analysis.Summary
	if analysis.Excerpt {
		entry.AISummary = ""
	}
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

func (p *aiEntryProcessor) closestReport(id int64, vector []float32, excluded map[int64]bool) (airanking.ClusterCandidate, bool) {
	var nearWatch bool
	var best airanking.ClusterCandidate
	threshold := p.settings.DedupThreshold
	for _, candidate := range p.clusterCands {
		if candidate.EntryID == id || excluded[candidate.ClusterID] {
			continue
		}
		score := airanking.Similarity(vector, candidate.Vector)
		// Reuse recent confirmed matches without sending private watch
		// conditions to the embedding provider. Similarity only promotes.
		if candidate.WatchMatch && score >= .75 {
			nearWatch = true
		}
		if score >= threshold && (score > threshold || candidate.EntryID > best.EntryID) {
			best, threshold = candidate, score
		}
	}
	return best, nearWatch
}

func (p *aiEntryProcessor) assignCluster(source *analysisSource, analysis *airanking.Analysis) (int64, int, bool, error) {
	entry := source.entry
	match, _ := p.closestReport(entry.ID, source.fact.Vector, source.excluded)
	if match.EntryID == 0 {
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
	finish := func(entry *model.Entry, err error) error {
		if errors.Is(err, storage.ErrBriefingBusy) {
			return err
		}
		if err != nil {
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
				return fmt.Errorf("aborted after %d consecutive errors: %w", consecutiveErrors, err)
			}
			return nil
		}
		consecutiveErrors = 0
		processed++
		recordAIProcessingSuccess(processor.userID)
		return nil
	}
	// Bound memory and allow cancellation between embeddings and generations.
	for start := 0; start < len(entries); start += ai.MaxScreeningSources {
		var prepared []*analysisSource
		for _, entry := range entries[start:min(start+ai.MaxScreeningSources, len(entries))] {
			if stop != nil && stop() {
				return processed, errAIProcessingStopped
			}
			setAIProcessingCurrentEntry(processor.userID, entry.ID, entry.Title)
			source, err := processor.prepare(entry)
			if err != nil {
				if abort := finish(entry, err); abort != nil {
					return processed, abort
				}
				continue
			}
			prepared = append(prepared, source)
		}
		groups, independent := groupRelatedSources(prepared, processor.settings.DedupThreshold)
		if err := processor.screenIndependent(independent, stop); err != nil {
			return processed, err
		}
		for _, group := range packAnalysisGroups(groups, independent) {
			if stop != nil && stop() {
				return processed, errAIProcessingStopped
			}
			if err := processor.processGroup(group, stop, finish); err != nil {
				return processed, err
			}
		}
	}
	return processed, nil
}

var errAIProcessingStopped = errors.New("AI processing stopped by user request")

// AnalyzeEntryNow analyzes a single entry synchronously on request.
// Upgrade local excerpts on demand. Reuse an existing model summary.
func AnalyzeEntryNow(store *storage.Storage, userIntegrations *model.Integration, language string, entry *model.Entry) error {
	existing, err := store.EntryAIAnalyses(userIntegrations.UserID, []int64{entry.ID})
	if err != nil {
		return err
	}
	if row := existing[entry.ID]; row != nil && !row.Analysis.Excerpt {
		entry.AISummary = row.Analysis.Summary
		return nil
	}
	processor, err := newAIEntryProcessor(store, userIntegrations, language, false)
	if err != nil {
		return err
	}
	defer processor.dispatchPushes()
	source, err := processor.prepare(entry)
	if err == nil {
		// An explicit request always evaluates the full source.
		source.excerptDecision = nil
		err = processor.processGroup([]*analysisSource{source}, nil, func(_ *model.Entry, err error) error { return err })
	}
	if err != nil && !errors.Is(err, storage.ErrBriefingBusy) {
		recordEntryAISummaryFailure(store, userIntegrations.UserID, entry.ID, err)
	}
	return err
}
