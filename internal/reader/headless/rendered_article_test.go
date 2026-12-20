// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build moli

package headless

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMoliRendersJavaScriptArticle(t *testing.T) {
	configureMoli(t, true)
	const paragraph = "The observatory recorded a new meteor shower above the northern mountains. Researchers compared the telescope measurements and published their findings for the local astronomy community."
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			http.Redirect(w, r, "/reports/article", http.StatusFound)
		case "/reports/article":
			requests.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!DOCTYPE html><html><head><title>Observatory report</title></head><body><main><article id="report"></article></main><script>setTimeout(() => {document.getElementById('report').innerHTML = '<h1>Observatory report</h1>' + '<p>%s</p>'.repeat(6)},100);</script></body></html>`, paragraph)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	base, content, err := RenderPage(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if base != server.URL+"/reports/article" || requests.Load() != 1 {
		t.Fatalf("unexpected base=%q requests=%d", base, requests.Load())
	}
	if !strings.Contains(content, "<p>"+paragraph+"</p>") || strings.Contains(content, "<script") {
		t.Fatalf("Expected extracted article paragraphs without scripts, got %.300s", content)
	}
	if after := ActiveProcessCount(); after != 0 {
		t.Fatalf("Browser processes after rendering: %d", after)
	}
}

func TestMoliNetworkPolicyAndHTTPError(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, "<html><body>Server error</body></html>")
	}))
	defer server.Close()
	configureMoli(t, false)
	if page, err := RenderPageHTML(server.URL, ""); err == nil || page != nil || requests.Load() != 0 {
		t.Fatalf("private network request: page=%v err=%v requests=%d", page, err, requests.Load())
	}
	configureMoli(t, true)
	if page, err := RenderPageHTML(server.URL, ""); err == nil || !strings.Contains(err.Error(), "HTTP status 502") || page != nil || requests.Load() != 1 {
		t.Fatalf("HTTP error: page=%v err=%v requests=%d", page, err, requests.Load())
	}
}
