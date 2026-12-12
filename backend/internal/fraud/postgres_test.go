package fraud_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/akshatdalakoti-stack/switchyard/internal/fraud"
	"github.com/akshatdalakoti-stack/switchyard/internal/testutil/testdb"
)

// seedPayment inserts a payment for customer with the given age and status.
func seedPayment(t *testing.T, pool *pgxpool.Pool, customer, token, status, failure, currency string, amount int64, age time.Duration) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	captured := status == "SUCCESS"
	var gateway, ref *string
	if captured {
		g, r := "gateway_a", "ref"
		gateway, ref = &g, &r
	}
	var fc *string
	if failure != "" {
		fc = &failure
	}
	var processed *time.Time
	if status == "SUCCESS" || status == "FAILED" {
		now := time.Now()
		processed = &now
	}
	_, err := pool.Exec(context.Background(), `
		INSERT INTO payments (id, merchant_id, customer_id, amount, currency, method_type, payment_token, status,
		                      failure_code, gateway, gateway_reference, processed_at, created_at, updated_at)
		VALUES ($1, 'mch_acme_store', $2, $3, $4, 'CARD', $5, $6, $7, $8, $9, $10, now() - $11::interval, now() - $11::interval)`,
		id, customer, amount, currency, token, status, fc, gateway, ref, processed, age.String())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestFeaturesQuery(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	store := fraud.NewStore(pool)
	const c = "cus_history"

	// Within the last minute.
	seedPayment(t, pool, c, "tok_visa_success", "SUCCESS", "", "USD", 1_000, 10*time.Second)
	seedPayment(t, pool, c, "tok_decline_card_declined", "FAILED", "card_declined", "USD", 500, 20*time.Second)
	// Within the hour.
	seedPayment(t, pool, c, "tok_decline_expired_card", "FAILED", "expired_card", "USD", 500, 10*time.Minute)
	seedPayment(t, pool, c, "tok_visa_success", "FAILED", "gateway_error", "USD", 500, 15*time.Minute) // not an issuer decline
	seedPayment(t, pool, c, "tok_visa_success", "FAILED", "fraud_blocked", "USD", 500, 20*time.Minute) // not an issuer decline
	// Earlier today, and a different currency.
	seedPayment(t, pool, c, "tok_visa_success", "SUCCESS", "", "USD", 3_000, 5*time.Hour)
	seedPayment(t, pool, c, "tok_upi_success", "SUCCESS", "", "INR", 90_000, 6*time.Hour)
	// Older than 24h: counts for history, not for the windows.
	seedPayment(t, pool, c, "tok_amex_success", "SUCCESS", "", "USD", 2_000, 48*time.Hour)
	// Another customer entirely.
	seedPayment(t, pool, "cus_other", "tok_visa_success", "SUCCESS", "", "USD", 99_999, time.Second)

	// The payment being scored, already inserted (as in the real flow).
	current := seedPayment(t, pool, c, "tok_mastercard_success", "PENDING", "", "USD", 7_000, 0)

	f, err := store.Features(context.Background(), fraud.Input{
		PaymentID: current, CustomerID: c, Currency: "USD", Amount: 7_000, Token: "tok_mastercard_success",
	})
	if err != nil {
		t.Fatal(err)
	}

	want := fraud.Features{
		OtherLastMinute:     2,
		OtherLastHour:       5,
		DeclinesLastHour:    2, // card_declined + expired_card; gateway_error and fraud_blocked excluded
		DistinctTokens24h:   5, // visa, decline x2, upi + the new mastercard
		Volume24h:           1_000 + 3_000,
		PriorSuccessful:     3, // USD captures only: 1000, 3000, 2000
		AvgSuccessfulAmount: 2_000,
	}
	if f != want {
		t.Fatalf("features =\n%+v\nwant\n%+v", f, want)
	}
}

func TestSaveIsDecidedOnceAndAppendOnly(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	store := fraud.NewStore(pool)
	id := seedPayment(t, pool, "cus_x", "tok_visa_success", "PENDING", "", "USD", 100, 0)

	engine := fraud.NewEngine(fraud.DefaultConfig())
	first, err := store.Save(context.Background(), engine.Assess(fraud.Input{PaymentID: id, Amount: 100, Currency: "USD"},
		fraud.Features{OtherLastMinute: 9, DeclinesLastHour: 9}))
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Save(context.Background(), engine.Assess(fraud.Input{PaymentID: id, Amount: 100, Currency: "USD"}, fraud.Features{}))
	if err != nil {
		t.Fatal(err)
	}
	if first.Level != fraud.LevelHigh || second.Level != first.Level || second.Score != first.Score || len(second.Signals) != len(first.Signals) {
		t.Fatalf("second save replaced the first decision: %+v vs %+v", first, second)
	}

	if _, err := pool.Exec(context.Background(), `UPDATE fraud_assessments SET score = 0, level = 'LOW', decision = 'ALLOW'`); err == nil {
		t.Fatal("an assessment was edited; they must be append-only")
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO fraud_assessments (payment_id, score, level, decision, rules_version) VALUES ($1, 90, 'LOW', 'ALLOW', 'v1')`,
		seedPayment(t, pool, "cus_y", "tok_visa_success", "PENDING", "", "USD", 100, 0)); err == nil {
		t.Fatal("an assessment whose level contradicts its score was accepted")
	}
}
