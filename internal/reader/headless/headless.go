// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package headless // import "miniflux.app/v2/internal/reader/headless"

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"miniflux.app/v2/internal/config"
)

const (
	navigationTimeout = 60 * time.Second
	renderTimeout     = navigationTimeout + 10*time.Second
)

var activeProcessCount atomic.Int64

func ActiveProcessCount() int64 {
	return activeProcessCount.Load()
}

// RenderedPage retains the effective URL for relative links after redirects.
type RenderedPage struct {
	FinalURL string `json:"final_url"`
	HTML     string `json:"html"`
	Status   int    `json:"status"`
}

func isWebURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

func moliArgs(pageURL, proxyURL string) []string {
	timeout := strconv.FormatInt(navigationTimeout.Milliseconds(), 10)
	args := []string{
		"fetch", "--dump", "json", "--block-host-file-access",
		"--wait", "load", "--delay-ms", "3000",
		"--timeout-ms", timeout, "--http-timeout", timeout,
		"--http-max-response-size", strconv.FormatInt(config.Opts.HTTPClientMaxBodySize(), 10),
	}
	if !config.Opts.MoliAllowPrivateNetworks() {
		args = append(args, "--block-private-networks")
	}
	if proxyURL != "" {
		args = append(args, "--http-proxy", proxyURL)
	}
	return append(args, "--", pageURL)
}

// RenderPageHTML runs one isolated browser per request. Moli owns the page
// lifecycle and returns the rendered DOM without a listening CDP server.
func RenderPageHTML(pageURL, proxyURL string) (*RenderedPage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), renderTimeout)
	defer cancel()
	return renderPageHTML(ctx, pageURL, proxyURL)
}

func renderPageHTML(ctx context.Context, pageURL, proxyURL string) (*RenderedPage, error) {
	if !isWebURL(pageURL) {
		return nil, errors.New("moli: expected an HTTP or HTTPS URL")
	}

	profile, err := os.MkdirTemp("", "miniflux-moli-")
	if err != nil {
		return nil, fmt.Errorf("moli: create browser directory: %w", err)
	}
	defer os.RemoveAll(profile)

	cmd := exec.CommandContext(ctx, config.Opts.MoliBinaryPath(), moliArgs(pageURL, proxyURL)...)
	// The container user has no writable home. Keep browser state isolated
	// and avoid passing server secrets or implicit proxy settings to Moli.
	cmd.Env = []string{"HOME=" + profile, "TMPDIR=" + profile, "XDG_CACHE_HOME=" + profile, "LANG=C.UTF-8"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("moli: open output: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("moli: start: %w", err)
	}
	activeProcessCount.Add(1)
	defer activeProcessCount.Add(-1)

	// Bound the serialized DOM separately from network responses, allowing
	// room for JSON escaping and response metadata.
	maxBody := config.Opts.HTTPClientMaxBodySize()
	maxOutput := 2*maxBody + 64*1024
	output, readErr := io.ReadAll(io.LimitReader(stdout, maxOutput+1))
	if readErr != nil || int64(len(output)) > maxOutput {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("moli: %w", ctx.Err())
	}
	if readErr != nil {
		return nil, fmt.Errorf("moli: read output: %w", readErr)
	}
	if int64(len(output)) > maxOutput {
		return nil, errors.New("moli: output exceeds size limit")
	}
	if waitErr != nil {
		// Browser diagnostics can include the full URL and proxy credentials.
		return nil, fmt.Errorf("moli: fetch failed: %w", waitErr)
	}

	var page RenderedPage
	if err := json.Unmarshal(output, &page); err != nil {
		return nil, fmt.Errorf("moli: invalid response: %w", err)
	}
	if page.Status < 200 || page.Status >= 300 {
		return nil, fmt.Errorf("moli: HTTP status %d", page.Status)
	}
	if !isWebURL(page.FinalURL) {
		return nil, errors.New("moli: invalid final URL")
	}
	if int64(len(page.HTML)) > maxBody {
		return nil, errors.New("moli: rendered HTML exceeds size limit")
	}
	if strings.TrimSpace(page.HTML) == "" {
		return nil, errors.New("moli: empty rendered HTML")
	}
	return &page, nil
}

// RenderPage extracts the article from the same DOM. Defuddle only parses
// local HTML and must never issue a second fetch.
func RenderPage(pageURL, proxyURL string) (string, string, error) {
	page, err := RenderPageHTML(pageURL, proxyURL)
	if err != nil {
		return "", "", err
	}
	content, err := runDefuddle(page.HTML, page.FinalURL)
	if err != nil {
		return "", "", err
	}
	return page.FinalURL, content, nil
}

const defuddleNodeScript = `
const {Defuddle} = require('/usr/share/miniflux/defuddle/dist/node.js');
const chunks = [];
process.stdin.on('data', chunk => chunks.push(chunk));
process.stdin.on('end', async () => {
  const html = Buffer.concat(chunks).toString();
  const result = await Defuddle(html, process.argv[1], {useAsync: false});
  process.stdout.write(result.content);
});
`

func runDefuddle(rawHTML, pageURL string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "node", "-e", defuddleNodeScript, pageURL)
	cmd.Stdin = strings.NewReader(rawHTML)
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("defuddle: %w", ctx.Err())
	}
	if err != nil {
		return "", fmt.Errorf("defuddle: extraction failed: %w", err)
	}
	return string(output), nil
}
