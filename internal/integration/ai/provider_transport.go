// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai // import "miniflux.app/v2/internal/integration/ai"

import (
	"net/http"
	"time"
)

// providerIdleConnectionTimeout closes pooled provider connections that
// stay unused this long. It matches http.DefaultTransport.
const providerIdleConnectionTimeout = 90 * time.Second

// providerTransport carries every chat and embedding request so that
// connections to a provider are reused and idle ones are closed.
//
// Do not create an http.Transport per request. Each one kept its finished
// connection in its own idle pool, and the zero value has no idle timeout.
// Providers such as CLIProxyAPI do not close idle connections either, so
// every AI request leaked one TCP connection and two goroutines until a
// container restarted.
var providerTransport = newProviderTransport()

func newProviderTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Environment proxies (HTTP_PROXY, HTTPS_PROXY, NO_PROXY) still apply.
	transport.Proxy = http.ProxyFromEnvironment
	transport.IdleConnTimeout = providerIdleConnectionTimeout
	return transport
}

// newProviderHTTPClient returns a client with its own request timeout that
// shares the provider connection pool.
func newProviderHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: providerTransport}
}
