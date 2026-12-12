package ledger

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrAlreadyPosted is returned when the payment's capture (or the refund) has
// already been booked. Posting is idempotent at the database level.
var ErrAlreadyPosted = errors.New("ledger: journal already posted")

// Post writes j inside the caller's transaction tx.
//
// Posting must share a transaction with the business state change it records
// (a payment becoming SUCCESS, a refund succeeding): either both commit or
// neither does, so the ledger can never disagree with payment states.
//
// Steps: resolve (creating if needed) every account; insert the journal (at
// most one per capture/refund, enforced by partial unique indexes); insert
// the entries. The database checks at commit that the journal balances.
//
// Posting runs inside the payment's SUCCESS transaction, so it is on the hot
// path of every capture. It uses three statements regardless of how many
// lines the journal has (set-based SQL with arrays), because round trips,
// not query execution, dominate its latency.
//
// It deliberately takes no lock on the accounts. Until Phase 10 it also
// updated a cached balance on each account row, which serialised every
// capture in a currency on the platform_revenue row until commit; a load
// test at ~75 captures/s showed that queue exceeding the 5 s finalize
// timeout. Balances are now summed from the entries when read (Accounts),
// so concurrent captures share no row they must wait for.
func Post(ctx context.Context, tx pgx.Tx, j Journal) error {
	if err := j.Validate(); err != nil {
		return err
	}

	accountIDs, err := resolveAccounts(ctx, tx, j)
	if err != nil {
		return err
	}

	// Insert the journal. ON CONFLICT DO NOTHING (instead of catching a
	// unique violation) keeps the caller's transaction usable.
	conflict := `ON CONFLICT (payment_id) WHERE kind = 'PAYMENT_CAPTURE' DO NOTHING`
	if j.Kind == KindRefund {
		conflict = `ON CONFLICT (refund_id) WHERE kind = 'REFUND' DO NOTHING`
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO ledger_journals (id, kind, payment_id, refund_id, currency, description)
		VALUES ($1, $2, $3, $4, $5, $6) `+conflict,
		j.ID, string(j.Kind), j.PaymentID, j.RefundID, j.Currency, j.Description)
	if err != nil {
		return fmt.Errorf("ledger: insert journal: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrAlreadyPosted
	}

	// Insert all entries in one statement.
	var (
		accIDs  = make([]int64, len(j.Lines))
		dirs    = make([]string, len(j.Lines))
		amounts = make([]int64, len(j.Lines))
	)
	for i, l := range j.Lines {
		accIDs[i], dirs[i], amounts[i] = accountIDs[l.Account.Code], string(l.Direction), l.Amount
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_entries (journal_id, account_id, direction, amount, currency)
		SELECT $1, a, d, m, $5
		FROM unnest($2::bigint[], $3::text[], $4::bigint[]) AS t(a, d, m)`,
		j.ID, accIDs, dirs, amounts, j.Currency); err != nil {
		return fmt.Errorf("ledger: insert entries: %w", err)
	}

	return nil
}

// resolveAccounts returns the id of every account in j, creating missing
// ones, normally in a single statement.
//
// The statement's SELECT branch cannot see rows inserted by its own INSERT
// (same snapshot), which is why both branches are combined. If another
// transaction creates the same new account concurrently, our INSERT skips it
// (ON CONFLICT) and our snapshot predates it, so it is missing from the
// result; a second query, with a fresh snapshot, picks it up.
func resolveAccounts(ctx context.Context, tx pgx.Tx, j Journal) (map[string]int64, error) {
	want := map[string]AccountType{}
	var codes, types []string
	for _, l := range j.Lines {
		if _, ok := want[l.Account.Code]; !ok {
			want[l.Account.Code] = l.Account.Type
			codes = append(codes, l.Account.Code)
			types = append(types, string(l.Account.Type))
		}
	}

	got := map[string]int64{}
	collect := func(rows pgx.Rows) error {
		defer rows.Close()
		for rows.Next() {
			var (
				id        int64
				code, typ string
			)
			if err := rows.Scan(&id, &code, &typ); err != nil {
				return err
			}
			if AccountType(typ) != want[code] {
				return fmt.Errorf("ledger: account %s/%s exists as %s, not %s", code, j.Currency, typ, want[code])
			}
			got[code] = id
		}
		return rows.Err()
	}

	rows, err := tx.Query(ctx, `
		WITH input AS (
			SELECT * FROM unnest($1::text[], $2::text[]) AS t(code, type)
		), created AS (
			INSERT INTO ledger_accounts (code, type, currency)
			SELECT code, type, $3 FROM input
			ON CONFLICT (code, currency) DO NOTHING
			RETURNING id, code, type
		)
		SELECT id, code, type FROM created
		UNION ALL
		SELECT a.id, a.code, a.type FROM ledger_accounts a
		JOIN input i ON i.code = a.code
		WHERE a.currency = $3`, codes, types, j.Currency)
	if err != nil {
		return nil, fmt.Errorf("ledger: resolve accounts: %w", err)
	}
	if err := collect(rows); err != nil {
		return nil, fmt.Errorf("ledger: resolve accounts: %w", err)
	}

	if len(got) < len(want) {
		var missing []string
		for code := range want {
			if _, ok := got[code]; !ok {
				missing = append(missing, code)
			}
		}
		rows, err := tx.Query(ctx, `SELECT id, code, type FROM ledger_accounts WHERE currency = $1 AND code = ANY($2)`, j.Currency, missing)
		if err != nil {
			return nil, fmt.Errorf("ledger: resolve accounts: %w", err)
		}
		if err := collect(rows); err != nil {
			return nil, fmt.Errorf("ledger: resolve accounts: %w", err)
		}
		if len(got) < len(want) {
			return nil, fmt.Errorf("ledger: could not resolve accounts %v", missing)
		}
	}
	return got, nil
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

// Store serves ledger queries.
type Store struct{ db *pgxpool.Pool }

// NewStore returns a ledger read store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{db: pool} }

// Account is an account with its balances.
type Account struct {
	Code     string      `json:"code"`
	Type     AccountType `json:"type"`
	Currency string      `json:"currency"`
	// Balance is in the account's normal direction (see package doc).
	Balance int64 `json:"balance"`
	// Net is debits − credits.
	Net       int64     `json:"net"`
	CreatedAt time.Time `json:"created_at"`
}

// Accounts lists accounts, optionally for one currency, ordered by code.
func (s *Store) Accounts(ctx context.Context, currency string) ([]Account, error) {
	// Each balance is summed from the account's entries (an index-only scan
	// on ledger_entries_balance_idx), so it can never drift from them.
	rows, err := s.db.Query(ctx, `
		SELECT a.code, a.type, a.currency, COALESCE(b.net, 0), a.created_at
		FROM ledger_accounts a
		LEFT JOIN LATERAL (
			SELECT SUM(CASE WHEN e.direction = 'DEBIT' THEN e.amount ELSE -e.amount END) AS net
			FROM ledger_entries e WHERE e.account_id = a.id
		) b ON true
		WHERE ($1 = '' OR a.currency = $1)
		ORDER BY a.currency, a.code`, currency)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var (
			a   Account
			typ string
		)
		if err := rows.Scan(&a.Code, &typ, &a.Currency, &a.Net, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.Type = AccountType(typ)
		a.Balance = a.Type.NormalBalance(a.Net)
		a.CreatedAt = a.CreatedAt.UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

// Entry is a posted ledger entry with its journal and account context.
type Entry struct {
	ID          int64       `json:"id"`
	JournalID   uuid.UUID   `json:"journal_id"`
	JournalKind JournalKind `json:"journal_kind"`
	PaymentID   uuid.UUID   `json:"payment_id"`
	RefundID    *uuid.UUID  `json:"refund_id,omitempty"`
	AccountCode string      `json:"account_code"`
	AccountType AccountType `json:"account_type"`
	Direction   Direction   `json:"direction"`
	Amount      int64       `json:"amount"`
	Currency    string      `json:"currency"`
	CreatedAt   time.Time   `json:"created_at"`
}

// EntryFilter narrows an entry query. Zero values mean no filter.
type EntryFilter struct {
	AccountCode string
	PaymentID   uuid.UUID
	Kind        JournalKind
	Currency    string
	Limit       int
	// BeforeID is the keyset cursor: entries with a smaller id.
	BeforeID int64
}

// EntryPage is one page of entries, newest first.
type EntryPage struct {
	Entries []Entry
	NextID  int64 // 0 on the last page
	HasMore bool
}

// Entries lists entries newest first with keyset pagination on id.
func (s *Store) Entries(ctx context.Context, f EntryFilter) (EntryPage, error) {
	var (
		where []string
		args  []any
	)
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if f.AccountCode != "" {
		where = append(where, "a.code = "+arg(f.AccountCode))
	}
	if f.PaymentID != uuid.Nil {
		where = append(where, "j.payment_id = "+arg(f.PaymentID))
	}
	if f.Kind != "" {
		where = append(where, "j.kind = "+arg(string(f.Kind)))
	}
	if f.Currency != "" {
		where = append(where, "e.currency = "+arg(f.Currency))
	}
	if f.BeforeID > 0 {
		where = append(where, "e.id < "+arg(f.BeforeID))
	}

	q := `
		SELECT e.id, e.journal_id, j.kind, j.payment_id, j.refund_id, a.code, a.type,
		       e.direction, e.amount, e.currency, e.created_at
		FROM ledger_entries e
		JOIN ledger_journals j ON j.id = e.journal_id
		JOIN ledger_accounts a ON a.id = e.account_id`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY e.id DESC LIMIT " + arg(f.Limit+1)

	rows, err := s.db.Query(ctx, q, args...)
	if err != nil {
		return EntryPage{}, err
	}
	defer rows.Close()

	var out []Entry
	for rows.Next() {
		var (
			e                    Entry
			kind, typ, direction string
		)
		if err := rows.Scan(&e.ID, &e.JournalID, &kind, &e.PaymentID, &e.RefundID, &e.AccountCode, &typ,
			&direction, &e.Amount, &e.Currency, &e.CreatedAt); err != nil {
			return EntryPage{}, err
		}
		e.JournalKind, e.AccountType, e.Direction = JournalKind(kind), AccountType(typ), Direction(direction)
		e.CreatedAt = e.CreatedAt.UTC()
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return EntryPage{}, err
	}

	page := EntryPage{Entries: out}
	if len(out) > f.Limit {
		page.Entries = out[:f.Limit]
		page.HasMore = true
		page.NextID = page.Entries[f.Limit-1].ID
	}
	return page, nil
}
