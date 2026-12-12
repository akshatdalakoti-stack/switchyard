// Command seed generates demonstration traffic against a running GoPayCore
// API.
//
// It goes through the public HTTP API, not the database, so every sample
// payment passes through the same authentication, idempotency, validation,
// gateway processing and audit trail as real traffic (and, in later phases,
// fraud scoring and ledger posting). The mix of tokens yields a realistic
// spread of successes, declines and gateway failures across merchants,
// customers and currencies.
//
// It signs in with BOOTSTRAP_ADMIN_EMAIL / BOOTSTRAP_ADMIN_PASSWORD (from the
// environment or .env) unless -email/-password are given. A fraction of
// payments (-retry-rate) are deliberately re-sent with the same
// Idempotency-Key to demonstrate safe retries: each must replay the original
// payment, never create a new one.
//
//	go run ./cmd/seed -url http://localhost:8090 -n 200
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/joho/godotenv"

	"github.com/akshatdalakoti-stack/switchyard/internal/cliutil"
)

type method struct {
	Type  string `json:"type"`
	Token string `json:"token"`
}

type request struct {
	MerchantID    string            `json:"merchant_id"`
	CustomerID    string            `json:"customer_id"`
	Amount        int64             `json:"amount"`
	Currency      string            `json:"currency"`
	PaymentMethod method            `json:"payment_method"`
	Description   string            `json:"description"`
	Metadata      map[string]string `json:"metadata"`
}

// weighted token mix: mostly approvals, with a realistic tail of declines and
// technical failures.
var tokens = []struct {
	m      method
	weight int
}{
	{method{"CARD", "tok_visa_success"}, 30},
	{method{"CARD", "tok_mastercard_success"}, 20},
	{method{"CARD", "tok_amex_success"}, 6},
	{method{"UPI", "tok_upi_success"}, 14},
	{method{"WALLET", "tok_wallet_success"}, 8},
	{method{"BANK_TRANSFER", "tok_bank_success"}, 5},
	{method{"CARD", "tok_decline_insufficient_funds"}, 5},
	{method{"CARD", "tok_decline_card_declined"}, 4},
	{method{"CARD", "tok_decline_expired_card"}, 2},
	{method{"CARD", "tok_decline_do_not_honor"}, 1},
	{method{"UPI", "tok_upi_decline_limit"}, 2},
	{method{"CARD", "tok_error_processing"}, 2},
	{method{"CARD", "tok_error_gateway_timeout"}, 1},
}

var merchants = []struct {
	id       string
	currency []string
	minor    [2]int64 // amount range in minor units
	what     []string
}{
	{"mch_acme_store", []string{"USD", "USD", "EUR"}, [2]int64{499, 45_000}, []string{"Headphones", "Desk lamp", "Keyboard", "Backpack", "Coffee beans"}},
	{"mch_bluebird_travel", []string{"EUR", "GBP", "USD", "SGD"}, [2]int64{8_900, 420_000}, []string{"Flight booking", "Hotel stay", "Rail pass", "Travel insurance"}},
	{"mch_nimbus_cloud", []string{"USD", "INR", "JPY"}, [2]int64{1_000, 95_000}, []string{"Pro plan (monthly)", "Team plan (annual)", "Usage overage", "Support add-on"}},
}

func main() {
	var (
		baseURL     = flag.String("url", "http://localhost:8090", "API base URL")
		caCert      = flag.String("cacert", "", "PEM file of an extra CA to trust (e.g. Caddy's local CA)")
		n           = flag.Int("n", 150, "number of payments to create")
		concurrency = flag.Int("c", 8, "concurrent requests")
		seed        = flag.Uint64("seed", 42, "random seed (same seed, same request mix)")
		retryRate   = flag.Float64("retry-rate", 0.05, "fraction of payments re-sent with the same Idempotency-Key")
		scenarios   = flag.Bool("fraud-scenarios", true, "also run scripted fraud scenarios (card testing, velocity burst, large first purchase)")
		email       = flag.String("email", "", "sign-in email (default $BOOTSTRAP_ADMIN_EMAIL)")
		custBase    = flag.Int("customer-base", 1000, "first seeded customer number (customers are cus_<base>..cus_<base+399>)")
		password    = flag.String("password", "", "sign-in password (default $BOOTSTRAP_ADMIN_PASSWORD)")
	)
	flag.Parse()

	for _, path := range []string{".env", "../.env"} {
		_ = godotenv.Load(path) // never overrides real environment variables
	}
	if *email == "" {
		*email = os.Getenv("BOOTSTRAP_ADMIN_EMAIL")
	}
	if *password == "" {
		*password = os.Getenv("BOOTSTRAP_ADMIN_PASSWORD")
	}
	if *email == "" || *password == "" {
		fmt.Fprintln(os.Stderr, "seed: no credentials; set BOOTSTRAP_ADMIN_EMAIL/BOOTSTRAP_ADMIN_PASSWORD or pass -email/-password")
		os.Exit(2)
	}

	customerBase = *custBase
	rng := rand.New(rand.NewPCG(*seed, *seed^0x9e3779b97f4a7c15))
	reqs := make([]request, *n)
	for i := range reqs {
		reqs[i] = sample(rng, i)
	}

	tlsCfg, err := cliutil.TLSConfig(*caCert)
	if err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsCfg}}
	token, err := login(client, *baseURL, *email, *password)
	if err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}

	type job struct {
		req   request
		retry bool
	}
	jobs := make(chan job)
	var (
		wg                           sync.WaitGroup
		created, failedReq, replayed atomic.Int64
		statusCount                  sync.Map
	)
	start := time.Now()
	for range *concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				key := uuid.NewString()
				res, err := post(client, *baseURL, token, key, j.req)
				if err != nil {
					failedReq.Add(1)
					fmt.Fprintln(os.Stderr, "seed:", err)
					continue
				}
				created.Add(1)
				v, _ := statusCount.LoadOrStore(res.Status, new(atomic.Int64))
				v.(*atomic.Int64).Add(1)

				if j.retry {
					// Simulate a client that lost the response and retries.
					again, err := post(client, *baseURL, token, key, j.req)
					switch {
					case err != nil:
						failedReq.Add(1)
						fmt.Fprintln(os.Stderr, "seed: retry:", err)
					case !again.Replayed || again.ID != res.ID:
						failedReq.Add(1)
						fmt.Fprintf(os.Stderr, "seed: retry of %s was not a replay (got %s, replayed=%v)\n", res.ID, again.ID, again.Replayed)
					default:
						replayed.Add(1)
					}
				}
			}
		}()
	}
	for _, r := range reqs {
		jobs <- job{req: r, retry: rng.Float64() < *retryRate}
	}
	close(jobs)
	wg.Wait()

	fmt.Printf("created %d payments in %s (%d request errors)\n", created.Load(), time.Since(start).Round(time.Millisecond), failedReq.Load())
	fmt.Printf("  %d deliberate retries replayed the original payment\n", replayed.Load())
	if *scenarios {
		if err := runFraudScenarios(client, *baseURL, token); err != nil {
			fmt.Fprintln(os.Stderr, "seed: fraud scenarios:", err)
			failedReq.Add(1)
		}
	}
	statusCount.Range(func(k, v any) bool {
		fmt.Printf("  %-8s %d\n", k, v.(*atomic.Int64).Load())
		return true
	})
	if failedReq.Load() > 0 {
		os.Exit(1)
	}
}

// customerBase offsets seeded customer IDs, so a fresh run can use customers
// with no history (useful for measuring fraud false positives).
var customerBase = 1000

func sample(rng *rand.Rand, i int) request {
	customer := customerBase + rng.IntN(400)
	m := merchants[rng.IntN(len(merchants))]
	cur := m.currency[rng.IntN(len(m.currency))]
	amount := m.minor[0] + rng.Int64N(m.minor[1]-m.minor[0])
	if cur == "JPY" { // zero-decimal currency: scale to a sensible yen amount
		amount = amount / 100 * 150
	}
	if cur == "INR" {
		amount *= 80
	}
	item := m.what[rng.IntN(len(m.what))]
	return request{
		MerchantID:    m.id,
		CustomerID:    fmt.Sprintf("cus_%04d", customer),
		Amount:        amount,
		Currency:      cur,
		PaymentMethod: customerInstrument(customer, rng),
		Description:   item,
		Metadata:      map[string]string{"order_id": fmt.Sprintf("ord_%06d", 100000+i), "channel": []string{"web", "ios", "android"}[rng.IntN(3)]},
	}
}

// customerInstrument gives each customer a stable wallet: a primary
// instrument used ~85% of the time and an occasional second one, both
// derived from the customer number. Real customers reuse one or two cards;
// picking a random card per payment would make every regular customer look
// like a card tester to the fraud engine.
func customerInstrument(customer int, rng *rand.Rand) method {
	wallet := rand.New(rand.NewPCG(uint64(customer), 0x5eed))
	primary, secondary := pickToken(wallet), pickToken(wallet)
	if rng.Float64() < 0.85 {
		return primary
	}
	return secondary
}

func pickToken(rng *rand.Rand) method {
	total := 0
	for _, t := range tokens {
		total += t.weight
	}
	x := rng.IntN(total)
	for _, t := range tokens {
		if x < t.weight {
			return t.m
		}
		x -= t.weight
	}
	return tokens[0].m
}

type result struct {
	ID          string
	Status      string
	FailureCode string
	Replayed    bool
}

// runFraudScenarios plays scripted attack patterns so the fraud dashboard
// has realistic alerts. Each customer ID is unique per run, so scenarios do
// not contaminate each other's history.
func runFraudScenarios(c *http.Client, base, token string) error {
	run := fmt.Sprintf("%04d", time.Now().Unix()%10000)
	type step struct {
		token    string
		method   string
		amount   int64
		currency string
	}
	scenarios := []struct {
		name     string
		customer string
		steps    []step
	}{
		{"card testing", "cus_ct" + run, []step{
			{"tok_decline_card_declined", "CARD", 100, "USD"},
			{"tok_decline_insufficient_funds", "CARD", 100, "USD"},
			{"tok_decline_expired_card", "CARD", 100, "USD"},
			{"tok_mastercard_success", "CARD", 100, "USD"},
			{"tok_amex_success", "CARD", 100, "USD"},
		}},
		{"velocity burst", "cus_vb" + run, []step{
			{"tok_visa_success", "CARD", 1_500, "USD"}, {"tok_visa_success", "CARD", 1_500, "USD"},
			{"tok_visa_success", "CARD", 1_500, "USD"}, {"tok_visa_success", "CARD", 1_500, "USD"},
			{"tok_visa_success", "CARD", 1_500, "USD"}, {"tok_visa_success", "CARD", 1_500, "USD"},
		}},
		{"large first purchase", "cus_lf" + run, []step{{"tok_visa_success", "CARD", 12_000_00, "USD"}}},
		{"huge round amount", "cus_hr" + run, []step{{"tok_visa_success", "CARD", 30_000_00, "EUR"}}},
	}

	fmt.Println("fraud scenarios:")
	for _, sc := range scenarios {
		var outcomes []string
		for _, st := range sc.steps {
			res, err := post(c, base, token, uuid.NewString(), request{
				MerchantID: "mch_acme_store", CustomerID: sc.customer, Amount: st.amount, Currency: st.currency,
				PaymentMethod: method{Type: st.method, Token: st.token}, Description: sc.name,
				Metadata: map[string]string{"scenario": strings.ReplaceAll(sc.name, " ", "_")},
			})
			if err != nil {
				return fmt.Errorf("%s: %w", sc.name, err)
			}
			o := res.Status
			if res.FailureCode != "" {
				o += "(" + res.FailureCode + ")"
			}
			outcomes = append(outcomes, o)
		}
		fmt.Printf("  %-22s %s\n", sc.name, strings.Join(outcomes, " -> "))
	}
	return nil
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func login(c *http.Client, base, email, password string) (string, error) {
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	resp, err := c.Post(base+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("login: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken string    `json:"access_token"`
		Error       *apiError `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("login: decode response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK {
		if out.Error != nil {
			return "", fmt.Errorf("login: HTTP %d %s: %s", resp.StatusCode, out.Error.Code, out.Error.Message)
		}
		return "", fmt.Errorf("login: HTTP %d", resp.StatusCode)
	}
	return out.AccessToken, nil
}

func post(c *http.Client, base, token, key string, r request) (result, error) {
	body, err := json.Marshal(r)
	if err != nil {
		return result{}, err
	}
	req, err := http.NewRequest(http.MethodPost, base+"/api/v1/payments", bytes.NewReader(body))
	if err != nil {
		return result{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", key)

	resp, err := c.Do(req)
	if err != nil {
		return result{}, err
	}
	defer resp.Body.Close()

	// A well-behaved client honours rate limits: wait as told and retry with
	// the same Idempotency-Key (safe: the limit is checked before the key is
	// claimed, so a 429 had no side effect).
	if resp.StatusCode == http.StatusTooManyRequests {
		wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		time.Sleep(time.Duration(max(wait, 1)) * time.Second)
		return post(c, base, token, key, r)
	}

	var out struct {
		ID          string    `json:"id"`
		Status      string    `json:"status"`
		FailureCode string    `json:"failure_code"`
		Error       *apiError `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return result{}, fmt.Errorf("decode response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusAccepted {
		if out.Error != nil {
			return result{}, fmt.Errorf("HTTP %d %s: %s", resp.StatusCode, out.Error.Code, out.Error.Message)
		}
		return result{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return result{ID: out.ID, Status: out.Status, FailureCode: out.FailureCode, Replayed: resp.Header.Get("Idempotent-Replayed") == "true"}, nil
}
