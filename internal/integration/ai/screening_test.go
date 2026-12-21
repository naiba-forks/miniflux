// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"miniflux.app/v2/internal/model"
)

func TestScreeningRequiresCompleteDecisions(t *testing.T) {
	first := `{"source":1,"watch":false,"full":false,"reject":90}`
	second := `{"source":2,"watch":false,"full":true,"reject":100}`
	third := `{"source":3,"watch":true,"full":false,"reject":100}`
	raw := `{"decisions":[` + third + "," + first + "," + second + "]}"
	if got, err := parseScreening(raw, 3); err != nil || !slices.Equal(got, []int{90, 0, 0}) {
		t.Fatalf("wrong decision order or watch protection %v %v", got, err)
	}
	for name, data := range map[string]string{
		"zero sources":     `{"decisions":[]}`,
		"missing":          strings.Replace(raw, first+",", "", 1),
		"repeated":         strings.Replace(raw, first, third, 1),
		"unknown source":   strings.Replace(raw, `"source":1`, `"source":4`, 1),
		"zero source":      strings.Replace(raw, `"source":1`, `"source":0`, 1),
		"missing watch":    strings.ReplaceAll(raw, `"watch":false,`, ""),
		"null watch":       strings.ReplaceAll(raw, `"watch":false`, `"watch":null`),
		"duplicate watch":  strings.ReplaceAll(raw, `"watch":true`, `"watch":true,"watch":false`),
		"missing full":     strings.ReplaceAll(raw, `"full":false,`, ""),
		"unknown field":    strings.ReplaceAll(raw, `"full":false`, `"full":false,"uncertain":true`),
		"missing score":    strings.Replace(raw, `,"reject":90`, "", 1),
		"quoted score":     strings.Replace(raw, "90", `"90"`, 1),
		"negative":         strings.Replace(raw, "90", "-1", 1),
		"over maximum":     strings.Replace(raw, "90", "101", 1),
		"truncated":        raw[:len(raw)-1],
		"multiple objects": raw + raw,
	} {
		if got, err := parseScreening(data, 3); err == nil || got != nil {
			t.Errorf("%s accepted %v %v", name, got, err)
		}
	}
	if got, err := parseScreening(`{"decisions":[]}`, 0); err == nil || got != nil {
		t.Fatalf("empty batch accepted %v %v", got, err)
	}
}

func TestScreeningKeepsWatchEvidence(t *testing.T) {
	input := AnalysisInput{Title: "Title", Content: "<p>" + strings.Repeat("闻", 240) + "</p>", Watches: []AnalysisWatch{{ID: 4, Condition: "tail"}}}
	if s, ok := ScreeningCandidate(input); !ok || s.Title != "Title" || s.Excerpt != strings.Repeat("闻", 240) || s.Truncated {
		t.Fatalf("short source lost %#v %v", s, ok)
	}
	input.Content += "tail"
	if _, ok := ScreeningCandidate(input); ok {
		t.Fatal("truncated evidence sent to screening")
	}
	input.Watches = nil
	if s, ok := ScreeningCandidate(input); !ok || !s.Truncated || s.Excerpt != strings.Repeat("闻", 240) {
		t.Fatalf("excerpt should be bounded and marked %#v %v", s, ok)
	}
	input.Content = "<br>"
	if _, ok := ScreeningCandidate(input); ok {
		t.Fatal("missing content treated as evidence")
	}
	for _, watch := range []string{"", `,"watch_matches":null`, `,"watch_matches":{}`, `,"watch_matches":[{}]`, `,"watch_matches":[{"id":"bad"}]`} {
		if _, err := parseAnalysis(strings.Replace(validAnalysisJSON, `,"watch_matches":[]`, watch, 1), true); err == nil {
			t.Errorf("invalid watch evaluation accepted %s", watch)
		}
	}
	spoofed := strings.Replace(validAnalysisJSON, `{`, `{"excerpt":true,"screening_reject":100,`, 1)
	if a, err := parseAnalysis(spoofed, true); err != nil || a.Excerpt || a.ScreeningReject != 0 {
		t.Fatalf("provider supplied internal fields %+v %v", a, err)
	}
}

func TestScreeningBudgetAndModelFallback(t *testing.T) {
	const count = MinScreeningSources
	const output = 64 + count*48
	sources := make([]ScreeningSource, count+1)
	var responses []string
	for i := range sources {
		sources[i] = ScreeningSource{Title: fmt.Sprintf("Title %d", i), Excerpt: "Body"}
		if i < count {
			responses = append(responses, fmt.Sprintf(`{"source":%d,"watch":false,"full":false,"reject":%d}`, i+1, i))
		}
	}
	common := AnalysisInput{InterestProfile: "My preferences", LearnedInterestProfile: "Recent patterns", Watches: []AnalysisWatch{{ID: 7, Condition: "Important finding"}}}
	server, requests := modelReplyServer(t, map[string]func(http.ResponseWriter){
		"invalid":   replyWithContent(`{"decisions":[]}`),
		"available": replyWithContent(`{"decisions":[` + strings.Join(responses, ",") + "]}"),
	})
	client := NewClient(server.URL, "", []model.AIModel{{Name: "limited", MaxOutputTokens: output - 1}, {Name: "small", ContextWindow: 1}})
	for _, input := range [][]ScreeningSource{nil, sources[:count-1], sources} {
		if got, name, err := client.ScreenSources(common, input); err != nil || got != nil || name != "" || len(*requests) != 0 {
			t.Fatalf("unnecessary request %v %q %v %v", got, name, err, *requests)
		}
	}
	client.models = append(client.models, model.AIModel{Name: "invalid", MaxOutputTokens: output}, model.AIModel{Name: "available", MaxOutputTokens: output})
	got, name, err := client.ScreenSources(common, sources)
	if err != nil || name != "available" || len(got) != count || got[0] != 0 || got[count-1] != count-1 || !slices.Equal(*requests, []string{"invalid", "available"}) {
		t.Fatalf("unexpected fallback or window %v %q %v %v", got, name, err, *requests)
	}
	inspect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatCompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			t.Error("invalid request", err)
			http.Error(w, "bad payload", 400)
			return
		}
		system := req.Messages[0].Content
		if !strings.Contains(system, "7: Important finding") || !strings.Contains(system, "My preferences") || !strings.Contains(system, "Recent patterns") || strings.Contains(system, "writing_quality") {
			t.Errorf("unexpected screening prompt %q", system)
		}
		var group struct{ Sources []ScreeningSource }
		if err := json.Unmarshal([]byte(req.Messages[1].Content), &group); err != nil || len(group.Sources) != count || group.Sources[0].Number != 1 || group.Sources[count-1].Number != count || group.Sources[0].Title != "Title 0" || group.Sources[0].Excerpt != "Body" || req.MaxTokens != output {
			t.Errorf("incorrect batch %+v %v", req, err)
		}
		replyWithContent(`{"decisions":[]}`)(w)
	}))
	defer inspect.Close()
	client = NewClient(inspect.URL, "", testDeployments("inspect"))
	if got, _, err := client.ScreenSources(common, sources[:count]); err == nil || got != nil {
		t.Fatalf("invalid batch should fail %v %v", got, err)
	}
}
