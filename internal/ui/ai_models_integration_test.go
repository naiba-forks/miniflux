// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"miniflux.app/v2/internal/http/server/servertest"
	"miniflux.app/v2/internal/model"
)

func TestAIModelPreviewDoesNotSaveOrForwardStoredCredentials(t *testing.T) {
	f := servertest.NewAIFixture(t)
	c := login(t, f)
	cfg, err := f.Store.Integration(f.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-key" || r.URL.Path != "/v1/models" || r.Method != "GET" {
			t.Error("wrong directory request")
		}
		io.WriteString(w, `{"data":[{"id":"primary","context_window":1000000,"max_tokens":128000}]}`)
	}))
	defer srv.Close()
	payload := map[string]any{"provider_url": srv.URL + "/v1", "models": []model.AIModel{{Name: "primary"}}}
	for _, path := range []string{"/ai-settings/model-limits", "/ai-test-connection"} {
		if code, _ := c.postJSON(path, payload); code != 400 || requests.Load() != 0 {
			t.Fatalf("stored key reused after URL change: %s %d", path, code)
		}
	}
	cfg.AIProviderURL = srv.URL + "/v1/"
	if err := f.Store.UpdateIntegration(cfg); err != nil {
		t.Fatal(err)
	}
	code, body := c.postJSON("/ai-settings/model-limits", payload)
	var limits map[string]model.AIModel
	if code != 200 || requests.Load() != 1 || strings.Contains(body, cfg.AIAPIKey) || json.Unmarshal([]byte(body), &limits) != nil || limits["primary"] != (model.AIModel{Name: "primary", ContextWindow: 1000000, MaxOutputTokens: 128000}) {
		t.Fatalf("invalid metadata response %d %s", code, body)
	}
	for _, bad := range [][]model.AIModel{nil, {{Name: ""}}, {{Name: "a,b"}}, {{Name: "a"}, {Name: "a"}}, {{Name: "a", MaxInputTokens: -1}}, {{Name: "a", ContextWindow: 512, MaxOutputTokens: 513}}} {
		payload["models"] = bad
		if code, _ := c.postJSON("/ai-settings/model-limits", payload); code != 400 || requests.Load() != 1 {
			t.Errorf("accepted invalid rows %+v: %d", bad, code)
		}
	}
	stored, err := f.Store.Integration(f.User.ID)
	if err != nil || !slices.Equal(stored.AIModels, cfg.AIModels) || stored.AIProviderURL != cfg.AIProviderURL {
		t.Fatalf("preview wrote settings: %v", err)
	}
}
