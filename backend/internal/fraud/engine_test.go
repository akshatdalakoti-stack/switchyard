package fraud

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func input(amount int64, currency string) Input {
	return Input{PaymentID: uuid.New(), CustomerID: "cus_1", MerchantID: "mch_acme_store", Amount: amount, Currency: currency, Token: "tok_visa_success"}
}

// A regular customer with an ordinary payment.
var normal = Features{DistinctTokens24h: 1, PriorSuccessful: 10, AvgSuccessfulAmount: 4_000, Volume24h: 4_000}

func rules(a Assessment) map[string]Signal {
	m := map[string]Signal{}
	for _, s := range a.Signals {
		m[s.Rule] = s
	}
	return m
}

func TestOrdinaryPaymentIsLowRisk(t *testing.T) {
	t.Parallel()
	a := NewEngine(DefaultConfig()).Assess(input(4_599, "USD"), normal)
	if a.Score != 0 || a.Level != LevelLow || a.Decision != Allow || len(a.Signals) != 0 {
		t.Fatalf("ordinary payment flagged: %+v", a)
	}
	if a.Signals == nil {
		t.Error("signals should be an empty list, not nil (serialised as [])")
	}
}

func TestLevelBoundaries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		score int
		level Level
		dec   Decision
	}{
		{0, LevelLow, Allow}, {29, LevelLow, Allow},
		{30, LevelMedium, Review}, {69, LevelMedium, Review},
		{70, LevelHigh, Block}, {100, LevelHigh, Block},
	}
	for _, c := range cases {
		if l, d := LevelFor(c.score); l != c.level || d != c.dec {
			t.Errorf("LevelFor(%d) = %s/%s, want %s/%s", c.score, l, d, c.level, c.dec)
		}
	}
}

func TestEachRuleFiresWithAnExplanation(t *testing.T) {
	t.Parallel()
	e := NewEngine(DefaultConfig())

	cases := []struct {
		name     string
		in       Input
		f        Features
		rule     string
		points   int
		inReason string
	}{
		{"third payment within a minute", input(1_000, "USD"), Features{OtherLastMinute: 2, PriorSuccessful: 5, AvgSuccessfulAmount: 1_000}, "velocity_minute", 30, "2 other payments"},
		{"burst within a minute", input(1_000, "USD"), Features{OtherLastMinute: 4, PriorSuccessful: 5, AvgSuccessfulAmount: 1_000}, "velocity_minute", 55, "last 60s"},
		{"busy hour", input(1_000, "USD"), Features{OtherLastHour: 9, PriorSuccessful: 5, AvgSuccessfulAmount: 1_000}, "velocity_hour", 20, "last hour"},
		{"recent declines", input(1_000, "USD"), Features{DeclinesLastHour: 2, PriorSuccessful: 5, AvgSuccessfulAmount: 1_000}, "recent_declines", 25, "issuer declines"},
		{"many cards", input(1_000, "USD"), Features{DistinctTokens24h: 5, PriorSuccessful: 5, AvgSuccessfulAmount: 1_000}, "many_instruments", 35, "5 different"},
		{"high amount", input(6_000_00, "USD"), Features{PriorSuccessful: 5, AvgSuccessfulAmount: 5_000_00}, "high_amount", 20, "6000.00 USD"},
		{"very high amount", input(30_000_00, "USD"), Features{PriorSuccessful: 5, AvgSuccessfulAmount: 25_000_00}, "very_high_amount", 40, "25000.00 USD"},
		{"large first payment", input(1_500_00, "USD"), Features{}, "new_customer_large_amount", 15, "first payment"},
		{"anomaly vs own average", input(60_00, "USD"), Features{PriorSuccessful: 3, AvgSuccessfulAmount: 10_00}, "amount_anomaly", 25, "6x"},
		{"strong anomaly", input(150_00, "USD"), Features{PriorSuccessful: 3, AvgSuccessfulAmount: 10_00}, "amount_anomaly", 40, "15x"},
		{"round amount", input(2_000_00, "USD"), Features{PriorSuccessful: 5, AvgSuccessfulAmount: 2_000_00}, "round_amount", 10, "2000.00 USD"},
		{"zero-decimal currency", input(800_000, "JPY"), Features{PriorSuccessful: 5, AvgSuccessfulAmount: 800_000}, "high_amount", 20, "800000 JPY"},
		{"daily volume", input(3_000_00, "USD"), Features{Volume24h: 7_500_00, PriorSuccessful: 5, AvgSuccessfulAmount: 3_000_00}, "daily_volume", 20, "10500.00 USD"},
	}
	for _, c := range cases {
		s, ok := rules(e.Assess(c.in, c.f))[c.rule]
		if !ok {
			t.Errorf("%s: rule %s did not fire", c.name, c.rule)
			continue
		}
		if s.Points != c.points || !strings.Contains(s.Reason, c.inReason) {
			t.Errorf("%s: got %d %q, want %d points containing %q", c.name, s.Points, s.Reason, c.points, c.inReason)
		}
	}
}

// Card testing: a burst of attempts across several cards after declines.
func TestCardTestingPatternIsBlocked(t *testing.T) {
	t.Parallel()
	a := NewEngine(DefaultConfig()).Assess(input(1_00, "USD"), Features{
		OtherLastMinute: 4, OtherLastHour: 6, DeclinesLastHour: 3, DistinctTokens24h: 4,
	})
	if a.Level != LevelHigh || a.Decision != Block {
		t.Fatalf("card testing scored %d (%s)", a.Score, a.Level)
	}
	if !strings.Contains(a.Summary(), "issuer declines") || !strings.Contains(a.Summary(), "risk score") {
		t.Errorf("summary does not explain the block: %q", a.Summary())
	}
}

func TestScoreIsCappedAt100(t *testing.T) {
	t.Parallel()
	a := NewEngine(DefaultConfig()).Assess(input(50_000_00, "USD"), Features{
		OtherLastMinute: 9, OtherLastHour: 30, DeclinesLastHour: 9, DistinctTokens24h: 9,
	})
	if a.Score != 100 {
		t.Fatalf("score = %d, want capped at 100", a.Score)
	}
}

func TestFewerThanThresholdDoesNotFire(t *testing.T) {
	t.Parallel()
	a := NewEngine(DefaultConfig()).Assess(input(1_234, "USD"), Features{
		OtherLastMinute: 1, OtherLastHour: 8, DeclinesLastHour: 1, DistinctTokens24h: 2,
		PriorSuccessful: 2, AvgSuccessfulAmount: 1, // too little history for the anomaly rule
	})
	if len(a.Signals) != 0 {
		t.Fatalf("rules fired below their thresholds: %+v", a.Signals)
	}
}

func TestMoneyFormatting(t *testing.T) {
	t.Parallel()
	for in, want := range map[[2]any]string{
		{int64(250000), "USD"}: "2500.00 USD",
		{int64(5), "EUR"}:      "0.05 EUR",
		{int64(750000), "JPY"}: "750000 JPY",
	} {
		if got := money(in[0].(int64), in[1].(string)); got != want {
			t.Errorf("money(%v) = %q, want %q", in, got, want)
		}
	}
}
