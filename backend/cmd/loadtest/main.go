// Command loadtest measures GoPayCore's throughput and latency through the
// public API, the way a client would see it.
//
// Each worker loops for -duration: it creates a payment (a fresh
// Idempotency-Key and customer every time, so fraud velocity rules and
// replays do not distort the result) and, for -read-ratio of iterations,
// also reads a payment back. Latencies are reported as percentiles per
// operation, together with throughput and every status code seen.
//
// Writes are rate-limited per user (WRITE_RATE_LIMIT_PER_MINUTE), so the
// tool signs in as the bootstrap admin, creates -users operator accounts
// with random passwords it never prints, and spreads the workers across
// them. The accounts stay (users cannot be deleted through the API); their
// emails start with "loadtest-".
//
//	go run ./cmd/loadtest -url http://localhost:8088 -duration 60s -c 32 -users 16
//
// The simulated gateways take 40-400 ms per call by design, so payment
// latency is dominated by them; GET latency shows the API's own overhead.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/joho/godotenv"

	"github.com/akshatdalakoti-stack/switchyard/internal/cliutil"
)

func main() {
	var (
		base      = flag.String("url", "http://localhost:8090", "API base URL")
		caCert    = flag.String("cacert", "", "PEM file of an extra CA to trust (e.g. Caddy's local CA)")
		duration  = flag.Duration("duration", 30*time.Second, "how long to run")
		workers   = flag.Int("c", 16, "concurrent workers")
		users     = flag.Int("users", 8, "operator accounts to spread the load over (write limits are per user)")
		readRatio = flag.Float64("read-ratio", 0.5, "fraction of iterations that also read a payment back")
		email     = flag.String("email", "", "admin email (default $BOOTSTRAP_ADMIN_EMAIL)")
		password  = flag.String("password", "", "admin password (default $BOOTSTRAP_ADMIN_PASSWORD)")
	)
	flag.Parse()
	for _, p := range []string{".env", "../.env"} {
		_ = godotenv.Load(p)
	}
	if *email == "" {
		*email = os.Getenv("BOOTSTRAP_ADMIN_EMAIL")
	}
	if *password == "" {
		*password = os.Getenv("BOOTSTRAP_ADMIN_PASSWORD")
	}
	if *email == "" || *password == "" {
		fail(errors.New("admin credentials missing: set BOOTSTRAP_ADMIN_EMAIL/PASSWORD or pass -email/-password"))
	}
	if *workers < 1 || *users < 1 {
		fail(errors.New("-c and -users must be at least 1"))
	}

	tlsCfg, err := cliutil.TLSConfig(*caCert)
	if err != nil {
		fail(err)
	}
	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{TLSClientConfig: tlsCfg, ForceAttemptHTTP2: true,
			MaxIdleConns: 512, MaxIdleConnsPerHost: 512, IdleConnTimeout: 90 * time.Second},
	}
	admin, err := login(client, *base, *email, *password)
	if err != nil {
		fail(fmt.Errorf("admin sign-in: %w", err))
	}

	// One operator per -users, signed in once.
	run := time.Now().UTC().Format("20060102t150405")
	tokens := make([]string, *users)
	for i := range tokens {
		pw := randomHex(24)
		addr := fmt.Sprintf("loadtest-%s-%d@gopaycore.local", run, i)
		body := fmt.Sprintf(`{"email":%q,"password":%q,"role":"OPERATOR"}`, addr, pw)
		if code, err := send(client, http.MethodPost, *base+"/api/v1/users", admin, body, nil); err != nil || code != http.StatusCreated {
			fail(fmt.Errorf("create load-test user: status %d, %v", code, err))
		}
		if tokens[i], err = login(client, *base, addr, pw); err != nil {
			fail(fmt.Errorf("load-test user sign-in: %w", err))
		}
	}

	fmt.Printf("load test: %s for %s, %d workers over %d users, read ratio %.2f\n",
		*base, *duration, *workers, *users, *readRatio)

	var (
		mu       sync.Mutex
		writes   []time.Duration
		reads    []time.Duration
		statuses = map[string]int{}
		recent   atomic.Pointer[string]
	)
	record := func(op string, d time.Duration, code int, err error) {
		mu.Lock()
		defer mu.Unlock()
		key := fmt.Sprintf("%s %d", op, code)
		if err != nil {
			key = op + " error: " + shortErr(err)
		}
		statuses[key]++
		if err == nil && code < 300 {
			if op == "POST" {
				writes = append(writes, d)
			} else {
				reads = append(reads, d)
			}
		}
	}

	deadline := time.Now().Add(*duration)
	started := time.Now()
	var wg sync.WaitGroup
	for w := range *workers {
		token := tokens[w%len(tokens)]
		wg.Go(func() {
			rng := mrand.New(mrand.NewPCG(uint64(w), uint64(started.UnixNano())))
			for n := 0; time.Now().Before(deadline); n++ {
				body := paymentBody(rng, w, n)
				var resp struct {
					ID string `json:"id"`
				}
				t0 := time.Now()
				code, err := send(client, http.MethodPost, *base+"/api/v1/payments", token, body,
					map[string]string{"Idempotency-Key": uuid.NewString()}, &resp)
				record("POST", time.Since(t0), code, err)
				if code == http.StatusTooManyRequests {
					time.Sleep(500 * time.Millisecond)
				}
				if resp.ID != "" {
					id := resp.ID
					recent.Store(&id)
				}
				if rng.Float64() < *readRatio {
					if id := recent.Load(); id != nil {
						t0 = time.Now()
						code, err = send(client, http.MethodGet, *base+"/api/v1/payments/"+*id, token, "", nil)
						record("GET", time.Since(t0), code, err)
					}
				}
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(started)

	fmt.Printf("\nelapsed %s\n", elapsed.Round(time.Millisecond))
	report("POST /api/v1/payments", writes, elapsed)
	report("GET  /api/v1/payments/:id", reads, elapsed)
	fmt.Println("\nresponses:")
	keys := make([]string, 0, len(statuses))
	for k := range statuses {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("  %-28s %d\n", k, statuses[k])
	}
}

// paymentBody returns a small payment with a unique customer, so velocity
// rules see ordinary traffic. Mostly approvals with some declines; no
// timeout tokens, which would measure the gateway deadline, not the system.
func paymentBody(rng *mrand.Rand, worker, n int) string {
	tok := "tok_visa_success"
	switch r := rng.IntN(100); {
	case r < 8:
		tok = "tok_decline_insufficient_funds"
	case r < 12:
		tok = "tok_decline_card_declined"
	case r < 40:
		tok = "tok_mastercard_success"
	}
	merchants := []string{"mch_acme_store", "mch_bluebird_travel", "mch_nimbus_cloud"}
	return fmt.Sprintf(`{"merchant_id":%q,"customer_id":"cus_load_%d_%d","amount":%d,"currency":"USD",`+
		`"payment_method":{"type":"CARD","token":%q},"description":"load test"}`,
		merchants[rng.IntN(len(merchants))], worker, n, 500+rng.Int64N(20_000), tok)
}

func report(name string, d []time.Duration, elapsed time.Duration) {
	if len(d) == 0 {
		fmt.Printf("\n%s: no successful requests\n", name)
		return
	}
	slices.Sort(d)
	pct := func(p float64) time.Duration { return d[min(len(d)-1, int(p*float64(len(d))))] }
	fmt.Printf("\n%s\n  ok %d  (%.1f/s)\n  p50 %s  p90 %s  p95 %s  p99 %s  max %s\n",
		name, len(d), float64(len(d))/elapsed.Seconds(),
		ms(pct(0.50)), ms(pct(0.90)), ms(pct(0.95)), ms(pct(0.99)), ms(d[len(d)-1]))
}

func ms(d time.Duration) string { return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000) }

func send(c *http.Client, method, url, token, body string, headers map[string]string, out ...any) (int, error) {
	var rd io.Reader
	if body != "" {
		rd = bytes.NewBufferString(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		return 0, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if len(out) > 0 && resp.StatusCode < 300 {
		if err := json.NewDecoder(resp.Body).Decode(out[0]); err != nil {
			return resp.StatusCode, err
		}
		return resp.StatusCode, nil
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func login(c *http.Client, base, email, password string) (string, error) {
	var resp struct {
		AccessToken string `json:"access_token"`
	}
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	code, err := send(c, http.MethodPost, base+"/api/v1/auth/login", "", string(body), nil, &resp)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK || resp.AccessToken == "" {
		return "", fmt.Errorf("status %d", code)
	}
	return resp.AccessToken, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		fail(err)
	}
	return hex.EncodeToString(b)
}

func shortErr(err error) string {
	s := err.Error()
	if i := strings.LastIndex(s, ": "); i >= 0 {
		s = s[i+2:]
	}
	return s
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "loadtest:", err)
	os.Exit(1)
}
