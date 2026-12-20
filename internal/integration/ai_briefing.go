// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/integration/ai"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

func PrepareBriefing(store *storage.Storage, userID int64, minutes int, shadow bool) (airanking.Briefing, int64, error) {
	if minutes == 0 {
		saved, err := store.BriefingMinutes(userID)
		if err != nil {
			return airanking.Briefing{}, 0, err
		}
		minutes = saved
	}
	articles, total, err := store.BriefingArticles(userID)
	if err != nil {
		return airanking.Briefing{}, 0, err
	}
	now := time.Now()
	interests, err := store.BriefingInterests(userID, now)
	if err != nil {
		return airanking.Briefing{}, 0, err
	}
	if !shadow {
		ids := make([]int64, len(articles))
		for i, a := range articles {
			ids[i] = a.ID
		}
		thumbs, err := store.AIThumbStates(userID, ids)
		if err != nil {
			return airanking.Briefing{}, 0, err
		}
		for i := range articles {
			vote := thumbs[articles[i].ID]
			articles[i].Up, articles[i].Down = vote.Up, vote.Down
		}
	}
	b := airanking.BuildBriefing(articles, interests, now, minutes)
	b.Total = total
	roundID, err := store.StartBriefing(userID, &b, shadow)
	return b, roundID, err
}

var ErrBriefingProvider = errors.New("topic summary unavailable")

type TopicResult struct {
	Points []ai.BriefingPoint `json:"points"`
	Cached bool               `json:"cached"`
}

func SummarizeBriefing(ctx context.Context, store *storage.Storage, userID int64, ids []int64) (TopicResult, error) {
	if len(ids) == 0 || len(ids) > ai.MaxBriefingSources {
		return TopicResult{}, storage.ErrBriefingExpired
	}
	// Never accept client-supplied article text or URLs. Only visible,
	// unfolded articles may be included, even after saving them for later.
	articles, _, err := store.BriefingArticles(userID)
	if err != nil {
		return TopicResult{}, err
	}
	byID := map[int64]airanking.BriefingArticle{}
	for _, a := range articles {
		if !a.Watch && !a.Folded {
			byID[a.ID] = a
		}
	}
	var sources []airanking.BriefingArticle
	for _, id := range ids {
		a, ok := byID[id]
		if !ok {
			return TopicResult{}, storage.ErrBriefingExpired
		}
		delete(byID, id)
		sources = append(sources, a)
	}
	user, err := store.UserByID(userID)
	if err != nil {
		return TopicResult{}, err
	}
	cfg, err := store.Integration(userID)
	if err != nil {
		return TopicResult{}, err
	}
	if !cfg.AIConfigured() {
		return TopicResult{}, ErrBriefingProvider
	}
	topic, err := ai.NewTopicBriefing(sources, user.Language, cfg.AIProviderURL, cfg.AIModels)
	if err != nil {
		return TopicResult{}, err
	}
	for _, deployment := range cfg.AIModels {
		if err := ctx.Err(); err != nil {
			return TopicResult{}, err
		}
		if !topic.Fits(deployment) {
			continue
		}
		id, cached, err := store.ReserveAIGeneration(userID, topic.Key, deployment.Name, "briefing", len(sources), false)
		if err != nil {
			return TopicResult{}, err
		}
		if cached != nil {
			result := TopicResult{Cached: true}
			err := json.Unmarshal(cached, &result.Points)
			return result, err
		}
		client := ai.NewClient(cfg.AIProviderURL, cfg.AIAPIKey, []model.AIModel{deployment})
		points, tokens, providerErr := client.GenerateBriefing(topic)
		var raw []byte
		if providerErr == nil {
			raw, err = json.Marshal(points)
			if err != nil {
				return TopicResult{}, err
			}
		}
		if err := store.FinishBriefingGeneration(userID, id, raw, tokens); err != nil {
			return TopicResult{}, err
		}
		if providerErr == nil {
			return TopicResult{Points: points}, nil
		}
	}
	return TopicResult{}, ErrBriefingProvider
}
