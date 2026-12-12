// Package fees computes percentage-plus-fixed fees in integer minor units.
//
// Both sides of the platform's margin use it: gateways charge the platform a
// processing fee, and the platform charges merchants its pricing fee. Fees
// are computed with integer arithmetic and round-half-up, never floats.
package fees

import "fmt"

// Schedule is a fee of BasisPoints/10000 of the amount plus Fixed minor units.
// 290 basis points + 30 is the classic "2.9% + 30¢".
type Schedule struct {
	BasisPoints int64 `json:"basis_points"`
	Fixed       int64 `json:"fixed"`
}

// Validate rejects schedules that could produce nonsense fees.
func (s Schedule) Validate() error {
	if s.BasisPoints < 0 || s.BasisPoints > 10_000 {
		return fmt.Errorf("fees: basis points must be in [0, 10000], got %d", s.BasisPoints)
	}
	if s.Fixed < 0 {
		return fmt.Errorf("fees: fixed fee must not be negative, got %d", s.Fixed)
	}
	return nil
}

// Fee returns the fee for amount, rounded half up and capped at amount, so a
// fee can never exceed the payment it is charged on (a 10¢ payment under
// "2.9% + 30¢" costs 10¢, not 30¢).
//
// amount is at most ~10^11 minor units (see payment.Currencies), so
// amount*BasisPoints stays far below the int64 limit.
func (s Schedule) Fee(amount int64) int64 {
	if amount <= 0 {
		return 0
	}
	fee := (amount*s.BasisPoints+5_000)/10_000 + s.Fixed
	if fee > amount {
		return amount
	}
	return fee
}
