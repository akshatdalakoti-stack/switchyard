package paymethod

import (
	"regexp"
	"testing"
)

func TestLooksLikeCardNumber(t *testing.T) {
	t.Parallel()

	cases := map[string]bool{
		"4111111111111111":    true,  // Visa test PAN
		"4111 1111 1111 1111": true,  // with spaces
		"5500-0000-0000-0004": true,  // Mastercard test PAN, dashed
		"378282246310005":     true,  // Amex test PAN (15 digits)
		"4111111111111112":    false, // fails Luhn
		"12345":               false, // too short
		"tok_visa_success":    false,
		"":                    false,
	}
	for in, want := range cases {
		if got := LooksLikeCardNumber(in); got != want {
			t.Errorf("LooksLikeCardNumber(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestContainsCardNumber(t *testing.T) {
	t.Parallel()

	cases := map[string]bool{
		"refund for card 4111 1111 1111 1111 please": true,
		"pan=5500-0000-0000-0004;":                   true,
		"Order #1001 for 3 items":                    false,
		"phone +1 415 555 0100":                      false, // digit run, but fails Luhn
		"":                                           false,
	}
	for in, want := range cases {
		if got := ContainsCardNumber(in); got != want {
			t.Errorf("ContainsCardNumber(%q) = %v, want %v", in, got, want)
		}
	}
}

// Every catalogue token must satisfy the same shape the database enforces,
// otherwise a valid demo token would be rejected by the CHECK constraint.
func TestCatalogTokensMatchDatabaseShape(t *testing.T) {
	t.Parallel()

	dbShape := regexp.MustCompile(`^tok_[a-z0-9_]{3,60}$`)
	for token, inst := range Catalog {
		if !dbShape.MatchString(token) {
			t.Errorf("token %q does not match the payments.payment_token CHECK", token)
		}
		if token != inst.Token {
			t.Errorf("catalog key %q != instrument token %q", token, inst.Token)
		}
		if !inst.Type.Valid() {
			t.Errorf("token %q has invalid type %q", token, inst.Type)
		}
		if (inst.Outcome == OutcomeDecline) != (inst.DeclineCode != "") {
			t.Errorf("token %q: decline code must be set exactly for declines", token)
		}
	}
}
