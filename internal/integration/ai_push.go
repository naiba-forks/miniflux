// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration // import "miniflux.app/v2/internal/integration"

import (
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net"
	"strings"
	"time"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/integration/apprise"
	"miniflux.app/v2/internal/integration/discord"
	"miniflux.app/v2/internal/integration/gotify"
	"miniflux.app/v2/internal/integration/matrixbot"
	"miniflux.app/v2/internal/integration/ntfy"
	"miniflux.app/v2/internal/integration/pushover"
	"miniflux.app/v2/internal/integration/slack"
	"miniflux.app/v2/internal/integration/telegrambot"
	"miniflux.app/v2/internal/integration/webhook"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

// AI push channels reuse the credentials of the upstream integrations.
const (
	AIPushChannelTelegram = "telegram_bot"
	AIPushChannelGotify   = "gotify"
	AIPushChannelNtfy     = "ntfy"
	AIPushChannelPushover = "pushover"
	AIPushChannelApprise  = "apprise"
	AIPushChannelDiscord  = "discord"
	AIPushChannelSlack    = "slack"
	AIPushChannelMatrix   = "matrix"
	AIPushChannelWebhook  = "webhook"
)

// AIPushChannels lists channels in display order.
var AIPushChannels = []string{
	AIPushChannelTelegram, AIPushChannelGotify, AIPushChannelNtfy, AIPushChannelPushover, AIPushChannelApprise,
	AIPushChannelDiscord, AIPushChannelSlack, AIPushChannelMatrix, AIPushChannelWebhook,
}

// Push triggers.
const (
	aiPushTriggerWatch     = "watch"
	aiPushTriggerHighValue = "high_value"
)

// Thresholds of the high value trigger: very unlikely to be rejected and
// rich in information.
const (
	aiHighValueMaxReject  = 0.05
	aiHighValueMinQuality = 0.75
)

// Failed deliveries are retried up to this many attempts in total.
const aiPushMaxAttempts = 3

// aiPushMessage is a channel-independent notification.
type aiPushMessage struct {
	Title string
	Body  string
	URL   string
}

type aiPushCandidate struct {
	EntryID int64
	Trigger string
	Message aiPushMessage
	// BatchLine names the entry in a merged message. A watch title only
	// names the condition, so merged watch matches were indistinguishable.
	BatchLine string
}

// AIPushChannelConfigured reports whether the integration of a channel is
// enabled and has the credentials needed to send.
func AIPushChannelConfigured(channel string, i *model.Integration) bool {
	switch channel {
	case AIPushChannelTelegram:
		return i.TelegramBotEnabled && i.TelegramBotToken != "" && i.TelegramBotChatID != ""
	case AIPushChannelGotify:
		return i.GotifyEnabled && i.GotifyURL != "" && i.GotifyToken != ""
	case AIPushChannelNtfy:
		return i.NtfyEnabled && i.NtfyTopic != ""
	case AIPushChannelPushover:
		return i.PushoverEnabled && i.PushoverUser != "" && i.PushoverToken != ""
	case AIPushChannelApprise:
		return i.AppriseEnabled && i.AppriseURL != "" && i.AppriseServicesURL != ""
	case AIPushChannelDiscord:
		return i.DiscordEnabled && i.DiscordWebhookLink != ""
	case AIPushChannelSlack:
		return i.SlackEnabled && i.SlackWebhookLink != ""
	case AIPushChannelMatrix:
		return i.MatrixBotEnabled && i.MatrixBotURL != "" && i.MatrixBotChatID != ""
	case AIPushChannelWebhook:
		return i.WebhookEnabled && i.WebhookURL != ""
	}
	return false
}

// aiPushSender sends a message; tests replace it.
var aiPushSender = sendAIPushMessage

// sendAIPushMessage sends through the upstream integration clients.
// Telegram, Gotify and Matrix use message-level APIs; the others only take
// entries, so a synthetic entry carries the notification.
func sendAIPushMessage(channel string, i *model.Integration, message aiPushMessage) error {
	switch channel {
	case AIPushChannelTelegram:
		text := "<b>" + html.EscapeString(message.Title) + "</b>\n" + html.EscapeString(message.Body)
		if message.URL != "" {
			text += "\n" + html.EscapeString(message.URL)
		}
		request := &telegrambot.MessageRequest{
			ChatID:                i.TelegramBotChatID,
			Text:                  text,
			ParseMode:             "HTML",
			DisableWebPagePreview: i.TelegramBotDisableWebPagePreview,
			DisableNotification:   i.TelegramBotDisableNotification,
		}
		if i.TelegramBotTopicID != nil {
			request.MessageThreadID = *i.TelegramBotTopicID
		}
		_, err := telegrambot.NewClient(i.TelegramBotToken, i.TelegramBotChatID).SendMessage(request)
		return err
	case AIPushChannelGotify:
		extras := map[string]any{}
		if message.URL != "" {
			extras["client::notification"] = map[string]any{"click": map[string]any{"url": message.URL}}
		}
		body := message.Body
		if message.URL != "" {
			body += "\n" + message.URL
		}
		return gotify.NewClient(i.GotifyURL, i.GotifyToken, i.GotifyPriority).SendMessage(message.Title, body, i.GotifyPriority, extras)
	case AIPushChannelMatrix:
		client := matrixbot.NewClient(i.MatrixBotURL)
		discovery, err := client.DiscoverEndpoints()
		if err != nil {
			return err
		}
		login, err := client.Login(discovery.HomeServerInformation.BaseURL, i.MatrixBotUser, i.MatrixBotPassword)
		if err != nil {
			return err
		}
		text := message.Title + "\n" + message.Body + "\n" + message.URL
		formatted := "<strong>" + html.EscapeString(message.Title) + "</strong><br>" + strings.ReplaceAll(html.EscapeString(message.Body), "\n", "<br>")
		if message.URL != "" {
			formatted += fmt.Sprintf(`<br><a href=%q>%s</a>`, message.URL, html.EscapeString(message.URL))
		}
		_, err = client.SendFormattedTextMessage(discovery.HomeServerInformation.BaseURL, login.AccessToken, i.MatrixBotChatID, text, formatted)
		return err
	}

	feed, entries := syntheticAIPushEntry(message)
	switch channel {
	case AIPushChannelNtfy:
		return ntfy.NewClient(i.NtfyURL, i.NtfyTopic, i.NtfyAPIToken, i.NtfyUsername, i.NtfyPassword, i.NtfyIconURL, i.NtfyInternalLinks, 0).SendMessages(feed, entries)
	case AIPushChannelPushover:
		return pushover.NewClient(i.PushoverUser, i.PushoverToken, 0, i.PushoverDevice, i.PushoverPrefix).SendMessages(feed, entries)
	case AIPushChannelApprise:
		return apprise.NewClient(i.AppriseServicesURL, i.AppriseURL).SendNotification(feed, entries)
	case AIPushChannelDiscord:
		return discord.NewClient(i.DiscordWebhookLink).SendDiscordMsg(feed, entries)
	case AIPushChannelSlack:
		return slack.NewClient(i.SlackWebhookLink).SendSlackMsg(feed, entries)
	case AIPushChannelWebhook:
		return webhook.NewClient(i.WebhookURL, i.WebhookSecret).SendNewEntriesWebhookEvent(feed, entries)
	}
	return fmt.Errorf("unknown AI push channel %q", channel)
}

func syntheticAIPushEntry(message aiPushMessage) (*model.Feed, model.Entries) {
	entry := model.NewEntry()
	entry.Title = message.Title + " — " + message.Body
	entry.URL = message.URL
	entry.Content = html.EscapeString(message.Body)
	entry.Date = time.Now()
	entry.Feed.Title = "Miniflux AI"
	return entry.Feed, model.Entries{entry}
}

// isUncertainPushError reports errors after which the message may or may
// not have been delivered (timeouts). Those are never resent automatically.
func isUncertainPushError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// SendAIPushTest sends a sample message with the given (possibly unsaved)
// integration configuration. Test messages are not recorded as deliveries.
func SendAIPushTest(channel string, i *model.Integration, language string) error {
	if !AIPushChannelConfigured(channel, i) {
		return errors.New(locale.NewPrinter(language).Print("error.ai_push_channel_not_configured"))
	}
	printer := locale.NewPrinter(language)
	return aiPushSender(channel, i, aiPushMessage{
		Title: printer.Print("ai.push.test_title"),
		Body:  printer.Print("ai.push.test_body"),
	})
}

// queuePush collects notifications for the batch: articles matching a
// watch with push enabled, and optionally very valuable articles.
func (p *aiEntryProcessor) queuePush(entry *model.Entry, analysis *airanking.Analysis, decision airanking.Decision, matches []model.AIWatchMatch) {
	if len(p.settings.PushChannels) == 0 {
		return
	}
	printer := locale.NewPrinter(p.language)
	pushWatch := make(map[int64]bool, len(p.watches))
	for _, watch := range p.watches {
		pushWatch[watch.ID] = watch.PushEnabled
	}
	var conditions, reasons []string
	for _, match := range matches {
		if !pushWatch[match.WatchID] {
			continue
		}
		conditions = append(conditions, match.Condition)
		if match.Reason != "" {
			reasons = append(reasons, match.Reason)
		}
	}
	if len(conditions) > 0 {
		body := entry.Title
		if len(reasons) > 0 {
			body += "\n" + strings.Join(reasons, "; ")
		}
		title := printer.Printf("ai.push.watch_title", strings.Join(conditions, "; "))
		p.pushCandidates = append(p.pushCandidates, aiPushCandidate{
			EntryID:   entry.ID,
			Trigger:   aiPushTriggerWatch,
			Message:   aiPushMessage{Title: title, Body: body + "\n" + analysis.Summary, URL: entry.URL},
			BatchLine: entry.Title + " (" + title + ")",
		})
		return
	}
	if p.settings.PushHighValueEnabled && len(matches) == 0 && decision.PReject <= aiHighValueMaxReject && analysis.QualityScore() >= aiHighValueMinQuality {
		p.pushCandidates = append(p.pushCandidates, aiPushCandidate{
			EntryID: entry.ID,
			Trigger: aiPushTriggerHighValue,
			Message: aiPushMessage{Title: printer.Printf("ai.push.high_value_title", entry.Title), Body: analysis.Summary, URL: entry.URL},
		})
	}
}

// dispatchPushes sends the batch notifications. Several candidates are
// merged into one message per channel. During quiet hours deliveries are
// stored as deferred and sent by the retry job afterwards.
func (p *aiEntryProcessor) dispatchPushes() {
	candidates := p.pushCandidates
	p.pushCandidates = nil
	if len(candidates) == 0 {
		return
	}
	userIntegrations, err := p.store.Integration(p.userID)
	if err != nil {
		slog.Warn("AI push: unable to load integrations", slog.Any("error", err))
		return
	}
	user, err := p.store.UserByID(p.userID)
	if err != nil || user == nil {
		slog.Warn("AI push: unable to load user", slog.Any("error", err))
		return
	}
	deliverAIPushCandidates(p.store, user, userIntegrations, p.settings, candidates, time.Now())
}

func deliverAIPushCandidates(store *storage.Storage, user *model.User, userIntegrations *model.Integration, settings *model.AISettings, candidates []aiPushCandidate, now time.Time) {
	startOfDay := startOfUserDay(now, user.Timezone)
	sent, err := store.CountAIPushDeliveriesSince(user.ID, startOfDay)
	if err != nil {
		slog.Warn("AI push: unable to count deliveries", slog.Any("error", err))
		return
	}
	remaining := settings.PushDailyLimit - sent
	if remaining <= 0 {
		slog.Info("AI push: daily limit reached, notifications skipped", slog.Int64("user_id", user.ID), slog.Int("skipped", len(candidates)))
		return
	}
	if len(candidates) > remaining {
		slog.Info("AI push: daily limit reached, notifications skipped", slog.Int64("user_id", user.ID), slog.Int("skipped", len(candidates)-remaining))
		candidates = candidates[:remaining]
	}
	quiet := inQuietHours(now, user.Timezone, settings.PushQuietStart, settings.PushQuietEnd)

	for _, channel := range settings.PushChannels {
		if !AIPushChannelConfigured(channel, userIntegrations) {
			slog.Warn("AI push: channel enabled for AI push but not configured", slog.Int64("user_id", user.ID), slog.String("channel", channel))
			continue
		}
		claimed := make([]aiPushCandidate, 0, len(candidates))
		for _, candidate := range candidates {
			status := "claimed"
			if quiet {
				status = "deferred"
			}
			ok, err := store.ClaimAIPushDelivery(user.ID, "entry", candidate.EntryID, channel, candidate.Trigger, candidate.Message.Title, aiPushMaxAttempts, status)
			if err != nil {
				slog.Warn("AI push: unable to claim delivery", slog.Any("error", err))
				continue
			}
			if ok && !quiet {
				claimed = append(claimed, candidate)
			}
		}
		if len(claimed) > 0 {
			sendClaimedAIPushes(store, user, userIntegrations, channel, claimed)
		}
	}
}

// sendClaimedAIPushes sends claimed candidates, merged into one message
// when there are several, and records the outcome for each target.
func sendClaimedAIPushes(store *storage.Storage, user *model.User, userIntegrations *model.Integration, channel string, claimed []aiPushCandidate) {
	message := claimed[0].Message
	if len(claimed) > 1 {
		printer := locale.NewPrinter(user.Language)
		parts := make([]string, 0, len(claimed))
		for _, candidate := range claimed {
			line := candidate.BatchLine
			if line == "" {
				line = candidate.Message.Title
			}
			parts = append(parts, "• "+line+"\n  "+candidate.Message.URL)
		}
		message = aiPushMessage{Title: printer.Plural("ai.push.batch_title", len(claimed), len(claimed)), Body: strings.Join(parts, "\n")}
	}
	err := aiPushSender(channel, userIntegrations, message)
	status, lastError := "sent", ""
	if err != nil {
		lastError = err.Error()
		status = "failed"
		if isUncertainPushError(err) {
			status = "uncertain"
		}
		slog.Warn("AI push: delivery failed", slog.Int64("user_id", user.ID), slog.String("channel", channel), slog.String("status", status), slog.Any("error", err))
	}
	for _, candidate := range claimed {
		if finishErr := store.FinishAIPushDelivery(user.ID, "entry", candidate.EntryID, channel, status, lastError); finishErr != nil {
			slog.Warn("AI push: unable to record delivery", slog.Any("error", finishErr))
		}
	}
}

// RetryAIPushDeliveries resends definitely failed deliveries and deferred
// ones once quiet hours are over. Uncertain deliveries are left alone.
func RetryAIPushDeliveries(store *storage.Storage, user *model.User, now time.Time) {
	settings, err := store.AISettings(user.ID)
	if err != nil || len(settings.PushChannels) == 0 {
		return
	}
	if inQuietHours(now, user.Timezone, settings.PushQuietStart, settings.PushQuietEnd) {
		return
	}
	pending, err := store.RetryableAIPushDeliveries(user.ID, aiPushMaxAttempts)
	if err != nil || len(pending) == 0 {
		return
	}
	userIntegrations, err := store.Integration(user.ID)
	if err != nil {
		return
	}
	byChannel := map[string][]aiPushCandidate{}
	for _, delivery := range pending {
		message, err := rebuildAIPushMessage(store, user, delivery)
		if err != nil {
			slog.Warn("AI push: unable to rebuild message", slog.Int64("entry_id", delivery.TargetID), slog.Any("error", err))
			continue
		}
		ok, err := store.ClaimAIPushDelivery(user.ID, delivery.TargetType, delivery.TargetID, delivery.Channel, delivery.Trigger, delivery.Title, aiPushMaxAttempts, "claimed")
		if err != nil || !ok {
			continue
		}
		byChannel[delivery.Channel] = append(byChannel[delivery.Channel], aiPushCandidate{EntryID: delivery.TargetID, Trigger: delivery.Trigger, Message: message})
	}
	for channel, claimed := range byChannel {
		if AIPushChannelConfigured(channel, userIntegrations) {
			sendClaimedAIPushes(store, user, userIntegrations, channel, claimed)
		} else {
			for _, candidate := range claimed {
				_ = store.FinishAIPushDelivery(user.ID, "entry", candidate.EntryID, channel, "failed", "channel is not configured")
			}
		}
	}
}

func rebuildAIPushMessage(store *storage.Storage, user *model.User, delivery storage.AIPushDelivery) (aiPushMessage, error) {
	entry, err := store.NewEntryQueryBuilder(user.ID).WithEntryIDs(delivery.TargetID).WithoutContent().GetEntry()
	if err != nil || entry == nil {
		return aiPushMessage{}, fmt.Errorf("entry not found: %v", err)
	}
	analyses, err := store.EntryAIAnalyses(user.ID, []int64{entry.ID})
	if err != nil {
		return aiPushMessage{}, err
	}
	summary := entry.AISummary
	if analysis, ok := analyses[entry.ID]; ok {
		summary = analysis.Analysis.Summary
	}
	return aiPushMessage{Title: delivery.Title, Body: entry.Title + "\n" + summary, URL: entry.URL}, nil
}

func userLocation(timezone string) *time.Location {
	location, err := time.LoadLocation(timezone)
	if err != nil {
		return time.UTC
	}
	return location
}

func startOfUserDay(now time.Time, timezone string) time.Time {
	local := now.In(userLocation(timezone))
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
}

// inQuietHours checks whether now falls in [start, end) in the user's
// timezone. The window may cross midnight; -1 disables it.
func inQuietHours(now time.Time, timezone string, start, end int) bool {
	if start < 0 || end < 0 || start == end {
		return false
	}
	hour := now.In(userLocation(timezone)).Hour()
	if start < end {
		return hour >= start && hour < end
	}
	return hour >= start || hour < end
}
