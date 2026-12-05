// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration // import "miniflux.app/v2/internal/integration"

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/net/http/httpproxy"

	"miniflux.app/v2/internal/airanking"
	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/storage"
)

// aiFXRatesURL is the Frankfurter API (European Central Bank reference
// rates, free, no key). Tests replace it.
var aiFXRatesURL = "https://api.frankfurter.dev/v1/latest"

// Rates are published once per working day.
const aiFXRefreshInterval = 20 * time.Hour

// After a failed fetch, wait before trying again instead of calling the
// service every worker cycle.
const aiFXRetryInterval = time.Hour

var (
	aiFXAttemptMutex sync.Mutex
	aiFXLastAttempt  time.Time
)

// aiFXProxyURL returns the proxy for the rates request: HTTP_CLIENT_PROXY
// when configured, otherwise the environment proxy settings.
var aiFXProxyURL = func() *url.URL {
	if config.Opts != nil && config.Opts.HasHTTPClientProxyURLConfigured() {
		return config.Opts.HTTPClientProxyURL()
	}
	return nil
}

// newAIFXHTTPClient never falls back to a direct connection when a proxy is
// configured: a failing proxy fails the request.
func newAIFXHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if proxyURL := aiFXProxyURL(); proxyURL != nil {
		transport.Proxy = http.ProxyURL(proxyURL)
	} else {
		proxyFunc := httpproxy.FromEnvironment().ProxyFunc()
		transport.Proxy = func(request *http.Request) (*url.URL, error) { return proxyFunc(request.URL) }
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: transport}
}

// FetchAIFXRates downloads the latest ECB reference rates.
func FetchAIFXRates() (*airanking.FXRates, error) {
	response, err := newAIFXHTTPClient().Get(aiFXRatesURL)
	if err != nil {
		return nil, fmt.Errorf("fx: unable to fetch rates: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("fx: unable to read rates: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fx: rates service returned status %d", response.StatusCode)
	}
	var payload struct {
		Base  string             `json:"base"`
		Date  string             `json:"date"`
		Rates map[string]float64 `json:"rates"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("fx: invalid rates response: %w", err)
	}
	if payload.Base != "EUR" || len(payload.Rates) == 0 {
		return nil, fmt.Errorf("fx: unexpected rates base %q with %d rates", payload.Base, len(payload.Rates))
	}
	date, err := time.Parse("2006-01-02", payload.Date)
	if err != nil {
		return nil, fmt.Errorf("fx: invalid rates date %q", payload.Date)
	}
	return &airanking.FXRates{Date: date, PerEUR: payload.Rates}, nil
}

// RefreshAIFXRatesIfDue fetches rates when the stored ones are stale. On
// failure the previous rates stay in use; comparisons show their date.
func RefreshAIFXRatesIfDue(store *storage.Storage, now time.Time) error {
	_, fetchedAt, err := store.LatestAIFXRates()
	if err != nil {
		return err
	}
	if fetchedAt != nil && now.Sub(*fetchedAt) < aiFXRefreshInterval {
		return nil
	}
	aiFXAttemptMutex.Lock()
	if now.Sub(aiFXLastAttempt) < aiFXRetryInterval {
		aiFXAttemptMutex.Unlock()
		return nil
	}
	aiFXLastAttempt = now
	aiFXAttemptMutex.Unlock()
	rates, err := FetchAIFXRates()
	if err != nil {
		return err
	}
	return store.SaveAIFXRates(rates, "frankfurter-ecb")
}
