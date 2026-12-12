package payment

import (
	"strings"
	"testing"
	"time"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/paymethod"
)

func TestStateMachine(t *testing.T) {
	t.Parallel()

	allowed := map[[2]Status]bool{
		{StatusPending, StatusProcessing}:                  true,
		{StatusPending, StatusFailed}:                      true,
		{StatusProcessing, StatusSuccess}:                  true,
		{StatusProcessing, StatusFailed}:                   true,
		{StatusSuccess, StatusPartiallyRefunded}:           true,
		{StatusSuccess, StatusRefunded}:                    true,
		{StatusPartiallyRefunded, StatusPartiallyRefunded}: true,
		{StatusPartiallyRefunded, StatusRefunded}:          true,
	}
	for _, from := range Statuses {
		for _, to := range Statuses {
			want := allowed[[2]Status{from, to}]
			if got := from.CanTransitionTo(to); got != want {
				t.Errorf("%s -> %s: got %v, want %v", from, to, got, want)
			}
		}
	}
	for _, s := range Statuses {
		wantTerminal := s == StatusFailed || s == StatusRefunded
		if s.Terminal() != wantTerminal {
			t.Errorf("%s.Terminal() = %v, want %v", s, s.Terminal(), wantTerminal)
		}
		wantInFlight := s == StatusPending || s == StatusProcessing
		if s.InFlight() != wantInFlight {
			t.Errorf("%s.InFlight() = %v, want %v", s, s.InFlight(), wantInFlight)
		}
		if s.Captured() != (s == StatusSuccess || s == StatusPartiallyRefunded || s == StatusRefunded) {
			t.Errorf("%s.Captured() wrong", s)
		}
	}
	if Status("BOGUS").Terminal() || Status("BOGUS").Valid() {
		t.Error("unknown statuses are neither valid nor terminal")
	}
}

func fieldsOf(errs []apperror.FieldError) map[string]string {
	m := map[string]string{}
	for _, e := range errs {
		m[e.Field] = e.Issue
	}
	return m
}

func TestValidateAcceptsValidInput(t *testing.T) {
	t.Parallel()
	in := validInput()
	in.Normalize()
	if errs := in.Validate(); len(errs) != 0 {
		t.Fatalf("valid input rejected: %+v", errs)
	}
}

func TestValidateRejections(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		mutate func(*CreateInput)
		field  string
	}{
		{"zero amount", func(in *CreateInput) { in.Amount = 0 }, "amount"},
		{"over currency max", func(in *CreateInput) { in.Amount = Currencies["USD"].MaxAmount + 1 }, "amount"},
		{"unknown currency", func(in *CreateInput) { in.Currency = "XYZ" }, "currency"},
		{"bad merchant id", func(in *CreateInput) { in.MerchantID = "acme" }, "merchant_id"},
		{"bad customer id", func(in *CreateInput) { in.CustomerID = "a b" }, "customer_id"},
		{"bad method type", func(in *CreateInput) { in.MethodType = "CHEQUE" }, "payment_method.type"},
		{"missing token", func(in *CreateInput) { in.Token = "" }, "payment_method.token"},
		{"unknown token", func(in *CreateInput) { in.Token = "tok_nope" }, "payment_method.token"},
		{"token/type mismatch", func(in *CreateInput) { in.MethodType = paymethod.TypeUPI }, "payment_method.token"},
		{"long description", func(in *CreateInput) { in.Description = strings.Repeat("x", 501) }, "description"},
		{"bad metadata key", func(in *CreateInput) { in.Metadata = map[string]string{"bad key": "v"} }, "metadata"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := validInput()
			tc.mutate(&in)
			in.Normalize()
			got := fieldsOf(in.Validate())
			if _, ok := got[tc.field]; !ok {
				t.Errorf("expected an error on %q, got %+v", tc.field, got)
			}
		})
	}
}

// Raw card numbers get an explicit rejection and are never echoed back.
func TestValidateRejectsRawCardNumbers(t *testing.T) {
	t.Parallel()

	const pan = "4111111111111111"
	for name, mutate := range map[string]func(*CreateInput){
		"as token":       func(in *CreateInput) { in.Token = pan },
		"in description": func(in *CreateInput) { in.Description = "card 4111 1111 1111 1111" },
		"in metadata":    func(in *CreateInput) { in.Metadata = map[string]string{"note": pan} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := validInput()
			mutate(&in)
			in.Normalize()
			errs := in.Validate()
			if len(errs) == 0 {
				t.Fatal("card number accepted")
			}
			for _, e := range errs {
				if strings.Contains(e.Issue, "4111") {
					t.Errorf("error echoes the card number: %q", e.Issue)
				}
			}
		})
	}
}

func TestValidateReportsAllErrorsAtOnce(t *testing.T) {
	t.Parallel()
	in := CreateInput{}
	in.Normalize()
	if n := len(in.Validate()); n < 5 {
		t.Errorf("an empty request should report every missing field, got %d errors", n)
	}
}

func TestListFilterValidation(t *testing.T) {
	t.Parallel()

	f := ListFilter{}
	if errs := f.Validate(); len(errs) != 0 || f.Limit != DefaultPageSize {
		t.Fatalf("empty filter should be valid with default limit, got %v limit=%d", errs, f.Limit)
	}

	now := time.Now()
	bad := ListFilter{
		Limit:       500,
		Statuses:    []Status{"BOGUS"},
		MinAmount:   100,
		MaxAmount:   10,
		CreatedFrom: now,
		CreatedTo:   now.Add(-time.Hour),
	}
	got := fieldsOf(bad.Validate())
	for _, field := range []string{"limit", "status", "min_amount", "created_from"} {
		if _, ok := got[field]; !ok {
			t.Errorf("expected error on %s, got %+v", field, got)
		}
	}
}

func TestCursorRoundTrip(t *testing.T) {
	t.Parallel()

	c := Cursor{CreatedAt: time.Date(2026, 11, 30, 10, 0, 0, 123456000, time.UTC), ID: mustV7(t)}
	got, err := DecodeCursor(c.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if !got.CreatedAt.Equal(c.CreatedAt) || got.ID != c.ID {
		t.Fatalf("round trip mismatch: %+v vs %+v", got, c)
	}
	for _, bad := range []string{"", "not-base64!", "e30"} { // e30 = "{}"
		if _, err := DecodeCursor(bad); err == nil {
			t.Errorf("DecodeCursor(%q) should fail", bad)
		}
	}
}
