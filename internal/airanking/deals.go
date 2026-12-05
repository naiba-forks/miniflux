// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Deal field types.
const (
	DealFieldNumber   = "number"
	DealFieldString   = "string"
	DealFieldMoney    = "money"
	DealFieldEnum     = "enum"
	DealFieldDatetime = "datetime"
	DealFieldBool     = "bool"
)

// Price normalizers. Only these fixed normalizers exist; definitions never
// contain user-provided expressions.
const (
	NormalizerAnnualize = "annualize"
	NormalizerPerUnit   = "per_unit"
	NormalizerPlain     = "plain"
)

// DealField describes one extracted field of a deal category.
type DealField struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Type        string   `json:"type"`
	Unit        string   `json:"unit,omitempty"`
	Values      []string `json:"values,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Description string   `json:"description,omitempty"`
}

// DealCompare describes how deals of a category are compared.
type DealCompare struct {
	Normalizer string `json:"normalizer"`
	PriceField string `json:"price_field"`
	CycleField string `json:"cycle_field,omitempty"`
	UnitField  string `json:"unit_field,omitempty"`
}

// DealCategory is a data-driven deal category definition. GroupBy entries
// are field keys, optionally suffixed with ":log2" to bucket numbers by
// powers of two (2G and 2.5G memory compare together).
type DealCategory struct {
	Key           string      `json:"key"`
	Name          string      `json:"name"`
	Version       int         `json:"version"`
	Description   string      `json:"description"`
	Fields        []DealField `json:"fields"`
	GroupBy       []string    `json:"group_by"`
	DealKeyFields []string    `json:"deal_key_fields"`
	Compare       DealCompare `json:"compare"`
	Enabled       bool        `json:"enabled"`
}

var dealKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// Validate checks that a definition is complete and self-consistent.
func (c *DealCategory) Validate() error {
	if !dealKeyPattern.MatchString(c.Key) {
		return fmt.Errorf("invalid category key %q", c.Key)
	}
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("category name is empty")
	}
	if len(c.Fields) == 0 {
		return errors.New("category has no fields")
	}
	fields := make(map[string]DealField, len(c.Fields))
	for _, field := range c.Fields {
		if !dealKeyPattern.MatchString(field.Key) {
			return fmt.Errorf("invalid field key %q", field.Key)
		}
		if _, exists := fields[field.Key]; exists {
			return fmt.Errorf("duplicate field %q", field.Key)
		}
		switch field.Type {
		case DealFieldNumber, DealFieldString, DealFieldMoney, DealFieldDatetime, DealFieldBool:
		case DealFieldEnum:
			if len(field.Values) == 0 {
				return fmt.Errorf("enum field %q has no values", field.Key)
			}
		default:
			return fmt.Errorf("field %q has invalid type %q", field.Key, field.Type)
		}
		fields[field.Key] = field
	}
	price, ok := fields[c.Compare.PriceField]
	if !ok || price.Type != DealFieldMoney {
		return fmt.Errorf("compare price field %q must be a money field", c.Compare.PriceField)
	}
	switch c.Compare.Normalizer {
	case NormalizerPlain:
	case NormalizerAnnualize:
		cycle, ok := fields[c.Compare.CycleField]
		if !ok || cycle.Type != DealFieldEnum {
			return fmt.Errorf("annualize needs an enum cycle field, got %q", c.Compare.CycleField)
		}
	case NormalizerPerUnit:
		unit, ok := fields[c.Compare.UnitField]
		if !ok || unit.Type != DealFieldNumber {
			return fmt.Errorf("per_unit needs a number unit field, got %q", c.Compare.UnitField)
		}
	default:
		return fmt.Errorf("invalid normalizer %q", c.Compare.Normalizer)
	}
	for _, group := range append(append([]string(nil), c.GroupBy...), c.DealKeyFields...) {
		key := strings.TrimSuffix(group, ":log2")
		if _, ok := fields[key]; !ok {
			return fmt.Errorf("unknown field %q in grouping", key)
		}
	}
	return nil
}

func (c *DealCategory) field(key string) (DealField, bool) {
	for _, field := range c.Fields {
		if field.Key == key {
			return field, true
		}
	}
	return DealField{}, false
}

// BuiltinDealCategories returns the initial categories: VPS, domains and
// consumer electronics.
func BuiltinDealCategories() []DealCategory {
	return []DealCategory{
		{
			Key:         "vps",
			Name:        "VPS",
			Version:     1,
			Description: "VPS / cloud server promotions with concrete specs and price",
			Enabled:     true,
			Fields: []DealField{
				{Key: "cpu_cores", Label: "CPU", Type: DealFieldNumber, Unit: "core"},
				{Key: "memory", Label: "Memory", Type: DealFieldNumber, Unit: "GB"},
				{Key: "disk", Label: "Disk", Type: DealFieldNumber, Unit: "GB"},
				{Key: "traffic", Label: "Traffic", Type: DealFieldNumber, Unit: "GB/month", Description: "monthly traffic; use -1 for unmetered"},
				{Key: "bandwidth", Label: "Bandwidth", Type: DealFieldNumber, Unit: "Mbps"},
				{Key: "location", Label: "Location", Type: DealFieldString, Description: "datacenter as 'Country, City' in English, e.g. 'Japan, Tokyo'"},
				{Key: "network_route", Label: "Route", Type: DealFieldString, Description: "network route such as CN2 GIA, 9929, CMIN2, BGP"},
				{Key: "price", Label: "Price", Type: DealFieldMoney, Required: true},
				{Key: "billing_cycle", Label: "Billing cycle", Type: DealFieldEnum, Values: []string{"month", "quarter", "half_year", "year", "two_years", "three_years", "once"}, Required: true},
				{Key: "merchant", Label: "Merchant", Type: DealFieldString},
				{Key: "coupon", Label: "Coupon", Type: DealFieldString},
			},
			GroupBy:       []string{"location", "memory:log2"},
			DealKeyFields: []string{"merchant", "location", "memory", "disk", "price"},
			Compare:       DealCompare{Normalizer: NormalizerAnnualize, PriceField: "price", CycleField: "billing_cycle"},
		},
		{
			Key:         "domain",
			Name:        "Domain",
			Version:     1,
			Description: "Domain name registration, renewal or transfer promotions",
			Enabled:     true,
			Fields: []DealField{
				{Key: "tld", Label: "TLD", Type: DealFieldString, Required: true, Description: "lowercase suffix without the leading dot, e.g. 'com'"},
				{Key: "registrar", Label: "Registrar", Type: DealFieldString},
				{Key: "first_year_price", Label: "First year", Type: DealFieldMoney},
				{Key: "renewal_price", Label: "Renewal", Type: DealFieldMoney, Required: true, Description: "regular yearly renewal price; required because cheap first years often renew expensively"},
				{Key: "transfer_price", Label: "Transfer", Type: DealFieldMoney},
				{Key: "coupon", Label: "Coupon", Type: DealFieldString},
			},
			GroupBy:       []string{"tld"},
			DealKeyFields: []string{"registrar", "tld", "first_year_price", "renewal_price"},
			Compare:       DealCompare{Normalizer: NormalizerPlain, PriceField: "renewal_price"},
		},
		{
			Key:         "electronics",
			Name:        "Electronics",
			Version:     1,
			Description: "Consumer electronics and computer hardware price drops",
			Enabled:     true,
			Fields: []DealField{
				{Key: "product_type", Label: "Type", Type: DealFieldString, Description: "e.g. 'gpu', 'ssd', 'phone', 'laptop' in English lowercase"},
				{Key: "model", Label: "Model", Type: DealFieldString, Required: true, Description: "normalized brand + model, e.g. 'nvidia rtx 4070 super'"},
				{Key: "original_price", Label: "Original price", Type: DealFieldMoney},
				{Key: "price", Label: "Price", Type: DealFieldMoney, Required: true},
				{Key: "platform", Label: "Platform", Type: DealFieldString},
			},
			GroupBy:       []string{"model"},
			DealKeyFields: []string{"platform", "model", "price"},
			Compare:       DealCompare{Normalizer: NormalizerPlain, PriceField: "price"},
		},
	}
}

// Money is a price in a currency.
type Money struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

// DealObservation is a normalized deal ready for storage and comparison.
type DealObservation struct {
	CategoryKey     string
	CategoryVersion int
	Fields          map[string]any
	GroupKey        string
	DealKey         string
	Price           Money
	ComparablePrice float64
	ExpiresAt       *time.Time
}

var currencySymbols = map[string]string{"$": "USD", "US$": "USD", "€": "EUR", "£": "GBP", "¥": "CNY", "￥": "CNY", "HK$": "HKD", "C$": "CAD", "A$": "AUD", "₩": "KRW", "円": "JPY", "元": "CNY", "RMB": "CNY"}

var numberPattern = regexp.MustCompile(`-?\d+(?:[.,]\d+)?`)
var currencyCodePattern = regexp.MustCompile(`\b[A-Z]{3}\b`)

// NormalizeDeal coerces extracted fields to the definition types and
// computes grouping keys and the comparable price (in the deal currency).
func NormalizeDeal(category *DealCategory, extraction *DealExtraction) (*DealObservation, error) {
	if extraction == nil {
		return nil, errors.New("no deal extraction")
	}
	fields := make(map[string]any, len(category.Fields))
	for _, field := range category.Fields {
		raw, ok := extraction.Fields[field.Key]
		if !ok || raw == nil {
			if field.Required {
				return nil, fmt.Errorf("required deal field %q is missing", field.Key)
			}
			continue
		}
		value, err := coerceDealField(field, raw)
		if err != nil {
			if field.Required {
				return nil, fmt.Errorf("deal field %q: %w", field.Key, err)
			}
			continue
		}
		fields[field.Key] = value
	}

	price, ok := fields[category.Compare.PriceField].(Money)
	if !ok || price.Amount <= 0 {
		return nil, fmt.Errorf("deal price field %q is missing or not positive", category.Compare.PriceField)
	}

	comparable := price.Amount
	switch category.Compare.Normalizer {
	case NormalizerAnnualize:
		cycle, _ := fields[category.Compare.CycleField].(string)
		factor, ok := annualizeFactors[cycle]
		if !ok {
			return nil, fmt.Errorf("unknown billing cycle %q", cycle)
		}
		comparable = price.Amount * factor
	case NormalizerPerUnit:
		units, _ := fields[category.Compare.UnitField].(float64)
		if units <= 0 {
			return nil, fmt.Errorf("unit field %q must be positive", category.Compare.UnitField)
		}
		comparable = price.Amount / units
	}

	observation := &DealObservation{
		CategoryKey:     category.Key,
		CategoryVersion: category.Version,
		Fields:          fields,
		Price:           price,
		ComparablePrice: comparable,
		GroupKey:        buildDealKey(category, category.GroupBy, fields),
		DealKey:         buildDealKey(category, category.DealKeyFields, fields),
	}
	if category.Compare.Normalizer == NormalizerAnnualize {
		// One-time (lifetime) offers are not comparable with yearly prices.
		if cycle, _ := fields[category.Compare.CycleField].(string); cycle == "once" {
			observation.GroupKey += "|once"
		}
	}
	if extraction.ExpiresAt != "" {
		if expiresAt, err := parseDealTime(extraction.ExpiresAt); err == nil {
			observation.ExpiresAt = &expiresAt
		}
	}
	return observation, nil
}

// Yearly multipliers of billing cycles. One-time offers are compared as is
// within their own "once" group.
var annualizeFactors = map[string]float64{
	"month": 12, "quarter": 4, "half_year": 2, "year": 1, "two_years": 0.5, "three_years": 1.0 / 3, "once": 1,
}

func buildDealKey(category *DealCategory, keys []string, fields map[string]any) string {
	parts := []string{category.Key}
	for _, key := range keys {
		bucket := strings.HasSuffix(key, ":log2")
		key = strings.TrimSuffix(key, ":log2")
		var part string
		switch value := fields[key].(type) {
		case float64:
			if bucket && value > 0 {
				part = strconv.Itoa(int(math.Round(math.Log2(value))))
			} else {
				part = strconv.FormatFloat(value, 'f', -1, 64)
			}
		case string:
			part = strings.ToLower(strings.TrimSpace(value))
		case Money:
			part = strconv.FormatFloat(value.Amount, 'f', 2, 64) + value.Currency
		case bool:
			part = strconv.FormatBool(value)
		case time.Time:
			part = value.Format("2006-01-02")
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "|")
}

func coerceDealField(field DealField, raw any) (any, error) {
	switch field.Type {
	case DealFieldNumber:
		return coerceNumber(raw)
	case DealFieldString:
		text := strings.TrimSpace(fmt.Sprint(raw))
		if text == "" {
			return nil, errors.New("empty string")
		}
		return text, nil
	case DealFieldEnum:
		text := strings.ToLower(strings.TrimSpace(fmt.Sprint(raw)))
		for _, value := range field.Values {
			if value == text {
				return text, nil
			}
		}
		return nil, fmt.Errorf("value %q is not one of %v", text, field.Values)
	case DealFieldMoney:
		return coerceMoney(raw)
	case DealFieldDatetime:
		return parseDealTime(fmt.Sprint(raw))
	case DealFieldBool:
		switch value := raw.(type) {
		case bool:
			return value, nil
		case string:
			return strconv.ParseBool(strings.TrimSpace(value))
		}
		return nil, errors.New("not a boolean")
	}
	return nil, fmt.Errorf("unknown field type %q", field.Type)
}

func coerceNumber(raw any) (float64, error) {
	switch value := raw.(type) {
	case float64:
		return value, nil
	case int:
		return float64(value), nil
	case int64:
		return float64(value), nil
	case string:
		match := numberPattern.FindString(value)
		if match == "" {
			return 0, fmt.Errorf("no number in %q", value)
		}
		return strconv.ParseFloat(strings.ReplaceAll(match, ",", "."), 64)
	}
	return 0, fmt.Errorf("not a number: %v", raw)
}

func coerceMoney(raw any) (Money, error) {
	switch value := raw.(type) {
	case map[string]any:
		amount, err := coerceNumber(value["amount"])
		if err != nil {
			return Money{}, err
		}
		currency := strings.ToUpper(strings.TrimSpace(fmt.Sprint(value["currency"])))
		if code, ok := currencySymbols[currency]; ok {
			currency = code
		}
		if len(currency) != 3 {
			return Money{}, fmt.Errorf("invalid currency %q", currency)
		}
		return Money{Amount: amount, Currency: currency}, nil
	case string:
		amount, err := coerceNumber(value)
		if err != nil {
			return Money{}, err
		}
		currency := currencyCodePattern.FindString(strings.ToUpper(value))
		if currency == "" {
			// Longest symbols first so "HK$" wins over "$".
			symbols := make([]string, 0, len(currencySymbols))
			for symbol := range currencySymbols {
				symbols = append(symbols, symbol)
			}
			sort.Slice(symbols, func(i, j int) bool { return len(symbols[i]) > len(symbols[j]) })
			for _, symbol := range symbols {
				if strings.Contains(value, symbol) {
					currency = currencySymbols[symbol]
					break
				}
			}
		}
		if currency == "" {
			return Money{}, fmt.Errorf("no currency in %q", value)
		}
		return Money{Amount: amount, Currency: currency}, nil
	}
	return Money{}, fmt.Errorf("not a price: %v", raw)
}

func parseDealTime(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid date %q", value)
}

// Minimum number of historical prices before a valuation is shown.
const minValuationSamples = 5

// DealValuation compares a price with the history of its group.
type DealValuation struct {
	SampleCount      int     `json:"sample_count"`
	Sufficient       bool    `json:"sufficient"`
	Median           float64 `json:"median,omitempty"`
	CheaperThanShare float64 `json:"cheaper_than_share,omitempty"`
	DiscountVsMedian float64 `json:"discount_vs_median,omitempty"`
}

// ValueDeal compares price with history (same currency). With fewer than
// minValuationSamples prices no conclusion is given.
func ValueDeal(price float64, history []float64) DealValuation {
	valuation := DealValuation{SampleCount: len(history)}
	if len(history) < minValuationSamples {
		return valuation
	}
	sorted := append([]float64(nil), history...)
	sort.Float64s(sorted)
	middle := len(sorted) / 2
	median := sorted[middle]
	if len(sorted)%2 == 0 {
		median = (sorted[middle-1] + sorted[middle]) / 2
	}
	higher := 0
	for _, value := range sorted {
		if value > price {
			higher++
		}
	}
	valuation.Sufficient = true
	valuation.Median = median
	valuation.CheaperThanShare = float64(higher) / float64(len(sorted))
	if median > 0 {
		valuation.DiscountVsMedian = (median - price) / median
	}
	return valuation
}

// Watch condition operators.
var watchOperators = map[string]bool{"eq": true, "ne": true, "gt": true, "gte": true, "lt": true, "lte": true, "contains": true, "in": true}

// ComparablePriceField is the virtual field referring to the normalized
// comparable price, converted into the condition currency.
const ComparablePriceField = "comparable_price"

// WatchCondition is one structured condition of a deal watch.
type WatchCondition struct {
	Field    string `json:"field"`
	Op       string `json:"op"`
	Value    any    `json:"value"`
	Currency string `json:"currency,omitempty"`
}

// DealWatch is a confirmed watch with structured conditions.
type DealWatch struct {
	ID          int64            `json:"id"`
	Description string           `json:"description"`
	CategoryKey string           `json:"category_key"`
	Conditions  []WatchCondition `json:"conditions"`
	Enabled     bool             `json:"enabled"`
}

// ValidateWatch checks the conditions against the category definition.
func ValidateWatch(watch *DealWatch, category *DealCategory) error {
	if watch.CategoryKey != category.Key {
		return fmt.Errorf("watch category %q does not match %q", watch.CategoryKey, category.Key)
	}
	if len(watch.Conditions) == 0 {
		return errors.New("watch has no conditions")
	}
	for _, condition := range watch.Conditions {
		if !watchOperators[condition.Op] {
			return fmt.Errorf("invalid operator %q", condition.Op)
		}
		if condition.Field == ComparablePriceField {
			if len(condition.Currency) != 3 {
				return errors.New("comparable price condition needs a currency")
			}
			continue
		}
		if _, ok := category.field(condition.Field); !ok {
			return fmt.Errorf("unknown field %q", condition.Field)
		}
	}
	return nil
}

// CurrencyConverter converts an amount between currencies.
type CurrencyConverter func(amount float64, from, to string) (float64, bool)

// Matches evaluates every condition deterministically. A condition on a
// missing field does not match: unknown is not treated as satisfied.
func (w *DealWatch) Matches(observation *DealObservation, convert CurrencyConverter) bool {
	if !w.Enabled || observation.CategoryKey != w.CategoryKey {
		return false
	}
	for _, condition := range w.Conditions {
		if !matchCondition(condition, observation, convert) {
			return false
		}
	}
	return true
}

func matchCondition(condition WatchCondition, observation *DealObservation, convert CurrencyConverter) bool {
	var actual any
	if condition.Field == ComparablePriceField {
		amount, ok := convert(observation.ComparablePrice, observation.Price.Currency, condition.Currency)
		if !ok {
			return false
		}
		actual = amount
	} else {
		value, ok := observation.Fields[condition.Field]
		if !ok {
			return false
		}
		actual = value
		if money, isMoney := value.(Money); isMoney {
			target := condition.Currency
			if target == "" {
				target = money.Currency
			}
			amount, ok := convert(money.Amount, money.Currency, target)
			if !ok {
				return false
			}
			actual = amount
		}
	}

	switch value := actual.(type) {
	case float64:
		expected, err := coerceNumber(condition.Value)
		if err != nil {
			return false
		}
		switch condition.Op {
		case "eq":
			return value == expected
		case "ne":
			return value != expected
		case "gt":
			return value > expected
		case "gte":
			return value >= expected
		case "lt":
			return value < expected
		case "lte":
			return value <= expected
		}
	case string:
		text := strings.ToLower(value)
		switch condition.Op {
		case "eq":
			return text == strings.ToLower(fmt.Sprint(condition.Value))
		case "ne":
			return text != strings.ToLower(fmt.Sprint(condition.Value))
		case "contains":
			return strings.Contains(text, strings.ToLower(fmt.Sprint(condition.Value)))
		case "in":
			options, ok := condition.Value.([]any)
			if !ok {
				return false
			}
			for _, option := range options {
				if strings.Contains(text, strings.ToLower(fmt.Sprint(option))) {
					return true
				}
			}
		}
	case bool:
		expected, ok := condition.Value.(bool)
		return ok && condition.Op == "eq" && value == expected
	}
	return false
}

// FXRates holds ECB reference rates: PerEUR[currency] is the number of
// currency units per 1 EUR, plus the date the rates apply to.
type FXRates struct {
	Date   time.Time
	PerEUR map[string]float64
}

// Convert converts using EUR cross rates. Same-currency conversion always
// succeeds, even without any rates.
func (r *FXRates) Convert(amount float64, from, to string) (float64, bool) {
	if from == to {
		return amount, true
	}
	if r == nil {
		return 0, false
	}
	fromRate, okFrom := r.eurRate(from)
	toRate, okTo := r.eurRate(to)
	if !okFrom || !okTo {
		return 0, false
	}
	return amount / fromRate * toRate, true
}

func (r *FXRates) eurRate(currency string) (float64, bool) {
	if currency == "EUR" {
		return 1, true
	}
	rate, ok := r.PerEUR[currency]
	return rate, ok && rate > 0
}
