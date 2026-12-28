# Switchyard

A payment processing and fraud detection platform written in Go: a working
simulation of the infrastructure behind a card processor. Payments are
idempotent end to end, screened for fraud before any gateway is called,
routed across three gateways with failover and circuit breakers, booked in a
database-enforced double-entry ledger, and published as events through a
transactional outbox to Kafka. A React operations console and a Grafana
dashboard show it all live.

The name comes from the industry's term for the system that routes card
transactions, a *payment switch*, and from the console, which is drawn as a
railway yard. Inside the code the service is called **GoPayCore**: that is
the name on its metrics (`gopaycore_*`), containers and configuration.

> **Simulation only.** GoPayCore moves no real money and never accepts or
> stores card numbers or CVVs: payment methods are test tokens, and anything
> that looks like a real card number is rejected.

![The console during a simulated outage of gateway_b: its breaker opens on the routing yard, the sidebar counts it as down, and the overview leads with it](docs/images/console-outage.gif)

**[Watch the full walkthrough](docs/images/console-demo.mp4)** (70 seconds,
MP4): signing in, the overview, a simulated outage started from the Gateways
page, the overview after it, the dark theme and the console on a phone. What
the recording leaves out is under [Demo](#demo).

## Highlights

- **No double charges, by construction.** Every write needs an
  `Idempotency-Key`; retries replay the original response byte for byte, and
  a UNIQUE constraint on the payment backs up the key table. 30 concurrent
  requests with one key create exactly one payment.
- **Books that cannot go wrong quietly.** Every capture and refund posts a
  balanced journal in the same transaction as the payment's status change.
  PostgreSQL itself rejects unbalanced or edited journals, and seven
  reconciliation checks prove the books against payments and refunds.
- **Routing that survives outages.** Gateways are scored on success rate,
  latency and fee; technical errors fail over, declines and timeouts never
  do (a timeout may have charged). A gateway outage injected live produced
  zero failed payments.
- **Events that are never lost.** Events are written in the same transaction
  as the change they describe and relayed to Kafka by a single elected
  leader: 60 payments made with Kafka stopped, all 120 events delivered after
  it returned.
- **Measured, then fixed.** A load test found captures queuing on one hot
  ledger row and returning 503 at about 75 payments/s. Removing that row lock
  took throughput to **114 payments/s with zero errors** and p99 from 983 ms
  to 583 ms ([why](docs/architecture.md#d22-lock-ordering-in-the-ledger-and-a-deadlock-the-tests-caught-phase-4)).
- **Operable.** Prometheus metrics counted exactly once per outcome, nine
  alert rules delivered by Alertmanager (email and Slack) with a runbook,
  graceful shutdown verified under load (0.15 s, nothing left
  half-processed), backups that are restored and reconciled to be trusted,
  and a production setup with automatic HTTPS.
- **Access that can be taken away.** Signing out, deactivating a user or
  changing their role ends their sessions on the very next request, live
  streams included, not when the token expires.

## Quick start

Requirements: Docker with Compose v2.24+, and Go 1.26+ for the demo tools.

```bash
cp .env.example .env     # then set POSTGRES_PASSWORD (in both URLs), JWT_SECRET (openssl rand -hex 32),
                         # BOOTSTRAP_ADMIN_PASSWORD and GRAFANA_ADMIN_PASSWORD
docker compose --profile app --profile monitoring up -d --build
cd backend && go run ./cmd/seed -url http://localhost:8088     # demo traffic and fraud scenarios
```

| URL | What |
|---|---|
| http://localhost:8088 | Operations console. Sign in with `BOOTSTRAP_ADMIN_EMAIL` / `BOOTSTRAP_ADMIN_PASSWORD`. |
| http://localhost:8088/swagger/index.html | Interactive API documentation |
| http://localhost:9090 | Prometheus: targets and alerts |
| http://localhost:9093 | Alertmanager: grouped alerts and silences |
| http://localhost:3300 | Grafana (`admin` / `GRAFANA_ADMIN_PASSWORD`), GoPayCore dashboard as home |

To watch failover, open Gateways in the console and press **Simulate
outage** on a gateway while traffic runs (`go run ./cmd/loadtest` keeps it
steady). Expect its breaker to take a while to open: once the gateway starts
failing, the router sends it little traffic, so the failures that trip the
breaker arrive slowly. In the recordings it took 17 and 39 seconds.

## Demo

The video and the GIF at the top are recordings of this repository's console
against a local stack, with traffic from `cmd/seed` and `cmd/loadtest`. What
they leave out:

- **One cut.** After **Simulate outage** is pressed, the wait for the breaker
  to open (about 15 seconds) is cut, and the video says so where it happens.
- **Synthetic, compressed traffic.** Every payment was made minutes before the
  recording, so *Payments per hour* shows a single bar, and the success rate
  of about 87% comes from the seed's deliberate declines and fraud scenarios,
  not from a real merchant's mix.
- **US formats.** The recording shows US number and time formats; the console
  follows the browser's locale.

![Grafana dashboard during a gateway outage](docs/images/grafana.png)

**Grafana**, during an injected gateway_b outage: the breaker opens and
traffic moves to the others.

## Architecture

```mermaid
flowchart LR
    C[Clients and console] -->|HTTPS| E[Caddy / nginx]
    E --> API

    subgraph API["API (Go, one binary)"]
        direction TB
        IDEM[Idempotency] --> PAY[Payment engine]
        PAY --> FR[Fraud screening]
        PAY --> RT[Router<br/>scores, failover, breakers]
        RT --> GW[Gateways A · B · C]
        PAY --> LED[Ledger]
        REL[Outbox relay<br/>leader-elected]
        CON[Consumer] --> HUB[Live stream]
    end

    PAY & LED -->|one transaction| PG[(PostgreSQL)]
    REL -->|poll| PG
    REL --> K[[Kafka]] --> CON
    CON --> PG
    IDEM & FR -.-> R[(Redis<br/>rate limits, fast locks)]
    P[Prometheus] -. /metrics .-> API
    G[Grafana] --> P
```

A modular monolith: one deployable binary whose packages have one-way
dependencies, sharing nothing in memory between instances, so it can scale
out behind a load balancer. PostgreSQL is the source of truth for every
guarantee; Redis only accelerates (and fails open), and Kafka carries events
that are already safe in the outbox. The reasoning behind each of these
choices is written up as numbered decisions in
[docs/architecture.md](docs/architecture.md).

## Features

**Payments.** `POST /api/v1/payments` validates, screens, routes and charges,
and returns the final state. The state machine
(`PENDING → PROCESSING → SUCCESS | FAILED`, then `PARTIALLY_REFUNDED`,
`REFUNDED`) moves only by compare-and-set, each step writing an append-only
audit row. No database connection is held during a gateway call; processing
continues if the client disconnects; a recovery worker finishes any payment
left in flight by a crash. Money is integer minor units throughout. History
has filters, free-text search and keyset pagination.

**Idempotency.** Required on every write. Replays are byte-identical
(`Idempotent-Replayed: true`); a concurrent duplicate gets `409` with
`Retry-After`; the same key with a different body gets `422`. A lease lets a
retry take over a request that died mid-flight. Redis adds a fast in-flight
lock; PostgreSQL keeps every guarantee without it.

**Fraud screening.** Nine explainable rules (velocity, card testing, many
cards, high and anomalous amounts, large first purchase, round amounts,
daily volume) score each payment before any gateway call. LOW passes, MEDIUM
is processed and alerted, HIGH is blocked and never charged. Each verdict is
decided once and stored with every rule's points and a readable reason; if
screening is unavailable, payments wait rather than being charged unscreened.

**Routing.** Three simulated gateways with real trade-offs (fast; cheapest
but flaky; most reliable but priciest). Score = 0.6 × reliability +
0.15 × speed + 0.25 × cost, from moving estimates, with 5% exploration. Each
gateway has a circuit breaker (ratio or consecutive failures, single probe
after cooldown). Every call is recorded, so a payment shows its exact path:
`gateway_a: error → gateway_c: approved`. Admins can inject outages, error
rates and latency through the API.

**Ledger and refunds.** A capture books four lines (gateway clearing,
gateway fees, merchant payable, platform revenue); a refund books its
reversal. Debits equal credits, checked at commit by deferred constraint
triggers; entries are append-only; one currency per journal, by composite
foreign keys; one journal per capture or refund, by unique indexes. Partial
and full refunds reserve their amount under a row lock first, so concurrent
refunds can never exceed the captured amount. Reconciliation runs seven
checks against one consistent snapshot.

**Events.** `PaymentCreated`, `PaymentProcessed`, `PaymentFailed`,
`FraudDetected` and `PaymentRefunded` go through a transactional outbox to
Kafka, keyed by payment so each payment's events stay in order. An
idempotent consumer group records them, dead-letters poison messages, and
feeds a Server-Sent Events stream for the console.

**Security.** JWT authentication with ADMIN, OPERATOR and VIEWER roles and
per-route permissions; tokens revocable at once (sign-out per session,
deactivation, role changes and forced sign-out end sessions on the next
request, checked in PostgreSQL and failing closed); bcrypt passwords; uniform login errors and
constant-time checks so emails cannot be enumerated; login throttling per
account and IP; per-user write limits; no default credentials anywhere;
validated configuration; an error envelope that never leaks internals;
`X-Forwarded-For` believed only from configured proxies. Containers run as
non-root (distroless API, unprivileged nginx) behind a strict
Content-Security-Policy.

**Console.** React 19, TypeScript, Tailwind 4 and Recharts. Six pages:
Overview, Transactions, Fraud, Gateways, Ledger and System health. The
overview opens with what needs someone now, worked out from live data: a
gateway whose breaker is open or recovering, a success rate under the 90%
target, payments sent for fraud review, an offline event stream. Each comes
with a link to where it is dealt with, and the sidebar counts waiting work on
every page. Designed as a railway signal box rather than an admin template:
signal lamps for state (always with a text label), a live routing yard on the
Gateways page where each payment event runs down its gateway's track, and a
reconciliation seal on the ledger. A light theme (slate beside a navy
sidebar) and a dark theme, with every text colour pair at 4.5:1 or more and
colour-blind-safe chart palettes; responsive to phone width,
keyboard-reachable, reduced motion respected.

**Observability.** Prometheus metrics on their own listener: HTTP traffic by
route template, payments by outcome, gateway calls and latency, breaker
state and routing score, fraud decisions, idempotency replays, outbox
backlog, Kafka consumer and live-stream counts. Nine alert rules, grouped,
de-duplicated and delivered by Alertmanager (email and Slack in production,
silences from its UI or Grafana), a 31-panel Grafana dashboard provisioned
as code, JSON logs with a request ID
from the edge to the payment engine, and `/health` reporting each dependency.

## Performance

Measured on a laptop (Docker Desktop on Windows, everything on one machine,
production configuration behind HTTPS), so treat the numbers as relative
rather than as a server's capacity.

**Load test**, 60 seconds, 32 concurrent clients, through Caddy (HTTPS),
nginx and the API (`go run ./cmd/loadtest`):

| | Before the ledger fix | After |
|---|---|---|
| Payments | 74.7/s, 21 × 503 (0.5%) | **113.8/s, no errors** |
| Payment latency p50 / p95 / p99 | 308 / 678 / 983 ms | **240 / 486 / 583 ms** |
| Payment latency max | 9.7 s | **0.78 s** |
| Reads (`GET /payments/:id`) p50 / p99 | 14 / 135 ms | 14 / 76 ms |

Payment latency includes the simulated gateway call, which takes 40-400 ms
by design; reads show the API's own overhead. After the run, all seven
reconciliation checks passed over 10,164 journals and 40,656 entries, with
no payment left in flight.

| Other measurements | |
|---|---|
| Graceful shutdown during load with an open live stream | 0.15 s, exit 0, nothing half-processed |
| Events with Kafka stopped for 60 payments | 120 of 120 delivered after restart |
| Posting a capture journal (`BenchmarkPostCapture`) | 11.8 ms, almost all of it the durable commit |
| Payment engine, in-memory stores (`BenchmarkCreatePayment`) | 0.38 ms per payment |
| Memory, whole stack under load | about 1.1 GB (Kafka 450 MB, Postgres 210 MB, API 53 MB) |
| Images | API 84 MB (distroless), console 93 MB (nginx) |

## Testing

```bash
docker compose up -d                                # Postgres, Redis and Kafka
cd backend && GOPAYCORE_REQUIRE_DB=1 go test -race ./...
cd ../frontend && npx tsc -b && npx oxlint src && npx vite build
```

**249 tests** (including subtests) run under the race detector against
real PostgreSQL, Redis and Kafka. Each test gets its own schema, key prefix
and topic, so packages run in parallel. `GOPAYCORE_REQUIRE_DB=1` makes a
missing service a failure instead of a silent skip. CI
(`.github/workflows/ci.yml`) runs the same suite, the console checks, both
image builds and config validation. Highlights of what is tested:

- **Money safety:** 30 concurrent requests with one idempotency key create
  one payment; 20 concurrent refunds against one payment, exactly 10
  succeed; a 20-way compare-and-set race on one payment, exactly one
  transition wins; a crash mid-payment finished by the retry.
- **Ledger:** the database refusing unbalanced, empty and edited journals;
  50 concurrent postings with exact balances and no deadlocks;
  reconciliation catching entries planted with the database's own guards
  switched off.
- **Routing:** failover only on technical errors; a breaker admitting
  exactly one probe under 100 concurrent callers; a live outage through the
  API with zero failed payments.
- **Events:** outbox atomicity, ordered relay with retry and dead-lettering,
  leader election, and a real Kafka round trip de-duplicated to exactly one
  row per event.
- **Fraud, auth, security:** every rule's threshold and reason, assessments
  decided once, token tampering (`alg: none`, forged role, expiry), uniform
  login errors, card numbers never accepted or echoed; revocation by
  sign-out, deactivation and role change taking effect on the next request,
  20 concurrent role flips never reviving an old token, a live stream ended
  by revocation, and a 503 rather than a pass when sessions cannot be
  checked.
- **Operations:** metrics counting each outcome once, proxy trust, shutdown
  ending live streams, migrations safe for concurrent instances.

## Development

Run the API and console outside containers, against the infrastructure:

```bash
docker compose up -d                       # Postgres (5434), Redis (6380), Kafka (9094)
cd backend && go run ./cmd/api             # reads ../.env, migrates, serves :8090 (HTTP_ADDR)
npm --prefix frontend install
npm --prefix frontend run dev              # http://localhost:5173, proxies /api to :8090 (VITE_API_TARGET)
```

| Tool | |
|---|---|
| `go run ./cmd/seed -url <api>` | Realistic traffic across merchants, currencies and outcomes, deliberate retries, and scripted fraud scenarios |
| `go run ./cmd/loadtest -url <api> -duration 60s -c 32 -users 16` | Throughput and latency percentiles per operation |
| `-cacert <file>` (both tools) | Trust an extra CA, e.g. Caddy's local CA when rehearsing HTTPS |
| `python infra/grafana/tools/build_dashboard.py infra/grafana/dashboards/gopaycore.json` | Regenerate the Grafana dashboard |
| `swag init -g cmd/api/main.go -o internal/apidocs --outputTypes go,json,yaml --parseInternal` | Regenerate the OpenAPI spec (in `backend/`, swag v1.16.4) |

## Documentation

| | |
|---|---|
| [docs/api.md](docs/api.md) | Using the API: authentication, idempotency, payments, refunds, pagination, errors, rate limits, the live stream |
| [docs/architecture.md](docs/architecture.md) | System design, data model, and 29 numbered engineering decisions with their reasoning |
| [docs/deployment.md](docs/deployment.md) | Production on one server: HTTPS, alert delivery, backups, updates, rollback, security checklist |
| [docs/runbook.md](docs/runbook.md) | Every alert and what to do about it; routine operations |
| `/swagger/` on a running instance | Generated OpenAPI reference (`backend/internal/apidocs/swagger.yaml`) |

## Repository layout

```
backend/
  cmd/api/              the API (serve | migrate | healthcheck)
  cmd/seed/             demo traffic and fraud scenarios
  cmd/loadtest/         load generator with latency percentiles
  migrations/           embedded, forward-only SQL migrations
  internal/
    api/                routes and HTTP handlers
    payment/            payment engine: model, state machine, validation, refunds, recovery
    payment/pgstore/    PostgreSQL store
    idempotency/        Idempotency-Key middleware and store
    fraud/              risk engine, features query, assessments, alerts
    routing/            router, circuit breakers, gateway statistics
    gateway/            simulated gateways (latency, fees, fault injection)
    ledger/             double-entry journals, posting, reconciliation
    fees/               fee schedules (integer, round half up)
    events/             outbox, relay, Kafka publisher and consumer, live hub
    analytics/          dashboard aggregates
    metrics/            Prometheus collectors and hooks
    auth/               passwords, JWTs, roles, users
    redisx/             rate limiter, login guard, idempotency fast lock
    config/  database/  health/  server/  middleware/  httpx/  apperror/  logger/  ...
  tests/                end-to-end API tests
frontend/               React console (Vite); nginx.conf and Dockerfile for the image
infra/                  Postgres init, Prometheus config and alerts, Alertmanager, Grafana provisioning
deploy/                 Caddyfile, production env and Alertmanager templates, backup and restore scripts
docs/                   API guide, architecture, deployment, runbook, demo recordings
docker-compose.yml      local stack (profiles: app, monitoring)
docker-compose.prod.yml production overlay (Caddy, no published internals, limits)
```

## Honest limits

What this project is not, and where it falls short.

**The system**

- Nothing here has carried real traffic. The gateways are simulators, the
  demo and test traffic comes from `cmd/seed` and `cmd/loadtest`, and the
  performance figures were measured on one laptop.
- A single-server deployment is one
  failure domain (one Postgres, one Kafka broker, one API container). The
  application is built to scale out (stateless instances, a leader-elected
  relay, a shared consumer group, migrations as a separate step); the
  deployment guide says what changes for real traffic.
- Account balances are summed from ledger entries when read. That stays
  fast into the millions of entries; beyond that it would need periodic
  balance snapshots.
- Alertmanager runs once on the same server it watches: if the whole server
  goes down, nothing is sent. An external dead man's switch would cover
  that.
- User management (creating users, roles, deactivation) is through the API
  and Swagger; the console has no page for it yet.

**The console**

- It has no automated tests. The backend's 249 tests stop at the API; the
  console is checked by the type checker, the linter, a production build and
  by hand in a browser.
- "Sent for fraud review" counts medium-risk alerts. There is no review
  workflow: an alert cannot be marked as reviewed, so the count only falls
  as alerts leave the 24-hour window.
- The 90% success target is a constant in the console (`TARGET_SUCCESS` in
  `frontend/src/pages/Overview.tsx`), not a setting, and no Prometheus alert
  watches the same figure.
- The overview covers the last 24 hours with no comparison against the
  previous period: the analytics API does not return one.
- Live events start when the page opens. The stream has no replay, so a
  freshly opened page waits for new events, and a slow client can miss some.
- Merchant names are a fixed list of the four demo merchants
  (`frontend/src/lib/format.ts`); any other merchant shows its ID.

## Troubleshooting

**A page shows a different app, or a container port is unreachable.**
Something else holds that host port. Docker Desktop's built-in Kubernetes
can hold ports for `LoadBalancer` services without `netstat` showing them,
and Docker then leaves the container's port unpublished without an error;
`kubectl get svc -A` lists them. Move ours with `WEB_PORT`,
`PROMETHEUS_PORT`, `GRAFANA_PORT`, or `HTTP_ADDR` for the API.

**`cannot find package` while the package is plainly there.** The
repository is in a OneDrive-synced folder with Files On-Demand: OneDrive
turns files into cloud reparse points, which Go skips. Keep the repository
outside OneDrive.

**Tests say `ok` but seem too fast.** Integration tests skip when their
service is not configured. Run with `GOPAYCORE_REQUIRE_DB=1`.

**Tests fail with `migrate: acquire lock: timeout`.** Each test migrates its
own schema, and migrations take turns behind one lock with a 30-second
limit. On a busy machine, with every package running at once, the queue can
outlast it. Run one package at a time (`go test -p 1 ./...`).

## How it was built

In ten phases, each runnable and tested before the next began:

| Phase | Scope |
|---|---|
| 1 | Go service foundation: configuration, logging, errors, health, graceful shutdown |
| 2 | PostgreSQL and the payment engine |
| 3 | Idempotency, concurrency, authentication and roles |
| 4 | Double-entry ledger and refunds |
| 5 | Fraud detection |
| 6 | Intelligent routing across gateways A, B and C |
| 7 | Redis and Kafka: rate limits, transactional outbox, event stream |
| 8 | React operations console |
| 9 | Containers, Prometheus, Grafana, CI |
| 10 | Production deployment, load testing, documentation |

After phase 10, the two gaps it left were closed: tokens became revocable
before expiry ([D28](docs/architecture.md#d28-tokens-are-revocable-one-indexed-lookup-per-request-after-phase-10-implemented)),
and alerts are delivered by Alertmanager ([D29](docs/architecture.md#d29-alerts-are-delivered-by-alertmanager-configured-per-environment-after-phase-10-implemented)).

## License

[MIT](LICENSE)
