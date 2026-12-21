// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai // import "miniflux.app/v2/internal/integration/ai"

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kaptinlin/jsonrepair"
	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/model"
)

const (
	defaultClientTimeout = 30 * time.Second
	maxContentLength     = 4000
	maxModelJSONLength   = 64 * 1024
)

var htmlTagRegexp = regexp.MustCompile("<[^>]*>")

// thinkingTagRegexp matches <think>...</think> blocks that some AI models (e.g. DeepSeek, QWen) include
// in their responses. These contain internal reasoning that must be stripped before using the content.
var thinkingTagRegexp = regexp.MustCompile(`(?s)<think>.*?</think>`)

// GenerationStore serializes identical requests per reader, without holding
// a transaction open while the provider runs.
type GenerationStore interface {
	ReserveAIGeneration(userID int64, key, model, kind string, sources int, force bool) (int64, []byte, error)
	FinishBriefingGeneration(userID, id int64, result []byte, tokens int) error
}

// Client communicates with an OpenAI-compatible chat completions API.
type Client struct {
	providerURL string // e.g. "https://api.openai.com/v1"
	apiKey      string
	// models are tried in order; a later model is used only when every
	// earlier model fails for the same request.
	models []model.AIModel
	ledger GenerationStore
	userID int64
	force  bool
}

func NewReaderClient(store GenerationStore, cfg *model.Integration, force bool) *Client {
	client := NewClient(cfg.AIProviderURL, cfg.AIAPIKey, cfg.AIModels)
	client.ledger, client.userID, client.force = store, cfg.UserID, force
	return client
}

// NewClient tries the configured deployments in priority order.
func NewClient(providerURL, apiKey string, models []model.AIModel) *Client {
	return &Client{providerURL: providerURL, apiKey: apiKey, models: models}
}

// TestConnection verifies the complete OpenAI-compatible analysis path,
// including authentication, model availability, and the expected JSON output.
// Every configured model is tested on its own, because a fallback model
// that does not work would only be found when the first model fails.
func (c *Client) TestConnection() error {
	if len(c.models) == 0 {
		return errors.New("ai: no model is configured")
	}
	for _, deployment := range c.models {
		single := &Client{providerURL: c.providerURL, apiKey: c.apiKey, models: []model.AIModel{deployment}}
		if _, _, err := single.AnalyzeEntry(AnalysisInput{
			Title:    "Connection test",
			Content:  "This is a short connection test article about a new open source release with concrete version numbers.",
			Language: "en_US",
		}); err != nil {
			return fmt.Errorf("%s: %w", deployment.Name, err)
		}
	}
	return nil
}

// Only article prose can be shortened. The system instructions, title,
// source lists and structured payloads must survive each attempt intact.
type chatTask struct {
	kind                  string
	sources, outputs      int
	system, user, article string
	outputTokens          int
	timeout               time.Duration
}

func (task chatTask) request(deployment model.AIModel) (chatCompletionRequest, error) {
	// Keep the previous page-summary spending limit for deployments with
	// unknown input capacity. Never silently drop articles from a digest.
	if deployment.ContextWindow == 0 && deployment.MaxInputTokens == 0 && utf8.RuneCountInString(task.user) > maxContentLength*8 {
		return chatCompletionRequest{}, errors.New("ai: set the model context window for this large request")
	}
	if task.outputs > 0 && deployment.MaxOutputTokens > 0 && deployment.MaxOutputTokens < task.outputs*320 {
		return chatCompletionRequest{}, errors.New("ai: output limit too small for source group")
	}
	output := task.outputTokens
	if deployment.MaxOutputTokens > 0 {
		if task.kind == "screening" && deployment.MaxOutputTokens < task.outputTokens {
			return chatCompletionRequest{}, errors.New("ai: output limit too small for screening")
		}
		output = min(output, deployment.MaxOutputTokens)
	}
	// Tokenizers differ across deployments. Budget one token per UTF-8
	// byte conservatively and reserve room for the chat message framing.
	const framingTokens = 64
	available := len(task.article)
	fixed := framingTokens + len(task.system) + len(task.user)
	if deployment.ContextWindow > 0 {
		available = min(available, deployment.ContextWindow-output-fixed)
	}
	if deployment.MaxInputTokens > 0 {
		available = min(available, deployment.MaxInputTokens-fixed)
	}
	if available < 0 {
		return chatCompletionRequest{}, errors.New("ai: prompt exceeds model limits")
	}
	if available < len(task.article) {
		for available > 0 && !utf8.RuneStart(task.article[available]) {
			available--
		}
		if available == 0 {
			return chatCompletionRequest{}, errors.New("ai: no room for article in model context")
		}
	}
	return chatCompletionRequest{
		Model:       deployment.Name,
		Messages:    []chatMessage{{Role: "system", Content: task.system}, {Role: "user", Content: task.user + task.article[:available]}},
		Temperature: 0.3,
		MaxTokens:   output,
	}, nil
}

// completeWithFallback sends the request to each model in order and returns
// the first reply that accept (when given) does not reject, together with
// the model that produced it. A rejected reply counts as a failure, so a
// model that answers with unusable output also moves to the next model.
func (c *Client) completeWithFallback(task chatTask, accept func(content string) error) (string, string, error) {
	if len(c.models) == 0 {
		return "", "", errors.New("ai: no model is configured")
	}
	var failures []error
	canSplit := task.kind == "event" || task.kind == "batch"
	var key string
	if c.ledger != nil {
		identity, err := json.Marshal([]any{c.providerURL, c.models, task.kind, task.sources, task.system, task.user, task.article, task.outputTokens})
		if err != nil {
			return "", "", err
		}
		key = crypto.HashFromBytes(identity)
	}
	for index, deployment := range c.models {
		modelName := deployment.Name
		payload, err := task.request(deployment)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", modelName, err))
			continue
		}
		var reservation int64
		var cached []byte
		if c.ledger != nil {
			reservation, cached, err = c.ledger.ReserveAIGeneration(c.userID, key, modelName, task.kind, max(1, task.sources), c.force)
			if err != nil {
				return "", "", err
			}
		}
		type response struct {
			Content string
			Model   string
		}
		var content string
		var tokens int
		if cached != nil {
			var hit response
			if err = json.Unmarshal(cached, &hit); err != nil {
				return "", "", err
			}
			content, modelName = hit.Content, hit.Model
		} else {
			content, err = c.sendChat(payload, task.timeout, &tokens)
			if err != nil {
				canSplit = false
			}
		}
		if err == nil && accept != nil {
			err = accept(content)
		}
		if reservation != 0 {
			var stored []byte
			if err == nil {
				stored, err = json.Marshal(response{content, modelName})
			}
			if writeErr := c.ledger.FinishBriefingGeneration(c.userID, reservation, stored, tokens); writeErr != nil {
				return "", "", writeErr
			}
		}
		if cached != nil && err != nil {
			return "", "", err
		}
		if err == nil {
			return content, modelName, nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", modelName, err))
		if index+1 < len(c.models) {
			slog.Warn("AI model failed, trying the next model",
				slog.String("model", modelName),
				slog.String("next_model", c.models[index+1].Name),
				slog.Any("error", err),
			)
		}
	}
	if canSplit {
		return "", "", fmt.Errorf("%w: %v", ErrSplitSources, errors.Join(failures...))
	}
	return "", "", errors.Join(failures...)
}

func (c *Client) chatWithUsage(deployment model.AIModel, task chatTask, tokens *int) (string, error) {
	requestPayload, err := task.request(deployment)
	if err != nil {
		return "", err
	}
	return c.sendChat(requestPayload, task.timeout, tokens)
}

func (c *Client) sendChat(requestPayload chatCompletionRequest, timeout time.Duration, tokens *int) (string, error) {
	requestBody, err := json.Marshal(requestPayload)
	if err != nil {
		return "", fmt.Errorf("ai: unable to encode request body: %v", err)
	}

	apiEndpoint := strings.TrimRight(c.providerURL, "/") + "/chat/completions"
	request, err := http.NewRequest(http.MethodPost, apiEndpoint, bytes.NewReader(requestBody))
	if err != nil {
		return "", fmt.Errorf("ai: unable to create request: %v", err)
	}

	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+c.apiKey)

	// The shared transport reuses connections; see providerTransport.
	response, err := newProviderHTTPClient(timeout).Do(request)
	if err != nil {
		return "", fmt.Errorf("ai: unable to send request: %v", err)
	}
	defer response.Body.Close()

	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return "", fmt.Errorf("ai: unable to read response body: %v", err)
	}

	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ai: provider returned status %d: %s", response.StatusCode, truncateContent(string(responseBody), 512))
	}

	var completionResp chatCompletionResponse
	if err := json.Unmarshal(responseBody, &completionResp); err != nil {
		return "", fmt.Errorf("ai: unable to parse response JSON: %v", err)
	}

	if tokens != nil {
		usage := completionResp.Usage
		*tokens = max(0, usage.TotalTokens)
		if *tokens == 0 {
			*tokens = max(0, usage.PromptTokens) + max(0, usage.CompletionTokens)
		}
	}
	if len(completionResp.Choices) == 0 {
		return "", fmt.Errorf("ai: response contains no choices")
	}

	messageContent := stripThinkingContent(strings.TrimSpace(completionResp.Choices[0].Message.Content))
	if messageContent == "" {
		return "", fmt.Errorf("ai: response message content is empty")
	}
	return messageContent, nil
}

// parseModelJSON extracts the first JSON object accepted by decode from a
// model response. It accepts plain JSON, Markdown fenced JSON, and a short
// prose preamble/suffix. Each opening brace is tried as a candidate so
// braces in a preamble do not prevent a later valid object from being
// decoded. JSON repair is the last resort.
func parseModelJSON(content string, decode func(*strings.Reader) error) error {
	content = stripThinkingContent(strings.TrimSpace(content))
	if len(content) > maxModelJSONLength {
		return fmt.Errorf("model response is too large (%d bytes)", len(content))
	}

	normalized := normalizeModelJSONWhitespace(content)
	normalized = removeModelJSONTrailingCommas(normalized)
	parseErr := extractModelJSON(normalized, decode)
	if parseErr == nil {
		return nil
	}

	repaired, repairErr := jsonrepair.Repair(content)
	if repairErr != nil {
		return fmt.Errorf("standard parse failed: %v; JSON repair failed: %v", parseErr, repairErr)
	}

	if repairedParseErr := extractModelJSON(repaired, decode); repairedParseErr != nil {
		return fmt.Errorf("standard parse failed: %v; repaired JSON is invalid: %v", parseErr, repairedParseErr)
	}
	return nil
}

func extractModelJSON(content string, decode func(*strings.Reader) error) error {
	var lastErr error
	for offset := 0; offset < len(content); {
		brace := strings.IndexByte(content[offset:], '{')
		if brace < 0 {
			break
		}
		offset += brace

		err := decode(strings.NewReader(content[offset:]))
		if err == nil {
			return nil
		}
		lastErr = err
		offset++
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("no JSON object found")
	}
	return lastErr
}

// decodeFlexibleInt accepts JSON numbers, numeric strings and floats, which
// models return interchangeably for integer fields.
func decodeFlexibleInt(raw json.RawMessage) (int, error) {
	var number float64
	if err := json.Unmarshal(raw, &number); err == nil {
		return int(math.Round(number)), nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, fmt.Errorf("value must be an integer")
	}
	parsed, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil {
		return 0, fmt.Errorf("value must be an integer: %v", err)
	}
	return int(math.Round(parsed)), nil
}

// normalizeModelJSONWhitespace converts Unicode whitespace outside JSON
// strings to regular spaces. Some models indent fenced JSON with non-breaking
// spaces, which encoding/json correctly rejects as invalid JSON whitespace.
func normalizeModelJSONWhitespace(content string) string {
	var builder strings.Builder
	builder.Grow(len(content))
	inString := false
	escaped := false

	for _, char := range content {
		if inString {
			builder.WriteRune(char)
			if escaped {
				escaped = false
			} else if char == '\\' {
				escaped = true
			} else if char == '"' {
				inString = false
			}
			continue
		}

		if char == '"' {
			inString = true
			builder.WriteRune(char)
		} else if unicode.IsSpace(char) {
			builder.WriteByte(' ')
		} else {
			builder.WriteRune(char)
		}
	}

	return builder.String()
}

// removeModelJSONTrailingCommas removes commas immediately before an object or
// array close, but only outside strings. This handles another common model JSON
// formatting mistake without modifying article text.
func removeModelJSONTrailingCommas(content string) string {
	runes := []rune(content)
	var builder strings.Builder
	builder.Grow(len(content))
	inString := false
	escaped := false

	for index, char := range runes {
		if inString {
			builder.WriteRune(char)
			if escaped {
				escaped = false
			} else if char == '\\' {
				escaped = true
			} else if char == '"' {
				inString = false
			}
			continue
		}

		if char == '"' {
			inString = true
			builder.WriteRune(char)
			continue
		}

		if char == ',' {
			next := index + 1
			for next < len(runes) && unicode.IsSpace(runes[next]) {
				next++
			}
			if next < len(runes) && (runes[next] == '}' || runes[next] == ']') {
				continue
			}
		}

		builder.WriteRune(char)
	}

	return builder.String()
}

// languageName maps a locale code (e.g. "zh_CN") to a language name the
// model understands.
func languageName(language, fallback string) string {
	switch {
	case strings.HasPrefix(language, "zh"):
		return "Simplified Chinese (中文)"
	case strings.HasPrefix(language, "ja"):
		return "Japanese"
	case strings.HasPrefix(language, "ko"):
		return "Korean"
	case strings.HasPrefix(language, "de"):
		return "German"
	case strings.HasPrefix(language, "fr"):
		return "French"
	case strings.HasPrefix(language, "es"):
		return "Spanish"
	case strings.HasPrefix(language, "pt"):
		return "Portuguese"
	case strings.HasPrefix(language, "ru"):
		return "Russian"
	case strings.HasPrefix(language, "ar"):
		return "Arabic"
	case strings.HasPrefix(language, "en"):
		return "English"
	}
	return fallback
}

// buildPageSummaryPrompt constructs the system prompt for generating a combined digest summary.
func buildPageSummaryPrompt(language string) string {
	langName := languageName(language, "the same language as the articles")

	// MUST cover ALL articles — never skip any. Previous prompt told AI to skip low-scored items,
	// causing users to see only ~half the articles in the digest.
	// MUST output plain text only — no markdown syntax (no #, *, -, >, ```, etc.).
	// The output is used for browser TTS (SpeechSynthesis), so markdown formatting
	// would be read aloud as literal characters, ruining the listening experience.
	return "Write one digest in " + langName + " of the article summaries below. Each line has the format [Source: <feed name>] <title>: <summary>. " +
		"Group the articles by source and start each group with the source name. Include every article. Attribute each fact to its source. " +
		"Write plain text with paragraph breaks only, without Markdown, because the digest is read aloud. Return only the digest text."
}

// GeneratePageSummary takes concatenated article summaries and produces a combined digest.
func (c *Client) GeneratePageSummary(combinedSummaries, language string) (string, error) {
	task := chatTask{
		kind: "page", system: buildPageSummaryPrompt(language),
		user:         combinedSummaries,
		outputTokens: 4096,
		timeout:      defaultClientTimeout * 4,
	}
	content, _, err := c.completeWithFallback(task, nil)
	return content, err
}

// stripHTMLTags removes HTML tags from content for AI consumption.
// This is a simple approach — not a full sanitizer, just for truncation purposes.
func stripHTMLTags(s string) string {
	cleaned := htmlTagRegexp.ReplaceAllString(s, " ")
	// Collapse multiple whitespace into single space.
	spaceRegexp := regexp.MustCompile(`\s+`)
	return strings.TrimSpace(spaceRegexp.ReplaceAllString(cleaned, " "))
}

// stripThinkingContent removes <think>...</think> blocks from AI model responses.
// Some models (e.g. DeepSeek, QWen) include internal chain-of-thought reasoning in their output.
// This reasoning must be stripped to avoid leaking raw thinking content into user-visible summaries.
func stripThinkingContent(s string) string {
	return strings.TrimSpace(thinkingTagRegexp.ReplaceAllString(s, ""))
}

// truncateContent limits content to maxLen runes (not bytes) to control token usage.
// Using rune-based truncation avoids splitting multi-byte UTF-8 characters (e.g. Chinese),
// which would produce invalid/garbled strings and cause model errors.
func truncateContent(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen])
}

// chatMessage represents a single message in the chat completions request.
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// chatCompletionRequest is the request body for the OpenAI-compatible chat completions endpoint.
type chatCompletionRequest struct {
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
}

// chatCompletionResponse is the response from the OpenAI-compatible chat completions endpoint.
type chatCompletionResponse struct {
	Usage struct {
		TotalTokens      int `json:"total_tokens"`
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}
