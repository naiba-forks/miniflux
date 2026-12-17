// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui // import "miniflux.app/v2/internal/ui"

import (
	json_parser "encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"miniflux.app/v2/internal/http/request"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/integration/ai"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/ui/form"
	"miniflux.app/v2/internal/ui/view"
)

// Maximum length of a watch condition.
const maxAIWatchConditionLength = 500

// aiPushChannelView is one row of the push channel list.
type aiPushChannelView struct {
	Key        string
	Configured bool
	Enabled    bool
}

// showAISettingsPage renders every AI setting on one page: the model
// provider (formerly on the integrations page), embeddings, profile,
// ranking, watches, push and the weekly report.
func (h *handler) showAISettingsPage(w http.ResponseWriter, r *http.Request) {
	user, err := h.store.UserByID(request.UserID(r))
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	settings, err := h.store.AISettings(user.ID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	userIntegrations, err := h.store.Integration(user.ID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	channels := make([]aiPushChannelView, 0, len(integration.AIPushChannels))
	for _, channel := range integration.AIPushChannels {
		channels = append(channels, aiPushChannelView{
			Key:        channel,
			Configured: integration.AIPushChannelConfigured(channel, userIntegrations),
			Enabled:    settings.PushChannelEnabled(channel),
		})
	}
	watches, err := h.store.AIWatches(user.ID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	report, err := integration.BuildAIWeeklyReport(h.store, user.ID, time.Now())
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	deliveries, err := h.store.RecentAIPushDeliveries(user.ID, 20)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}

	view := view.New(h.tpl, r)
	view.Set("settings", settings)
	view.Set("provider", userIntegrations)
	view.Set("channels", channels)
	view.Set("watches", watches)
	view.Set("report", report)
	view.Set("deliveries", deliveries)
	view.Set("health", h.aiHealth(user.ID))
	view.Set("menu", "settings")
	view.Set("user", user)
	navMetadata, _ := h.store.GetNavMetadata(user.ID)
	view.Set("countUnread", navMetadata.CountUnread)
	view.Set("countErrorFeeds", navMetadata.CountErrorFeeds)
	view.Set("showAIDigest", navMetadata.ShowAIDigest)
	view.Set("countAIDigest", navMetadata.CountAIDigest)
	view.Set("hasSaveEntry", navMetadata.HasSaveEntry)
	view.HTML(w, r, "ai_settings")
}

// updateAISettings saves the whole settings form. Invalid values are
// rejected with a message instead of being clamped silently.
func (h *handler) updateAISettings(w http.ResponseWriter, r *http.Request) {
	sess := request.WebSession(r)
	printer := locale.NewPrinter(sess.Language())
	userID := request.UserID(r)
	settings, err := h.store.AISettings(userID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	userIntegrations, err := h.store.Integration(userID)
	if err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	providerChanged := applyAIProviderForm(r, userIntegrations)
	if err := applyAISettingsForm(r, settings); err != nil {
		sess.SetErrorMessage(printer.Printf("error.ai_settings_invalid", err.Error()))
		response.HTMLRedirect(w, r, h.routePath("/ai-settings"))
		return
	}
	if err := h.store.UpdateIntegration(userIntegrations); err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	// A new provider or model deserves another try on entries that failed
	// with the old configuration.
	if providerChanged {
		if err := h.store.ResetEntryAISummaryFailures(userID); err != nil {
			response.HTMLServerError(w, r, err)
			return
		}
	}
	if err := h.store.UpdateAISettings(settings); err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	sess.SetSuccessMessage(printer.Print("alert.prefs_saved"))
	response.HTMLRedirect(w, r, h.routePath("/ai-settings"))
}

// applyAIProviderForm updates the provider fields and reports whether they
// changed. An empty key field keeps the stored key (it is never echoed).
func applyAIProviderForm(r *http.Request, userIntegrations *model.Integration) bool {
	enabled := r.FormValue("ai_enabled") == "1"
	providerURL := strings.TrimSpace(r.FormValue("ai_provider_url"))
	modelName := strings.TrimSpace(r.FormValue("ai_model"))
	apiKey := userIntegrations.AIAPIKey
	if key := strings.TrimSpace(r.FormValue("ai_api_key")); key != "" {
		apiKey = key
	}
	changed := userIntegrations.AIEnabled != enabled || userIntegrations.AIProviderURL != providerURL ||
		userIntegrations.AIModel != modelName || userIntegrations.AIAPIKey != apiKey
	userIntegrations.AIEnabled, userIntegrations.AIProviderURL = enabled, providerURL
	userIntegrations.AIModel, userIntegrations.AIAPIKey = modelName, apiKey
	return changed
}

func applyAISettingsForm(r *http.Request, settings *model.AISettings) error {
	parseFloat := func(name string, minValue, maxValue float64) (float64, error) {
		value, err := strconv.ParseFloat(strings.TrimSpace(r.FormValue(name)), 64)
		if err != nil || value < minValue || value > maxValue {
			return 0, errors.New(name)
		}
		return value, nil
	}
	parseInt := func(name string, minValue, maxValue int) (int, error) {
		value, err := strconv.Atoi(strings.TrimSpace(r.FormValue(name)))
		if err != nil || value < minValue || value > maxValue {
			return 0, errors.New(name)
		}
		return value, nil
	}
	var err error
	settings.EmbeddingURL = strings.TrimSpace(r.FormValue("embedding_url"))
	settings.EmbeddingModel = strings.TrimSpace(r.FormValue("embedding_model"))
	if key := strings.TrimSpace(r.FormValue("embedding_api_key")); key != "" {
		settings.EmbeddingAPIKey = key
	}
	if r.FormValue("embedding_api_key_clear") == "1" {
		settings.EmbeddingAPIKey = ""
	}
	if (settings.EmbeddingURL == "") != (settings.EmbeddingModel == "") {
		return errors.New("embedding_url / embedding_model")
	}
	profile := strings.TrimSpace(r.FormValue("interest_profile"))
	if len([]rune(profile)) > 4000 {
		return errors.New("interest_profile")
	}
	if profile != settings.InterestProfile {
		settings.InterestProfile = profile
		settings.InterestProfileEdited = true
	}
	if r.Form.Has("learned_interest_profile") {
		learned := strings.TrimSpace(r.FormValue("learned_interest_profile"))
		if len([]rune(learned)) > 4000 {
			return errors.New("learned_interest_profile")
		}
		// A manually entered recent preference needs its own expiry clock.
		if learned != "" && learned != settings.LearnedInterestProfile {
			editedAt := time.Now()
			settings.InterestProfileGeneratedAt = &editedAt
		}
		settings.LearnedInterestProfile = learned
	}
	if settings.FoldThreshold, err = parseFloat("fold_threshold", 0.05, 0.99); err != nil {
		return err
	}
	if settings.WeakNegativeWeight, err = parseFloat("weak_negative_weight", 0, 1); err != nil {
		return err
	}
	if settings.DedupThreshold, err = parseFloat("dedup_threshold", 0.5, 0.999); err != nil {
		return err
	}
	if settings.DecayHalfLifeDays, err = parseInt("decay_half_life_days", 1, 3650); err != nil {
		return err
	}
	if settings.DailyExplorationLimit, err = parseInt("daily_exploration_limit", 0, 100); err != nil {
		return err
	}
	if settings.DedupWindowHours, err = parseInt("dedup_window_hours", 1, 720); err != nil {
		return err
	}
	if settings.AutoReadFoldedDays, err = parseInt("auto_read_folded_days", 0, 365); err != nil {
		return err
	}
	if settings.PushDailyLimit, err = parseInt("push_daily_limit", 0, 1000); err != nil {
		return err
	}
	if settings.PushQuietStart, err = parseInt("push_quiet_start", -1, 23); err != nil {
		return err
	}
	if settings.PushQuietEnd, err = parseInt("push_quiet_end", -1, 23); err != nil {
		return err
	}
	settings.PushHighValueEnabled = r.FormValue("push_high_value_enabled") == "1"
	channels := []string{}
	for _, channel := range integration.AIPushChannels {
		if r.FormValue("push_channel_"+channel) == "1" {
			channels = append(channels, channel)
		}
	}
	settings.PushChannels = channels
	return nil
}

type aiEmbeddingTestRequest struct {
	URL    string `json:"url"`
	Model  string `json:"model"`
	APIKey string `json:"api_key"`
}

// testAIEmbedding checks the (possibly unsaved) vector service settings.
func (h *handler) testAIEmbedding(w http.ResponseWriter, r *http.Request) {
	var req aiEmbeddingTestRequest
	if err := json_parser.NewDecoder(r.Body).Decode(&req); err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	if strings.TrimSpace(req.URL) == "" || strings.TrimSpace(req.Model) == "" {
		response.JSONBadRequest(w, r, errors.New("url and model are required"))
		return
	}
	if req.APIKey == "" {
		settings, err := h.store.AISettings(request.UserID(r))
		if err == nil {
			req.APIKey = settings.EmbeddingAPIKey
		}
	}
	dims, err := ai.NewEmbeddingClient(strings.TrimSpace(req.URL), req.APIKey, strings.TrimSpace(req.Model)).TestConnection()
	if err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	response.JSON(w, r, map[string]any{"ok": true, "dimensions": dims})
}

// testAIPush sends a test notification with the integration form as it is
// on screen (unsaved values included). Nothing is stored.
func (h *handler) testAIPush(w http.ResponseWriter, r *http.Request) {
	userID := request.UserID(r)
	channel := r.FormValue("ai_push_test_channel")
	known := false
	for _, value := range integration.AIPushChannels {
		known = known || value == channel
	}
	if !known {
		response.JSONBadRequest(w, r, errors.New("unknown channel"))
		return
	}
	userIntegrations, err := h.store.Integration(userID)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	form.NewIntegrationForm(r).Merge(userIntegrations)
	if err := integration.SendAIPushTest(channel, userIntegrations, request.WebSession(r).Language()); err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	response.JSON(w, r, map[string]bool{"ok": true})
}

// regenerateAIProfile rebuilds the profile from feedback with the LLM.
func (h *handler) regenerateAIProfile(w http.ResponseWriter, r *http.Request) {
	userID := request.UserID(r)
	user, err := h.store.UserByID(userID)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	userIntegrations, err := h.store.Integration(userID)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	settings, err := h.store.AISettings(userID)
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	profile, err := integration.GenerateAIInterestProfile(h.store, user, userIntegrations, settings, time.Now(), true)
	if err != nil {
		response.JSONBadRequest(w, r, err)
		return
	}
	response.JSON(w, r, map[string]string{"profile": profile})
}

// retrainAIModel refits the model now instead of waiting for the night.
func (h *handler) retrainAIModel(w http.ResponseWriter, r *http.Request) {
	fitted, err := integration.RetrainAIRankingModel(h.store, request.UserID(r), time.Now())
	if err != nil {
		response.JSONServerError(w, r, err)
		return
	}
	if fitted == nil {
		response.JSON(w, r, map[string]any{"trained": false})
		return
	}
	response.JSON(w, r, map[string]any{"trained": true, "version": fitted.Version})
}

// createAIWatch adds a watch; it applies to articles analyzed from now on.
func (h *handler) createAIWatch(w http.ResponseWriter, r *http.Request) {
	sess := request.WebSession(r)
	printer := locale.NewPrinter(sess.Language())
	condition := strings.TrimSpace(r.FormValue("condition"))
	if condition == "" || len([]rune(condition)) > maxAIWatchConditionLength {
		sess.SetErrorMessage(printer.Printf("error.ai_settings_invalid", "condition"))
		response.HTMLRedirect(w, r, h.routePath("/ai-settings#ai-watches"))
		return
	}
	if _, err := h.store.CreateAIWatch(request.UserID(r), condition, r.FormValue("push_enabled") == "1"); err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	response.HTMLRedirect(w, r, h.routePath("/ai-settings#ai-watches"))
}

// updateAIWatch changes whether a watch is checked and pushed.
func (h *handler) updateAIWatch(w http.ResponseWriter, r *http.Request) {
	watchID := request.RouteInt64Param(r, "watchID")
	if err := h.store.UpdateAIWatchFlags(request.UserID(r), watchID, r.FormValue("enabled") == "1", r.FormValue("push_enabled") == "1"); err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	response.HTMLRedirect(w, r, h.routePath("/ai-settings#ai-watches"))
}

// deleteAIWatch removes a watch and its matches.
func (h *handler) deleteAIWatch(w http.ResponseWriter, r *http.Request) {
	watchID := request.RouteInt64Param(r, "watchID")
	if err := h.store.DeleteAIWatch(request.UserID(r), watchID); err != nil {
		response.HTMLServerError(w, r, err)
		return
	}
	response.HTMLRedirect(w, r, h.routePath("/ai-settings#ai-watches"))
}
