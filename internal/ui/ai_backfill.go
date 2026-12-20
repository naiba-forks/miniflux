// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	json_parser "encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/integration/ai"
	"miniflux.app/v2/internal/model"
)

func (h *handler) aiBackfill(w http.ResponseWriter, r *http.Request) {
	userID := request.UserID(r)

	if integration.IsAIProcessingRunning(userID) {
		response.NoContent(w, r)
		return
	}

	userIntegrations, err := h.store.Integration(userID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	user, err := h.store.UserByID(userID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	go integration.BackfillAISummaries(h.store, userID, userIntegrations, user.Language)

	response.NoContent(w, r)
}

func (h *handler) aiForceBackfill(w http.ResponseWriter, r *http.Request) {
	userID := request.UserID(r)

	if integration.IsAIProcessingRunning(userID) {
		response.NoContent(w, r)
		return
	}

	userIntegrations, err := h.store.Integration(userID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	user, err := h.store.UserByID(userID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	go integration.ForceBackfillAISummaries(h.store, userID, userIntegrations, user.Language)

	response.NoContent(w, r)
}

type aiBackfillStatusResponse struct {
	Running     bool                           `json:"running"`
	Stoppable   bool                           `json:"stoppable"`
	Pending     int                            `json:"pending"`
	Summarized  int                            `json:"summarized"`
	Failed      int                            `json:"failed"`
	LastError   string                         `json:"last_error,omitempty"`
	LastErrorAt *time.Time                     `json:"last_error_at,omitempty"`
	MaxAttempts int                            `json:"max_attempts"`
	State       *integration.AIProcessingState `json:"state,omitempty"`
}

func (h *handler) aiBackfillStatus(w http.ResponseWriter, r *http.Request) {
	userID := request.UserID(r)

	stats, err := h.store.AISummaryQueueStats(userID)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}

	backfillRunning := integration.IsBackfillRunning(userID)
	result := aiBackfillStatusResponse{
		Running:     integration.IsAIProcessingRunning(userID) || backfillRunning,
		Stoppable:   backfillRunning,
		Pending:     stats.Pending,
		Summarized:  stats.Summarized,
		Failed:      stats.Failed,
		LastError:   stats.LastError,
		LastErrorAt: stats.LastErrorAt,
		MaxAttempts: model.MaxAISummaryFailures,
	}
	if state, ok := integration.GetAIProcessingState(userID); ok {
		result.State = &state
	}

	response.JSON(w, r, result)
}

func (h *handler) aiStopBackfill(w http.ResponseWriter, r *http.Request) {
	userID := request.UserID(r)
	integration.StopBackfill(userID)
	response.NoContent(w, r)
}

func (h *handler) aiProviderPreview(r *http.Request) (*ai.Client, error) {
	var req struct {
		ProviderURL string          `json:"provider_url"`
		APIKey      string          `json:"api_key"`
		Models      []model.AIModel `json:"models"`
	}
	if err := json_parser.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, err
	}
	if err := validateAIModels(req.Models); err != nil {
		return nil, err
	}
	req.ProviderURL = strings.TrimSpace(req.ProviderURL)
	stored, err := h.store.Integration(request.UserID(r))
	if err != nil {
		return nil, errors.New("unable to load provider")
	}
	key, err := providerAPIKey(stored, req.ProviderURL, req.APIKey)
	if err != nil {
		return nil, err
	}
	if req.ProviderURL == "" || key == "" || len(req.Models) == 0 {
		return nil, errors.New("provider URL, API key, and model are required")
	}
	return ai.NewClient(req.ProviderURL, key, req.Models), nil
}

func (h *handler) aiModelLimits(w http.ResponseWriter, r *http.Request) {
	client, err := h.aiProviderPreview(r)
	if err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	limits, err := client.ModelLimits(r.Context())
	if err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	response.JSON(w, r, limits)
}

func (h *handler) aiTestConnection(w http.ResponseWriter, r *http.Request) {
	client, err := h.aiProviderPreview(r)
	if err == nil {
		err = client.TestConnection()
	}
	if err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	response.JSON(w, r, map[string]bool{"ok": true})
}
