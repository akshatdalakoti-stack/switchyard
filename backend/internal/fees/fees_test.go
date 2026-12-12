package fees

import "testing"

func TestFee(t *testing.T) {
	t.Parallel()

	std := Schedule{BasisPoints: 290, Fixed: 30}
	cases := []struct {
		s      Schedule
		amount int64
		want   int64
	}{
		{std, 10_000, 320},                  // 2.9% of 100.00 = 2.90, + 0.30
		{std, 2_599, 105},                   // 75.371 -> 75 (round half up), + 30
		{std, 1_724, 80},                    // 49.996 -> 50, + 30
		{std, 10, 10},                       // capped at the amount
		{std, 0, 0},                         // nothing to charge
		{Schedule{}, 5_000, 0},              // free
		{Schedule{BasisPoints: 50}, 100, 1}, // 0.5 -> rounds up to 1
		{Schedule{BasisPoints: 10_000}, 777, 777},
	}
	for _, c := range cases {
		if got := c.s.Fee(c.amount); got != c.want {
			t.Errorf("%+v.Fee(%d) = %d, want %d", c.s, c.amount, got, c.want)
		}
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()

	for _, bad := range []Schedule{{BasisPoints: -1}, {BasisPoints: 10_001}, {Fixed: -5}} {
		if bad.Validate() == nil {
			t.Errorf("%+v should be invalid", bad)
		}
	}
	if (Schedule{BasisPoints: 290, Fixed: 30}).Validate() != nil {
		t.Error("standard schedule rejected")
	}
}
