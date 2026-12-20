// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// connectionCountingServer starts a test server that counts the TCP
// connections clients open to it.
func connectionCountingServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var openedConnections atomic.Int64
	server := httptest.NewUnstartedServer(handler)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			openedConnections.Add(1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	return server, &openedConnections
}

func TestProviderTransportClosesIdleConnectionsAndUsesEnvironmentProxy(t *testing.T) {
	if providerTransport.IdleConnTimeout <= 0 {
		t.Fatalf("provider transport must close idle connections, IdleConnTimeout=%v", providerTransport.IdleConnTimeout)
	}
	if providerTransport.IdleConnTimeout != providerIdleConnectionTimeout {
		t.Fatalf("IdleConnTimeout=%v, want %v", providerTransport.IdleConnTimeout, providerIdleConnectionTimeout)
	}
	if providerTransport.Proxy == nil {
		t.Fatal("provider transport must keep honoring HTTP_PROXY, HTTPS_PROXY and NO_PROXY")
	}
	if newProviderHTTPClient(defaultClientTimeout).Transport != providerTransport {
		t.Fatal("provider HTTP clients must share one transport")
	}
}

func TestChatRequestsReuseOneProviderConnection(t *testing.T) {
	server, openedConnections := connectionCountingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		replyWithContent("ok")(w)
	})
	client := NewClient(server.URL, "key", testDeployments("model-a"))

	const requestCount = 3
	for range requestCount {
		content, err := client.GeneratePageSummary("user", "en_US")
		if err != nil {
			t.Fatal(err)
		}
		if content != "ok" {
			t.Fatalf("unexpected reply %q", content)
		}
	}

	if opened := openedConnections.Load(); opened != 1 {
		t.Fatalf("%d sequential chat requests opened %d connections, want 1 reused connection", requestCount, opened)
	}
}

func TestEmbeddingRequestsReuseOneProviderConnection(t *testing.T) {
	server, openedConnections := connectionCountingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		vector := make([]float32, 128)
		vector[0] = 1
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"embedding": vector}}})
	})
	client := NewEmbeddingClient(server.URL, "", "embedding-model")

	const requestCount = 3
	for range requestCount {
		vector, err := client.Embed("text")
		if err != nil {
			t.Fatal(err)
		}
		if len(vector) == 0 {
			t.Fatal("embedding must return a vector")
		}
	}

	if opened := openedConnections.Load(); opened != 1 {
		t.Fatalf("%d sequential embedding requests opened %d connections, want 1 reused connection", requestCount, opened)
	}
}
