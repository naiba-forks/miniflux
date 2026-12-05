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
		metricEvents = append(metricEvents, airanking.MetricEvent{EntryID: event.EntryID, Type: event.Type, Folded: folded, Exploration: exploration})
		if event.Type == airanking.EventThumbDown && event.Reason != "" {
			reasons = append(reasons, event.Reason)
		}
		entryIDs = append(entryIDs, event.EntryID)
	}
	report := &AIWeeklyReport{Since: since, Metrics: airanking.ComputeWeeklyMetrics(metricEvents, reasons)}

	settings, err := store.AISettings(userID)
	if err != nil {
		return nil, err
	}
	feedbackEvents := make([]airanking.FeedbackEvent, 0, len(events))
	for _, event := range events {
		feedbackEvents = append(feedbackEvents, airanking.FeedbackEvent{EntryID: event.EntryID, Type: event.Type, Reason: event.Reason, CreatedAt: event.CreatedAt})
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
		if event.Type == airanking.EventOpened || event.Type == airanking.EventStarred {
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

// RefreshAIInterestProfileIfDue regenerates the profile weekly. A profile
// the user edited is never overwritten automatically.
func RefreshAIInterestProfileIfDue(store *storage.Storage, user *model.User, userIntegrations *model.Integration, now time.Time) error {
	settings, err := store.AISettings(user.ID)
	if err != nil {
		return err
	}
	if settings.InterestProfileEdited {
		return nil
	}
	if settings.InterestProfileGeneratedAt != nil && now.Sub(*settings.InterestProfileGeneratedAt) < aiProfileRefreshInterval {
		return nil
	}
	_, err = GenerateAIInterestProfile(store, user, userIntegrations, settings, now, false)
	return err
}

// GenerateAIInterestProfile summarizes recent feedback with the LLM and
// stores it. force=true is the explicit "regenerate" action; it also works
// on an edited profile (kept as the base for the new one).
func GenerateAIInterestProfile(store *storage.Storage, user *model.User, userIntegrations *model.Integration, settings *model.AISettings, now time.Time, force bool) (string, error) {
	if !aiIntegrationComplete(userIntegrations) {
		return "", fmt.Errorf("AI integration is disabled or incomplete")
	}
	events, err := store.AIFeedbackEvents(user.ID, now.Add(-90*24*time.Hour))
	if err != nil {
		return "", err
	}
	feedbackEvents := make([]airanking.FeedbackEvent, 0, len(events))
	for _, event := range events {
		feedbackEvents = append(feedbackEvents, airanking.FeedbackEvent{EntryID: event.EntryID, Type: event.Type, Reason: event.Reason, CreatedAt: event.CreatedAt})
	}
	labels := airanking.BuildLabels(feedbackEvents, settings.WeakNegativeWeight)
	if len(labels) < aiProfileMinLabels && !force {
		return "", nil
	}
	digest, err := buildAIFeedbackDigest(store, user.ID, labels, settings)
	if err != nil {
		return "", err
	}
	if digest == "" {
		return "", fmt.Errorf("no feedback yet")
	}
	client := ai.NewClient(userIntegrations.AIProviderURL, userIntegrations.AIAPIKey, userIntegrations.AIModel)
	profile, err := client.GenerateInterestProfile(digest, settings.InterestProfile, user.Language)
	if err != nil {
		return "", err
	}
	settings.InterestProfile = strings.TrimSpace(profile)
	settings.InterestProfileGeneratedAt = &now
	settings.InterestProfileEdited = false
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
	return "Rejected articles:\n" + strings.Join(rejected, "\n") + "\n\nWanted articles (opened, starred or unfolded):\n" + strings.Join(wanted, "\n"), nil
}
