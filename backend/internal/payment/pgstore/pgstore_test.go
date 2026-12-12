package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/akshatdalakoti-stack/switchyard/internal/database"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment/pgstore"
	"github.com/akshatdalakoti-stack/switchyard/internal/paymethod"
	"github.com/akshatdalakoti-stack/switchyard/internal/testutil/testdb"
)

func newStore(t *testing.T) (*pgstore.Store, *pgxpool.Pool) {
	t.Helper()
	pool := testdb.New(t)
	return pgstore.New(pool), pool
}

func newPending(t *testing.T, mutate ...func(*payment.Payment)) *payment.Payment {
	t.Helper()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	p := &payment.Payment{
		ID:          id,
		MerchantID:  "mch_acme_store",
		CustomerID:  "cus_1001",
		Amount:      2599,
		Currency:    "USD",
		Method:      payment.Method{Type: paymethod.TypeCard, Token: "tok_visa_success"},
		Status:      payment.StatusPending,
		Description: "Order #1001",
		Metadata:    map[string]string{"order_id": "1001"},
	}
	for _, m := range mutate {
		m(p)
	}
	return p
}

func mustCreate(t *testing.T, s *pgstore.Store, p *payment.Payment) {
	t.Helper()
	if err := s.Create(context.Background(), p, "created"); err != nil {
		t.Fatalf("Create: %v", err)
	}
}

func TestCreateAndGet(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t)
	ctx := context.Background()

	p := newPending(t)
	mustCreate(t, s, p)
	if p.CreatedAt.IsZero() || p.Version != 1 {
		t.Fatalf("server fields not filled: %+v", p)
	}

	got, err := s.Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Amount != 2599 || got.Currency != "USD" || got.Status != payment.StatusPending ||
		got.Method.Brand != "visa" || got.Metadata["order_id"] != "1001" {
		t.Fatalf("round trip mismatch: %+v", got)
	}

	if _, err := s.Get(ctx, uuid.New()); !errors.Is(err, payment.ErrNotFound) {
		t.Fatalf("missing payment: err = %v, want ErrNotFound", err)
	}
}

func TestCreateUnknownMerchant(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t)

	err := s.Create(context.Background(), newPending(t, func(p *payment.Payment) { p.MerchantID = "mch_ghost" }), "created")
	if !errors.Is(err, payment.ErrMerchantNotFound) {
		t.Fatalf("err = %v, want ErrMerchantNotFound", err)
	}
}

func TestTransitionLifecycleAndHistory(t *testing.T) {
	t.Parallel()
	s, pool := newStore(t)
	ctx := context.Background()

	p := newPending(t)
	mustCreate(t, s, p)

	if _, err := s.Transition(ctx, p.ID, payment.StatusPending, payment.StatusProcessing, payment.Update{}, "submitted"); err != nil {
		t.Fatal(err)
	}
	done, err := s.Transition(ctx, p.ID, payment.StatusProcessing, payment.StatusSuccess,
		payment.Update{Gateway: "gateway_a", GatewayReference: "gateway_a_123", MarkProcessed: true, Fees: &payment.Fees{Gateway: 50, Platform: 105}}, "captured")
	if err != nil {
		t.Fatal(err)
	}
	if done.GatewayFee != 50 || done.PlatformFee != 105 {
		t.Errorf("fees not stored: gateway=%d platform=%d", done.GatewayFee, done.PlatformFee)
	}
	var entries int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ledger_entries e JOIN ledger_journals j ON j.id = e.journal_id WHERE j.payment_id = $1`, p.ID).Scan(&entries); err != nil || entries != 4 {
		t.Errorf("capture journal has %d entries (err %v), want 4 (posted in the SUCCESS transaction)", entries, err)
	}
	if done.Status != payment.StatusSuccess || done.Gateway != "gateway_a" || done.ProcessedAt == nil || done.Version != 3 {
		t.Fatalf("unexpected final payment: %+v", done)
	}

	h, err := s.History(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 3 || h[0].From != nil || h[0].To != payment.StatusPending ||
		*h[1].From != payment.StatusPending || h[2].To != payment.StatusSuccess {
		t.Fatalf("unexpected history: %+v", h)
	}
}

func TestTransitionRejectsWrongCurrentStatus(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t)
	ctx := context.Background()

	p := newPending(t)
	mustCreate(t, s, p)

	// Payment is PENDING, caller believes it is PROCESSING.
	_, err := s.Transition(ctx, p.ID, payment.StatusProcessing, payment.StatusSuccess,
		payment.Update{Gateway: "g", GatewayReference: "r", MarkProcessed: true, Fees: &payment.Fees{}}, "x")
	if !errors.Is(err, payment.ErrStatusConflict) {
		t.Fatalf("err = %v, want ErrStatusConflict", err)
	}

	// Illegal edge in the state machine.
	if _, err := s.Transition(ctx, p.ID, payment.StatusPending, payment.StatusSuccess, payment.Update{}, "x"); !errors.Is(err, payment.ErrStatusConflict) {
		t.Fatalf("PENDING->SUCCESS: err = %v, want ErrStatusConflict", err)
	}

	if _, err := s.Transition(ctx, uuid.New(), payment.StatusPending, payment.StatusProcessing, payment.Update{}, "x"); !errors.Is(err, payment.ErrNotFound) {
		t.Fatalf("missing payment: err = %v, want ErrNotFound", err)
	}
}

// Twenty workers race to finalise the same payment, half trying SUCCESS and
// half FAILED. Exactly one must win, and the audit trail must show exactly one
// terminal transition. This is the property that prevents double-processing.
func TestConcurrentTransitionsExactlyOneWins(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t)
	ctx := context.Background()

	p := newPending(t)
	mustCreate(t, s, p)
	if _, err := s.Transition(ctx, p.ID, payment.StatusPending, payment.StatusProcessing, payment.Update{}, "submitted"); err != nil {
		t.Fatal(err)
	}

	const workers = 20
	var wins, conflicts atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			to, upd := payment.StatusSuccess, payment.Update{Gateway: "g", GatewayReference: fmt.Sprint("ref", i), MarkProcessed: true, Fees: &payment.Fees{Gateway: 10, Platform: 20}}
			if i%2 == 1 {
				to, upd = payment.StatusFailed, payment.Update{FailureCode: "card_declined", MarkProcessed: true}
			}
			_, err := s.Transition(ctx, p.ID, payment.StatusProcessing, to, upd, "worker")
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, payment.ErrStatusConflict):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("wins=%d conflicts=%d, want 1 and %d", wins.Load(), conflicts.Load(), workers-1)
	}
	h, _ := s.History(ctx, p.ID)
	if len(h) != 3 {
		t.Fatalf("history has %d rows, want exactly 3 (one terminal transition)", len(h))
	}
}

// The database enforces invariants even if application code is bypassed.
func TestDatabaseConstraintsRejectInvalidRows(t *testing.T) {
	t.Parallel()
	_, pool := newStore(t)
	ctx := context.Background()

	insert := func(amount int64, status, gateway, token string) error {
		_, err := pool.Exec(ctx, `
			INSERT INTO payments (id, merchant_id, customer_id, amount, currency, method_type, payment_token, status, gateway, processed_at)
			VALUES ($1, 'mch_acme_store', 'cus_1', $2, 'USD', 'CARD', $3, $4, NULLIF($5, ''), CASE WHEN $4 IN ('SUCCESS','FAILED') THEN now() END)`,
			uuid.New(), amount, token, status, gateway)
		return err
	}

	cases := map[string]error{
		"zero amount":                insert(0, "PENDING", "", "tok_visa_success"),
		"unknown status":             insert(100, "AUTHORIZED", "", "tok_visa_success"),
		"success without gateway":    insert(100, "SUCCESS", "", "tok_visa_success"),
		"failed without reason":      insert(100, "FAILED", "", "tok_visa_success"),
		"raw card number as a token": insert(100, "PENDING", "", "4111111111111111"),
	}
	for name, err := range cases {
		if !database.IsPgError(err, database.CodeCheckViolation, "") {
			t.Errorf("%s: want check violation, got %v", name, err)
		}
	}
}

func TestStatusHistoryIsAppendOnly(t *testing.T) {
	t.Parallel()
	s, pool := newStore(t)
	ctx := context.Background()

	p := newPending(t)
	mustCreate(t, s, p)

	for _, stmt := range []string{
		`UPDATE payment_status_history SET reason = 'tampered'`,
		`DELETE FROM payment_status_history`,
		`TRUNCATE payment_status_history CASCADE`,
	} {
		if _, err := pool.Exec(ctx, stmt); err == nil {
			t.Errorf("%q succeeded; the audit trail must be immutable", stmt)
		}
	}
}

func TestListFiltersAndKeysetPagination(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t)
	ctx := context.Background()

	// 30 payments: alternating customers, increasing amounts, two currencies.
	var ids []uuid.UUID
	for i := range 30 {
		p := newPending(t, func(p *payment.Payment) {
			p.Amount = int64(1000 + i*100)
			p.CustomerID = fmt.Sprintf("cus_%d", i%3)
			if i%5 == 0 {
				p.Currency = "EUR"
			}
			p.Description = fmt.Sprintf("Order #%d", i)
		})
		mustCreate(t, s, p)
		ids = append(ids, p.ID)
		if i%4 == 0 {
			if _, err := s.Transition(ctx, p.ID, payment.StatusPending, payment.StatusFailed,
				payment.Update{FailureCode: "blocked", MarkProcessed: true}, "test"); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("pages cover every row exactly once, newest first", func(t *testing.T) {
		seen := map[uuid.UUID]bool{}
		var cursor *payment.Cursor
		var prev *payment.Payment
		pages := 0
		for {
			page, err := s.List(ctx, payment.ListFilter{Limit: 7, After: cursor})
			if err != nil {
				t.Fatal(err)
			}
			pages++
			for i := range page.Payments {
				p := page.Payments[i]
				if seen[p.ID] {
					t.Fatalf("payment %s returned twice", p.ID)
				}
				seen[p.ID] = true
				if prev != nil && p.CreatedAt.After(prev.CreatedAt) {
					t.Fatal("results not ordered newest first")
				}
				prev = &p
			}
			if page.Next == nil {
				break
			}
			cursor = page.Next
		}
		if len(seen) != 30 || pages != 5 {
			t.Fatalf("saw %d payments over %d pages, want 30 over 5", len(seen), pages)
		}
	})

	count := func(f payment.ListFilter) int {
		t.Helper()
		f.Limit = 100
		page, err := s.List(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		return len(page.Payments)
	}

	tests := []struct {
		name   string
		filter payment.ListFilter
		want   int
	}{
		{"status FAILED", payment.ListFilter{Statuses: []payment.Status{payment.StatusFailed}}, 8},
		{"status PENDING or FAILED", payment.ListFilter{Statuses: []payment.Status{payment.StatusPending, payment.StatusFailed}}, 30},
		{"currency EUR", payment.ListFilter{Currency: "EUR"}, 6},
		{"customer", payment.ListFilter{CustomerID: "cus_1"}, 10},
		{"amount range", payment.ListFilter{MinAmount: 1500, MaxAmount: 2000}, 6},
		{"search by id", payment.ListFilter{Query: ids[7].String()}, 1},
		{"search description", payment.ListFilter{Query: "Order #2"}, 11}, // #2, #20-#29
		{"search is literal, not a wildcard", payment.ListFilter{Query: "%"}, 0},
		{"merchant with no payments", payment.ListFilter{MerchantID: "mch_nimbus_cloud"}, 0},
	}
	for _, tc := range tests {
		if got := count(tc.filter); got != tc.want {
			t.Errorf("%s: got %d payments, want %d", tc.name, got, tc.want)
		}
	}
}

// Attempts are written with the final transition, in order, and cannot be
// edited afterwards.
func TestAttemptsRecordedWithTransition(t *testing.T) {
	t.Parallel()
	s, pool := newStore(t)
	ctx := context.Background()

	p := newPending(t)
	mustCreate(t, s, p)
	if _, err := s.Transition(ctx, p.ID, payment.StatusPending, payment.StatusProcessing, payment.Update{}, "submitted"); err != nil {
		t.Fatal(err)
	}
	attempts := []payment.Attempt{
		{Gateway: "gateway_b", Outcome: payment.AttemptError, LatencyMS: 12, Error: "gateway unreachable", StartedAt: time.Now().UTC()},
		{Gateway: "gateway_a", Outcome: payment.AttemptApproved, LatencyMS: 85, StartedAt: time.Now().UTC()},
	}
	if _, err := s.Transition(ctx, p.ID, payment.StatusProcessing, payment.StatusSuccess, payment.Update{
		Gateway: "gateway_a", GatewayReference: "ref", MarkProcessed: true, Fees: &payment.Fees{}, Attempts: attempts,
	}, "captured"); err != nil {
		t.Fatal(err)
	}

	got, err := s.Attempts(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Gateway != "gateway_b" || got[0].Outcome != payment.AttemptError || got[0].Error != "gateway unreachable" ||
		got[1].Gateway != "gateway_a" || got[1].Outcome != payment.AttemptApproved || got[1].LatencyMS != 85 {
		t.Fatalf("attempts = %+v", got)
	}
	if _, err := pool.Exec(ctx, `UPDATE payment_attempts SET outcome = 'approved'`); err == nil {
		t.Fatal("attempts must be append-only")
	}
}
