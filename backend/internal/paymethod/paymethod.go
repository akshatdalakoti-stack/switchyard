// Package paymethod is the catalogue of simulated payment instruments.
//
// GoPayCore never handles real card numbers. Clients pay with tokens, the way a
// real merchant integration receives a token from a vault or a hosted payment
// page instead of the PAN. Each simulated token has a fixed, documented
// behaviour so demos and tests are deterministic:
//
//	tok_visa_success              CARD    approved
//	tok_decline_insufficient_funds CARD   declined: insufficient_funds
//	tok_error_gateway_timeout     CARD    gateway does not answer in time
//
// The full list is in Catalog. Both payment validation (is this a known token
// of the right type?) and the gateway simulator (what should this charge do?)
// read from it, which is why it lives in its own package.
package paymethod

import (
	"regexp"
	"sort"
)

// Type is the payment method family.
type Type string

const (
	TypeCard         Type = "CARD"
	TypeUPI          Type = "UPI"
	TypeWallet       Type = "WALLET"
	TypeBankTransfer Type = "BANK_TRANSFER"
)

// Types lists every supported method type.
var Types = []Type{TypeCard, TypeUPI, TypeWallet, TypeBankTransfer}

// Valid reports whether t is a supported method type.
func (t Type) Valid() bool {
	for _, v := range Types {
		if t == v {
			return true
		}
	}
	return false
}

// Outcome is what a simulated gateway does when charged with a token.
type Outcome string

const (
	// OutcomeApprove: the issuer approves the charge.
	OutcomeApprove Outcome = "approve"
	// OutcomeDecline: the issuer declines; DeclineCode says why. A decline is a
	// final business answer, not a technical failure, and must not be retried
	// on another gateway.
	OutcomeDecline Outcome = "decline"
	// OutcomeGatewayTimeout: the gateway hangs until the caller times out.
	OutcomeGatewayTimeout Outcome = "gateway_timeout"
)

// Instrument describes one simulated token.
type Instrument struct {
	Token       string  `json:"token"`
	Type        Type    `json:"type"`
	Brand       string  `json:"brand"`
	Outcome     Outcome `json:"outcome"`
	DeclineCode string  `json:"decline_code,omitempty"`
	Description string  `json:"description"`
}

// Catalog maps token to instrument.
var Catalog = map[string]Instrument{}

func add(i Instrument) { Catalog[i.Token] = i }

func init() {
	// Approvals across every method type.
	add(Instrument{"tok_visa_success", TypeCard, "visa", OutcomeApprove, "", "Visa card, always approved"})
	add(Instrument{"tok_mastercard_success", TypeCard, "mastercard", OutcomeApprove, "", "Mastercard, always approved"})
	add(Instrument{"tok_amex_success", TypeCard, "amex", OutcomeApprove, "", "American Express, always approved"})
	add(Instrument{"tok_upi_success", TypeUPI, "upi", OutcomeApprove, "", "UPI VPA, always approved"})
	add(Instrument{"tok_wallet_success", TypeWallet, "wallet", OutcomeApprove, "", "Digital wallet, always approved"})
	add(Instrument{"tok_bank_success", TypeBankTransfer, "ach", OutcomeApprove, "", "Bank transfer, always approved"})

	// Issuer declines.
	add(Instrument{"tok_decline_insufficient_funds", TypeCard, "visa", OutcomeDecline, "insufficient_funds", "Declined: insufficient funds"})
	add(Instrument{"tok_decline_card_declined", TypeCard, "mastercard", OutcomeDecline, "card_declined", "Declined: generic issuer decline"})
	add(Instrument{"tok_decline_expired_card", TypeCard, "visa", OutcomeDecline, "expired_card", "Declined: card expired"})
	add(Instrument{"tok_decline_do_not_honor", TypeCard, "amex", OutcomeDecline, "do_not_honor", "Declined: do not honor"})
	add(Instrument{"tok_upi_decline_limit", TypeUPI, "upi", OutcomeDecline, "limit_exceeded", "Declined: UPI daily limit exceeded"})

	// Technical failures.
	add(Instrument{"tok_error_gateway_timeout", TypeCard, "visa", OutcomeGatewayTimeout, "", "Gateway never responds (timeout)"})
	// An error that follows the card to every gateway is not a gateway fault:
	// it is the issuer or card network being unreachable (ISO 8583 code 91).
	// Gateways answer it like a decline, so it is neither retried on another
	// gateway nor counted against gateway health. Gateway-side faults are
	// simulated per gateway instead (failure rate, outages).
	add(Instrument{"tok_error_processing", TypeCard, "visa", OutcomeDecline, "issuer_unavailable", "Issuer or card network unavailable (ISO 8583 code 91)"})
}

// Lookup returns the instrument for token.
func Lookup(token string) (Instrument, bool) {
	i, ok := Catalog[token]
	return i, ok
}

// All returns the catalogue sorted by token, for documentation endpoints.
func All() []Instrument {
	out := make([]Instrument, 0, len(Catalog))
	for _, i := range Catalog {
		out = append(out, i)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Token < out[b].Token })
	return out
}

// panLike matches 12-19 digits with optional spaces or dashes, which is the
// shape of a primary account number.
var panLike = regexp.MustCompile(`^[0-9][0-9 -]{10,22}[0-9]$`)

// LooksLikeCardNumber reports whether s looks like a raw card number (a
// digit string of PAN length that passes the Luhn checksum). It is used to
// give an explicit "raw card data is not accepted" error instead of a vague
// "unknown token", and to make sure such values are never stored or logged.
func LooksLikeCardNumber(s string) bool {
	if !panLike.MatchString(s) {
		return false
	}
	var digits []int
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits = append(digits, int(r-'0'))
		}
	}
	if len(digits) < 12 || len(digits) > 19 {
		return false
	}
	return luhnValid(digits)
}

// panRun finds card-number-shaped digit runs inside longer text.
var panRun = regexp.MustCompile(`[0-9][0-9 -]{10,22}[0-9]`)

// ContainsCardNumber reports whether free text (a description, a metadata
// value) contains something that looks like a card number anywhere in it,
// e.g. "refund for card 4111 1111 1111 1111".
func ContainsCardNumber(s string) bool {
	for _, run := range panRun.FindAllString(s, -1) {
		if LooksLikeCardNumber(run) {
			return true
		}
	}
	return false
}

func luhnValid(digits []int) bool {
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := digits[i]
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}
