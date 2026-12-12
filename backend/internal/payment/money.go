package payment

import "fmt"

// Currency describes a supported ISO-4217 currency.
type Currency struct {
	Code string
	// Exponent is the number of minor-unit digits: 2 for USD (cents), 0 for
	// JPY (no minor unit). Amounts are always integers in minor units, so a
	// client sending JPY 500 sends 500, and USD 5.00 is sent as 500.
	Exponent int
	// MaxAmount is the largest single payment accepted, in minor units. It is
	// a sanity limit against fat-finger and overflow errors; fraud rules apply
	// tighter, behaviour-based limits.
	MaxAmount int64
}

// Currencies is the set of currencies the platform settles in.
var Currencies = map[string]Currency{
	"USD": {Code: "USD", Exponent: 2, MaxAmount: 1_000_000_00},  // 1,000,000.00
	"EUR": {Code: "EUR", Exponent: 2, MaxAmount: 1_000_000_00},  // 1,000,000.00
	"GBP": {Code: "GBP", Exponent: 2, MaxAmount: 1_000_000_00},  // 1,000,000.00
	"INR": {Code: "INR", Exponent: 2, MaxAmount: 10_000_000_00}, // 10,000,000.00
	"JPY": {Code: "JPY", Exponent: 0, MaxAmount: 100_000_000},   // 100,000,000
	"SGD": {Code: "SGD", Exponent: 2, MaxAmount: 1_000_000_00},  // 1,000,000.00
}

// FormatAmount renders minor units in major units for people to read:
// 5000 EUR -> "50.00 EUR", 500 JPY -> "500 JPY". Unknown currencies are
// printed as raw minor units rather than guessed at.
func FormatAmount(amount int64, currency string) string {
	cur, ok := Currencies[currency]
	if !ok || cur.Exponent == 0 {
		return fmt.Sprintf("%d %s", amount, currency)
	}
	unit := int64(1)
	for range cur.Exponent {
		unit *= 10
	}
	sign := ""
	if amount < 0 {
		sign, amount = "-", -amount
	}
	return fmt.Sprintf("%s%d.%0*d %s", sign, amount/unit, cur.Exponent, amount%unit, currency)
}
