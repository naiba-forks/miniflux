// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai // import "miniflux.app/v2/internal/integration/ai"

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"miniflux.app/v2/internal/airanking"
)

const (
	embeddingClientTimeout = 60 * time.Second
	// Embedding input: title plus the beginning of the article. The vector
	// is computed before the LLM call, so it cannot use the summary.
	maxEmbeddingInputLength = 2000
)

// EmbeddingClient calls an OpenAI-compatible /embeddings endpoint, such as
// llama.cpp's llama-server started with --embedding.
type EmbeddingClient struct {
	baseURL string
	apiKey  string
	model   string
}

// NewEmbeddingClient creates a client. baseURL is e.g. "http://llama-embedding:8080/v1".
func NewEmbeddingClient(baseURL, apiKey, model string) *EmbeddingClient {
	return &EmbeddingClient{baseURL: baseURL, apiKey: apiKey, model: model}
}

// Model returns the configured model name stored with every vector.
func (c *EmbeddingClient) Model() string {
	return c.model
}

// EmbeddingInput builds the text embedded for an article.
func EmbeddingInput(title, content string) string {
	return truncateContent(title+"\n\n"+stripHTMLTags(content), maxEmbeddingInputLength)
}

// Embed returns the normalized, truncated vector for the text.
func (c *EmbeddingClient) Embed(text string) ([]float32, error) {
	requestBody, err := json.Marshal(map[string]any{"model": c.model, "input": []string{text}, "encoding_format": "float"})
	if err != nil {
		return nil, fmt.Errorf("embedding: unable to encode request: %v", err)
	}
	endpoint := strings.TrimRight(c.baseURL, "/") + "/embeddings"
	request, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(requestBody))
	if err != nil {
		return nil, fmt.Errorf("embedding: unable to create request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		request.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	// The embedding service runs on the compose network; environment
	// proxies still apply for remote providers (NO_PROXY can exclude it).
	httpClient := &http.Client{Timeout: embeddingClientTimeout, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("embedding: unable to send request: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("embedding: unable to read response: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embedding: service returned status %d: %s", response.StatusCode, truncateContent(string(body), 512))
	}

	var payload struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("embedding: unable to parse response: %v", err)
	}
	if len(payload.Data) == 0 {
		return nil, fmt.Errorf("embedding: response contains no vectors")
	}
	vector, err := airanking.PrepareEmbedding(payload.Data[0].Embedding, airanking.StoredEmbeddingDims)
	if err != nil {
		return nil, fmt.Errorf("embedding: %v", err)
	}
	return vector, nil
}

// TestConnection embeds two related and one unrelated sentence and checks
// the dimensions and that similarity orders them sensibly.
func (c *EmbeddingClient) TestConnection() (int, error) {
	first, err := c.Embed("The new phone has a faster processor and a larger battery.")
	if err != nil {
		return 0, err
	}
	if len(first) < 64 {
		return 0, fmt.Errorf("embedding: vector has only %d dimensions", len(first))
	}
	related, err := c.Embed("这款新手机的处理器更快，电池也更大。")
	if err != nil {
		return 0, err
	}
	unrelated, err := c.Embed("Mix flour, eggs and milk, then bake the cake for forty minutes.")
	if err != nil {
		return 0, err
	}
	if airanking.Similarity(first, related) <= airanking.Similarity(first, unrelated) {
		return 0, fmt.Errorf("embedding: related sentences are not closer than unrelated ones; check the model and pooling settings")
	}
	return len(first), nil
}
