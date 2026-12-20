// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package scraper

import (
	"strings"
	"testing"
)

func TestValidateArticleContent(t *testing.T) {
	const challenge = "thedefiant.io Performing security verification This website uses a security service to protect against malicious bots. This page is displayed while the website verifies you are not a bot."
	for _, tc := range []struct {
		name, content string
		want          error
	}{
		{"blank", "", ErrEmptyArticle},
		{"shell", "<!--loading--><div> &nbsp; </div><style>body{}</style><script>hydrate()</script>", ErrEmptyArticle},
		{"text", challenge, ErrVerificationPage},
		{"markup", "<p>Performing&nbsp;<strong>security</strong> verification</p><div>Malicious bots</div>", ErrVerificationPage},
		{"blocked", "Sorry, you have been blocked. Why have I been blocked?", ErrVerificationPage},
		{"connection", "Verify you are human. Reviewing the security of your connection.", ErrVerificationPage},
		{"short", "<p>好</p>", nil},
		{"photo", `<img alt="news" src="photo.png">`, nil},
		{"no image", "<img>", ErrEmptyArticle},
		{"legitimate topic", "<p>Performing security verification</p><p>How it works</p>", nil},
		{"article quoting challenge", challenge + strings.Repeat("reference ", 250), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ValidateArticleContent(tc.content); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
