package payment

import "testing"

func TestFormatAmount(t *testing.T) {
	cases := []struct {
		amount   int64
		currency string
		want     string
	}{
		{5000, "EUR", "50.00 EUR"},
		{5, "USD", "0.05 USD"},
		{100_000_00, "INR", "100000.00 INR"},
		{500, "JPY", "500 JPY"},
		{-1250, "GBP", "-12.50 GBP"},
		{42, "XYZ", "42 XYZ"},
	}
	for _, c := range cases {
		if got := FormatAmount(c.amount, c.currency); got != c.want {
			t.Errorf("FormatAmount(%d, %q) = %q, want %q", c.amount, c.currency, got, c.want)
		}
	}
}
