// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"miniflux.app/v2/internal/model"
)

type catalogModel struct {
	ID                  string `json:"id"`
	Slug                string `json:"slug"`
	ContextWindow       int    `json:"context_window"`
	ContextLength       int    `json:"context_length"`
	MaxContextLength    int    `json:"max_context_length"`
	MaxInputTokens      int    `json:"max_input_tokens"`
	MaxOutputTokens     int    `json:"max_output_tokens"`
	MaxCompletionTokens int    `json:"max_completion_tokens"`
	MaxTokens           int    `json:"max_tokens"`
}

func firstLimit(limits ...int) int {
	for _, n := range limits {
		if n > 0 && n <= MaxTokenLimit {
			return n
		}
	}
	return 0
}

const MaxTokenLimit = 1<<31 - 1

func (c *Client) catalog(ctx context.Context, suffix string) ([]catalogModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.providerURL, "/")+"/models"+suffix, nil)
	if err != nil {
		return nil, errors.New("ai: invalid provider URL")
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	client := newProviderHTTPClient(10 * time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("ai: model directory unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("ai: model directory returned HTTP " + strconv.Itoa(resp.StatusCode))
	}
	const sizeLimit = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, sizeLimit+1))
	var directory struct {
		Data   []catalogModel `json:"data"`
		Models []catalogModel `json:"models"`
	}
	if err != nil || len(raw) > sizeLimit || json.Unmarshal(raw, &directory) != nil {
		return nil, errors.New("ai: invalid model directory")
	}
	for i := range directory.Models {
		if directory.Models[i].Slug != "" {
			directory.Models[i].ID = directory.Models[i].Slug
		}
	}
	return append(directory.Data, directory.Models...), nil
}

// ModelLimits only returns limits for exact deployment names. A fallback
// catalog supplies metadata stripped from the ordinary OpenAI model list.
func (c *Client) ModelLimits(ctx context.Context) (map[string]model.AIModel, error) {
	limits := make(map[string]model.AIModel, len(c.models))
	for _, m := range c.models {
		limits[m.Name] = model.AIModel{Name: m.Name}
	}
	if len(limits) == 0 {
		return limits, nil
	}
	for _, suffix := range []string{"", "?client_version=cpa"} {
		rows, err := c.catalog(ctx, suffix)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if suffix == "" {
				return nil, err
			}
			// Providers without an extended catalog can still supply
			// partial metadata through the standard endpoint.
			break
		}
		for _, row := range rows {
			m, ok := limits[row.ID]
			if !ok {
				continue
			}
			m.ContextWindow = firstLimit(m.ContextWindow, row.ContextWindow, row.ContextLength, row.MaxContextLength)
			m.MaxInputTokens = firstLimit(m.MaxInputTokens, row.MaxInputTokens)
			m.MaxOutputTokens = firstLimit(m.MaxOutputTokens, row.MaxOutputTokens, row.MaxCompletionTokens, row.MaxTokens)
			limits[row.ID] = m
		}
		complete := true
		for _, m := range limits {
			if m.ContextWindow == 0 || m.MaxOutputTokens == 0 {
				complete = false
				break
			}
		}
		if complete {
			break
		}
	}
	return limits, nil
}
