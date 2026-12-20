// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"miniflux.app/v2/internal/model"
)

func TestSourceAnalysisReferences(t *testing.T) {
	first := strings.Replace(validAnalysisJSON, "{", `{"source":1,`, 1)
	second := strings.Replace(strings.Replace(first, `"source":1`, `"source":2`, 1), "Release 2.0 adds X", "Another angle", 1)
	raw := `{"articles":[` + second + "," + first + `],"event":{"text":"A shared finding","sources":[2,1]}}`
	result, err := parseSourceAnalysis(raw, 2, true, true)
	if err != nil || len(result.Articles) != 2 || result.Articles[0].Summary != "Release 2.0 adds X" || result.Articles[1].Summary != "Another angle" || result.Event.Text != "A shared finding" || !slices.Equal(result.Event.Sources, []int{2, 1}) {
		t.Fatalf("incorrectly aligned sources %+v %v", result, err)
	}
	unrelated, err := parseSourceAnalysis(raw, 2, false, true)
	if err != nil || unrelated.Event.Text != "" || len(unrelated.Articles) != 2 {
		t.Fatalf("unrelated reports merged %+v %v", unrelated, err)
	}
	for name, invalid := range map[string]string{
		"missing":              strings.Replace(raw, second+",", "", 1),
		"duplicate":            strings.Replace(raw, second, first, 1),
		"unknown":              strings.Replace(raw, `"source":2`, `"source":3`, 1),
		"zero":                 strings.Replace(raw, `"source":2`, `"source":0`, 1),
		"absent watch results": strings.Replace(raw, `,"watch_matches":[]`, "", 1),
		"invalid summary":      strings.Replace(raw, "Another angle", "", 1),
		"empty event":          strings.Replace(raw, "A shared finding", " ", 1),
		"invented citation":    strings.Replace(raw, "[2,1]", "[3]", 1),
		"duplicate citation":   strings.Replace(raw, "[2,1]", "[1,1]", 1),
		"no citation":          strings.Replace(raw, "[2,1]", "[]", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := parseSourceAnalysis(invalid, 2, true, true); err == nil || len(got.Articles) != 0 || got.Event.Text != "" {
				t.Errorf("accepted invalid analysis %+v %v", got, err)
			}
		})
	}
}

func TestSourceAnalysisRequestBoundaries(t *testing.T) {
	server, requests := modelReplyServer(t, map[string]func(http.ResponseWriter){
		"unavailable":  replyWithStatus(http.StatusTooManyRequests),
		"incompatible": replyWithContent(validAnalysisJSON),
	})
	inputs := []AnalysisInput{{Title: "A"}, {Title: "B"}}
	client := NewClient(server.URL, "", []model.AIModel{{Name: "unavailable", MaxOutputTokens: 639}, {Name: "incompatible", ContextWindow: 1}})
	for _, entries := range [][]AnalysisInput{nil, make([]AnalysisInput, MaxAnalysisSources+1)} {
		if _, _, err := client.AnalyzeSources(entries, false, ""); err == nil || errors.Is(err, ErrSplitSources) {
			t.Fatal("invalid source count")
		}
	}
	if _, _, err := client.AnalyzeSources(inputs, false, "history"); err == nil {
		t.Fatal("history without an event")
	}
	if _, _, err := client.AnalyzeSources(inputs, true, ""); !errors.Is(err, ErrSplitSources) || len(*requests) != 0 {
		t.Fatalf("called provider despite local rejection %v %v", err, *requests)
	}
	client.models = testDeployments("incompatible")
	if _, _, err := client.AnalyzeSources(inputs, false, ""); !errors.Is(err, ErrSplitSources) || !slices.Equal(*requests, []string{"incompatible"}) {
		t.Fatalf("schema mismatch %v %v", err, *requests)
	}
	*requests = nil
	client.models = testDeployments("incompatible", "unavailable")
	if _, _, err := client.AnalyzeSources(inputs, false, ""); err == nil || errors.Is(err, ErrSplitSources) || !slices.Equal(*requests, []string{"incompatible", "unavailable"}) {
		t.Fatalf("must not retry sources during outage %v %v", err, *requests)
	}
}

func TestSourceExcerpt(t *testing.T) {
	if SourceExcerpt("", "") != "" || SourceExcerpt("Title", "<br>") != "Title" || SourceExcerpt("Title", "<p>Body</p>") != "Body" {
		t.Fatal("incorrect excerpt or title fallback")
	}
	s := SourceExcerpt("", strings.Repeat("闻", 300))
	if !utf8.ValidString(s) || !strings.HasPrefix(s, strings.Repeat("闻", 239)) || utf8.RuneCountInString(s) > 243 {
		t.Fatalf("invalid truncation %q", s)
	}
}

func TestRepeatedSourcesAndCitations(t *testing.T) {
	first := strings.Replace(validAnalysisJSON, "{", `{"source":1,`, 1)
	second := strings.Replace(strings.Replace(first, `"source":1`, `"source":2`, 1), "Release 2.0 adds X", "New finding", 1)
	answer := `{"articles":[` + first + "," + second + `],"event":{"text":"Change","sources":[2,1]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatCompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			t.Error("invalid request")
			http.Error(w, "unexpected request", 400)
			return
		}
		var group struct {
			Sources []struct {
				Number int
				Title  string
			}
		}
		if err := json.Unmarshal([]byte(req.Messages[1].Content), &group); err != nil || len(group.Sources) != 2 || group.Sources[0].Title != "First" || group.Sources[1].Number != 2 || group.Sources[1].Title != "Follow-up" {
			t.Errorf("bad source list %+v %v", group, err)
		}
		replyWithContent(answer)(w)
	}))
	defer server.Close()
	client := NewClient(server.URL, "", []model.AIModel{{Name: "model", MaxOutputTokens: 640}})
	inputs := []AnalysisInput{{Title: "First"}, {Title: "First"}, {Title: "Follow-up"}}
	result, modelName, err := client.AnalyzeSources(inputs, true, "")
	if err != nil || modelName != "model" || len(result.Articles) != 3 || result.Articles[0] == result.Articles[1] || result.Articles[0].Summary != result.Articles[1].Summary || result.Articles[2].Summary != "New finding" || !slices.Equal(result.Event.Sources, []int{3, 1}) {
		t.Fatalf("unexpected source mapping %+v %v", result, err)
	}
	inputs[1].Watches = []AnalysisWatch{{ID: 23, Condition: "Private watch"}}
	if _, _, err := client.AnalyzeSources(inputs, true, ""); !errors.Is(err, ErrSplitSources) {
		t.Fatalf("mixed preference contexts %v", err)
	}
}

func TestPartialUsageReport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"usage":{"prompt_tokens":123,"completion_tokens":45},"choices":[]}`))
	}))
	defer server.Close()
	var tokens int
	client := NewClient(server.URL, "", testDeployments("provider"))
	if _, err := client.chatWithUsage(client.models[0], chatTask{user: "hello", timeout: defaultClientTimeout}, &tokens); err == nil || tokens != 168 {
		t.Fatalf("invalid response usage %d %v", tokens, err)
	}
}
