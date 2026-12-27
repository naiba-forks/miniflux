// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/model"
)

const validAnalysisJSON = `{"reason":"Concrete release notes","summary":"Release 2.0 adds X","key_points":["a"],"content_type":"news","topics":["Go"],"clickbait":0,"info_density":3,"promotional":1,"originality":2,"writing_quality":2,"reject_likelihood":15,"watch_matches":[]}`

// trailingCommaAnalysisJSON adds a trailing comma and non-breaking space
// indentation, both common model formatting mistakes.
func trailingCommaAnalysisJSON() string {
	content := strings.Replace(validAnalysisJSON, `"watch_matches":[]}`, "\"watch_matches\":[],\n}", 1)
	if content == validAnalysisJSON {
		panic("test fixture: trailing comma not inserted")
	}
	return strings.Replace(content, "{", "{\n\u00a0", 1)
}

func TestParseAnalysisToleratesCommonModelFormatting(t *testing.T) {
	tests := map[string]string{
		"plain JSON":                      validAnalysisJSON,
		"JSON Markdown fence":             "```json\n" + validAnalysisJSON + "\n```",
		"fence after thinking":            "<think>internal reasoning</think>\n```\n" + validAnalysisJSON + "\n```",
		"preamble with unrelated braces":  "Here is {not JSON}. Example: {}. Final answer: " + validAnalysisJSON,
		"Unicode whitespace and trailing": trailingCommaAnalysisJSON(),
	}
	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			analysis, err := parseAnalysis(content, false)
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}
			if analysis.Summary != "Release 2.0 adds X" || analysis.InfoDensity != 3 || analysis.RejectLikelihood != 15 || analysis.ContentType != "news" {
				t.Fatalf("unexpected analysis %+v", analysis)
			}
			if len(analysis.Topics) != 1 || analysis.Topics[0] != "go" {
				t.Fatalf("topics must be normalized: %v", analysis.Topics)
			}
		})
	}
}

// A missing required key is a failed analysis, never a silently defaulted
// zero that would look like a real judgment.
func TestParseAnalysisRejectsMissingRequiredKeys(t *testing.T) {
	for _, key := range airanking.RequiredAnalysisKeys {
		var payload map[string]any
		if err := json.Unmarshal([]byte(validAnalysisJSON), &payload); err != nil {
			t.Fatal(err)
		}
		delete(payload, key)
		encoded, _ := json.Marshal(payload)
		if _, err := parseAnalysis(string(encoded), false); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("missing %s must fail with its name, got %v", key, err)
		}
	}
	if _, err := parseAnalysis(strings.Replace(validAnalysisJSON, `"news"`, `"gossip"`, 1), false); err == nil {
		t.Error("invalid content_type must fail")
	}
	if _, err := parseAnalysis(strings.Repeat("x", maxModelJSONLength+1), false); err == nil {
		t.Error("oversized response must fail")
	}
}

func TestParseAnalysisAcceptsStringNumbersAndWatchMatches(t *testing.T) {
	content := strings.Replace(validAnalysisJSON, `"clickbait":0`, `"clickbait":"2"`, 1)
	content = strings.Replace(content, `"watch_matches":[]`, `"watch_matches":[{"id":3,"reason":"Tokyo, 2 GB, 25 USD per year"}]`, 1)
	analysis, err := parseAnalysis(content, false)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Clickbait != 2 || len(analysis.WatchMatches) != 1 || analysis.WatchMatches[0].WatchID != 3 {
		t.Fatalf("unexpected analysis %+v", analysis)
	}
	// watch_matches is optional: an analysis without it is still valid.
	if analysis, err := parseAnalysis(strings.Replace(validAnalysisJSON, `,"watch_matches":[]`, "", 1), false); err != nil || len(analysis.WatchMatches) != 0 {
		t.Fatalf("missing watch_matches must mean no match: %+v %v", analysis, err)
	}
}

func TestAnalysisPromptIncludesProfileExamplesAndWatches(t *testing.T) {
	prompt := buildAnalysisPrompt(AnalysisInput{
		Language:        "zh_CN",
		InterestProfile: "不想看手机促销",
		Examples:        []AnalysisExample{{Title: "Phone sale", Rejected: true, Reason: "promotional"}, {Title: "Go release", Rejected: false}, {Title: "Which rod to buy?", Rejected: true, Reason: "not_interested"}},
		Watches:         []AnalysisWatch{{ID: 7, Condition: "Go 发布新版本"}},
	})
	for _, expected := range []string{
		"Simplified Chinese", "不想看手机促销", "REJECTED (advertorial): Phone sale",
		"Put the main subject first", "use its purpose as the first label",
		"REJECTED (not interested in this topic or kind of post): Which rod to buy?", "ACCEPTED: Go release",
		"7: Go 发布新版本", "satisfies all its conditions", "do not decrease info_density or originality because the body is missing",
	} {
		if !strings.Contains(prompt, expected) {
			t.Errorf("prompt is missing %q", expected)
		}
	}
	empty := buildAnalysisPrompt(AnalysisInput{})
	for _, unexpected := range []string{"Watches:", "User profile:", "Past judgments", "deal"} {
		if strings.Contains(empty, unexpected) {
			t.Errorf("prompt without inputs must not contain %q", unexpected)
		}
	}
}

func TestConnectionChecksCompatibleCompletion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Fatalf("unexpected endpoint: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Fatalf("unexpected authorization header: %q", r.Header.Get("Authorization"))
		}
		var request chatCompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("unable to decode request: %v", err)
		}
		if request.Model != "test-model" {
			t.Fatalf("unexpected model: %q", request.Model)
		}
		encoded, _ := json.Marshal(validAnalysisJSON)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + string(encoded) + `}}]}`))
	}))
	defer server.Close()

	if err := NewClient(server.URL, "secret", testDeployments("test-model")).TestConnection(); err != nil {
		t.Fatalf("unexpected connection test error: %v", err)
	}
}

func TestConnectionReturnsProviderError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid API key", http.StatusUnauthorized)
	}))
	defer server.Close()

	if err := NewClient(server.URL, "bad-secret", testDeployments("test-model")).TestConnection(); err == nil {
		t.Fatal("expected a provider error")
	}
}

func TestEmbeddingClientNormalizesAndTestsSimilarity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Fatalf("unexpected endpoint %s", r.URL.Path)
		}
		var request struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		vector := make([]float32, 1024)
		// Phone sentences share a direction; the cake sentence differs.
		if strings.Contains(request.Input[0], "cake") {
			vector[1] = 3
		} else {
			vector[0] = 3
			vector[2] = 0.1
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"embedding": vector}}})
	}))
	defer server.Close()

	client := NewEmbeddingClient(server.URL+"/v1", "", "qwen3-embedding")
	dims, err := client.TestConnection()
	if err != nil {
		t.Fatal(err)
	}
	if dims != airanking.StoredEmbeddingDims {
		t.Fatalf("vectors must be truncated to %d, got %d", airanking.StoredEmbeddingDims, dims)
	}
	vector, _ := client.Embed("phone")
	if similarity := airanking.Similarity(vector, vector); similarity < 0.9999 || similarity > 1.0001 {
		t.Fatalf("vector must be normalized, |v|^2=%.4f", similarity)
	}
}

func TestEmbeddingClientRejectsUnorderedSimilarity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vector := make([]float32, 128)
		vector[0] = 1
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"embedding": vector}}})
	}))
	defer server.Close()
	if _, err := NewEmbeddingClient(server.URL, "", "m").TestConnection(); err == nil {
		t.Fatal("identical vectors for unrelated sentences must fail the connection test")
	}
}

// modelReplyServer answers each model with the reply registered for it and
// records the order in which models were asked.
func modelReplyServer(t *testing.T, replies map[string]func(w http.ResponseWriter)) (*httptest.Server, *[]string) {
	t.Helper()
	var requestedModels []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request chatCompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("unable to decode request: %v", err)
		}
		requestedModels = append(requestedModels, request.Model)
		reply, ok := replies[request.Model]
		if !ok {
			t.Fatalf("unexpected model %q", request.Model)
		}
		reply(w)
	}))
	t.Cleanup(server.Close)
	return server, &requestedModels
}

func replyWithContent(content string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		encoded, _ := json.Marshal(content)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + string(encoded) + `}}]}`))
	}
}

func replyWithStatus(status int) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		http.Error(w, "model capacity is saturated", status)
	}
}

func testDeployments(names ...string) []model.AIModel {
	var models []model.AIModel
	for _, name := range names {
		models = append(models, model.AIModel{Name: name})
	}
	return models
}

func TestAnalyzeEntryFallsBackWhenModelRequestFails(t *testing.T) {
	server, requestedModels := modelReplyServer(t, map[string]func(w http.ResponseWriter){
		"busy-model":   replyWithStatus(http.StatusTooManyRequests),
		"backup-model": replyWithContent(validAnalysisJSON),
	})

	analysis, modelName, err := NewClient(server.URL, "secret", testDeployments("busy-model", "backup-model")).AnalyzeEntry(AnalysisInput{Title: "Release", Content: "Release 2.0"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if modelName != "backup-model" {
		t.Fatalf("model = %q, want backup-model", modelName)
	}
	if analysis.Summary != "Release 2.0 adds X" {
		t.Fatalf("summary = %q", analysis.Summary)
	}
	if strings.Join(*requestedModels, "|") != "busy-model|backup-model" {
		t.Fatalf("requested models = %q", *requestedModels)
	}
}

func TestAnalyzeEntryFallsBackWhenReplyIsNotAnAnalysis(t *testing.T) {
	server, requestedModels := modelReplyServer(t, map[string]func(w http.ResponseWriter){
		"chatty-model": replyWithContent("I cannot produce JSON for this article."),
		"backup-model": replyWithContent(validAnalysisJSON),
	})

	_, modelName, err := NewClient(server.URL, "secret", testDeployments("chatty-model", "backup-model")).AnalyzeEntry(AnalysisInput{Title: "Release", Content: "Release 2.0"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if modelName != "backup-model" {
		t.Fatalf("model = %q, want backup-model", modelName)
	}
	if strings.Join(*requestedModels, "|") != "chatty-model|backup-model" {
		t.Fatalf("requested models = %q", *requestedModels)
	}
}

func TestAnalyzeEntryStopsAtFirstWorkingModel(t *testing.T) {
	server, requestedModels := modelReplyServer(t, map[string]func(w http.ResponseWriter){
		"first-model":  replyWithContent(validAnalysisJSON),
		"second-model": replyWithStatus(http.StatusInternalServerError),
	})

	_, modelName, err := NewClient(server.URL, "secret", testDeployments("first-model", "second-model")).AnalyzeEntry(AnalysisInput{Title: "Release", Content: "Release 2.0"})
	if err != nil || modelName != "first-model" {
		t.Fatalf("AnalyzeEntry() model = %q, err = %v; want first-model without error", modelName, err)
	}
	if strings.Join(*requestedModels, "|") != "first-model" {
		t.Fatalf("requested models = %q, want only first-model", *requestedModels)
	}
}

func TestAnalyzeEntryReportsEveryModelWhenAllFail(t *testing.T) {
	server, _ := modelReplyServer(t, map[string]func(w http.ResponseWriter){
		"first-model":  replyWithStatus(http.StatusTooManyRequests),
		"second-model": replyWithStatus(http.StatusServiceUnavailable),
	})

	_, _, err := NewClient(server.URL, "secret", testDeployments("first-model", "second-model")).AnalyzeEntry(AnalysisInput{Title: "Release", Content: "Release 2.0"})
	if err == nil {
		t.Fatal("expected an error when every model fails")
	}
	for _, expected := range []string{"first-model", "status 429", "second-model", "status 503"} {
		if !strings.Contains(err.Error(), expected) {
			t.Fatalf("error %q does not contain %q", err, expected)
		}
	}
}

func TestPageSummaryFallsBackToNextModel(t *testing.T) {
	server, _ := modelReplyServer(t, map[string]func(w http.ResponseWriter){
		"busy-model":   replyWithStatus(http.StatusTooManyRequests),
		"backup-model": replyWithContent("Digest of the page."),
	})

	summary, err := NewClient(server.URL, "secret", testDeployments("busy-model", "backup-model")).GeneratePageSummary("[Source: Blog] Release: notes", "en_US")
	if err != nil || summary != "Digest of the page." {
		t.Fatalf("GeneratePageSummary() = %q, %v", summary, err)
	}
}

func TestConnectionNamesFailingFallbackModel(t *testing.T) {
	server, requestedModels := modelReplyServer(t, map[string]func(w http.ResponseWriter){
		"working-model": replyWithContent(validAnalysisJSON),
		"broken-model":  replyWithStatus(http.StatusNotFound),
	})

	err := NewClient(server.URL, "secret", testDeployments("working-model", "broken-model")).TestConnection()
	if err == nil || !strings.HasPrefix(err.Error(), "broken-model: ") {
		t.Fatalf("TestConnection() error = %v, want an error naming broken-model", err)
	}
	if strings.Join(*requestedModels, "|") != "working-model|broken-model" {
		t.Fatalf("requested models = %q, want each model tested", *requestedModels)
	}
}

func TestConnectionRejectsEmptyModelList(t *testing.T) {
	if err := NewClient("http://127.0.0.1:1", "secret", testDeployments()).TestConnection(); err == nil {
		t.Fatal("expected an error for an empty model list")
	}
}

func TestInterestProfileAdditionsParsesNewLinesOnly(t *testing.T) {
	server, _ := modelReplyServer(t, map[string]func(w http.ResponseWriter){
		"profile-model":   replyWithContent("Here are the lines:\n- Does not want buying requests\n- Wants Go releases\nnote\n- third\n- fourth\n- fifth"),
		"none-model":      replyWithContent("NONE"),
		"invalid-profile": replyWithContent("no valid answer"),
	})

	additions, err := NewClient(server.URL, "secret", testDeployments("invalid-profile", "profile-model")).GenerateInterestProfileAdditions("feedback", "- Wants security news", "en_US")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"- Does not want buying requests", "- Wants Go releases", "- third", "- fourth"}
	if strings.Join(additions, "|") != strings.Join(want, "|") {
		t.Fatalf("additions = %q, want the first four '- ' lines %q", additions, want)
	}

	none, err := NewClient(server.URL, "secret", testDeployments("none-model")).GenerateInterestProfileAdditions("feedback", "- Wants security news", "en_US")
	if err != nil || len(none) != 0 {
		t.Fatalf("NONE must mean no additions, got %q (%v)", none, err)
	}
}

func TestWatchMatchesAcceptQuotedIDsWithoutLosingPrecision(t *testing.T) {
	content := strings.Replace(validAnalysisJSON, `"watch_matches":[]`, `"watch_matches":[{"id":"9007199254740993","reason":"matches"},{"id":2,"reason":"also matches"}]`, 1)
	a, err := parseAnalysis(content, true)
	if err != nil || len(a.WatchMatches) != 2 || a.WatchMatches[0].WatchID != 9007199254740993 || a.WatchMatches[1].WatchID != 2 {
		t.Fatalf("quoted watch lost: %+v %v", a, err)
	}
}
