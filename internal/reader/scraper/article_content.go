// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package scraper

import (
	"errors"
	"strings"

	"golang.org/x/net/html"
)

var ErrVerificationPage = errors.New("scraper: received a verification page instead of an article")
var ErrEmptyArticle = errors.New("scraper: no article content found")

// ValidateArticleContent checks extracted article fragments from HTTP or Moli.
// Treat short posts and media as articles.
// Match paired signals only on short interstitials to avoid rejecting articles
// that discuss browser security.
func ValidateArticleContent(content string) error {
	tokens := html.NewTokenizer(strings.NewReader(content))
	var text strings.Builder
	media := false
	hidden := false
	for kind := tokens.Next(); kind != html.ErrorToken; kind = tokens.Next() {
		switch kind {
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := tokens.TagName()
			switch string(name) {
			case "script", "style", "title":
				hidden = true
			case "img", "audio", "video", "iframe":
				for {
					key, value, more := tokens.TagAttr()
					if string(key) == "src" && len(value) > 0 {
						media = true
						break
					}
					if !more {
						break
					}
				}
			}
		case html.EndTagToken:
			hidden = false
		case html.TextToken:
			if hidden {
				continue
			}
			part := strings.TrimSpace(string(tokens.Text()))
			if part == "" {
				continue
			}
			if text.Len()+len(part) > 2048 {
				return nil
			}
			text.WriteString(part)
			text.WriteByte(' ')
		}
	}
	plain := strings.ToLower(strings.Join(strings.Fields(text.String()), " "))
	if plain == "" && !media {
		return ErrEmptyArticle
	}
	contains := func(s string) bool { return strings.Contains(plain, s) }
	if (contains("performing security verification") && (contains("malicious bots") || contains("verifies you are not a bot"))) ||
		(contains("verify you are human") && (contains("security of your connection") || contains("cloudflare ray id"))) ||
		(contains("sorry, you have been blocked") && contains("why have i been blocked")) ||
		(contains("just a moment") && contains("enable javascript and cookies to continue")) ||
		plain == "enable javascript and cookies to continue" {
		return ErrVerificationPage
	}
	return nil
}
