// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package headless

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"miniflux.app/v2/internal/config"
)

func configureMoli(t *testing.T, allowPrivate bool) {
	t.Helper()
	t.Setenv("MOLI_ENABLED", "1")
	t.Setenv("MOLI_ALLOW_PRIVATE_NETWORKS", strconv.FormatBool(allowPrivate))
	t.Setenv("HTTP_CLIENT_MAX_BODY_SIZE", "1")
	opts, err := config.NewConfigParser().ParseEnvironmentVariables()
	if err != nil {
		t.Fatal(err)
	}
	previous := config.Opts
	config.Opts = opts
	t.Cleanup(func() { config.Opts = previous })
}

func installMoliFixture(t *testing.T, script string) {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "moli")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nset -eu\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOLI_BINARY_PATH", binary)
	configureMoli(t, false)
}

func TestMoliArguments(t *testing.T) {
	const target = "https://example.org/news?q=one&n=2"
	const proxy = "socks5://user:password@proxy.example.org:1080"
	configureMoli(t, false)
	args := moliArgs(target, proxy)
	if !slices.Contains(args, "--block-private-networks") || !slices.Contains(args, "--block-host-file-access") ||
		!slices.Equal(args[len(args)-4:], []string{"--http-proxy", proxy, "--", target}) {
		t.Fatalf("invalid browser policy or proxy arguments: %q", args)
	}
	configureMoli(t, true)
	args = moliArgs(target, "")
	if slices.Contains(args, "--block-private-networks") || slices.Contains(args, "--http-proxy") || !slices.Contains(args, "--block-host-file-access") {
		t.Fatalf("unexpected browser policy: %q", args)
	}
}

func TestMoliRejectsNonWebURLsBeforeStarting(t *testing.T) {
	configureMoli(t, false)
	for _, raw := range []string{"", "/relative", "https:///empty", "file:///etc/hosts", "data:text/html,body", "--help"} {
		page, err := RenderPageHTML(raw, "")
		if page != nil || err == nil || !strings.Contains(err.Error(), "HTTP or HTTPS") {
			t.Errorf("URL %q: got page=%v err=%v", raw, page, err)
		}
	}
}

func TestMoliOutput(t *testing.T) {
	const valid = `{"final_url":"https://example.org/archive/","status":200,"html":"<p>News</p>"}`
	for _, tt := range []struct{ name, script, wantError string }{
		{"redirect", "echo '" + valid + "'", ""},
		{"empty output", "exit 0", "invalid response"},
		{"malformed", "echo '{'", "invalid response"},
		{"missing status", `echo '{"html":"error"}'`, "HTTP status 0"},
		{"HTTP error", `echo '{"status":503,"html":"unavailable"}'`, "HTTP status 503"},
		{"non-web redirect", `echo '{"status":200,"final_url":"file:///article","html":"text"}'`, "invalid final URL"},
		{"empty DOM", `echo '{"status":200,"final_url":"https://example.org","html":"   "}'`, "empty rendered HTML"},
		{"process failure", "echo '" + valid + "'; echo 'sensitive details' >&2; exit 22", "fetch failed"},
		{"output overflow", "head -c 2200000 /dev/zero", "output exceeds size limit"},
		{"DOM overflow", `printf '{"status":200,"final_url":"https://example.org","html":"'; head -c 1048577 /dev/zero | tr '\000' 'a'; printf '"}'`, "rendered HTML exceeds size limit"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			installMoliFixture(t, tt.script)
			page, err := RenderPageHTML("https://example.org", "")
			if tt.wantError == "" {
				if err != nil || page == nil || page.FinalURL != "https://example.org/archive/" || page.HTML != "<p>News</p>" || page.Status != 200 {
					t.Fatalf("page=%v err=%v", page, err)
				}
			} else if err == nil || page != nil || !strings.Contains(err.Error(), tt.wantError) || strings.Contains(err.Error(), "sensitive details") {
				t.Fatalf("got page=%v err=%v, want %q", page, err, tt.wantError)
			}
			if got := ActiveProcessCount(); got != 0 {
				t.Fatalf("still tracking %d browser processes", got)
			}
		})
	}
}

func TestConcurrentMoliCancellationCleansProfiles(t *testing.T) {
	t.Setenv("MINIFLUX_RENDER_TEST_SECRET", "private")
	profiles := t.TempDir()
	t.Setenv("TMPDIR", profiles)
	installMoliFixture(t, `
test -z "${MINIFLUX_RENDER_TEST_SECRET:-}"
test "$HOME" = "$TMPDIR"
test "$XDG_CACHE_HOME" = "$TMPDIR"
touch "$HOME/started"
exec sleep 30`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := renderPageHTML(ctx, "https://example.org", "")
			errs <- err
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	var started []string
	for time.Now().Before(deadline) {
		started, _ = filepath.Glob(filepath.Join(profiles, "miniflux-moli-*", "started"))
		if len(started) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	count := ActiveProcessCount()
	cancel()
	for range 2 {
		if err := <-errs; !errors.Is(err, context.Canceled) {
			t.Errorf("render returned %v, want canceled", err)
		}
	}
	if len(started) != 2 || count != 2 || ActiveProcessCount() != 0 {
		t.Fatalf("started=%v running=%d remaining=%d", started, count, ActiveProcessCount())
	}
	if entries, err := os.ReadDir(profiles); err != nil || len(entries) != 0 {
		t.Fatalf("browser state left behind: %v, err=%v", entries, err)
	}
}

func TestMoliDeadlineAndStartFailure(t *testing.T) {
	installMoliFixture(t, "exec sleep 30")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if page, err := renderPageHTML(ctx, "https://example.org", ""); page != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, %v after deadline", page, err)
	}
	t.Setenv("MOLI_BINARY_PATH", filepath.Join(t.TempDir(), "absent-moli"))
	configureMoli(t, false)
	if page, err := RenderPageHTML("https://example.org", ""); page != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("got %v, %v for missing executable", page, err)
	}
	if got := ActiveProcessCount(); got != 0 {
		t.Fatalf("active browsers: %d", got)
	}
}
