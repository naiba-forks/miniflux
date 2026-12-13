// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration // import "miniflux.app/v2/internal/integration"

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/integration/ai"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// Report period.
const aiReportPeriod = 7 * 24 * time.Hour

// Interest profiles are regenerated weekly from at least this many labels.
const (
	aiProfileRefreshInterval = 7 * 24 * time.Hour
	aiProfileMinLabels       = 20
)

// AIWeeklyReport bundles the metrics and feed report of the last 7 days.
type AIWeeklyReport struct {
	Since   time.Time
	Metrics airanking.WeeklyMetrics
	Feeds   []airanking.FeedReport
	Model   *model.AIRankingModelRow
	Weights []AIModelWeight
}

// AIModelWeight is one learned weight with its uncertainty.
type AIModelWeight struct {
	Feature string
	Mean    float64
	StdDev  float64
}

// BuildAIWeeklyReport computes the report from stored events, so every
// number can be recomputed from the event table.
func BuildAIWeeklyReport(store *storage.Storage, userID int64, now time.Time) (*AIWeeklyReport, error) {
	since := now.Add(-aiReportPeriod)
	events, err := store.AIFeedbackEvents(userID, since)
	if err != nil {
		return nil, err
	}
	metricEvents := make([]airanking.MetricEvent, 0, len(events))
	var reasons []string
	entryIDs := make([]int64, 0, len(events))
	for _, event := range events {
		folded, _ := event.Context["folded"].(bool)
		exploration, _ := event.Context["exploration"].(bool)
		metricEvents = append(metricEvents, airanking.MetricEvent{EntryID: event.EntryID, Type: event.Type, Reason: event.Reason, Folded: folded, Exploration: exploration})
		if event.Type == airanking.EventThumbDown && event.Reason != "" {
			reasons = append(reasons, event.Reason)
		}
		entryIDs = append(entryIDs, event.EntryID)
	}
	// P(reject) is frozen when an article is first displayed, so it is the
	// prediction the user actually saw.
	analyses, err := store.EntryAIAnalyses(userID, entryIDs)
	if err != nil {
		return nil, err
	}
	pReject := make(map[int64]float64, len(analyses))
	for entryID, analysis := range analyses {
		pReject[entryID] = analysis.PReject
	}
	report := &AIWeeklyReport{Since: since, Metrics: airanking.ComputeWeeklyMetrics(metricEvents, reasons, pReject)}

	settings, err := store.AISettings(userID)
	if err != nil {
		return nil, err
	}
	feedbackEvents := make([]airanking.FeedbackEvent, 0, len(events))
	for _, event := range events {
		feedbackEvents = append(feedbackEvents, toFeedbackEvent(event))
	}
	labels := airanking.BuildLabels(feedbackEvents, settings.WeakNegativeWeight)
	entryFeeds, err := store.AIEntryFeeds(userID, entryIDs)
	if err != nil {
		return nil, err
	}
	activity, err := store.AIFeedActivitySince(userID, since)
	if err != nil {
		return nil, err
	}
	inputs := map[int64]*airanking.FeedReportInput{}
	for feedID, value := range activity {
		inputs[feedID] = &airanking.FeedReportInput{FeedID: feedID, FeedTitle: value.FeedTitle, Analyzed: value.Analyzed, DuplicateOnly: value.DuplicateOnly}
	}
	engaged := map[int64]bool{}
	for _, event := range events {
		if event.Type == airanking.EventOpened || event.Type == airanking.EventStarred || event.Type == airanking.EventThumbUp {
			engaged[event.EntryID] = true
		}
	}
	for _, label := range labels {
		feedID, ok := entryFeeds[label.EntryID]
		if !ok {
			continue
		}
		input, ok := inputs[feedID]
		if !ok {
			input = &airanking.FeedReportInput{FeedID: feedID}
			inputs[feedID] = input
		}
		// Seen counts articles (not weights) so rates stay interpretable.
		input.Seen++
		input.Rejected += label.Y
		if engaged[label.EntryID] {
			input.Engaged++
		}
	}
	list := make([]airanking.FeedReportInput, 0, len(inputs))
	for _, input := range inputs {
		if input.FeedTitle == "" {
			continue
		}
		list = append(list, *input)
	}
	report.Feeds = airanking.BuildFeedReport(list, airanking.GlobalRejectRate(labels))

	if report.Model, err = store.LatestAIRankingModel(userID); err != nil {
		return nil, err
	}
	current := airanking.NewColdStartModel()
	if report.Model != nil {
		current = report.Model.Model
	}
	for i, name := range current.Names {
		if name == "bias" {
			continue
		}
		report.Weights = append(report.Weights, AIModelWeight{Feature: name, Mean: current.Mean[i], StdDev: 1 / math.Sqrt(math.Max(current.Precision[i], 1e-9))})
	}
	sort.SliceStable(report.Weights, func(i, j int) bool { return math.Abs(report.Weights[i].Mean) > math.Abs(report.Weights[j].Mean) })
	return report, nil
}

// RefreshAIInterestProfileIfDue updates the profile weekly. A profile the
// user edited is never rewritten: only new lines are appended. Skipping
// edited profiles entirely left them stale while feedback kept arriving.
func RefreshAIInterestProfileIfDue(store *storage.Storage, user *model.User, userIntegrations *model.Integration, now time.Time) error {
	settings, err := store.AISettings(user.ID)
	if err != nil {
		return err
	}
	if settings.InterestProfileGeneratedAt != nil && now.Sub(*settings.InterestProfileGeneratedAt) < aiProfileRefreshInterval {
		return nil
	}
	if settings.InterestProfileEdited {
		return appendAIInterestProfileLines(store, user, userIntegrations, settings, now)
	}
	_, err = GenerateAIInterestProfile(store, user, userIntegrations, settings, now, false)
	return err
}

// appendAIInterestProfileLines adds lines for patterns in recent feedback
// that the edited profile does not state, and keeps every line of the user.
func appendAIInterestProfileLines(store *storage.Storage, user *model.User, userIntegrations *model.Integration, settings *model.AISettings, now time.Time) error {
	if !aiIntegrationComplete(userIntegrations) {
		return nil
	}
	digest, err := recentAIFeedbackDigest(store, user.ID, settings, now, aiProfileMinLabels)
	if err != nil || digest == "" {
		return err
	}
	client := ai.NewClient(userIntegrations.AIProviderURL, userIntegrations.AIAPIKey, userIntegrations.AIModel)
	additions, err := client.GenerateInterestProfileAdditions(digest, settings.InterestProfile, user.Language)
	if err != nil {
		return err
	}
	settings.InterestProfile, settings.InterestProfileAdded = mergeInterestProfileAdditions(settings.InterestProfile, additions)
	// The date is set even without additions so the check runs weekly.
	settings.InterestProfileGeneratedAt = &now
	return store.UpdateAISettings(settings)
}

// mergeInterestProfileAdditions appends the additions that are not already
// lines of the profile. Every line of the profile is kept unchanged. It
// returns the merged profile and the lines actually added.
func mergeInterestProfileAdditions(profile string, additions []string) (string, string) {
	existing := map[string]bool{}
	for _, line := range strings.Split(profile, "\n") {
		existing[strings.TrimSpace(line)] = true
	}
	var added []string
	for _, line := range additions {
		if !existing[line] {
			existing[line] = true
			added = append(added, line)
		}
	}
	if len(added) == 0 {
		return profile, ""
	}
	return strings.TrimSpace(profile + "\n" + strings.Join(added, "\n")), strings.Join(added, "\n")
}

// recentAIFeedbackDigest summarizes the feedback of the last 90 days, or
// returns "" when there are fewer than minimumLabels labels.
func recentAIFeedbackDigest(store *storage.Storage, userID int64, settings *model.AISettings, now time.Time, minimumLabels int) (string, error) {
	events, err := store.AIFeedbackEvents(userID, now.Add(-90*24*time.Hour))
	if err != nil {
		return "", err
	}
	feedbackEvents := make([]airanking.FeedbackEvent, 0, len(events))
	for _, event := range events {
		feedbackEvents = append(feedbackEvents, toFeedbackEvent(event))
	}
	labels := airanking.BuildLabels(feedbackEvents, settings.WeakNegativeWeight)
	if len(labels) < minimumLabels {
		return "", nil
	}
	return buildAIFeedbackDigest(store, userID, labels, settings)
}

// GenerateAIInterestProfile summarizes recent feedback with the LLM and
// stores it. force=true is the explicit "regenerate" action; it also works
// on an edited profile (kept as the base for the new one).
func GenerateAIInterestProfile(store *storage.Storage, user *model.User, userIntegrations *model.Integration, settings *model.AISettings, now time.Time, force bool) (string, error) {
	if !aiIntegrationComplete(userIntegrations) {
		return "", fmt.Errorf("AI integration is disabled or incomplete")
	}
	minimumLabels := aiProfileMinLabels
	if force {
		minimumLabels = 1
	}
	digest, err := recentAIFeedbackDigest(store, user.ID, settings, now, minimumLabels)
	if err != nil {
		return "", err
	}
	if digest == "" {
		if force {
			return "", fmt.Errorf("no feedback yet")
		}
		return "", nil
	}
	client := ai.NewClient(userIntegrations.AIProviderURL, userIntegrations.AIAPIKey, userIntegrations.AIModel)
	profile, err := client.GenerateInterestProfile(digest, settings.InterestProfile, user.Language)
	if err != nil {
		return "", err
	}
	settings.InterestProfile = strings.TrimSpace(profile)
	settings.InterestProfileGeneratedAt = &now
	settings.InterestProfileEdited = false
	settings.InterestProfileAdded = ""
	return settings.InterestProfile, store.UpdateAISettings(settings)
}

// buildAIFeedbackDigest lists recent rejected (with reasons) and wanted
// titles; weak negatives are left out, they say little about interests.
func buildAIFeedbackDigest(store *storage.Storage, userID int64, labels []airanking.Label, settings *model.AISettings) (string, error) {
	sort.SliceStable(labels, func(i, j int) bool { return labels[i].Time.After(labels[j].Time) })
	ids := make([]int64, 0, len(labels))
	for _, label := range labels {
		if label.Y == 1 || label.Weight >= 1 {
			ids = append(ids, label.EntryID)
		}
	}
	rows, err := store.AIEntryTrainingRows(userID, ids, settings.EmbeddingModel)
	if err != nil {
		return "", err
	}
	var rejected, wanted []string
	for _, label := range labels {
		row, ok := rows[label.EntryID]
		if !ok {
			continue
		}
		topics := strings.Join(row.Analysis.Topics, ", ")
		if label.Y == 1 && len(rejected) < 60 {
			reason := label.Reason
			if reason == "" {
				reason = "no reason"
			}
			rejected = append(rejected, fmt.Sprintf("- [%s] %s (topics: %s)", reason, row.Title, topics))
		} else if label.Y == 0 && label.Weight >= 1 && len(wanted) < 40 {
			wanted = append(wanted, fmt.Sprintf("- %s (topics: %s)", row.Title, topics))
		}
	}
	if len(rejected) == 0 && len(wanted) == 0 {
		return "", nil
	}
	return "Rejected articles:\n" + strings.Join(rejected, "\n") + "\n\nWanted articles (marked as wanted, opened, starred or unfolded):\n" + strings.Join(wanted, "\n"), nil
}
