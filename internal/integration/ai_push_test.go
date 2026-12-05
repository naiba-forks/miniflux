// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration // import "miniflux.app/v2/internal/integration"

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/model"
)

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
