// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ai // import "miniflux.app/v2/internal/integration/ai"

import (
	"encoding/json"
	"fmt"
	"strings"

	"miniflux.app/v2/internal/airanking"
)

// AnalysisExample is a labeled article similar to the one being analyzed,
// shown to the model so it can generalize from the user's past feedback.
type AnalysisExample struct {
	Title    string
	Rejected bool
	Reason   string
}

// AnalysisWatch is a user watch the model checks the article against.
type AnalysisWatch struct {
	ID        int64
	Condition string
}

// AnalysisInput holds everything sent to the model for one article.
type AnalysisInput struct {
	Title           string
	Content         string
	Language        string
	InterestProfile string
	Examples        []AnalysisExample
	Watches         []AnalysisWatch
}

// thumbDownReasonLabels describes stored reasons to the model. Duplicate
// reports are not labels, so they never reach the prompt.
var thumbDownReasonLabels = map[string]string{
	airanking.ReasonNotInterested: "not interested in this topic or kind of post",
	airanking.ReasonLowQuality:    "low quality",
	airanking.ReasonPromotional:   "advertorial",
}

// buildAnalysisPrompt constructs the system prompt. The model describes the
// article; the final ranking is learned from the user's feedback. The
// prompt states rules only: example lists cannot be complete and bias the
// model toward the listed cases.
func buildAnalysisPrompt(input AnalysisInput) string {
	lang := languageName(input.Language, "the language of the article")
	var b strings.Builder
	b.WriteString("You analyze one article for a feed reader. Return one JSON object with the keys below. Base each value on the article text only.\n\n")
	b.WriteString("reason: one sentence in " + lang + " that explains your values. Write it first.\n")
	b.WriteString("summary: in " + lang + ". One sentence for a routine or short article. Up to three sentences for an article with substantial information.\n")
	b.WriteString("key_points: up to four short points in " + lang + " for an article with substantial information that is not obvious. Otherwise an empty list.\n")
	b.WriteString("content_type: news, tutorial, review, opinion, promotion, question or other. Use promotion when the article sells or advertises. Use question when the author asks readers for help or advice.\n")
	b.WriteString("topics: one to three short lowercase English labels.\n")
	b.WriteString("clickbait, info_density, promotional, originality, writing_quality: integers from 0 to 3. 0 is the lowest amount of the property, 3 is the highest.\n")
	b.WriteString("reject_likelihood: integer from 0 to 100. It is the probability that this user does not want the article. Use the user profile and the past judgments when they are given.\n")
	b.WriteString("watch_matches: a list of {\"id\": watch id, \"reason\": one short sentence in " + lang + "}. Include a watch only when the article satisfies all its conditions. Use an empty list when no watch matches.\n")
	// Feeds with only a title and an excerpt made strong essays look empty.
	b.WriteString("When the input is only a title, a link or a short excerpt, do not decrease info_density or originality because the body is missing.\n")

	if len(input.Watches) > 0 {
		b.WriteString("\nWatches:\n")
		for _, watch := range input.Watches {
			b.WriteString(fmt.Sprintf("%d: %s\n", watch.ID, truncateContent(watch.Condition, 500)))
		}
	}
	if profile := strings.TrimSpace(input.InterestProfile); profile != "" {
		b.WriteString("\nUser profile:\n" + truncateContent(profile, 2000) + "\n")
	}
	if len(input.Examples) > 0 {
		b.WriteString("\nPast judgments of the user on similar articles:\n")
		for _, example := range input.Examples {
			if example.Rejected {
				reason := thumbDownReasonLabels[example.Reason]
				if reason == "" {
					reason = "no reason given"
				}
				b.WriteString("- REJECTED (" + reason + "): " + truncateContent(example.Title, 200) + "\n")
			} else {
				b.WriteString("- ACCEPTED: " + truncateContent(example.Title, 200) + "\n")
			}
		}
	}
	return b.String()
}

// AnalyzeEntry sends one article to the model and returns the validated
// structured analysis and the model that produced it. A reply that is not a
// valid analysis makes the next configured model try the article.
func (c *Client) AnalyzeEntry(input AnalysisInput) (*airanking.Analysis, string, error) {
	cleanContent := truncateContent(stripHTMLTags(input.Content), maxContentLength)
	var analysis *airanking.Analysis
	_, modelName, err := c.completeWithFallback(buildAnalysisPrompt(input), input.Title+"\n\n"+cleanContent, defaultClientTimeout*2, func(content string) error {
		parsed, parseErr := parseAnalysis(content)
		if parseErr != nil {
			return fmt.Errorf("ai: unable to parse analysis JSON from model response: %v (raw: %s)", parseErr, truncateContent(content, 256))
		}
		analysis = parsed
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return analysis, modelName, nil
}

func parseAnalysis(content string) (*airanking.Analysis, error) {
	var result *airanking.Analysis
	err := parseModelJSON(content, func(reader *strings.Reader) error {
		analysis, decodeErr := decodeAnalysis(reader)
		if decodeErr == nil {
			result = analysis
		}
		return decodeErr
	})
	return result, err
}

func decodeAnalysis(reader *strings.Reader) (*airanking.Analysis, error) {
	var payload map[string]json.RawMessage
	if err := json.NewDecoder(reader).Decode(&payload); err != nil {
		return nil, err
	}
	for _, key := range airanking.RequiredAnalysisKeys {
		if _, ok := payload[key]; !ok {
			return nil, fmt.Errorf("%s is missing", key)
		}
	}

	analysis := &airanking.Analysis{}
	stringFields := map[string]*string{"summary": &analysis.Summary, "content_type": &analysis.ContentType, "reason": &analysis.Reason}
	for key, target := range stringFields {
		if err := json.Unmarshal(payload[key], target); err != nil {
			return nil, fmt.Errorf("%s must be a string", key)
		}
	}
	intFields := map[string]*int{
		"clickbait": &analysis.Clickbait, "info_density": &analysis.InfoDensity, "promotional": &analysis.Promotional,
		"originality": &analysis.Originality, "writing_quality": &analysis.WritingQuality, "reject_likelihood": &analysis.RejectLikelihood,
	}
	for key, target := range intFields {
		value, err := decodeFlexibleInt(payload[key])
		if err != nil {
			return nil, fmt.Errorf("%s: %v", key, err)
		}
		*target = value
	}
	// Optional fields: invalid shapes are dropped rather than failing the
	// whole analysis, because they do not affect ranking correctness.
	if raw, ok := payload["key_points"]; ok {
		_ = json.Unmarshal(raw, &analysis.KeyPoints)
	}
	if raw, ok := payload["topics"]; ok {
		_ = json.Unmarshal(raw, &analysis.Topics)
	}
	if raw, ok := payload["watch_matches"]; ok {
		_ = json.Unmarshal(raw, &analysis.WatchMatches)
	}
	if err := analysis.Normalize(); err != nil {
		return nil, err
	}
	return analysis, nil
}

// GenerateInterestProfile summarizes recent feedback into a short profile
// that the user can read and edit.
func (c *Client) GenerateInterestProfile(feedbackDigest, currentProfile, language string) (string, error) {
	system := "Write the reading profile of a feed reader user in " + languageName(language, "English") + ", based on the feedback below. " +
		"Write two short sections: what the user wants to read, and what the user does not want to read with the reasons. " +
		"Write at most twelve lines that start with '- '. When a current profile is given, keep the statements that the feedback does not contradict. " +
		"Return only the profile text.\n"
	message := "Feedback:\n" + truncateContent(feedbackDigest, maxContentLength*3)
	if strings.TrimSpace(currentProfile) != "" {
		message += "\n\nCurrent profile:\n" + truncateContent(currentProfile, 2000)
	}
	return c.chat(system, message, defaultClientTimeout*4)
}

// GenerateInterestProfileAdditions returns new profile lines for patterns
// in the feedback that the profile the user edited does not state yet. The
// user's own lines are kept by the caller; the model never rewrites them.
func (c *Client) GenerateInterestProfileAdditions(feedbackDigest, currentProfile, language string) ([]string, error) {
	system := "Read the reading profile of a feed reader user and the feedback below. " +
		"Write in " + languageName(language, "English") + " up to four new lines for clear patterns in the feedback that the profile does not state. " +
		"Each line starts with '- ' and states what the user wants or does not want to read. " +
		"Do not repeat or rewrite lines of the profile. Return only the new lines, or NONE when no line is needed.\n"
	message := "Profile:\n" + truncateContent(currentProfile, 2000) + "\n\nFeedback:\n" + truncateContent(feedbackDigest, maxContentLength*3)
	content, err := c.chat(system, message, defaultClientTimeout*4)
	if err != nil {
		return nil, err
	}
	var additions []string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "- ") && len(additions) < 4 {
			additions = append(additions, line)
		}
	}
	return additions, nil
}
