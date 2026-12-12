package ledger

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Check is one reconciliation rule and its outcome.
type Check struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	OK          bool   `json:"ok"`
	Violations  int    `json:"violations"`
	// Samples lists up to maxSamples offending records.
	Samples []string `json:"samples,omitempty"`
}

// Report is the result of a reconciliation run.
type Report struct {
	OK         bool      `json:"ok"`
	CheckedAt  time.Time `json:"checked_at"`
	DurationMS float64   `json:"duration_ms"`
	Journals   int64     `json:"journals"`
	Entries    int64     `json:"entries"`
	Accounts   int64     `json:"accounts"`
	Checks     []Check   `json:"checks"`
}

const maxSamples = 10

// rule is a query that returns one human-readable line per violation.
type rule struct {
	name, description, query string
}

// rules are independent consistency checks between the ledger and the
// business tables. The database constraints make most of them impossible to
// violate through normal operation; reconciliation exists to *prove* that,
// and to catch anything that bypassed the application (manual SQL, a bad
// migration, a restored backup).
var rules = []rule{
	{
		"journals_balanced",
		"Every journal's debits equal its credits and it has at least two entries.",
		`SELECT j.id::text || ' debits=' || COALESCE(SUM(e.amount) FILTER (WHERE e.direction = 'DEBIT'), 0)
		        || ' credits=' || COALESCE(SUM(e.amount) FILTER (WHERE e.direction = 'CREDIT'), 0)
		 FROM ledger_journals j LEFT JOIN ledger_entries e ON e.journal_id = j.id
		 GROUP BY j.id
		 HAVING count(e.id) < 2
		     OR COALESCE(SUM(e.amount) FILTER (WHERE e.direction = 'DEBIT'), 0)
		     <> COALESCE(SUM(e.amount) FILTER (WHERE e.direction = 'CREDIT'), 0)`,
	},
	{
		"entry_currencies_consistent",
		"Every entry is in the currency of both its journal and its account.",
		`SELECT e.id::text || ' entry=' || e.currency || ' journal=' || j.currency || ' account=' || a.currency
		 FROM ledger_entries e
		 JOIN ledger_journals j ON j.id = e.journal_id
		 JOIN ledger_accounts a ON a.id = e.account_id
		 WHERE e.currency <> j.currency OR e.currency <> a.currency`,
	},
	{
		"trial_balance_zero",
		"Per currency, the sum of all account balances is zero (assets + expenses = liabilities + revenue).",
		`SELECT currency || ' sum=' || SUM(CASE WHEN direction = 'DEBIT' THEN amount ELSE -amount END)
		 FROM ledger_entries GROUP BY currency
		 HAVING SUM(CASE WHEN direction = 'DEBIT' THEN amount ELSE -amount END) <> 0`,
	},
	{
		"captured_payments_booked",
		"Every captured payment (SUCCESS, PARTIALLY_REFUNDED, REFUNDED) has exactly one capture journal for its full amount.",
		`SELECT p.id::text || ' status=' || p.status || ' amount=' || p.amount || ' booked=' || COALESCE(b.total, 0) || ' journals=' || COALESCE(b.n, 0)
		 FROM payments p
		 LEFT JOIN (SELECT j.payment_id, count(DISTINCT j.id) AS n,
		                   SUM(e.amount) FILTER (WHERE e.direction = 'DEBIT') AS total
		            FROM ledger_journals j JOIN ledger_entries e ON e.journal_id = j.id
		            WHERE j.kind = 'PAYMENT_CAPTURE' GROUP BY j.payment_id) b ON b.payment_id = p.id
		 WHERE p.status IN ('SUCCESS', 'PARTIALLY_REFUNDED', 'REFUNDED')
		   AND (b.n IS DISTINCT FROM 1 OR b.total IS DISTINCT FROM p.amount)`,
	},
	{
		"uncaptured_payments_not_booked",
		"No capture journal exists for a payment that was never captured.",
		`SELECT p.id::text || ' status=' || p.status
		 FROM ledger_journals j JOIN payments p ON p.id = j.payment_id
		 WHERE j.kind = 'PAYMENT_CAPTURE' AND p.status NOT IN ('SUCCESS', 'PARTIALLY_REFUNDED', 'REFUNDED')`,
	},
	{
		"refunded_amounts_match",
		"Each payment's refunded_amount equals the sum of its succeeded refunds.",
		`SELECT p.id::text || ' refunded_amount=' || p.refunded_amount || ' succeeded_refunds=' || COALESCE(r.total, 0)
		 FROM payments p
		 LEFT JOIN (SELECT payment_id, SUM(amount) AS total FROM refunds WHERE status = 'SUCCEEDED' GROUP BY payment_id) r
		   ON r.payment_id = p.id
		 WHERE p.refunded_amount <> COALESCE(r.total, 0)`,
	},
	{
		"refunds_booked",
		"Every succeeded refund has exactly one refund journal for its amount, and no other refund is booked.",
		`SELECT r.id::text || ' status=' || r.status || ' amount=' || r.amount || ' booked=' || COALESCE(b.total, 0)
		 FROM refunds r
		 LEFT JOIN (SELECT j.refund_id, SUM(e.amount) FILTER (WHERE e.direction = 'DEBIT') AS total
		            FROM ledger_journals j JOIN ledger_entries e ON e.journal_id = j.id
		            WHERE j.kind = 'REFUND' GROUP BY j.refund_id) b ON b.refund_id = r.id
		 WHERE (r.status = 'SUCCEEDED' AND b.total IS DISTINCT FROM r.amount)
		    OR (r.status <> 'SUCCEEDED' AND b.total IS NOT NULL)`,
	},
}

// Reconcile runs every rule inside one REPEATABLE READ, read-only
// transaction, so all checks see the same snapshot even while payments keep
// flowing. Without that, a payment captured between two checks could be
// reported as an inconsistency that never existed.
func (s *Store) Reconcile(ctx context.Context) (Report, error) {
	start := time.Now()
	rep := Report{OK: true, CheckedAt: start.UTC()}

	tx, err := s.db.BeginTx(ctx, pgxTxOptions)
	if err != nil {
		return Report{}, fmt.Errorf("reconcile: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM ledger_journals),
		(SELECT count(*) FROM ledger_entries),
		(SELECT count(*) FROM ledger_accounts)`).Scan(&rep.Journals, &rep.Entries, &rep.Accounts); err != nil {
		return Report{}, fmt.Errorf("reconcile: counts: %w", err)
	}

	for _, r := range rules {
		c := Check{Name: r.name, Description: r.description, OK: true}
		rows, err := tx.Query(ctx, r.query)
		if err != nil {
			return Report{}, fmt.Errorf("reconcile %s: %w", r.name, err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				rows.Close()
				return Report{}, fmt.Errorf("reconcile %s: %w", r.name, err)
			}
			c.Violations++
			if len(c.Samples) < maxSamples {
				c.Samples = append(c.Samples, line)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Report{}, fmt.Errorf("reconcile %s: %w", r.name, err)
		}
		if c.Violations > 0 {
			c.OK, rep.OK = false, false
		}
		rep.Checks = append(rep.Checks, c)
	}

	rep.DurationMS = float64(time.Since(start).Microseconds()) / 1000
	return rep, nil
}

var pgxTxOptions = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
