// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration // import "miniflux.app/v2/internal/integration"

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/model"
)

const fakeRatesJSON = `{"amount":1.0,"base":"EUR","date":"2026-12-04","rates":{"USD":1.05,"CNY":7.6}}`

// The rates request must go through the configured proxy.
func TestFetchAIFXRatesUsesConfiguredProxy(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A forward proxy receives the absolute target URL.
		if r.URL.Host != "rates.example" {
			t.Errorf("proxy received unexpected target %q", r.URL.String())
		}
		proxied.Add(1)
		w.Write([]byte(fakeRatesJSON))
	}))
	defer proxy.Close()

	restore := replaceAIFXEndpoints(t, "http://rates.example/v1/latest", proxy.URL)
	defer restore()

	rates, err := FetchAIFXRates()
	if err != nil {
		t.Fatal(err)
	}
	if proxied.Load() != 1 {
		t.Fatal("the request did not go through the proxy")
	}
	if rates.PerEUR["USD"] != 1.05 || rates.Date.Format("2006-01-02") != "2026-12-04" {
		t.Fatalf("unexpected rates %+v", rates)
	}
}

// A failing proxy must fail the request instead of connecting directly,
// even when the rates service is reachable directly.
func TestFetchAIFXRatesDoesNotBypassFailingProxy(t *testing.T) {
	var direct atomic.Int32
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct.Add(1)
		w.Write([]byte(fakeRatesJSON))
	}))
	defer service.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedProxy := "http://" + listener.Addr().String()
	listener.Close()

	restore := replaceAIFXEndpoints(t, service.URL+"/v1/latest", closedProxy)
	defer restore()

	if _, err := FetchAIFXRates(); err == nil {
		t.Fatal("expected an error with an unreachable proxy")
	}
	if direct.Load() != 0 {
		t.Fatal("the request bypassed the proxy")
	}
}

func TestFetchAIFXRatesRejectsUnexpectedBase(t *testing.T) {
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"base":"USD","date":"2026-12-04","rates":{"EUR":0.9}}`))
	}))
	defer service.Close()
	restore := replaceAIFXEndpoints(t, service.URL, "")
	defer restore()
	if _, err := FetchAIFXRates(); err == nil {
		t.Fatal("rates must be EUR based")
	}
}

func replaceAIFXEndpoints(t *testing.T, ratesURL, proxyURL string) func() {
	t.Helper()
	previousURL, previousProxy := aiFXRatesURL, aiFXProxyURL
	aiFXRatesURL = ratesURL
	aiFXProxyURL = func() *url.URL {
		if proxyURL == "" {
			return nil
		}
		parsed, _ := url.Parse(proxyURL)
		return parsed
	}
	return func() { aiFXRatesURL, aiFXProxyURL = previousURL, previousProxy }
}

func TestInQuietHours(t *testing.T) {
	at := func(hour int) time.Time { return time.Date(2026, 1, 1, hour, 30, 0, 0, time.UTC) }
	for _, test := range []struct {
		start, end, hour int
		quiet            bool
	}{
		{23, 7, 23, true}, {23, 7, 3, true}, {23, 7, 7, false}, {23, 7, 12, false},
		{9, 17, 9, true}, {9, 17, 17, false}, {-1, 7, 3, false}, {5, 5, 5, false},
	} {
		if got := inQuietHours(at(test.hour), "UTC", test.start, test.end); got != test.quiet {
			t.Errorf("start=%d end=%d hour=%d: got %v", test.start, test.end, test.hour, got)
		}
	}
	// 23:30 UTC is 07:30 in Shanghai: outside a 23-7 window there.
	if inQuietHours(at(23), "Asia/Shanghai", 23, 7) {
		t.Error("quiet hours must use the user's timezone")
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestIsUncertainPushError(t *testing.T) {
	if !isUncertainPushError(&url.Error{Op: "Post", URL: "x", Err: timeoutError{}}) {
		t.Error("timeouts are uncertain: the message may have been delivered")
	}
	if !isUncertainPushError(context.DeadlineExceeded) {
		t.Error("deadline exceeded is uncertain")
	}
	if isUncertainPushError(errors.New("gotify: status 401")) {
		t.Error("an HTTP error response is a definite failure")
	}
}

func TestSendAIPushTestUsesUnsavedGotifyConfiguration(t *testing.T) {
	var received struct {
		Title   string `json:"title"`
		Message string `json:"message"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Gotify-Key") != "token-from-form" && !strings.Contains(r.URL.RawQuery, "token-from-form") {
			t.Errorf("token not sent, headers=%v query=%s", r.Header, r.URL.RawQuery)
		}
		_ = json.NewDecoder(r.Body).Decode(&received)
		w.Write([]byte(`{"id":1}`))
	}))
	defer server.Close()

	allowPrivateIntegrationNetworks(t)
	i := &model.Integration{GotifyEnabled: true, GotifyURL: server.URL, GotifyToken: "token-from-form"}
	if err := SendAIPushTest(AIPushChannelGotify, i, "en_US"); err != nil {
		t.Fatal(err)
	}
	if received.Title == "" || !strings.Contains(received.Message, "test") {
		t.Fatalf("unexpected test message %+v", received)
	}
	if err := SendAIPushTest(AIPushChannelTelegram, i, "en_US"); err == nil {
		t.Fatal("an unconfigured channel must report an error instead of pretending to send")
	}
}

// allowPrivateIntegrationNetworks lets integration clients reach httptest
// servers on 127.0.0.1 for the duration of the test.
func allowPrivateIntegrationNetworks(t *testing.T) {
	t.Helper()
	t.Setenv("INTEGRATION_ALLOW_PRIVATE_NETWORKS", "1")
	previous := config.Opts
	opts, err := config.NewConfigParser().ParseEnvironmentVariables()
	if err != nil {
		t.Fatal(err)
	}
	config.Opts = opts
	t.Cleanup(func() { config.Opts = previous })
}
