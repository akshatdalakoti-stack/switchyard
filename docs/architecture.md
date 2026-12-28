# GoPayCore Architecture

This document describes the target architecture and the engineering decisions
behind it. Sections are marked with the phase that implements them; anything
not yet built is labelled **planned**, so the document never claims more than
the code does.

## 1. System overview

```mermaid
flowchart LR
    subgraph Clients
        D[React dashboard]
        M[Merchant API client]
    end

    subgraph API["gopaycore-api (Go, Gin)"]
        MW[Middleware<br/>request-id · auth · logging<br/>recovery · body limit]
        PAY[payment]
        IDEM[idempotency]
        FR[fraud]
        RT[routing]
        GW[gateway sims<br/>A · B · C]
        LED[ledger]
        OUT[outbox relay]
    end

    PG[(PostgreSQL<br/>payments · ledger · outbox)]
    RD[(Redis<br/>idempotency locks<br/>velocity windows)]
    K[[Kafka<br/>payment.events]]
    CON[Event consumers<br/>analytics · alerts]
    PROM[Prometheus] --> GRAF[Grafana]

    D & M --> MW --> PAY
    PAY --> IDEM --> RD
    IDEM --> PG
    PAY --> FR --> RD
    PAY --> RT --> GW
    PAY --> LED --> PG
    PAY -->|same DB tx| PG
    OUT -->|poll unsent rows| PG
    OUT --> K --> CON
    PROM -. scrape /metrics .-> API
```

### Payment request lifecycle (Phases 2–7, implemented)

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant A as API
    participant I as Idempotency
    participant F as Fraud
    participant R as Router
    participant G as Gateway
    participant DB as PostgreSQL
    participant K as Kafka (via outbox)

    C->>A: POST /api/v1/payments (Idempotency-Key)
    A->>I: claim key (hash of request body)
    alt key seen, same body
        I-->>C: replay stored response
    else key seen, different body
        I-->>C: 422 IDEMPOTENCY_KEY_REUSED
    end
    A->>DB: INSERT payment PENDING + outbox PaymentCreated
    A->>F: score(payment)
    alt risk HIGH
        A->>DB: status FAILED, fraud alert, outbox FraudDetected
    else LOW / MEDIUM
        A->>DB: status PROCESSING
        A->>R: choose gateway
        R->>G: charge (timeout, failover)
        G-->>A: approved / declined
        A->>DB: one tx: status SUCCESS + balanced journal + outbox PaymentProcessed
    end
    DB-->>K: outbox relay publishes events
    A-->>C: 201 payment
```

### Payment state machine (Phases 2 and 4, implemented)

```mermaid
stateDiagram-v2
    [*] --> PENDING: validated + persisted
    PENDING --> PROCESSING: submitted to gateway
    PENDING --> FAILED: blocked by fraud screening (HIGH risk)
    PROCESSING --> SUCCESS: approved + captured
    PROCESSING --> FAILED: declined / gateway error / timeout
    SUCCESS --> PARTIALLY_REFUNDED: partial refund
    SUCCESS --> REFUNDED: full refund
    PARTIALLY_REFUNDED --> PARTIALLY_REFUNDED: another partial refund
    PARTIALLY_REFUNDED --> REFUNDED: remainder refunded
    FAILED --> [*]
    REFUNDED --> [*]
```

### Data model (Phase 2)

| Table | Purpose |
|---|---|
| `merchants` | Accounts payments are collected for (4 demo merchants, one suspended) |
| `payments` | One row per payment; `BIGINT` amount, CHECK-enforced invariants, `version` counter |
| `payment_status_history` | Append-only audit trail of every transition |
| `users` | Accounts with bcrypt hash and role (Phase 3) |
| `idempotency_keys` | Claimed keys: fingerprint, lease, cached response (Phase 3) |
| `schema_migrations` | Applied migration versions and checksums |

`payments` gained `idempotency_scope`, `idempotency_key` (UNIQUE together)
and `created_by` in Phase 3, and `gateway_fee`, `platform_fee` and
`refunded_amount` in Phase 4.

| Table (Phase 4) | Purpose |
|---|---|
| `refunds` | One row per refund: PENDING (reserved) → SUCCEEDED / FAILED |
| `ledger_accounts` | Chart of accounts per currency (balances are summed from entries, D22) |
| `ledger_journals` | One per business event (capture, refund); append-only |
| `ledger_entries` | Debit/credit lines; append-only, single-currency by FK |
| `fraud_assessments` (Phase 5) | One per payment: score, level, decision, fired rules; append-only |
| `payment_attempts` (Phase 6) | One per gateway call: gateway, outcome, latency, error; append-only |
| `outbox_events` (Phase 7) | Events written in the business transaction, awaiting publication |
| `event_log` (Phase 7) | Consumer-side record of every event received from Kafka (dedupe by event ID) |
| `revoked_tokens` (D28) | Signed-out tokens (by `jti`) until their own expiry |

`users` gained `token_version` with token revocation (D28).

## 2. Module boundaries

GoPayCore is a **modular monolith**: one deployable Go binary whose internal
packages have strict, one-directional dependencies.

| Package | Responsibility | Phase |
|---|---|---|
| `cmd/api` | Wiring only: config → logger → deps → server | 1 ✅ |
| `internal/config` | Env-var config, validated at startup | 1 ✅ |
| `internal/logger` | slog setup, request-scoped logger in context | 1 ✅ |
| `internal/requestid` | Correlation ID generation/validation | 1 ✅ |
| `internal/apperror` | Client-safe error type (no Gin dependency) | 1 ✅ |
| `internal/httpx` | JSON + error-envelope helpers for Gin | 1 ✅ |
| `internal/middleware` | Request ID, access log, recovery, headers, body limit | 1 ✅ |
| `internal/health` | Concurrent dependency checks, draining flag | 1 ✅ |
| `internal/server` | Graceful shutdown | 1 ✅ |
| `internal/api` | Routes and handlers (HTTP ⇄ domain translation) | 1–2 ✅ |
| `internal/database` | pgx pool, forward-only migrator, tx helper | 2 ✅ |
| `internal/payment` | Payment model, state machine, validation, orchestration | 2 ✅ |
| `internal/payment/pgstore` | PostgreSQL `payment.Store` (CAS transitions, keyset lists) | 2 ✅ |
| `internal/paymethod` | Simulated token catalogue, card-number detection | 2 ✅ |
| `internal/gateway` | Gateway simulators: latency, fees, fault injection, idempotent capture/refund | 2, 6 ✅ |
| `migrations/` | Embedded SQL schema migrations | 2 ✅ |
| `cmd/seed` | Sample-traffic generator (through the public API) | 2 ✅ |
| `internal/idempotency` | Idempotency keys: claim, fingerprint, replay, lease takeover, janitor | 3 ✅ |
| `internal/auth` | bcrypt passwords, HS256 JWTs, permission-based roles, users | 3 ✅ |
| `internal/payment` (recovery) | Resume + stuck-payment recovery worker | 3 ✅ |
| `internal/ledger` | Double-entry journals, posting, balances, reconciliation | 4 ✅ |
| `internal/fees` | Integer percentage-plus-fixed fee schedules | 4 ✅ |
| `internal/payment` (refunds) | Refund reservation, gateway refund, recovery | 4 ✅ |
| `internal/fraud` | Rule engine, features query, assessments, alerts | 5 ✅ |
| `internal/routing` | Router (scoring, failover, probes), circuit breakers, gateway stats | 6 ✅ |
| `internal/events` | Outbox, relay (leader-elected), Kafka publisher, consumers, DLQ, live hub | 7 ✅ |
| `internal/redisx` | Sliding-window limiter, login guard, idempotency fast lock | 7 ✅ |
| `internal/analytics` | Read-only dashboard aggregates (overview) | 8 ✅ |
| `frontend/` | React operations dashboard (separate Vite app) | 8 ✅ |
| `internal/metrics` | Prometheus collectors; implements the domain packages' observer hooks | 9 ✅ |
| `backend/Dockerfile`, `frontend/Dockerfile`, `infra/` | Images, nginx, Prometheus rules, Grafana provisioning | 9 ✅ |

Dependency rule: `api → domain services → repositories`. Domain packages never
import Gin or `net/http`; handlers never contain SQL.

## 3. Engineering decisions

### D1. Modular monolith instead of microservices
A payment's state change, its ledger journal and its outbound event must be
**atomic**. Inside one service that is a single PostgreSQL transaction. Split
across services it becomes a distributed saga with compensations, which adds
failure modes without adding learning value at this scale. Module boundaries
are kept strict so a package (e.g. `fraud`) could become its own service later;
Kafka already decouples the asynchronous consumers.

### D2. Money is `int64` minor units
Amounts are stored and computed as integer minor units (paise/cents) with an
ISO-4217 currency code. Floating point cannot represent 0.10 exactly, and
rounding drift in a ledger is a correctness bug, not a cosmetic one. Each
supported currency declares its exponent (JPY has none) and a sanity cap. A
decimal `amount` in a request is rejected with an explicit "minor units" hint.
*(Phase 2, implemented)*

### D3. Idempotency in two independent layers *(Phase 3, implemented)*
`POST /payments` requires an `Idempotency-Key` header. Keys are scoped to the
authenticated user, so two clients choosing the same key never collide.

**Layer 1, the `idempotency_keys` table (HTTP behaviour).** The middleware
claims the key with `INSERT … ON CONFLICT DO NOTHING`: the unique index
arbitrates between concurrent requests, so there is no check-then-act race.
A claim holds a *lease* (`locked_until`). Then:

| Situation | Response |
|---|---|
| Key new | Handler runs; on 2xx the exact response bytes are stored |
| Same key, same request, completed | Stored response replayed, `Idempotent-Replayed: true` |
| Same key, lease still held | `409 REQUEST_IN_PROGRESS`, `Retry-After: 1` |
| Same key, different request | `422 IDEMPOTENCY_KEY_REUSED` |
| Same key, lease expired (holder crashed) | Retry takes over the key and re-runs |
| 4xx validation failure | Key released: no side effect happened, fix and reuse |
| 5xx / 202 | Key kept (fingerprint still enforced) but unlocked for the retry |

The fingerprint is SHA-256 over method, route and the *canonicalised* JSON
body (keys sorted, whitespace dropped, numbers kept verbatim), so a client that
re-serialises the same payload differently is still recognised.

**Layer 2, `UNIQUE (idempotency_scope, idempotency_key)` on `payments`
(correctness).** Even if layer 1 were bypassed, expired or buggy, a second
payment for the same key cannot be inserted. When `Create` hits that
constraint it loads the existing payment and **resumes** it instead of
failing. That is what makes the crash-takeover path correct: the retry finds
the half-finished payment and drives it to a terminal state.

Validated in tests: 30 concurrent identical requests produce one payment (with
both 409s and replays observed), a simulated crash with an orphaned PENDING
payment is finished by the retry, and keys are isolated per user.

Redis adds a fast in-flight check in front of layer 1 *(Phase 7,
implemented)*: a token-checked `SET NX PX` lock per (user, key) turns a
concurrent duplicate away with 409 before it reaches PostgreSQL. It is purely
an optimisation. If Redis is down the middleware logs it and relies on the
PostgreSQL claim, and the lock is released only after the outcome is
persisted, so a retry always finds the final state in PostgreSQL.

### D4. Transactional outbox, ordered relay, idempotent consumers *(Phase 7, implemented)*
Writing to the database and then publishing to Kafka is a dual write: a crash
between the two either loses the event or emits an event for a rolled-back
payment. Every event is instead INSERTed into `outbox_events` **in the same
transaction** as the state change it describes:

| Event | Written in |
|---|---|
| `PaymentCreated` | the payment INSERT transaction |
| `FraudDetected` (MEDIUM/HIGH) | the fraud-assessment transaction |
| `PaymentProcessed` / `PaymentFailed` | the SUCCESS/FAILED compare-and-set transaction (with the ledger journal) |
| `PaymentRefunded` | the refund-completion transaction (with the refund journal) |

Events use a versioned envelope (`id`, `type`, `version`, `occurred_at`,
`aggregate_id`, `data`) and are keyed by payment ID, so all events of one
payment go to the same partition, in order.

**Relay.** A background relay publishes committed rows in `seq` order with
`acks=all`, marks them published, and on failure records the error, backs off
exponentially (200 ms → 30 s) and retries the *same* batch. It never skips
past a failure, so per-payment order holds. A message the broker rejects
permanently (e.g. too large) is dead-lettered after 5 attempts so it cannot
block the queue forever. One relay per database is elected with a Postgres
advisory lock: other instances wait in standby and take over if the leader's
session ends. Two relays would race and could reorder events.

**Consumers.** The `gopaycore-event-log` consumer group writes each event to
`event_log` with `ON CONFLICT (event_id) DO NOTHING`, because delivery is
at-least-once (a crash after publishing but before marking republishes). It
commits a Kafka offset only after the write succeeds. Transient failures (DB
down) are retried with backoff and never skipped. Poison messages (not a
valid envelope) go to `<topic>.dlq` with the reason and are committed so they
cannot stall a partition. Newly stored events are fanned out to the live SSE
stream (`GET /events/stream`); slow SSE clients drop events rather than slow
the pipeline. The live feed is best-effort; Kafka and `event_log` are the
durable record. (The fan-out runs in the consumer-group member, so with
several API instances each instance's stream would see only its own
partitions; a per-instance group would fix that if needed.)

**Measured** (live API, real Kafka): 339 events from 150 payments plus fraud
scenarios were all published and consumed with 0 per-payment order
violations across 3 partitions, and the SSE stream delivered all 339. With
**Kafka stopped**, 60 more payments succeeded normally and their 120 events
waited in the outbox (`/health` reported Kafka down). After restart, the relay
drained them in about 8 s (up to 7 backoff attempts), 120 of 120 were consumed,
and 0 events were lost.

Two issues the integration test surfaced, both fixed: `CreateTopics` returns
before partition leaders are elected, so `EnsureTopic` now waits for leaders;
and kafka-go's shared default transport caches metadata, so a newly created
topic looked nonexistent for ~6 s. Each publisher now has its own transport.

### D5. Immutable, self-balancing ledger *(Phase 4, implemented)*
Every money movement is a journal of debit and credit entries with equal
totals. The database enforces the invariants itself, so no application bug
can violate them:

| Invariant | Enforcement |
|---|---|
| Debits = credits, ≥ 2 entries per journal | `DEFERRABLE INITIALLY DEFERRED` constraint triggers on entries *and* journals, checked at `COMMIT` |
| Entries and journals never change | `BEFORE UPDATE/DELETE/TRUNCATE` triggers |
| One currency per journal | Composite FKs `(journal_id, currency)` and `(account_id, currency)` |
| One capture journal per payment, one per refund | Partial unique indexes |
| Positive amounts | `CHECK (amount > 0)` |

Corrections are new journals, never edits. An account's balance is the sum
of its entries (debits − credits), computed when read; until Phase 10 it was
also cached on the account row (see D22 for why that changed).

**Chart of accounts and the capture journal.** For a capture of A with
gateway fee G and platform fee P:

```
DR gateway_clearing:<gw>     A − G   asset: net amount the gateway settles to us
DR gateway_fees:<gw>         G       expense: what the gateway kept
CR merchant_payable:<mch>    A − P   liability: what we owe the merchant
CR platform_revenue          P       revenue: our pricing fee
```

The platform's margin per payment is P − G, which is exactly what
intelligent routing (Phase 6) will try to maximise. A refund of R is
`DR merchant_payable R / CR gateway_clearing R`. Fees are not returned (the
usual industry policy), so a fully refunded payment leaves the merchant owing
the platform fee, visible as a reduced payable balance.

**Atomic with the business state.** The capture journal is posted inside the
same transaction as the PROCESSING→SUCCESS compare-and-set, and the refund
journal inside the refund's completion transaction. A payment can never be
SUCCESS without its journal, and a journal never exists for a state change
that rolled back. Historical payments captured before the ledger existed were
backfilled by migration 0003 (zero fees), so reconciliation holds across all
data.

### D20. Reconciliation *(Phase 4, implemented)*
`GET /api/v1/ledger/reconciliation` runs seven checks inside one `REPEATABLE
READ, READ ONLY` transaction, so all checks see the same snapshot while
payments keep flowing:

1. every journal balances;
2. every entry is in the currency of its journal and of its account (this
   replaced "cached balance equals entries" when the cache was removed);
3. per currency, all accounts net to zero (the trial balance);
4. every captured payment has exactly one capture journal for its full amount;
5. no capture journal exists for an uncaptured payment;
6. each payment's `refunded_amount` equals its succeeded refunds;
7. every succeeded refund, and only those, has a refund journal for its
   amount.

The database constraints make most violations impossible through the
application. Reconciliation exists to *prove* that, and to catch anything
that bypassed it (manual SQL, a bad migration, a restore). Tests tamper with
balances directly and assert the checks fire.

### D21. Refunds reserve before they call the gateway *(Phase 4, implemented)*
`POST /payments/{id}/refund` (Idempotency-Key required) runs as:

1. **Reserve.** In one transaction: lock the payment row (`FOR UPDATE`),
   compute `amount − refunded − SUM(pending refunds)`, and insert the refund
   as PENDING. Concurrent refunds for one payment serialise on the row lock,
   and the PENDING row counts against the remainder, so two refunds can never
   both pass the check.
2. **Gateway refund**, outside any transaction, with the refund ID as the
   gateway's idempotency key.
3. **Complete.** In one transaction: lock the payment, CAS the refund
   PENDING→SUCCEEDED, add to `refunded_amount`, move the payment to
   PARTIALLY_REFUNDED or REFUNDED, write the status-history row, and post the
   refund journal. On gateway failure the refund becomes FAILED and the
   reservation is released.

All refund transactions lock payment then refund, in the same order, so they
cannot deadlock. Stuck PENDING refunds are resumed by the recovery worker,
the same way as payments. Verified with 20 concurrent 10% refunds: exactly 10
succeed, 10 are rejected, and the books reconcile.

### D22. Lock ordering in the ledger, and a deadlock the tests caught *(Phase 4)*
Many captures update the same few account rows (one `platform_revenue` per
currency, one clearing account per gateway). Posting locks the touched
accounts in ascending id order, so concurrent postings queue rather than
deadlock.

The lock *mode* matters as much as the order. Inserting entries runs
foreign-key checks that hold `FOR KEY SHARE` on the referenced account rows.
An optimisation briefly locked the accounts with `FOR UPDATE`, which conflicts
with `KEY SHARE`, and the 50-way concurrent-posting test immediately produced
`deadlock detected`. Postgres aborted the victims, so no data was corrupted.
The fix is `FOR NO KEY UPDATE` (what a plain `UPDATE` of a non-key column
takes), which still serialises balance writers but does not conflict with FK
checks. That test now runs ten times in a row under `-race` as a regression
guard.

**Hot rows, and what the load test showed (Phase 10).** Every capture in a
currency updated the cached balance on the same `platform_revenue` row, and
held that row lock until the payment's transaction committed, fsync
included. Phase 4 judged that acceptable at this scale. The Phase 10 load
test disproved it: at about 75 captures per second through HTTPS on Docker
Desktop, 21 of 4,532 payments (0.5%) queued on that row past the 5 s finalize
timeout and returned 503, staying PROCESSING until the client retried or the
recovery worker finished them. No money moved twice and the books still
reconciled, but it was a hard availability ceiling.

The fix removes the cached balance rather than sharding it. Posting now only
inserts the journal and its entries and locks no account row, so concurrent
captures share nothing they must wait for; balances are summed from the
entries when read, an index-only scan on a covering index
(`ledger_entries_balance_idx`, migration 0007). The entries were always the
source of truth, and reconciliation existed partly to prove the cache had
not drifted from them; now it cannot. The cost moves to reads: listing
balances sums each account's entries, which stays fast into the millions of
entries but would eventually call for periodic balance snapshots (a rollup
up to a known entry, plus the entries after it), built off the hot path.
The lock-ordering lesson above still applies wherever rows are locked; the
ledger simply no longer needs to.

**Measured cost** (before the Phase 10 change, which removed two of the
statements). Posting used five statements regardless of journal size
(set-based SQL over arrays). Against Postgres in Docker Desktop on Windows,
one round trip is about 0.8 ms and one durable commit about 6.5 ms. Posting a
capture journal takes about 12.5 ms end to end, down from about 20 ms when it
issued about 14 sequential statements. The remainder is dominated by the
commit's fsync, which is the cost of durability, not something to optimise
away.

### D6. Fraud scoring is synchronous, explainable and decided once *(Phase 5, implemented)*
Every payment is scored after it is persisted as PENDING and **before** it is
sent to a gateway, since blocking fraud after charging is pointless. Rules are pure
functions of the payment and a `Features` snapshot of the customer's history,
built by one SQL query over the payments table (served by the
`(customer_id, created_at)` index). Each fired rule adds points and a
human-readable reason:

| Rule | Fires when | Points |
|---|---|---|
| `velocity_minute` | ≥ 2 / ≥ 4 other payments in 60 s | 30 / 55 |
| `velocity_hour` | ≥ 9 / ≥ 19 other payments in 1 h | 20 / 35 |
| `recent_declines` | ≥ 2 / ≥ 4 issuer declines in 1 h (gateway errors and fraud blocks excluded) | 25 / 40 |
| `many_instruments` | ≥ 3 / ≥ 5 distinct instruments in 24 h | 20 / 35 |
| `high_amount` / `very_high_amount` | ≥ ~5,000 / ≥ ~25,000 USD-equivalent | 20 / 40 |
| `new_customer_large_amount` | first capture and ≥ ~1,000 USD-equivalent | 15 |
| `amount_anomaly` | ≥ 5× / ≥ 10× the customer's own average (needs ≥ 3 prior captures) | 25 / 40 |
| `daily_volume` | 24 h volume would reach ≥ ~10,000 USD-equivalent | 20 |
| `round_amount` | exact multiple of 1,000 major units | 10 |

`score = min(100, Σ points)`. **LOW** (< 30) → ALLOW. **MEDIUM** (30–69) →
REVIEW: processed, and listed in `GET /fraud/alerts`. **HIGH** (≥ 70) → BLOCK:
the payment moves PENDING → FAILED with `failure_code = fraud_blocked`, the
explanation as its failure message, and no gateway call or ledger entry.
Single signals stay below HIGH on purpose. A burst from a real customer is
reviewed, not declined. Combinations, like card testing (declines plus new
cards plus velocity), cross into HIGH.

**Decided once.** The assessment is stored (one per payment, append-only, with
`rules_version`) and screening is idempotent: a retried or resumed payment
gets its original verdict instead of being re-scored against newer history.
Screening runs in `process()`, so the recovery worker also screens payments it
resumes, and a crash can't let a blocked payment slip through to a charge.

**Outage behaviour.** If screening fails, the payment is neither charged
unscreened (fail-open) nor declined (fail-closed). It stays PENDING with a
503, and the client's idempotent retry or the recovery worker completes it.

**Calibration.** Seed data originally picked a random card per payment, which
made regular customers look like card testers (16 of 20 false MEDIUMs came from
`many_instruments`). Giving each seeded customer a stable wallet removed
those entirely. On 300 fresh payments: 93% LOW, 6% MEDIUM, 0.3% HIGH. The
remaining flags come from the seed compressing a day of traffic into
seconds (genuine velocity) and from customers whose card always declines.

Velocity counts stay in PostgreSQL. One indexed query computes every
feature (velocity, declines, instruments, volume, history) consistently with
what was actually charged. Moving only the velocity counts to Redis would add
a second source of truth that can drift, without removing that query.

### D7. Intelligent routing with failover and circuit breakers *(Phase 6, implemented)*
Three simulated gateways with real trade-offs:

| Gateway | Fee | Latency | Technical error rate | Character |
|---|---|---|---|---|
| `gateway_a` | 2.2% + 15 | 40–120 ms | 1% | fast, mid-priced |
| `gateway_b` | 1.6% + 10 | 150–400 ms | 4% | cheapest, slow, flaky |
| `gateway_c` | 2.6% + 20 | 60–150 ms | 0.2% | most reliable, priciest |

`routing.Router` implements `payment.Processor`, so the payment engine does not
know routing exists. For each charge it scores every gateway whose breaker
admits traffic:

```
score = 0.60 × success-rate EWMA
      + 0.15 × (1 − min(1, latency EWMA / 1 s))
      + 0.25 × (1 − min(1, fee(amount) / amount / 5%))
```

The fee term uses the fee *for this amount*, so fixed fees weigh more on small
payments. It tries the best gateway, explores the runner-up 5% of the time to
keep statistics fresh, and records every call in `payment_attempts`. The
platform margin (D5) is directly affected: routing a $100 payment to
`gateway_b` instead of `gateway_c` saves $1.10 in gateway fees.

**Failover rules** encode what each outcome means:

| Outcome | Action | Why |
|---|---|---|
| approved | done | |
| issuer decline | done, no failover | the issuer answered; retrying elsewhere is a card-testing pattern |
| technical error | next gateway | the gateway refused the request; nothing was captured |
| timeout | stop, `gateway_timeout` | the capture may have happened; another gateway could double-charge |

**Circuit breakers**, one per gateway, count only technical failures. A breaker
opens at ≥ 50% failures over the last 20 calls (minimum 5) or 5 in a row, then
stays open for 15 s. After that, the *next* payment probes the gateway first
(one probe at a time). If it is still down, failover makes the cost one fast
failed attempt and the breaker reopens. If it is back, the breaker closes and
the gateway's success EWMA is reset to the prior, so outage-era statistics
don't keep a healthy gateway ranked last.

Refunds bypass routing: they must go to the gateway that captured the funds
(including the pre-Phase-6 `gateway_sim`, kept registered but non-routable).

**What the live demo surfaced.** The first end-to-end run looked fine on the
surface (zero request errors) but the numbers were wrong, and fixing them
improved the design:

1. *Sticky errors poisoned gateway health.* The simulated
   `tok_error_processing` card errored on every gateway, so the router failed
   over a → b → c and one bad card counted as three gateway failures. Worse,
   low-ranked gateways mostly received this failover traffic, so their stats
   looked terrible and they stayed low-ranked (selection bias); `gateway_c`'s
   breaker opened after 11 calls. An error that follows the card everywhere
   is not a gateway fault. It is the issuer or network being unavailable (ISO
   8583 code 91), which gateways report like a decline. It is now
   `issuer_unavailable`: no failover, no health penalty. Real gateway faults
   (per-gateway error rates, outages) still fail over.
2. *One timeout distorted latency.* A hung call fed its 3 s deadline into the
   latency EWMA (α 0.2 → +600 ms at once). Timeouts now count only against the
   success rate, and both EWMAs use α 0.1.
3. *Recovered gateways never got traffic back.* Recovery depended on 2.5%
   random exploration, and the success EWMA still reflected the outage. Probe
   priority and the post-recovery reset fixed it.

Measured on the final run (live API, 700 payments): during a `gateway_a`
outage **0 payments failed**, 5 failed over, and `gateway_a` received 3 calls
before its breaker opened. After the outage ended, the probe closed the breaker
and `gateway_a` won back 83 of the next 300 payments. Books reconciled
throughout. Before fixes 1 and 2, the same outage failed 13 payments.

Breaker and EWMA state is per API instance and in memory (it rebuilds within a
few calls after a restart); `GET /gateways` also reports persisted 24 h
statistics from `payment_attempts`, which cover all instances.

### D23. Redis as an accelerator, never a source of truth *(Phase 7, implemented)*
Redis backs three things, each an atomic Lua script or `SET NX`:

| Use | Behaviour | If Redis is down |
|---|---|---|
| Login guard | ≥ 5 failures per email+IP in 15 min → 429 with `Retry-After`; also 50 per IP. Failures only; success clears the account+IP window | Allow (logged) |
| Write rate limit | Payments and refunds: 120 per user per minute (sliding window, rejected calls not counted) → 429, `X-RateLimit-*` headers | Allow (logged) |
| Idempotency fast path | Concurrent duplicate → 409 without a DB round trip | PostgreSQL claim only |

The login guard is keyed by account+IP, not account alone, so an attacker
cannot lock a real user out from their own network, and a per-IP ceiling
stops one source spraying many accounts. Limits fail **open** because
refusing every payment during a cache outage would turn a Redis incident into
a payments incident; the gap is logged. In production `REDIS_URL` and
`KAFKA_BROKERS` are mandatory (startup fails without them). In development the
features switch off with a warning and events wait in the outbox.

### D24. The dashboard is an operations console, fed by the event stream *(Phase 8, implemented)*
The dashboard is a separate Vite + React app, not pages rendered by the Go
binary. In development Vite proxies `/api` and `/health` to the API, so the
browser sees one origin and the API needs no CORS configuration; Phase 9
puts the same proxy in nginx.

**Live data without polling every query.** One `EventStreamProvider` holds
the SSE connection for the whole app. `EventSource` cannot send an
`Authorization` header, and putting the token in the URL would leak it into
access logs, so the stream is read with `fetch` and parsed by hand, with
reconnect and exponential backoff. Each event invalidates only the TanStack
Query queries marked `meta.live`, throttled to once every 1.5 s, so a burst
of 400 events a minute causes a handful of refetches, not hundreds. Pages
whose data cannot change from an event (health, reconciliation) poll or
refresh on demand instead.

**The API stays the authority.** The token lives in `sessionStorage` (gone
when the tab closes; never `localStorage`). The UI hides controls the role
lacks, using `/auth/me` permissions, but that is a convenience: every action
is still checked server-side. Writes carry an `Idempotency-Key` generated per
user action, not per HTTP attempt, so a retry or double click is a replay.
Amounts are entered in major units and converted with the currency's
exponent; the UI never does arithmetic on floats it sends back.

**Design.** The brief asked for something that does not read as an admin
template. The chosen direction treats payment operations as a railway signal
box: lamps (green, amber, red) for state, always paired with a text label;
a routing yard that draws the router's real decisions from the event stream;
and, on the ledger page, a reconciliation seal (circle, square, triangle in
balance) whose ring breaks in proportion to failing checks. Chart colours are
one categorical order (blue, magenta, violet), chosen separately for dark and
light surfaces and checked with a palette validator for colour-blind
separation and contrast; status colours are never reused as series colours.
Pages are lazy-loaded, so the charting library only ships with pages that
chart.

**After phase 10: the overview leads with exceptions.** Five figures of equal
weight left the operator to work out what was wrong. The overview now opens
with what needs someone, worked out in the console from data the API already
returns (breaker states, the success rate against a 90% target, medium-risk
alerts, the stream's state), most urgent first, and the sidebar counts that
work on every page. The routing yard moved to the Gateways page. The light
theme became slate beside a navy sidebar, and the dark theme's stop red was
lightened so it reaches 4.5:1 on panels. Comparison with the previous 24
hours, shown in the design, waits for the analytics API to return it.

### D25. Dashboard aggregates are computed in SQL, on demand *(Phase 8, implemented)*
`GET /api/v1/analytics/overview` answers the dashboard's summary in one call:
totals, success rate, p95 processing time, fraud counts, per-currency volume
and fees, an hourly series (zero-filled with `generate_series`, so gaps are
real zeros rather than missing points), gateway share and top failure codes.
Each figure is one indexed query over a bounded window (1–168 hours). At this
scale that is milliseconds; materialised rollups would add a second source of
truth to keep consistent for no measurable gain. If volume grows, the event
stream is already the natural feed for a rollup table.

### D26. Metrics: hooks in the domain, Prometheus at the edge *(Phase 9, implemented)*
Domain packages never import Prometheus. Each exposes a small hook
(`payment.Observer`, `routing.Config.OnAttempt`, `RelayConfig.OnPublished`,
`idempotency.Config.Observe`) and `internal/metrics` implements them, so the
payment engine stays testable without a metrics registry, and swapping the
metrics backend touches one package.

**Counted once, where the outcome is decided.** `PaymentFinished` fires only
in the caller whose compare-and-set transition recorded the final status;
`FraudScreened` only after the PENDING→PROCESSING (or PENDING→FAILED) CAS
succeeds. A resumed payment, a racing retry or an idempotent replay
therefore never increments a counter twice; an end-to-end test checks that a
replay shows up as a replay and not as a second payment.

**State is read at scrape time, not mirrored.** Breaker state, routing
scores, outbox backlog, consumer counts and live-stream subscribers already
live somewhere; custom collectors read them when Prometheus scrapes, so the
gauges cannot drift from the truth. The outbox query has a 2 s timeout and,
if it fails, its series are omitted rather than failing the whole scrape.

**Bounded cardinality.** Labels are route templates (`/api/v1/payments/:id`,
never the concrete path), statuses, gateway names and failure codes. No IDs,
amounts or customers become labels. The live stream is counted but kept out
of the latency histogram, where minute-long connections would swamp it.

**A separate listener.** `/metrics` is served on `METRICS_ADDR` (:9091), not
the public API port; in compose it is reachable only on the internal
network. Runtime internals are not published to clients.

### D27. Containers, deploy steps and a shutdown that actually drains *(Phase 9, implemented)*

```mermaid
flowchart LR
    B[Browser] -->|:8088| N[nginx<br/>static build, CSP<br/>proxy /api /health /swagger]
    N -->|X-Forwarded-For| A[api<br/>distroless, non-root]
    MG[migrate<br/>one-shot] -->|then| A
    A --> PG[(Postgres)] & RD[(Redis)] & K[[Kafka]]
    P[Prometheus :9090] -. scrape :9091 .-> A
    P -. host.docker.internal:9091 .-> H[api via go run]
    G[Grafana :3300] --> P
```

- **One binary, three commands.** `api serve`, `api migrate` (the deploy
  step: production config never migrates on start, so instances cannot race
  to change the schema while serving) and `api healthcheck` (the distroless
  image has no shell or curl, so the binary probes its own liveness). Compose
  runs `migrate` to completion before starting `api`.
- **nginx in front.** The dashboard and API share an origin, so there is no
  CORS to configure. The event stream gets its own location with buffering
  off; static assets with hashed names are cached for a year and
  `index.html` never, so a deploy is picked up on the next load. The CSP
  forbids inline scripts (the theme bootstrap moved to a file for this); API
  responses, including the Swagger UI, keep the API's own headers.
- **Client IPs behind the proxy.** Without configuration every request
  would appear to come from nginx, so per-IP login throttling would lock
  everyone out together. The API now believes `X-Forwarded-For` only from
  `TRUSTED_PROXIES`, which compose sets to nginx's fixed address on a
  dedicated network. A spoofed header from anywhere else is ignored, and
  nginx appends rather than replaces, so a client cannot claim another IP
  through it either.
- **SIGTERM, verified under load.** `http.Server.Shutdown` waits for active
  connections but never cancels them, and a dashboard's SSE stream never
  ends by itself: every `docker stop` would have waited the full 20 s
  timeout, force-closed and exited non-zero. Shutdown now marks the service
  draining, then closes the live-stream hub, which ends each stream cleanly
  while in-flight payment requests finish. Measured with 6 concurrent
  payment streams and an open SSE connection: drained in 0.15 s, exit code
  0, nothing left PENDING or PROCESSING, outbox empty, and the second API
  instance (started with `go run`) took over outbox publishing within a
  second. `stop_grace_period` (30 s) exceeds the shutdown timeout so Docker
  never escalates to SIGKILL mid-drain.
- **No default credentials anywhere.** Grafana refuses to start without
  `GRAFANA_ADMIN_PASSWORD` (checked in its entrypoint, because Compose
  interpolates `${VAR:?}` for every service whatever the profile, which would
  break the infrastructure-only stack).

### D28. Tokens are revocable: one indexed lookup per request *(after Phase 10, implemented)*
Stateless tokens meant a deactivated or demoted user kept their old powers
for up to an hour, and signing out only made the browser forget a token
that still worked. For a system that moves money, "remove this person's
access now" has to mean now.

**Two mechanisms, for two questions.**

- *Is the user still allowed in, with this role?* Each user has a
  `token_version`, stamped into every token as the `ver` claim. Changing the
  role or the active flag, or an admin's "revoke sessions", increments it, so
  every token issued before stops matching. The increment happens in the same
  `UPDATE` as the change, comparing new values against the row's old ones
  under its lock, so concurrent updates cannot both conclude "nothing
  changed" and skip it. Setting the values a user already has does not
  increment, so a no-op does not sign anyone out.
- *Did this one session sign out?* Signing out inserts the token's `jti` into
  `revoked_tokens` with the token's own expiry. One tab's sign-out leaves the
  user's other sessions alone, which a version bump could not do. Rows past
  their expiry are deleted by later sign-outs, so the table holds only
  signed-out tokens that would otherwise still work.

**The check.** After the signature is verified, one query reads the user's
`active`, `role` and `token_version` by primary key and probes
`revoked_tokens` by primary key. The token must match all of them, so a
token claiming a role the user no longer has fails even without a version
change. A user that does not exist is the same 401 as a bad signature.

**Fail closed, but say so.** If PostgreSQL cannot be reached the request
gets **503 SERVICE_UNAVAILABLE**, not 401: the client should retry, not
throw its token away. Nothing is accepted unchecked. This does not make the
API less available than before, because every authenticated route reads or
writes PostgreSQL anyway.

**Long-lived requests.** The live stream was authenticated once, when it
opened. The middleware now leaves a re-check function in the request, and
the stream calls it at every 15-second heartbeat, ending within one
heartbeat of a revocation. The console stops reconnecting on a 401 and
returns to sign-in.

**Admins cannot change themselves.** `PATCH /users/{id}` refuses the
caller's own ID with 409. That also guarantees at least one active admin
remains (the one making the change), without counting admins in a
transaction.

**Cost and alternatives.** One primary-key lookup per authenticated request
(well under a millisecond against a payment that takes hundreds) for
immediate revocation. Alternatives considered: a Redis denylist (fast, but
D23 makes Redis an accelerator that fails open, and revocation must not
fail open); caching session state in each instance (a revoked token would
work on other instances until the cache expires); shorter TTLs with refresh
tokens (still a window, and more moving parts). Tokens from before this
change carry no version and are refused once, so users sign in again after
the upgrade.

### D29. Alerts are delivered by Alertmanager, configured per environment *(after Phase 10, implemented)*
Phase 9 evaluated alert rules in Prometheus but sent them nowhere: someone
had to be looking at a page to learn that every gateway's breaker was open.
Prometheus now sends firing alerts to Alertmanager, which:

- **Groups** by alert and gateway, so an outage of `gateway_b` is one
  thread that repeats every 4 hours, not a message per evaluation.
  Critical alerts go out after 10 s and repeat hourly.
- **Inhibits** alerts another one already explains: `AllGatewaysOpen`
  silences the per-gateway breaker and failure alerts, and an open breaker
  silences the technical-failure alert for the same gateway, which caused
  it.
- **Silences** on demand during planned work, from its UI or from Grafana,
  which reads it as a data source.

The routing tree is the same everywhere; only the receivers differ. The
local file delivers nowhere (a workstation has no one to page). Production
copies `deploy/alertmanager.example.yml`, which sends email and Slack, and
selects it with `ALERTMANAGER_CONFIG`. The SMTP password and Slack webhook
URL are read from files in `deploy/secrets/` (git-ignored, mounted
read-only), never written into the config, because Alertmanager does not
expand environment variables. CI checks both files with `amtool`.

Two rules watch the alerting itself: `AlertmanagerDown` and
`AlertDeliveryFailing` (failed notifications, for example an expired SMTP
password). If Alertmanager is down these can only be seen on Prometheus's
and Grafana's pages; a second, external check (a dead man's switch) is what
a larger deployment would add.

### D8. Liveness vs readiness *(Phase 1, implemented)*
`/health/live` never touches dependencies, so a database outage does not cause
an orchestrator to restart healthy processes in a loop. `/health` runs every
registered dependency check **concurrently** with a per-check timeout and
returns 503 if any is down. During shutdown the instance reports `draining`
before it stops accepting connections, so load balancers stop sending new
payments while in-flight ones finish.

### D9. Errors never leak internals *(Phase 1, implemented)*
Domain code returns `apperror.Error` values with a stable `code`. Anything that
is not an `apperror.Error` becomes a generic `500 INTERNAL_ERROR`; the real
cause is logged with the request ID and never sent to the client. Panics are
recovered into the same envelope.

### D10. Request IDs are validated, not trusted *(Phase 1, implemented)*
Client-supplied `X-Request-ID` values are reused only if they match
`[A-Za-z0-9._-]{8,64}`; otherwise one is generated. IDs go into logs and
headers, so unvalidated values would allow log injection.

### D11. No transaction or connection is held across a gateway call *(Phase 2, implemented)*
A charge is three short transactions: INSERT (PENDING), CAS to PROCESSING,
CAS to SUCCESS/FAILED. The gateway call between the last two can take
seconds; holding a pooled connection for it would cap throughput at
`DB_MAX_CONNS` concurrent payments and turn a slow gateway into a database
outage. Each step is durable, so a crash leaves an accurate status behind.

### D12. Status changes are compare-and-set *(Phase 2, implemented)*
`UPDATE payments SET status = $to … WHERE id = $id AND status = $from`
checks and writes in one statement. Under concurrency PostgreSQL's row lock
serialises competing updates; exactly one matches, the rest see zero rows and
get `ErrStatusConflict`. An integration test races 20 goroutines (half trying
SUCCESS, half FAILED) at one payment and asserts exactly one wins. Every
transition appends to `payment_status_history` in the same transaction; that
table is append-only (UPDATE/DELETE/TRUNCATE are blocked by triggers).

### D13. Processing survives client disconnects *(Phase 2, implemented)*
Once the payment row exists, processing runs under
`context.WithoutCancel(requestCtx)` with its own gateway and DB deadlines. A
client that hangs up mid-charge would otherwise cancel the context and strand
the payment in PROCESSING. Request-scoped values (request ID, logger) are
kept, so logs stay correlated.

### D14. A declined payment is `201 Created`, not a 4xx *(Phase 2, implemented)*
The payment resource was created and reached a terminal state; the business
outcome is in `status` and `failure_code`. 4xx is reserved for requests that
were not accepted at all (validation, malformed JSON). This matches how
acquirer APIs report refusals and keeps "did my request work?" separate from
"was the card charged?".

### D15. Keyset pagination *(Phase 2, implemented)*
`GET /payments` pages on `(created_at, id)` with an opaque cursor, served by
composite indexes. `OFFSET` pagination slows down linearly with depth and
duplicates/skips rows when new payments arrive between page loads, which on a
payment system is constant. One extra row is fetched to compute `has_more`
instead of a `COUNT(*)`.

### D16. Defence in depth for card data and invariants *(Phase 2, implemented)*
Raw card data is refused at three layers: the JSON decoder rejects unknown
fields such as `card_number`/`cvv` with a specific message; validation
detects Luhn-valid PAN-shaped strings in tokens, descriptions and metadata;
and the `payment_token` column has a CHECK that only admits `tok_…` values.
Likewise every business invariant (positive amount, failure code iff FAILED,
gateway reference iff SUCCESS, processed_at iff terminal) is a CHECK
constraint, tested by inserting bad rows directly.

### D17. Migrations: embedded, forward-only, locked, checksummed *(Phase 2, implemented)*
SQL files are embedded into the binary. A Postgres advisory lock lets
several instances boot at once without racing; each migration and its
bookkeeping row commit together; an edited, already-applied migration is
detected by SHA-256 and refuses to run. Production defaults to
`DB_MIGRATE_ON_START=false` (run migrations as a deploy step).

### D18. Resume and stuck-payment recovery *(Phase 3, implemented)*
`Service.Resume` drives a payment from wherever it stopped: from PENDING
through the normal CAS, from PROCESSING by re-sending the charge with the
payment ID as the gateway's idempotency key (a capture that already happened
is reported back, not repeated). It is safe to call concurrently: CAS lets one
caller record the outcome, and losers return the current state.

A background `Recoverer` resumes payments that have sat in PENDING/PROCESSING
longer than `PAYMENT_RECOVERY_AFTER` (default 2m). This covers the Phase 2
gap where the gateway answered but the database write failed. Config
validation enforces `PAYMENT_RECOVERY_AFTER` and `IDEMPOTENCY_LEASE` ≥ gateway
timeout + 10s, so neither the worker nor a retry can take over a request that
is still legitimately running. The query uses a partial index containing only
non-terminal payments. Running the worker on several instances is redundant
but correct.

If `Resume` finds another worker mid-flight, the API answers **202 Accepted**
with the PROCESSING payment, and the idempotency key is unlocked so the
client's retry returns the final state once it is known.

### D19. Stateless JWTs with permission-based roles *(Phase 3, implemented)*
Access tokens are HS256 JWTs (issuer, audience, expiry required, algorithm
pinned to block `alg: none` and algorithm-confusion attacks). Phase 3 kept
verification free of any database lookup, so deactivation or a role change
took effect only at token expiry; D28 replaced that with a per-request
session check. The TTL stays short (1h default, 24h max). Handlers require
*permissions* (`payments:write`), and roles are permission sets in one
table.

Passwords are bcrypt (cost 12). Passwords over 72 bytes are rejected, not
silently truncated. Login returns one identical error for unknown email, wrong
password and deactivated account, and compares against a dummy hash for
unknown emails, so neither the message nor the timing reveals which emails
exist. The first admin comes from `BOOTSTRAP_ADMIN_*` env vars and is created
only when the users table is empty (safe when several instances boot at once).
There are no default credentials.

Login brute-force protection arrived in Phase 7 (D23); revocation before
expiry in D28.

## 4. Security model

- No real card data: payment methods are simulated tokens (`tok_visa_success`,
  `tok_decline_insufficient_funds`, ...; full list at
  `GET /api/v1/payment-methods`). PAN/CVV fields are rejected (D16).
  *(Phase 2, implemented)*
- JWT authentication with roles: `ADMIN` (everything, user management),
  `OPERATOR` (create payments, read), `VIEWER` (read-only). See D19.
  *(Phase 3, implemented)*
- All configuration through environment variables. The service refuses to
  start without `DATABASE_URL` and a ≥32-byte `JWT_SECRET`, and there are no
  default passwords anywhere. *(Phase 3, implemented)*
- `X-Forwarded-For` is not trusted by default, so client IPs used by fraud rules
  and login throttling cannot be spoofed; behind nginx only its address is
  trusted (`TRUSTED_PROXIES`, D27). *(Phases 1 and 9)*
- Containers run as non-root: the API on distroless (no shell, no package
  manager), the dashboard on unprivileged nginx with a Content-Security-Policy
  that forbids inline scripts. `/metrics` is on its own unpublished listener.
  *(Phase 9)*
