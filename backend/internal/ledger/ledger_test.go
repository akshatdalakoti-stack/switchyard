package ledger_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/akshatdalakoti-stack/switchyard/internal/database"
	"github.com/akshatdalakoti-stack/switchyard/internal/ledger"
	"github.com/akshatdalakoti-stack/switchyard/internal/testutil/testdb"
)

// ---------------------------------------------------------------------------
// Journal construction (no database)
// ---------------------------------------------------------------------------

func TestCaptureJournalBalancesWithFees(t *testing.T) {
	t.Parallel()

	j, err := ledger.CaptureJournal(ledger.Capture{
		PaymentID: uuid.New(), MerchantID: "mch_acme_store", Gateway: "gateway_a",
		Currency: "USD", Amount: 10_000, GatewayFee: 210, PlatformFee: 320,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		d ledger.Direction
		a int64
	}{
		"gateway_clearing:gateway_a":      {ledger.Debit, 9_790},
		"gateway_fees:gateway_a":          {ledger.Debit, 210},
		"merchant_payable:mch_acme_store": {ledger.Credit, 9_680},
		"platform_revenue":                {ledger.Credit, 320},
	}
	if len(j.Lines) != len(want) {
		t.Fatalf("got %d lines, want %d", len(j.Lines), len(want))
	}
	for _, l := range j.Lines {
		w := want[l.Account.Code]
		if l.Direction != w.d || l.Amount != w.a {
			t.Errorf("%s: %s %d, want %s %d", l.Account.Code, l.Direction, l.Amount, w.d, w.a)
		}
	}
	if j.Total() != 10_000 {
		t.Errorf("total = %d, want 10000", j.Total())
	}
}

func TestZeroFeesProduceTwoLineJournal(t *testing.T) {
	t.Parallel()
	j, err := ledger.CaptureJournal(ledger.Capture{PaymentID: uuid.New(), MerchantID: "mch_x_shop", Gateway: "g", Currency: "EUR", Amount: 500})
	if err != nil || len(j.Lines) != 2 {
		t.Fatalf("lines=%d err=%v, want 2 lines", len(j.Lines), err)
	}
}

func TestCaptureRejectsFeesAboveAmount(t *testing.T) {
	t.Parallel()
	if _, err := ledger.CaptureJournal(ledger.Capture{PaymentID: uuid.New(), MerchantID: "mch_x_shop", Gateway: "g", Currency: "USD", Amount: 100, GatewayFee: 101}); err == nil {
		t.Fatal("a fee larger than the payment must be rejected")
	}
}

func TestValidateRejectsBadJournals(t *testing.T) {
	t.Parallel()
	base := func() ledger.Journal {
		return ledger.Journal{ID: uuid.New(), Kind: ledger.KindCapture, PaymentID: uuid.New(), Currency: "USD",
			Lines: []ledger.Line{
				{Account: ledger.GatewayClearing("g"), Direction: ledger.Debit, Amount: 100},
				{Account: ledger.MerchantPayable("mch_a_b"), Direction: ledger.Credit, Amount: 100},
			}}
	}
	cases := map[string]func(*ledger.Journal){
		"unbalanced":        func(j *ledger.Journal) { j.Lines[1].Amount = 99 },
		"single line":       func(j *ledger.Journal) { j.Lines = j.Lines[:1] },
		"zero amount":       func(j *ledger.Journal) { j.Lines[0].Amount, j.Lines[1].Amount = 0, 0 },
		"negative amount":   func(j *ledger.Journal) { j.Lines[0].Amount, j.Lines[1].Amount = -5, -5 },
		"bad account code":  func(j *ledger.Journal) { j.Lines[0].Account.Code = "Bad Code" },
		"bad currency":      func(j *ledger.Journal) { j.Currency = "usd" },
		"bad direction":     func(j *ledger.Journal) { j.Lines[0].Direction = "SIDEWAYS" },
		"refund without id": func(j *ledger.Journal) { j.Kind = ledger.KindRefund },
		"type conflict": func(j *ledger.Journal) {
			j.Lines[1].Account = ledger.AccountRef{Code: j.Lines[0].Account.Code, Type: ledger.Liability}
		},
	}
	for name, mutate := range cases {
		j := base()
		mutate(&j)
		if err := j.Validate(); err == nil {
			t.Errorf("%s: journal accepted", name)
		}
	}
	j := base()
	j.Lines[1].Amount = 50
	if err := j.Validate(); !errors.Is(err, ledger.ErrUnbalanced) {
		t.Errorf("unbalanced journal should wrap ErrUnbalanced, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// PostgreSQL
// ---------------------------------------------------------------------------

// insertCapturedPayment inserts a SUCCESS payment row so journals can
// reference it.
func insertCapturedPayment(t testing.TB, pool *pgxpool.Pool, currency string, amount int64) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	_, err := pool.Exec(context.Background(), `
		INSERT INTO payments (id, merchant_id, customer_id, amount, currency, method_type, payment_token,
		                      status, gateway, gateway_reference, processed_at, gateway_fee, platform_fee)
		VALUES ($1, 'mch_acme_store', 'cus_1', $2, $3, 'CARD', 'tok_visa_success',
		        'SUCCESS', 'gateway_a', 'ref', now(), 0, 0)`, id, amount, currency)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func post(t testing.TB, pool *pgxpool.Pool, j ledger.Journal) error {
	t.Helper()
	return database.WithTx(context.Background(), pool, func(tx pgx.Tx) error {
		return ledger.Post(context.Background(), tx, j)
	})
}

func capture(t testing.TB, paymentID uuid.UUID, currency string, amount, gwFee, platformFee int64) ledger.Journal {
	t.Helper()
	j, err := ledger.CaptureJournal(ledger.Capture{
		PaymentID: paymentID, MerchantID: "mch_acme_store", Gateway: "gateway_a",
		Currency: currency, Amount: amount, GatewayFee: gwFee, PlatformFee: platformFee,
	})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func accountsByCode(t *testing.T, s *ledger.Store, currency string) map[string]ledger.Account {
	t.Helper()
	accs, err := s.Accounts(context.Background(), currency)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]ledger.Account{}
	for _, a := range accs {
		out[a.Code] = a
	}
	return out
}

func mustReconcile(t *testing.T, s *ledger.Store) ledger.Report {
	t.Helper()
	rep, err := s.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func failedChecks(rep ledger.Report) []string {
	var out []string
	for _, c := range rep.Checks {
		if !c.OK {
			out = append(out, c.Name)
		}
	}
	return out
}

func TestPostUpdatesBalancesAndReconciles(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	store := ledger.NewStore(pool)

	pid := insertCapturedPayment(t, pool, "USD", 10_000)
	if err := post(t, pool, capture(t, pid, "USD", 10_000, 210, 320)); err != nil {
		t.Fatal(err)
	}

	accs := accountsByCode(t, store, "USD")
	for code, want := range map[string]int64{
		"gateway_clearing:gateway_a":      9_790, // asset, debit-normal
		"gateway_fees:gateway_a":          210,
		"merchant_payable:mch_acme_store": 9_680, // liability, shown credit-normal
		"platform_revenue":                320,
	} {
		if got := accs[code].Balance; got != want {
			t.Errorf("%s balance = %d, want %d", code, got, want)
		}
	}

	// The fees in this test don't match the payment row's fee columns, but
	// reconciliation checks booking totals, which do match.
	if rep := mustReconcile(t, store); !rep.OK {
		t.Fatalf("reconciliation failed: %v", failedChecks(rep))
	}
}

func TestPostingIsIdempotentPerPayment(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	pid := insertCapturedPayment(t, pool, "USD", 1_000)

	if err := post(t, pool, capture(t, pid, "USD", 1_000, 0, 0)); err != nil {
		t.Fatal(err)
	}
	// A second capture journal for the same payment is refused, and the
	// refusal leaves the transaction usable (no aborted-transaction error).
	err := database.WithTx(context.Background(), pool, func(tx pgx.Tx) error {
		if err := ledger.Post(context.Background(), tx, capture(t, pid, "USD", 1_000, 0, 0)); !errors.Is(err, ledger.ErrAlreadyPosted) {
			t.Errorf("second post: %v, want ErrAlreadyPosted", err)
		}
		_, err := tx.Exec(context.Background(), `SELECT 1`)
		return err
	})
	if err != nil {
		t.Fatalf("transaction unusable after duplicate post: %v", err)
	}
}

// The database itself refuses to commit an unbalanced journal, even when the
// application is bypassed entirely.
func TestDatabaseRejectsUnbalancedJournals(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	ctx := context.Background()
	pid := insertCapturedPayment(t, pool, "USD", 100)

	// Create accounts through a legitimate posting first.
	if err := post(t, pool, capture(t, pid, "USD", 100, 0, 0)); err != nil {
		t.Fatal(err)
	}
	var clearing, payable int64
	_ = pool.QueryRow(ctx, `SELECT id FROM ledger_accounts WHERE code = 'gateway_clearing:gateway_a'`).Scan(&clearing)
	_ = pool.QueryRow(ctx, `SELECT id FROM ledger_accounts WHERE code = 'merchant_payable:mch_acme_store'`).Scan(&payable)

	pid2 := insertCapturedPayment(t, pool, "USD", 100)
	cases := map[string]func(tx pgx.Tx, j uuid.UUID) error{
		"debits != credits": func(tx pgx.Tx, j uuid.UUID) error {
			_, err := tx.Exec(ctx, `INSERT INTO ledger_entries (journal_id, account_id, direction, amount, currency)
				VALUES ($1, $2, 'DEBIT', 100, 'USD'), ($1, $3, 'CREDIT', 99, 'USD')`, j, clearing, payable)
			return err
		},
		"single entry": func(tx pgx.Tx, j uuid.UUID) error {
			_, err := tx.Exec(ctx, `INSERT INTO ledger_entries (journal_id, account_id, direction, amount, currency)
				VALUES ($1, $2, 'DEBIT', 100, 'USD')`, j, clearing)
			return err
		},
		"no entries at all": func(pgx.Tx, uuid.UUID) error { return nil },
	}
	for name, insertEntries := range cases {
		err := database.WithTx(ctx, pool, func(tx pgx.Tx) error {
			j := uuid.New()
			if _, err := tx.Exec(ctx, `INSERT INTO ledger_journals (id, kind, payment_id, currency) VALUES ($1, 'PAYMENT_CAPTURE', $2, 'USD')`, j, pid2); err != nil {
				return err
			}
			return insertEntries(tx, j)
		})
		if err == nil || !strings.Contains(err.Error(), "unbalanced") {
			t.Errorf("%s: commit succeeded or failed for the wrong reason: %v", name, err)
		}
	}
}

func TestEntriesAreImmutableAndSingleCurrency(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	ctx := context.Background()
	pid := insertCapturedPayment(t, pool, "USD", 100)
	if err := post(t, pool, capture(t, pid, "USD", 100, 0, 0)); err != nil {
		t.Fatal(err)
	}

	for _, stmt := range []string{
		`UPDATE ledger_entries SET amount = amount + 1`,
		`DELETE FROM ledger_entries`,
		`UPDATE ledger_journals SET description = 'edited'`,
		`DELETE FROM ledger_journals`,
		`TRUNCATE ledger_entries CASCADE`,
	} {
		if _, err := pool.Exec(ctx, stmt); err == nil {
			t.Errorf("%q succeeded; the ledger must be append-only", stmt)
		}
	}

	// A EUR entry cannot be attached to a USD journal or account.
	var journal uuid.UUID
	var account int64
	_ = pool.QueryRow(ctx, `SELECT id FROM ledger_journals LIMIT 1`).Scan(&journal)
	_ = pool.QueryRow(ctx, `SELECT id FROM ledger_accounts LIMIT 1`).Scan(&account)
	_, err := pool.Exec(ctx, `INSERT INTO ledger_entries (journal_id, account_id, direction, amount, currency) VALUES ($1, $2, 'DEBIT', 1, 'EUR')`, journal, account)
	if !database.IsPgError(err, database.CodeForeignKeyViolation, "") {
		t.Fatalf("cross-currency entry: %v, want a foreign key violation", err)
	}
}

// Fifty captures posted concurrently into the same four accounts: no lost
// balance updates, no deadlocks, and the books still reconcile.
func TestConcurrentPostingsKeepBalancesExact(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	store := ledger.NewStore(pool)

	const n = 50
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = insertCapturedPayment(t, pool, "USD", 1_000)
	}

	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := post(t, pool, capture(t, id, "USD", 1_000, 25, 59)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	accs := accountsByCode(t, store, "USD")
	if got := accs["platform_revenue"].Balance; got != n*59 {
		t.Errorf("platform_revenue = %d, want %d (lost updates?)", got, n*59)
	}
	if got := accs["merchant_payable:mch_acme_store"].Balance; got != n*(1_000-59) {
		t.Errorf("merchant_payable = %d, want %d", got, n*(1_000-59))
	}
	if rep := mustReconcile(t, store); !rep.OK {
		t.Fatalf("reconciliation failed: %v", failedChecks(rep))
	}
}

// Reconciliation must catch tampering that bypassed the application.
func TestReconcileDetectsInconsistencies(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	store := ledger.NewStore(pool)
	ctx := context.Background()

	pid := insertCapturedPayment(t, pool, "USD", 500)
	if err := post(t, pool, capture(t, pid, "USD", 500, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if rep := mustReconcile(t, store); !rep.OK {
		t.Fatalf("clean books failed reconciliation: %v", failedChecks(rep))
	}

	// 1. Someone writes entries directly with the database's own guards
	//    switched off (replica mode skips triggers and foreign keys): an
	//    unbalanced extra entry, and an entry in the wrong currency.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SET LOCAL session_replication_role = replica`,
		`INSERT INTO ledger_entries (journal_id, account_id, direction, amount, currency)
		 SELECT journal_id, account_id, 'DEBIT', 7, currency FROM ledger_entries LIMIT 1`,
		`INSERT INTO ledger_entries (journal_id, account_id, direction, amount, currency)
		 SELECT journal_id, account_id, 'DEBIT', 3, 'EUR' FROM ledger_entries LIMIT 1`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("tampering setup (%s): %v", strings.Fields(q)[0], err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// 2. A captured payment exists with no journal.
	insertCapturedPayment(t, pool, "USD", 900)

	rep := mustReconcile(t, store)
	got := strings.Join(failedChecks(rep), ",")
	for _, want := range []string{"journals_balanced", "entry_currencies_consistent", "trial_balance_zero", "captured_payments_booked"} {
		if !strings.Contains(got, want) {
			t.Errorf("reconciliation missed %s (failed: %s)", want, got)
		}
	}
	if rep.OK {
		t.Fatal("report claims OK despite violations")
	}
}

func TestEntriesPagination(t *testing.T) {
	t.Parallel()
	pool := testdb.New(t)
	store := ledger.NewStore(pool)

	for range 5 {
		pid := insertCapturedPayment(t, pool, "USD", 1_000)
		if err := post(t, pool, capture(t, pid, "USD", 1_000, 10, 20)); err != nil {
			t.Fatal(err)
		}
	}
	// 5 journals x 4 lines = 20 entries; walk them 6 at a time.
	seen := map[int64]bool{}
	var before int64
	for {
		page, err := store.Entries(context.Background(), ledger.EntryFilter{Limit: 6, BeforeID: before})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range page.Entries {
			if seen[e.ID] {
				t.Fatalf("entry %d returned twice", e.ID)
			}
			seen[e.ID] = true
		}
		if !page.HasMore {
			break
		}
		before = page.NextID
	}
	if len(seen) != 20 {
		t.Fatalf("saw %d entries, want 20", len(seen))
	}

	rev, _ := store.Entries(context.Background(), ledger.EntryFilter{Limit: 100, AccountCode: "platform_revenue"})
	if len(rev.Entries) != 5 {
		t.Fatalf("platform_revenue entries = %d, want 5", len(rev.Entries))
	}
}

func BenchmarkPostCapture(b *testing.B) {
	pool := testdb.New(b)
	ids := make([]uuid.UUID, b.N)
	for i := range ids {
		ids[i] = insertCapturedPayment(b, pool, "USD", 1_000)
	}
	b.ResetTimer()
	for i := range b.N {
		if err := post(b, pool, capture(b, ids[i], "USD", 1_000, 25, 59)); err != nil {
			b.Fatal(err)
		}
	}
}
