package fraud

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
	"github.com/akshatdalakoti-stack/switchyard/internal/paymethod"
)

// memAssessments is an in-memory AssessmentStore whose features can be
// changed between calls, to prove decisions are not recomputed.
type memAssessments struct {
	mu           sync.Mutex
	features     Features
	saved        map[uuid.UUID]Assessment
	featureCalls int
}

func (m *memAssessments) Features(context.Context, Input) (Features, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.featureCalls++
	return m.features, nil
}

func (m *memAssessments) Save(_ context.Context, a Assessment) (Assessment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.saved[a.PaymentID]; ok {
		return existing, nil
	}
	m.saved[a.PaymentID] = a
	return a, nil
}

func (m *memAssessments) Get(_ context.Context, id uuid.UUID) (Assessment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.saved[id]
	if !ok {
		return Assessment{}, ErrNotFound
	}
	return a, nil
}

func testPayment() payment.Payment {
	return payment.Payment{
		ID: uuid.New(), CustomerID: "cus_1", MerchantID: "mch_acme_store",
		Amount: 1_00, Currency: "USD", Method: payment.Method{Type: paymethod.TypeCard, Token: "tok_visa_success"},
	}
}

func TestScreenerBlocksCardTesting(t *testing.T) {
	t.Parallel()
	store := &memAssessments{saved: map[uuid.UUID]Assessment{}, features: Features{
		OtherLastMinute: 4, DeclinesLastHour: 3, DistinctTokens24h: 4,
	}}
	v, err := NewScreener(store, NewEngine(DefaultConfig())).Screen(context.Background(), testPayment())
	if err != nil || !v.Block || v.Level != "HIGH" || v.Summary == "" {
		t.Fatalf("verdict %+v err %v; want a HIGH block with an explanation", v, err)
	}
}

// Once assessed, a payment keeps its verdict even if the customer's history
// changes afterwards (a resumed payment must not be re-scored).
func TestScreeningIsDecidedOnce(t *testing.T) {
	t.Parallel()
	store := &memAssessments{saved: map[uuid.UUID]Assessment{}, features: Features{OtherLastMinute: 9, DeclinesLastHour: 9}}
	s := NewScreener(store, NewEngine(DefaultConfig()))
	p := testPayment()

	first, _ := s.Screen(context.Background(), p)
	store.mu.Lock()
	store.features = Features{} // history now looks clean
	store.mu.Unlock()
	second, _ := s.Screen(context.Background(), p)

	if !first.Block || second != first {
		t.Fatalf("verdict changed on re-screening: %+v then %+v", first, second)
	}
	if store.featureCalls != 1 {
		t.Fatalf("features computed %d times, want once", store.featureCalls)
	}
}
