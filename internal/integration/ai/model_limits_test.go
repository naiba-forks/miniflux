// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"miniflux.app/v2/internal/model"
)

func TestModelLimitsMatchDeploymentAndIgnoreInstructions(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer key" || r.Method != "GET" || r.URL.Path != "/v1/models" {
			t.Error("unexpected request")
		}
		switch r.URL.RawQuery {
		case "":
			io.WriteString(w, `{"data":[{"id":"wb/flash","context_window":1000000},{"id":"wb-ai/flash"},{"id":"flash","max_tokens":3}]}`)
		case "client_version=cpa":
			io.WriteString(w, `{"models":[{"slug":"wb/flash","context_window":2000000,"max_context_window":3000000,"max_tokens":128000,"instructions":"ignored"},{"slug":"wb-ai/flash","context_length":8192,"max_input_tokens":7000,"max_output_tokens":1200,"max_tokens":9999},{"slug":"other/flash","max_tokens":17}]}`)
		default:
			t.Error("unexpected directory query")
		}
	}))
	defer server.Close()
	models := testDeployments("wb/flash", "wb-ai/flash", "missing")
	got, err := NewClient(server.URL+"/v1/", "key", models).ModelLimits(t.Context())
	if err != nil || requests.Load() != 2 || len(got) != 3 || got["wb/flash"] != (model.AIModel{Name: "wb/flash", ContextWindow: 1000000, MaxOutputTokens: 128000}) || got["wb-ai/flash"] != (model.AIModel{Name: "wb-ai/flash", ContextWindow: 8192, MaxInputTokens: 7000, MaxOutputTokens: 1200}) || got["missing"] != models[2] {
		t.Fatalf("invalid limits: %+v err=%v requests=%d", got, err, requests.Load())
	}
}

func TestModelDirectoryFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		response string
		valid    bool
		calls    int32
	}{
		{"malformed", 200, "{", false, 1},
		{"unauthorized", 401, "private provider text", false, 1},
		{"rate limited", 429, "private provider text", false, 1},
		{"complete", 200, `{"data":[{"id":"news","context_window":4096,"max_output_tokens":1024}]}`, true, 1},
		{"unknown", 200, `{"data":[{"id":"news","max_context_window":10000,"max_tokens":-1}]}`, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.response)
			}))
			defer srv.Close()
			client := NewClient(srv.URL, "key", testDeployments("news"))
			limits, err := client.ModelLimits(t.Context())
			if (err == nil) != tc.valid || attempts.Load() != tc.calls || (err != nil && strings.Contains(err.Error(), "private provider text")) {
				t.Fatalf("err=%v attempts=%d", err, attempts.Load())
			}
			if tc.name == "unknown" && limits["news"] != (model.AIModel{Name: "news"}) {
				t.Errorf("invented a limit: %+v", limits)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := client.ModelLimits(ctx); !errors.Is(err, context.Canceled) || attempts.Load() != tc.calls {
				t.Fatalf("cancelled request retried: %v", err)
			}
		})
	}
}

func TestModelLimitsRetainStandardCatalogWhenExtensionIsMissing(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.URL.RawQuery != "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		io.WriteString(w, `{"data":[{"id":"news","context_length":8192}]}`)
	}))
	defer srv.Close()
	limits, err := NewClient(srv.URL, "key", nil).ModelLimits(t.Context())
	if err != nil || len(limits) != 0 || attempts.Load() != 0 {
		t.Fatalf("empty model list: limits=%v err=%v attempts=%d", limits, err, attempts.Load())
	}
	limits, err = NewClient(srv.URL, "key", testDeployments("news")).ModelLimits(t.Context())
	if err != nil || limits["news"] != (model.AIModel{Name: "news", ContextWindow: 8192}) || attempts.Load() != 2 {
		t.Fatalf("lost standard limits: limits=%v err=%v attempts=%d", limits, err, attempts.Load())
	}
}

func TestPageSummaryKeepsLastSourceWhenFallingBack(t *testing.T) {
	atLimit := strings.Repeat("文", maxContentLength*8)
	fullPage := atLimit + "\n[Source: final] last article"
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request chatCompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) != 2 {
			t.Errorf("invalid summary request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		want := atLimit
		if request.Model == "large" {
			want = fullPage
		} else if request.Model != "unknown" {
			t.Errorf("unexpected model %q", request.Model)
		}
		if request.Messages[1].Content != want {
			t.Error("summary input was truncated")
		}
		replyWithContent("digest")(w)
	}))
	defer srv.Close()
	client := NewClient(srv.URL, "key", testDeployments("unknown"))
	if result, err := client.GeneratePageSummary(atLimit, "en_US"); err != nil || result != "digest" || calls.Load() != 1 {
		t.Fatalf("at limit: result=%s err=%v calls=%d", result, err, calls.Load())
	}
	if _, err := client.GeneratePageSummary(fullPage, "en_US"); err == nil || !strings.Contains(err.Error(), "context window") || calls.Load() != 1 {
		t.Fatalf("unknown limits must reject oversized page locally: err=%v calls=%d", err, calls.Load())
	}
	client = NewClient(srv.URL, "key", []model.AIModel{{Name: "unknown"}, {Name: "small", MaxInputTokens: len(atLimit)}, {Name: "large", ContextWindow: 128000}})
	if result, err := client.GeneratePageSummary(fullPage, "en_US"); err != nil || result != "digest" || calls.Load() != 2 {
		t.Fatalf("fallback: result=%s err=%v calls=%d", result, err, calls.Load())
	}
}

func TestChatTaskFitsExactByteBudgetAndPreservesCitations(t *testing.T) {
	task := chatTask{system: "rule", user: "title", article: "中🙂", outputTokens: 800}
	// 64 framing + 9 fixed bytes, with 3 bytes left for the first rune.
	req, err := task.request(model.AIModel{ContextWindow: 276, MaxOutputTokens: 200})
	if err != nil || req.MaxTokens != 200 || req.Messages[1].Content != "title中" {
		t.Fatalf("wrong exact fit: %+v %v", req, err)
	}
	req, err = task.request(model.AIModel{ContextWindow: 10000, MaxInputTokens: 79})
	if err != nil || req.MaxTokens != 800 || req.Messages[1].Content != "title中" || !utf8.ValidString(req.Messages[1].Content) {
		t.Fatalf("invalid UTF-8 clipping: %+v %v", req, err)
	}
	if _, err := task.request(model.AIModel{MaxInputTokens: 75}); err == nil {
		t.Error("accepted incomplete first rune")
	}
	req, err = task.request(model.AIModel{})
	if err != nil || req.Messages[1].Content != "title中🙂" {
		t.Error("unknown limits lost content")
	}
	topic := TopicBriefing{system: "rule", input: "[1,2]", count: 2}
	if topic.Fits(model.AIModel{ContextWindow: 872}) || !topic.Fits(model.AIModel{ContextWindow: 873}) {
		t.Fatal("a source list must fit completely")
	}
}

func TestConcurrentFallbackRebuildsBudgetFromFullArticle(t *testing.T) {
	var small, large atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatCompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			t.Errorf("invalid request: %v", err)
			w.WriteHeader(400)
			return
		}
		switch req.Model {
		case "small":
			small.Add(1)
			if req.Messages[1].Content != "title中" || req.MaxTokens != 200 {
				t.Errorf("bad smaller request %+v", req)
			}
			w.WriteHeader(http.StatusTooManyRequests)
		case "large":
			large.Add(1)
			if req.Messages[1].Content != "title中🙂" || req.MaxTokens != 800 {
				t.Errorf("bad fallback request %+v", req)
			}
			replyWithContent("success")(w)
		default:
			t.Errorf("unexpected remote request for %s", req.Model)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	client := NewClient(server.URL, "key", []model.AIModel{{Name: "cannot-fit", ContextWindow: 64}, {Name: "small", ContextWindow: 276, MaxOutputTokens: 200}, {Name: "large", ContextWindow: 1000000}})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			content, chosen, err := client.completeWithFallback(chatTask{system: "rule", user: "title", article: "中🙂", outputTokens: 800, timeout: 5 * time.Second}, nil)
			if err != nil || content != "success" || chosen != "large" {
				t.Errorf("result=%s deployment=%s err=%v", content, chosen, err)
			}
		})
	}
	wg.Wait()
	if small.Load() != 4 || large.Load() != 4 {
		t.Fatalf("unexpected calls: %d, %d", small.Load(), large.Load())
	}
}
