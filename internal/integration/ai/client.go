// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai // import "miniflux.app/v2/internal/integration/ai"

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kaptinlin/jsonrepair"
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

// Client communicates with an OpenAI-compatible chat completions API.
type Client struct {
	providerURL string // e.g. "https://api.openai.com/v1"
	apiKey      string
	model       string
}

// NewClient creates a new AI client for the given OpenAI-compatible provider.
func NewClient(providerURL, apiKey, model string) *Client {
	return &Client{
		providerURL: providerURL,
		apiKey:      apiKey,
		model:       model,
	}
}

// TestConnection verifies the complete OpenAI-compatible analysis path,
// including authentication, model availability, and the expected JSON output.
func (c *Client) TestConnection() error {
	_, err := c.AnalyzeEntry(AnalysisInput{
		Title:    "Connection test",
		Content:  "This is a short connection test article about a new open source release with concrete version numbers.",
		Language: "en_US",
	})
	return err
}

// chat sends one system + user message pair to /chat/completions and
// returns the assistant text with any <think> block removed.
func (c *Client) chat(systemPrompt, userMessage string, timeout time.Duration) (string, error) {
	requestPayload := chatCompletionRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userMessage},
		},
		Temperature: 0.3,
	}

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

	// Use system proxy settings (HTTP_PROXY, HTTPS_PROXY, NO_PROXY env vars).
	httpClient := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
		},
	}

	response, err := httpClient.Do(request)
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
	return "You are a news digest writer. You will receive a list of article summaries, each prefixed with its source in the format:\n" +
		"[Source: <feed name>] <article title>: <summary>\n\n" +
		"Your task: produce a cohesive overall digest in " + langName + ".\n\n" +
		"Requirements:\n" +
		"1. Group articles by their source. Use the source name as a section header.\n" +
		"2. Cover ALL articles provided. Do not skip any.\n" +
		"3. Clearly attribute information to the correct source.\n" +
		"4. Output PLAIN TEXT only. Do NOT use any Markdown formatting " +
		"(no #, *, -, >, ```, numbered lists with dots, or any other Markdown syntax). " +
		"Use natural paragraph breaks only.\n" +
		"Respond with the digest text only, no JSON wrapper."
}

// GeneratePageSummary takes concatenated article summaries and produces a combined digest.
func (c *Client) GeneratePageSummary(combinedSummaries, language string) (string, error) {
	return c.chat(buildPageSummaryPrompt(language), truncateContent(combinedSummaries, maxContentLength*8), defaultClientTimeout*4)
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
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
}

// chatCompletionResponse is the response from the OpenAI-compatible chat completions endpoint.
type chatCompletionResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}
