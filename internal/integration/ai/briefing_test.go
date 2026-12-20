// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"miniflux.app/v2/internal/airanking"
)

func TestBriefingSourceLimitsAndCacheKey(t *testing.T) {
	sources := make([]airanking.BriefingArticle, MaxBriefingSources)
	for i := range sources {
		sources[i] = airanking.BriefingArticle{ID: int64(i + 1), Title: strings.Repeat("题", 200), URL: "https://example.org/private", Previous: strings.Repeat("前", 401), Analysis: airanking.Analysis{Summary: strings.Repeat("后", 470)}}
	}
	for _, bad := range [][]airanking.BriefingArticle{nil, append(sources, airanking.BriefingArticle{})} {
		if _, err := NewTopicBriefing(bad, "zh_CN", "provider", testDeployments("model")); err == nil {
			t.Fatalf("accepted %d sources", len(bad))
		}
	}
	makeTopic := func(lang, models string) TopicBriefing {
		t.Helper()
		b, err := NewTopicBriefing(sources, lang, "provider", testDeployments(models))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	original := makeTopic("zh_CN", "model")
	var input []struct {
		Number                   int
		Title, Summary, Previous string
	}
	if err := json.Unmarshal([]byte(original.input), &input); err != nil || len(input) != MaxBriefingSources || strings.Contains(original.input, "private") {
		t.Fatalf("invalid model input %v", err)
	}
	for i, s := range input {
		if s.Number != i+1 || utf8.RuneCountInString(s.Title) != 140 || utf8.RuneCountInString(s.Summary) != 360 || utf8.RuneCountInString(s.Previous) != 360 {
			t.Fatalf("wrong source %d", i)
		}
	}
	if original.Key == "" || makeTopic("zh_CN", "model").Key != original.Key || makeTopic("en_US", "model").Key == original.Key || makeTopic("zh_CN", "fallback").Key == original.Key {
		t.Fatal("incorrect cache scope")
	}
	sources[0], sources[1] = sources[1], sources[0]
	if makeTopic("zh_CN", "model").Key == original.Key {
		t.Fatal("citation order must be part of key")
	}
	sources[0], sources[1] = sources[1], sources[0]
	sources[1].Previous = "new fact"
	if makeTopic("zh_CN", "model").Key == original.Key {
		t.Fatal("stale previous coverage")
	}
}

func TestBriefingCitationsAndUsage(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"valid", `{"points":[{"text":"Fact","sources":[2,1]}]}`, true},
		{"empty", `{"points":[]}`, false},
		{"uncited", `{"points":[{"text":"Fact"}]}`, false},
		{"empty text", `{"points":[{"text":" ","sources":[1]}]}`, false},
		{"negative", `{"points":[{"text":"Fact","sources":[-1]}]}`, false},
		{"zero", `{"points":[{"text":"Fact","sources":[0]}]}`, false},
		{"out of range", `{"points":[{"text":"Fact","sources":[1,3]}]}`, false},
		{"duplicate", `{"points":[{"text":"Fact","sources":[1,1]}]}`, false},
		{"too long", `{"points":[{"text":"` + strings.Repeat("长", 321) + `","sources":[1]}]}`, false},
		{"too many", `{"points":[` + strings.TrimSuffix(strings.Repeat(`{"text":"Fact","sources":[1]},`, 5), ",") + `]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req chatCompletionRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MaxTokens != 800 || req.Model != "current" {
					t.Errorf("missing output cap or model %+v error %v", req, err)
				}
				content, _ := json.Marshal(tc.body)
				fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}],"usage":{"total_tokens":37}}`, content)
			}))
			defer server.Close()
			client := NewClient(server.URL, "test", testDeployments("current"))
			points, tokens, err := client.GenerateBriefing(TopicBriefing{count: 2})
			if (err == nil) != tc.valid || tokens != 37 {
				t.Fatalf("points %v tokens %d err %v", points, tokens, err)
			}
			if tc.valid && (len(points) != 1 || points[0].Text != "Fact" || len(points[0].Sources) != 2 || points[0].Sources[0] != 2 || points[0].Sources[1] != 1) {
				t.Fatalf("lost source attribution %v", points)
			}
			if !tc.valid && len(points) != 0 {
				t.Fatalf("returned invalid claims %v", points)
			}
		})
	}
}
