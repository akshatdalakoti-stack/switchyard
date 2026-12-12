// Package fraud scores payments for fraud risk before they reach a gateway.
//
// The engine is deliberately rule-based and explainable: every rule that
// fires contributes points and a human-readable reason, so an operator can
// see exactly why a payment was flagged ("4 other payments from this
// customer in the last 60s") instead of an opaque model score. Rules are
// pure functions of the payment and a Features snapshot of the customer's
// recent history, which makes each one independently testable.
//
//	score = min(100, sum of points of fired rules)
//
//	LOW    (score < 30)   ALLOW   processed normally
//	MEDIUM (30..69)       REVIEW  processed, raised as an alert for review
//	HIGH   (score >= 70)  BLOCK   never sent to a gateway; payment FAILED
package fraud

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

// RulesVersion identifies the rule set that produced an assessment, so
// historical decisions stay explainable after the rules change.
const RulesVersion = "v1"

// Level is the risk band.
type Level string

const (
	LevelLow    Level = "LOW"
	LevelMedium Level = "MEDIUM"
	LevelHigh   Level = "HIGH"
)

// Decision is what the platform does with the payment.
type Decision string

const (
	Allow  Decision = "ALLOW"
	Review Decision = "REVIEW"
	Block  Decision = "BLOCK"
)

// Score thresholds.
const (
	MediumThreshold = 30
	HighThreshold   = 70
	maxScore        = 100
)

// Signal is one fired rule.
type Signal struct {
	Rule   string `json:"rule"`
	Points int    `json:"points"`
	Reason string `json:"reason"`
}

// Assessment is the stored outcome of scoring one payment.
type Assessment struct {
	PaymentID    uuid.UUID `json:"payment_id"`
	Score        int       `json:"score"`
	Level        Level     `json:"level"`
	Decision     Decision  `json:"decision"`
	Signals      []Signal  `json:"signals"`
	RulesVersion string    `json:"rules_version"`
	CreatedAt    time.Time `json:"created_at"`
}

// Summary is a one-line explanation, used as the payment failure message
// when a payment is blocked.
func (a Assessment) Summary() string {
	if len(a.Signals) == 0 {
		return fmt.Sprintf("risk score %d (%s)", a.Score, a.Level)
	}
	reasons := make([]string, len(a.Signals))
	for i, s := range a.Signals {
		reasons[i] = s.Reason
	}
	return fmt.Sprintf("risk score %d (%s): %s", a.Score, a.Level, strings.Join(reasons, "; "))
}

// LevelFor maps a score to its level and decision.
func LevelFor(score int) (Level, Decision) {
	switch {
	case score >= HighThreshold:
		return LevelHigh, Block
	case score >= MediumThreshold:
		return LevelMedium, Review
	default:
		return LevelLow, Allow
	}
}

// Input is the payment being scored.
type Input struct {
	PaymentID  uuid.UUID
	CustomerID string
	MerchantID string
	Amount     int64
	Currency   string
	Token      string
}

// Features summarises the customer's recent history. Counts exclude the
// payment being scored, unless stated otherwise.
type Features struct {
	// Other payments by the customer (any status, any merchant).
	OtherLastMinute int
	OtherLastHour   int
	// Issuer declines (not gateway errors or timeouts, not fraud blocks, not
	// issuer/network outages) in the last hour:
	// repeated declines followed by another attempt is the classic
	// card-testing pattern.
	DeclinesLastHour int
	// Distinct payment instruments used in the last 24h, including this one.
	DistinctTokens24h int
	// Sum of the customer's non-failed payments in this currency over 24h.
	Volume24h int64
	// Captured payments in this currency, ever, and their average amount.
	PriorSuccessful     int
	AvgSuccessfulAmount int64
}

// Config holds the rule thresholds and weights.
type Config struct {
	// Velocity: other payments in the last minute / hour.
	MinuteCountMedium, MinuteCountHigh   int
	MinuteMediumPoints, MinuteHighPoints int
	HourCountMedium, HourCountHigh       int
	HourMediumPoints, HourHighPoints     int

	// Card testing.
	DeclinesMedium, DeclinesHigh             int
	DeclinesMediumPoints, DeclinesHighPoints int
	TokensMedium, TokensHigh                 int
	TokensMediumPoints, TokensHighPoints     int

	// Amounts. HighAmount is per currency, in minor units; the large tier is
	// HighAmountMultiplier times that.
	HighAmount                             map[string]int64
	HighAmountPoints                       int
	HighAmountMultiplier                   int64
	VeryHighAmountPoints                   int
	NewCustomerFraction                    int64 // new customer with amount >= HighAmount/NewCustomerFraction
	NewCustomerPoints                      int
	AnomalyMinHistory                      int
	AnomalyMedium, AnomalyHigh             int64 // multiples of the customer's average
	AnomalyMediumPoints, AnomalyHighPoints int
	RoundAmountPoints                      int
	DailyVolumeMultiplier                  int64 // 24h volume >= multiplier x HighAmount
	DailyVolumePoints                      int
}

// DefaultConfig returns the v1 thresholds. A third payment from the same
// customer within a minute is MEDIUM on its own; card testing (several
// declines, several cards, in quick succession) crosses HIGH.
func DefaultConfig() Config {
	return Config{
		MinuteCountMedium: 2, MinuteCountHigh: 4, MinuteMediumPoints: 30, MinuteHighPoints: 55,
		HourCountMedium: 9, HourCountHigh: 19, HourMediumPoints: 20, HourHighPoints: 35,

		DeclinesMedium: 2, DeclinesHigh: 4, DeclinesMediumPoints: 25, DeclinesHighPoints: 40,
		TokensMedium: 3, TokensHigh: 5, TokensMediumPoints: 20, TokensHighPoints: 35,

		// Roughly 5,000 USD in each currency.
		HighAmount: map[string]int64{
			"USD": 5_000_00, "EUR": 5_000_00, "GBP": 4_000_00, "SGD": 7_000_00,
			"INR": 400_000_00, "JPY": 750_000,
		},
		HighAmountPoints: 20, HighAmountMultiplier: 5, VeryHighAmountPoints: 40,
		NewCustomerFraction: 5, NewCustomerPoints: 15,
		AnomalyMinHistory: 3, AnomalyMedium: 5, AnomalyHigh: 10, AnomalyMediumPoints: 25, AnomalyHighPoints: 40,
		RoundAmountPoints:     10,
		DailyVolumeMultiplier: 2, DailyVolumePoints: 20,
	}
}

// Engine evaluates the rules.
type Engine struct {
	cfg Config
	now func() time.Time
}

// NewEngine returns an engine with cfg.
func NewEngine(cfg Config) *Engine { return &Engine{cfg: cfg, now: time.Now} }

// Assess scores a payment. It is a pure function of its inputs.
func (e *Engine) Assess(in Input, f Features) Assessment {
	var signals []Signal
	fire := func(rule string, points int, format string, args ...any) {
		signals = append(signals, Signal{Rule: rule, Points: points, Reason: fmt.Sprintf(format, args...)})
	}
	c := e.cfg

	// Velocity.
	switch {
	case f.OtherLastMinute >= c.MinuteCountHigh:
		fire("velocity_minute", c.MinuteHighPoints, "%d other payments from this customer in the last 60s", f.OtherLastMinute)
	case f.OtherLastMinute >= c.MinuteCountMedium:
		fire("velocity_minute", c.MinuteMediumPoints, "%d other payments from this customer in the last 60s", f.OtherLastMinute)
	}
	switch {
	case f.OtherLastHour >= c.HourCountHigh:
		fire("velocity_hour", c.HourHighPoints, "%d other payments from this customer in the last hour", f.OtherLastHour)
	case f.OtherLastHour >= c.HourCountMedium:
		fire("velocity_hour", c.HourMediumPoints, "%d other payments from this customer in the last hour", f.OtherLastHour)
	}

	// Card testing.
	switch {
	case f.DeclinesLastHour >= c.DeclinesHigh:
		fire("recent_declines", c.DeclinesHighPoints, "%d issuer declines for this customer in the last hour", f.DeclinesLastHour)
	case f.DeclinesLastHour >= c.DeclinesMedium:
		fire("recent_declines", c.DeclinesMediumPoints, "%d issuer declines for this customer in the last hour", f.DeclinesLastHour)
	}
	switch {
	case f.DistinctTokens24h >= c.TokensHigh:
		fire("many_instruments", c.TokensHighPoints, "%d different payment instruments used in 24h", f.DistinctTokens24h)
	case f.DistinctTokens24h >= c.TokensMedium:
		fire("many_instruments", c.TokensMediumPoints, "%d different payment instruments used in 24h", f.DistinctTokens24h)
	}

	// Amounts.
	high, known := c.HighAmount[in.Currency]
	if known && high > 0 {
		switch {
		case in.Amount >= high*c.HighAmountMultiplier:
			fire("very_high_amount", c.VeryHighAmountPoints, "amount %s is at least %s", money(in.Amount, in.Currency), money(high*c.HighAmountMultiplier, in.Currency))
		case in.Amount >= high:
			fire("high_amount", c.HighAmountPoints, "amount %s is at least %s", money(in.Amount, in.Currency), money(high, in.Currency))
		}
		if f.PriorSuccessful == 0 && c.NewCustomerFraction > 0 && in.Amount >= high/c.NewCustomerFraction {
			fire("new_customer_large_amount", c.NewCustomerPoints, "first payment from this customer and amount %s is at least %s",
				money(in.Amount, in.Currency), money(high/c.NewCustomerFraction, in.Currency))
		}
		if total := f.Volume24h + in.Amount; total >= high*c.DailyVolumeMultiplier {
			fire("daily_volume", c.DailyVolumePoints, "customer volume in 24h would reach %s (limit %s)",
				money(total, in.Currency), money(high*c.DailyVolumeMultiplier, in.Currency))
		}
	}

	if f.PriorSuccessful >= c.AnomalyMinHistory && f.AvgSuccessfulAmount > 0 {
		ratio := in.Amount / f.AvgSuccessfulAmount
		switch {
		case ratio >= c.AnomalyHigh:
			fire("amount_anomaly", c.AnomalyHighPoints, "amount is %dx this customer's average of %s", ratio, money(f.AvgSuccessfulAmount, in.Currency))
		case ratio >= c.AnomalyMedium:
			fire("amount_anomaly", c.AnomalyMediumPoints, "amount is %dx this customer's average of %s", ratio, money(f.AvgSuccessfulAmount, in.Currency))
		}
	}

	if unit := majorUnit(in.Currency); unit > 0 && in.Amount >= 1_000*unit && in.Amount%(1_000*unit) == 0 {
		fire("round_amount", c.RoundAmountPoints, "suspiciously round amount %s", money(in.Amount, in.Currency))
	}

	score := 0
	for _, s := range signals {
		score += s.Points
	}
	score = min(score, maxScore)
	level, decision := LevelFor(score)
	if signals == nil {
		signals = []Signal{}
	}
	return Assessment{
		PaymentID:    in.PaymentID,
		Score:        score,
		Level:        level,
		Decision:     decision,
		Signals:      signals,
		RulesVersion: RulesVersion,
		CreatedAt:    e.now().UTC(),
	}
}

// majorUnit is one unit of the currency in minor units (100 for USD, 1 for
// JPY), or 0 for an unknown currency.
func majorUnit(currency string) int64 {
	cur, ok := payment.Currencies[currency]
	if !ok {
		return 0
	}
	u := int64(1)
	for range cur.Exponent {
		u *= 10
	}
	return u
}

// money formats minor units for reasons: 250000 USD -> "2500.00 USD".
func money(amount int64, currency string) string {
	return payment.FormatAmount(amount, currency)
}
