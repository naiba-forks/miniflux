// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"miniflux.app/v2/internal/airanking"
)

const MaxAnalysisSources = 4

// ErrSplitSources permits smaller requests only for capacity or schema
// mismatches. Never multiply a provider outage into per-article retries.
var ErrSplitSources = errors.New("ai: sources require separate analysis")

type SourceAnalysis struct {
	Articles []*airanking.Analysis
	Event    BriefingPoint
}

// SourceExcerpt contains original text only. It is labelled separately in
// the reader and carries no model judgments.
func SourceExcerpt(title, content string) string {
	text := stripHTMLTags(content)
	if text == "" {
		text = title
	}
	return truncateContent(text, 240)
}

// AnalyzeSources shares instructions across articles. Only an actual event
// cluster can request a joint finding. Identifiers in the prompt are local.
func (c *Client) AnalyzeSources(inputs []AnalysisInput, event bool, previous string) (SourceAnalysis, string, error) {
	if len(inputs) == 0 || len(inputs) > MaxAnalysisSources || (!event && previous != "") {
		return SourceAnalysis{}, "", errors.New("ai: invalid source group")
	}
	if len(inputs) == 1 && previous == "" {
		a, name, err := c.AnalyzeEntry(inputs[0])
		if err != nil {
			return SourceAnalysis{}, "", err
		}
		return SourceAnalysis{Articles: []*airanking.Analysis{a}}, name, nil
	}
	type source struct {
		Number   int               `json:"number"`
		Title    string            `json:"title"`
		Content  string            `json:"content"`
		Examples []AnalysisExample `json:"preferences,omitempty"`
	}
	common := inputs[0]
	var sources []source
	// Exact copies contribute once. Map provider ordinals back to the
	// original input order before storing feedback or references.
	var positions, originals []int
	for i, input := range inputs {
		if input.Language != common.Language || input.InterestProfile != common.InterestProfile ||
			input.LearnedInterestProfile != common.LearnedInterestProfile || !slices.Equal(input.Watches, common.Watches) {
			return SourceAnalysis{}, "", ErrSplitSources
		}
		body := truncateContent(stripHTMLTags(input.Content), maxContentLength)
		idx := slices.IndexFunc(sources, func(s source) bool {
			return s.Title == input.Title && s.Content == body && slices.Equal(s.Examples, input.Examples)
		})
		if idx < 0 {
			idx = len(sources)
			originals = append(originals, i+1)
			sources = append(sources, source{idx + 1, input.Title, body, input.Examples})
		}
		positions = append(positions, idx)
	}
	if len(sources) == 1 && previous == "" {
		event = false
	}
	common.Examples = nil
	system := buildAnalysisPrompt(common) + "\nReturn one JSON object. Its articles array must contain one analysis per source, with its integer source number in the source field. Keep facts, preferences and watch matches separate. Use preferences only for reject_likelihood."
	kind := "batch"
	if event {
		kind = "event"
		system += " Add an event object with text (one sentence in " + languageName(common.Language, "the language of the articles") + ") and sources (supporting source numbers). Merge overlapping facts. State what changed since previous when provided. Preserve conflicts and uncertainty. Return null for unrelated reports or no verified change."
	}
	raw, err := json.Marshal(struct {
		Sources  []source `json:"sources"`
		Previous string   `json:"previous,omitempty"`
	}{sources, truncateContent(previous, 600)})
	if err != nil {
		return SourceAnalysis{}, "", err
	}
	task := chatTask{kind: kind, sources: len(inputs), outputs: len(sources), system: system, user: string(raw), outputTokens: len(sources)*800 + 256, timeout: defaultClientTimeout * 2}
	var result SourceAnalysis
	_, name, err := c.completeWithFallback(task, func(text string) error {
		var decodeErr error
		result, decodeErr = parseSourceAnalysis(text, len(sources), event, len(common.Watches) > 0)
		return decodeErr
	})
	if err != nil {
		return SourceAnalysis{}, "", err
	}
	unique := result.Articles
	result.Articles = make([]*airanking.Analysis, len(inputs))
	for i, pos := range positions {
		copy := *unique[pos]
		copy.WatchMatches = slices.Clone(copy.WatchMatches)
		result.Articles[i] = &copy
	}
	for i, n := range result.Event.Sources {
		result.Event.Sources[i] = originals[n-1]
	}
	return result, name, nil
}

func parseSourceAnalysis(text string, count int, event, watches bool) (SourceAnalysis, error) {
	var result SourceAnalysis
	err := parseModelJSON(text, func(r *strings.Reader) error {
		var payload struct {
			Articles []json.RawMessage `json:"articles"`
			Event    *BriefingPoint    `json:"event"`
		}
		if err := json.NewDecoder(r).Decode(&payload); err != nil {
			return err
		}
		if len(payload.Articles) != count {
			return errors.New("missing source analysis")
		}
		articles := make([]*airanking.Analysis, count)
		for _, raw := range payload.Articles {
			var ref struct {
				Source  int               `json:"source"`
				Watches []json.RawMessage `json:"watch_matches"`
			}
			if json.Unmarshal(raw, &ref) != nil || ref.Source < 1 || ref.Source > count || articles[ref.Source-1] != nil || (watches && ref.Watches == nil) {
				return errors.New("invalid article reference or missing watch evaluation")
			}
			a, err := decodeAnalysis(strings.NewReader(string(raw)))
			if err != nil {
				return err
			}
			articles[ref.Source-1] = a
		}
		result = SourceAnalysis{Articles: articles}
		if p := payload.Event; event && p != nil {
			p.Text = strings.TrimSpace(p.Text)
			if p.Text == "" || utf8.RuneCountInString(p.Text) > 320 || len(p.Sources) == 0 {
				return errors.New("invalid event summary")
			}
			seen := map[int]bool{}
			for _, n := range p.Sources {
				if n < 1 || n > count || seen[n] {
					return errors.New("invalid event reference")
				}
				seen[n] = true
			}
			result.Event = *p
		}
		return nil
	})
	if err != nil {
		return SourceAnalysis{}, err
	}
	return result, nil
}
