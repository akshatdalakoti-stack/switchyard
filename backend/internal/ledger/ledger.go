// Package ledger is GoPayCore's double-entry accounting ledger.
//
// Every movement of money is a Journal: a set of entries (lines) that debit
// some accounts and credit others by exactly the same total. Balances are
// never edited directly; they are the sum of the entries posted to an
// account. A journal is immutable once posted, and mistakes or reversals are
// recorded as new journals, as in real bookkeeping.
//
// Chart of accounts (one account per code per currency):
//
//	gateway_clearing:<gateway>   ASSET      money the gateway will settle to us
//	gateway_fees:<gateway>       EXPENSE    processing fees the gateway kept
//	merchant_payable:<merchant>  LIABILITY  money we owe the merchant
//	platform_revenue             REVENUE    the platform's pricing fees
//
// Sign convention: internally every account stores net = debits − credits.
// "Normal" balances shown to people are positive in the account's natural
// direction (debit-normal for assets and expenses, credit-normal for
// liabilities, revenue and equity). Across all accounts of one currency the
// nets sum to zero; that is the accounting equation, and reconciliation
// checks it.
package ledger

import (
	"errors"
	"fmt"
	"math"
	"regexp"

	"github.com/google/uuid"
)

// AccountType is the accounting class of an account.
type AccountType string

const (
	Asset     AccountType = "ASSET"
	Liability AccountType = "LIABILITY"
	Revenue   AccountType = "REVENUE"
	Expense   AccountType = "EXPENSE"
	Equity    AccountType = "EQUITY"
)

// DebitNormal reports whether the account's balance naturally increases with
// debits.
func (t AccountType) DebitNormal() bool { return t == Asset || t == Expense }

// NormalBalance converts a net (debits − credits) figure to the account's
// natural sign.
func (t AccountType) NormalBalance(net int64) int64 {
	if t.DebitNormal() {
		return net
	}
	return -net
}

// Direction is the side of an entry.
type Direction string

const (
	Debit  Direction = "DEBIT"
	Credit Direction = "CREDIT"
)

// JournalKind says what business event a journal records.
type JournalKind string

const (
	KindCapture JournalKind = "PAYMENT_CAPTURE"
	KindRefund  JournalKind = "REFUND"
)

// AccountRef identifies an account by code; the currency comes from the
// journal.
type AccountRef struct {
	Code string
	Type AccountType
}

// Line is one entry of a journal before it is posted.
type Line struct {
	Account   AccountRef
	Direction Direction
	Amount    int64
}

// Journal is a balanced set of lines in a single currency.
type Journal struct {
	ID          uuid.UUID
	Kind        JournalKind
	PaymentID   uuid.UUID
	RefundID    *uuid.UUID
	Currency    string
	Description string
	Lines       []Line
}

var (
	codePattern     = regexp.MustCompile(`^[a-z_]+(:[a-z0-9_]+)?$`)
	currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
)

// ErrUnbalanced is returned by Validate for a journal whose debits and
// credits differ.
var ErrUnbalanced = errors.New("ledger: journal is unbalanced")

// Validate checks the journal before it reaches the database (which checks
// balance again at commit).
func (j Journal) Validate() error {
	if j.ID == uuid.Nil || j.PaymentID == uuid.Nil {
		return errors.New("ledger: journal and payment IDs are required")
	}
	if j.Kind != KindCapture && j.Kind != KindRefund {
		return fmt.Errorf("ledger: unknown journal kind %q", j.Kind)
	}
	if (j.Kind == KindRefund) != (j.RefundID != nil) {
		return errors.New("ledger: refund journals, and only they, reference a refund")
	}
	if !currencyPattern.MatchString(j.Currency) {
		return fmt.Errorf("ledger: invalid currency %q", j.Currency)
	}
	if len(j.Lines) < 2 {
		return errors.New("ledger: a journal needs at least two entries")
	}

	types := map[string]AccountType{}
	var debits, credits int64
	for _, l := range j.Lines {
		if !codePattern.MatchString(l.Account.Code) {
			return fmt.Errorf("ledger: invalid account code %q", l.Account.Code)
		}
		if prev, ok := types[l.Account.Code]; ok && prev != l.Account.Type {
			return fmt.Errorf("ledger: account %s used with types %s and %s", l.Account.Code, prev, l.Account.Type)
		}
		types[l.Account.Code] = l.Account.Type
		if l.Amount <= 0 {
			return fmt.Errorf("ledger: entry amounts must be positive (got %d on %s)", l.Amount, l.Account.Code)
		}
		switch l.Direction {
		case Debit:
			if debits > math.MaxInt64-l.Amount {
				return errors.New("ledger: debit total overflows")
			}
			debits += l.Amount
		case Credit:
			if credits > math.MaxInt64-l.Amount {
				return errors.New("ledger: credit total overflows")
			}
			credits += l.Amount
		default:
			return fmt.Errorf("ledger: invalid direction %q", l.Direction)
		}
	}
	if debits != credits {
		return fmt.Errorf("%w: debits=%d credits=%d", ErrUnbalanced, debits, credits)
	}
	return nil
}

// Total returns the journal's debit total (equal to its credit total when
// valid).
func (j Journal) Total() int64 {
	var t int64
	for _, l := range j.Lines {
		if l.Direction == Debit {
			t += l.Amount
		}
	}
	return t
}

// Chart of accounts.

func GatewayClearing(gateway string) AccountRef {
	return AccountRef{Code: "gateway_clearing:" + gateway, Type: Asset}
}

func GatewayFees(gateway string) AccountRef {
	return AccountRef{Code: "gateway_fees:" + gateway, Type: Expense}
}

func MerchantPayable(merchantID string) AccountRef {
	return AccountRef{Code: "merchant_payable:" + merchantID, Type: Liability}
}

func PlatformRevenue() AccountRef {
	return AccountRef{Code: "platform_revenue", Type: Revenue}
}

// Capture describes a captured payment to be booked.
type Capture struct {
	PaymentID   uuid.UUID
	MerchantID  string
	Gateway     string
	Currency    string
	Amount      int64
	GatewayFee  int64
	PlatformFee int64
}

// CaptureJournal books a captured payment of amount A with gateway fee G and
// platform fee P:
//
//	DR gateway_clearing:<gw>     A − G   the gateway settles the net to us
//	DR gateway_fees:<gw>         G       what the gateway kept
//	CR merchant_payable:<mch>    A − P   what we owe the merchant
//	CR platform_revenue          P       our pricing fee
//
// Both sides total A. Zero-amount lines are omitted (an entry must move
// money), so a fee-free payment is a plain two-line journal.
func CaptureJournal(c Capture) (Journal, error) {
	if c.GatewayFee < 0 || c.PlatformFee < 0 || c.GatewayFee > c.Amount || c.PlatformFee > c.Amount {
		return Journal{}, fmt.Errorf("ledger: fees must be within [0, amount] (amount=%d gateway=%d platform=%d)", c.Amount, c.GatewayFee, c.PlatformFee)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Journal{}, err
	}
	j := Journal{
		ID:          id,
		Kind:        KindCapture,
		PaymentID:   c.PaymentID,
		Currency:    c.Currency,
		Description: fmt.Sprintf("capture via %s", c.Gateway),
	}
	j.add(GatewayClearing(c.Gateway), Debit, c.Amount-c.GatewayFee)
	j.add(GatewayFees(c.Gateway), Debit, c.GatewayFee)
	j.add(MerchantPayable(c.MerchantID), Credit, c.Amount-c.PlatformFee)
	j.add(PlatformRevenue(), Credit, c.PlatformFee)
	return j, j.Validate()
}

// RefundPosting describes a successful refund to be booked.
type RefundPosting struct {
	RefundID   uuid.UUID
	PaymentID  uuid.UUID
	MerchantID string
	Gateway    string
	Currency   string
	Amount     int64
}

// RefundJournal books a refund of R. The merchant's payable balance funds it
// and the gateway returns it to the customer from what it owes us:
//
//	DR merchant_payable:<mch>    R
//	CR gateway_clearing:<gw>     R
//
// Fees are not returned (the common industry policy), so a fully refunded
// payment leaves the merchant owing the platform fee.
func RefundJournal(r RefundPosting) (Journal, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return Journal{}, err
	}
	refundID := r.RefundID
	j := Journal{
		ID:          id,
		Kind:        KindRefund,
		PaymentID:   r.PaymentID,
		RefundID:    &refundID,
		Currency:    r.Currency,
		Description: fmt.Sprintf("refund via %s", r.Gateway),
	}
	j.add(MerchantPayable(r.MerchantID), Debit, r.Amount)
	j.add(GatewayClearing(r.Gateway), Credit, r.Amount)
	return j, j.Validate()
}

func (j *Journal) add(a AccountRef, d Direction, amount int64) {
	if amount != 0 {
		j.Lines = append(j.Lines, Line{Account: a, Direction: d, Amount: amount})
	}
}
