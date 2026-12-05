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

// AnalysisInput holds everything sent to the model for one article.
type AnalysisInput struct {
	Title           string
	Content         string
	Language        string
	InterestProfile string
	Examples        []AnalysisExample
	DealCategories  []airanking.DealCategory
}

// thumbDownReasonLabels describes stored reasons to the model.
var thumbDownReasonLabels = map[string]string{
	"clickbait":           "clickbait title",
	"poor_writing":        "poorly written",
	"duplicate":           "duplicate of other coverage",
	"promotional":         "advertorial",
	"not_interested":      "not interested in the topic",
	"unanswered_question": "a question without good answers",
}

// buildAnalysisPrompt constructs the system prompt. The model describes the
// article; it does not decide the final ranking, which is learned from the
// user's feedback.
func buildAnalysisPrompt(input AnalysisInput) string {
	langName := languageName(input.Language, "the same language as the article")
	var b strings.Builder
	b.WriteString("You analyze one article for a personal feed reader. Describe it with the fields below. ")
	b.WriteString("Judge each field independently from the article itself; do not let the topic category decide quality. ")
	// Feeds that only carry a title and an excerpt made strong essays look
	// like empty posts and get folded.
	b.WriteString("If the input is only a title, a link or a short excerpt (the full text is elsewhere), do not treat the missing body as low information or low originality: judge from what the title and excerpt indicate, and keep reject_likelihood moderate unless the title itself is clearly unwanted.\n\n")
	b.WriteString("Fields (write \"reason\" before deciding the numbers):\n")
	b.WriteString("- reason: one sentence explaining your judgments, in " + langName + ".\n")
	b.WriteString("- summary: in " + langName + ". Length adapts to value: one sentence for thin or routine items; 2-3 sentences for substantial ones. ")
	b.WriteString("For news state key facts and impact; for reviews key specs and verdict; for tutorials what is taught; for deals the offer, price and conditions.\n")
	b.WriteString("- key_points: up to 4 short points in " + langName + " only when the article has substantial, non-obvious information; otherwise [].\n")
	b.WriteString("- content_type: one of news, tutorial, review, opinion, deal, promotion, question, other. ")
	b.WriteString("\"deal\" = explicit price, discount, coupon or time limit for something purchasable. \"promotion\" = marketing or advertorial without a concrete offer. ")
	b.WriteString("\"question\" = a forum post asking for help, advice or recommendations (judge it by the question itself; answers may come later).\n")
	b.WriteString("- topics: 1-3 short lowercase English topic labels (e.g. \"ai\", \"vps\", \"smartphones\").\n")
	b.WriteString("- clickbait (0-3): 0 title matches content; 1 slightly exaggerated; 2 misleading or withholding the point; 3 bait with little behind it.\n")
	b.WriteString("- info_density (0-3): 0 almost no facts; 1 little new information; 2 useful concrete information; 3 dense, specific, data-rich.\n")
	b.WriteString("- promotional (0-3): 0 none; 1 mentions products naturally; 2 clearly promotes a seller; 3 advertorial or press release.\n")
	b.WriteString("- originality (0-3): 0 copied or rewritten; 1 aggregation of known reports; 2 some original analysis or reporting; 3 primary source, original data or research.\n")
	b.WriteString("- writing_quality (0-3): 0 broken or machine-spun; 1 sloppy; 2 clear; 3 excellent.\n")
	b.WriteString("- reject_likelihood (0-100): probability that THIS user would mark the article as unwanted, using the profile and examples below when present.\n")
	if len(input.DealCategories) > 0 {
		b.WriteString("- deal: only when content_type is deal and it matches a category below, an object {\"category\": key, \"fields\": {...}, \"expires_at\": \"YYYY-MM-DD\" or \"\"}; otherwise null. ")
		b.WriteString("Money fields are objects {\"amount\": number, \"currency\": \"ISO 4217 code\"}. Convert values into the listed units. Omit unknown fields instead of guessing. When the post lists several plans or offers, extract the single plan with the lowest price.\n")
		b.WriteString("Deal categories:\n")
		for _, category := range input.DealCategories {
			b.WriteString(fmt.Sprintf("  * %s (%s): %s. Fields:", category.Key, category.Name, category.Description))
			for _, field := range category.Fields {
				b.WriteString(" " + field.Key + "[" + field.Type)
				if field.Unit != "" {
					b.WriteString(", " + field.Unit)
				}
				if len(field.Values) > 0 {
					b.WriteString(", one of " + strings.Join(field.Values, "|"))
				}
				if field.Required {
					b.WriteString(", required")
				}
				b.WriteString("]")
				if field.Description != "" {
					b.WriteString(" (" + field.Description + ")")
				}
			}
			b.WriteString("\n")
		}
	} else {
		b.WriteString("- deal: always null.\n")
	}

	if profile := strings.TrimSpace(input.InterestProfile); profile != "" {
		b.WriteString("\nUser interest profile (written or confirmed by the user):\n")
		b.WriteString(truncateContent(profile, 2000))
		b.WriteString("\n")
	}
	if len(input.Examples) > 0 {
		b.WriteString("\nSimilar articles the user already judged:\n")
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

	b.WriteString("\nRespond ONLY with one JSON object with exactly these keys: reason, summary, key_points, content_type, topics, clickbait, info_density, promotional, originality, writing_quality, reject_likelihood, deal.")
	return b.String()
}

// AnalyzeEntry sends one article to the model and returns the validated
// structured analysis.
func (c *Client) AnalyzeEntry(input AnalysisInput) (*airanking.Analysis, error) {
	cleanContent := truncateContent(stripHTMLTags(input.Content), maxContentLength)
	content, err := c.chat(buildAnalysisPrompt(input), input.Title+"\n\n"+cleanContent, defaultClientTimeout*2)
	if err != nil {
		return nil, err
	}
	analysis, err := parseAnalysis(content)
	if err != nil {
		return nil, fmt.Errorf("ai: unable to parse analysis JSON from model response: %v (raw: %s)", err, truncateContent(content, 256))
	}
	return analysis, nil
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
	if raw, ok := payload["deal"]; ok && string(raw) != "null" {
		var deal airanking.DealExtraction
		if err := json.Unmarshal(raw, &deal); err == nil {
			analysis.Deal = &deal
		}
	}
	if err := analysis.Normalize(); err != nil {
		return nil, err
	}
	return analysis, nil
}

// DraftDealCategory asks the model for a category definition draft from a
// one-sentence description. The user confirms the draft before it is used.
func (c *Client) DraftDealCategory(description, language string) (*airanking.DealCategory, error) {
	system := "You design data extraction schemas for deal posts in a feed reader. Given a short description of a product category, " +
		"return ONE JSON object: {\"key\": lowercase snake_case id, \"name\": display name in " + languageName(language, "English") + ", " +
		"\"description\": one English sentence describing which posts belong, \"fields\": [{\"key\", \"label\", \"type\" (number|string|money|enum|datetime|bool), \"unit\", \"values\" (enum only), \"required\", \"description\"}], " +
		"\"group_by\": field keys identifying comparable items (append \":log2\" to bucket numeric sizes), \"deal_key_fields\": field keys identifying the same offer posted by several sources, " +
		"\"compare\": {\"normalizer\": annualize|per_unit|plain, \"price_field\": a money field, \"cycle_field\": enum billing cycle (annualize only, values month|quarter|half_year|year|two_years|three_years|once), \"unit_field\": number field (per_unit only)}}. " +
		"Include a required money field for the price. Keep 4-10 fields. Respond with JSON only."
	content, err := c.chat(system, description, defaultClientTimeout*2)
	if err != nil {
		return nil, err
	}
	var category airanking.DealCategory
	err = parseModelJSON(content, func(reader *strings.Reader) error {
		var draft airanking.DealCategory
		if decodeErr := json.NewDecoder(reader).Decode(&draft); decodeErr != nil {
			return decodeErr
		}
		draft.Version = 1
		draft.Enabled = true
		if validateErr := draft.Validate(); validateErr != nil {
			return validateErr
		}
		category = draft
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ai: invalid category draft: %v (raw: %s)", err, truncateContent(content, 256))
	}
	return &category, nil
}

// ParseDealWatch converts a natural language watch into structured
// conditions for one of the categories. The user confirms the result.
func (c *Client) ParseDealWatch(text string, categories []airanking.DealCategory) (*airanking.DealWatch, error) {
	definitions, err := json.Marshal(categories)
	if err != nil {
		return nil, err
	}
	system := "Convert the user's deal watch request into structured conditions. Categories (JSON): " + string(definitions) + "\n" +
		"Return ONE JSON object {\"category_key\": key, \"conditions\": [{\"field\", \"op\" (eq|ne|gt|gte|lt|lte|contains|in), \"value\", \"currency\"}]}. " +
		"Use only fields of that category, or the virtual field \"comparable_price\" for the normalized price (yearly price for annualized categories; " +
		"a currency is required for it). Use English lowercase values for text fields (locations as country or city names in English); " +
		"use \"in\" with a list for alternatives. Units must match the field units. Respond with JSON only."
	content, err := c.chat(system, text, defaultClientTimeout*2)
	if err != nil {
		return nil, err
	}
	var watch airanking.DealWatch
	err = parseModelJSON(content, func(reader *strings.Reader) error {
		var parsed airanking.DealWatch
		if decodeErr := json.NewDecoder(reader).Decode(&parsed); decodeErr != nil {
			return decodeErr
		}
		for i := range parsed.Conditions {
			parsed.Conditions[i].Currency = strings.ToUpper(strings.TrimSpace(parsed.Conditions[i].Currency))
		}
		for _, category := range categories {
			if category.Key == parsed.CategoryKey {
				if validateErr := airanking.ValidateWatch(&parsed, &category); validateErr != nil {
					return validateErr
				}
				parsed.Description = text
				parsed.Enabled = true
				watch = parsed
				return nil
			}
		}
		return fmt.Errorf("unknown category %q", parsed.CategoryKey)
	})
	if err != nil {
		return nil, fmt.Errorf("ai: invalid watch: %v (raw: %s)", err, truncateContent(content, 256))
	}
	return &watch, nil
}

// GenerateInterestProfile summarizes recent feedback into a short profile
// that the user can read and edit.
func (c *Client) GenerateInterestProfile(feedbackDigest, currentProfile, language string) (string, error) {
	system := "Write a concise reading interest profile of a user from their feed reader feedback, in " + languageName(language, "English") + ". " +
		"Use two short sections: what they want to see, and what they do not want (with the typical reasons such as clickbait, duplicates, advertorials, topics). " +
		"Be specific (topics, sources, styles). At most 12 bullet lines using '- '. If a current profile is given, keep statements the feedback does not contradict. " +
		"Output the profile text only."
	message := "Feedback:\n" + truncateContent(feedbackDigest, maxContentLength*3)
	if strings.TrimSpace(currentProfile) != "" {
		message += "\n\nCurrent profile:\n" + truncateContent(currentProfile, 2000)
	}
	return c.chat(system, message, defaultClientTimeout*4)
}
