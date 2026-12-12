# GoPayCore API guide

How to use the API, with worked examples. The complete, generated schema
for every request and response is the OpenAPI spec: open `/swagger/` on a
running instance (`http://localhost:8088/swagger/index.html` with the
containers, `http://localhost:8090/swagger/index.html` with `go run`), or
read `backend/internal/apidocs/swagger.yaml`.

> GoPayCore is a simulation. It moves no money, and it rejects anything that
> looks like a real card number. Payment methods are test tokens.

## Conventions

| Topic | Rule |
|---|---|
| Base path | `/api/v1` |
| Format | JSON in and out; send `Content-Type: application/json` (otherwise **415**) |
| Money | Integers in **minor units**: `2599` is 25.99 USD, `500` is ¥500 (JPY has no minor unit). A decimal like `25.99` is rejected with a hint. |
| Currencies | USD, EUR, GBP, INR, JPY, SGD |
| IDs | Payments and refunds have UUIDv7 IDs (time-ordered) |
| Times | RFC 3339, UTC |
| Body size | 1 MiB at most (**413**) |
| Request ID | Every response carries `X-Request-ID`; send your own (8-64 letters, digits, `.`, `_` or `-`) to correlate logs |

## Authentication

Sign in for a bearer token (HS256 JWT, one hour by default):

```bash
curl -s http://localhost:8088/api/v1/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"email":"ops@example.com","password":"..."}'
```

```json
{
  "access_token": "eyJhbGciOi...",
  "token_type": "Bearer",
  "expires_at": "2026-12-01T13:00:00Z",
  "expires_in": 3600,
  "user": { "id": "...", "email": "ops@example.com", "role": "OPERATOR", "active": true }
}
```

Send it on every other call: `Authorization: Bearer <access_token>`.
`GET /api/v1/auth/me` returns the caller and their permissions.

Wrong email, wrong password and a deactivated account all return the same
**401**, so the API never reveals which emails exist. After 5 failures for
one email from one IP (or 50 from one IP) within 15 minutes, sign-in returns
**429** with `Retry-After`.

### Roles

| Permission | ADMIN | OPERATOR | VIEWER |
|---|:-:|:-:|:-:|
| `payments:read` (payments, analytics, live stream) | ✓ | ✓ | ✓ |
| `payments:write` (create payments) | ✓ | ✓ | |
| `refunds:write` | ✓ | ✓ | |
| `ledger:read` | ✓ | ✓ | ✓ |
| `fraud:read` | ✓ | ✓ | ✓ |
| `gateways:read` | ✓ | ✓ | ✓ |
| `gateways:manage` (fault injection) | ✓ | | |
| `users:manage` | ✓ | | |

A missing permission is **403**. Accounts are created by an admin
(`POST /api/v1/users`); the first admin comes from `BOOTSTRAP_ADMIN_*`.

### Signing out and revoking access

Tokens can be revoked before they expire, and revocation applies to the
very next request (the API checks each token's session in PostgreSQL):

| Call | Who | Effect |
|---|---|---|
| `POST /api/v1/auth/logout` | anyone signed in | **204**. This token stops working; the user's other sessions continue. |
| `PATCH /api/v1/users/{id}` with `{"role":"VIEWER"}` and/or `{"active":false}` | admin | **200** with the user. If anything actually changed, every session the user has ends. |
| `POST /api/v1/users/{id}/revoke-sessions` | admin | **204**. Every session ends; the account is otherwise unchanged (for a leaked token). |

Admins cannot change their own role or active flag (**409**), so the
account making the change always remains an active admin. Setting the
values a user already has changes nothing and signs nobody out. A revoked
token gets the same **401** as an expired one, and an open live stream
ends within one heartbeat (15 s). If the session cannot be checked because
the database is unavailable, the request gets **503** (retry), never a
pass.

## Idempotency

Every request that moves money (`POST /payments`, `POST /payments/{id}/refund`)
**requires** an `Idempotency-Key` header: a value unique to that one
logical operation (a UUID is ideal), reused unchanged when retrying it.

| What happens | Response |
|---|---|
| First request with the key | Processed normally |
| Retry after it completed | The original response, byte for byte, with `Idempotent-Replayed: true`. Nothing is charged twice. |
| Retry while the first is still running | **409** `REQUEST_IN_PROGRESS` with `Retry-After: 1` |
| Same key, different body or path | **422** `IDEMPOTENCY_KEY_REUSED` |
| First attempt failed validation (4xx) | The key is released: fix the body and retry with the same key |
| First attempt ended in 5xx or **202** | The key keeps its fingerprint; the retry resumes the same payment |

Keys are scoped to the signed-in user and replayable for 24 hours. The body
fingerprint ignores JSON formatting and key order, so re-serialising the
same payload still counts as the same request.

## Payments

### Create

```bash
curl -s http://localhost:8088/api/v1/payments \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $(uuidgen)" \
  -d '{
    "merchant_id": "mch_acme_store",
    "customer_id": "cus_1001",
    "amount": 2599,
    "currency": "USD",
    "payment_method": { "type": "CARD", "token": "tok_visa_success" },
    "description": "Order #1001",
    "metadata": { "order_id": "1001" }
  }'
```

The call screens the payment for fraud, routes it to a gateway and returns
the final outcome:

```json
{
  "id": "01938f6e-8a52-7c1e-9d4b-2f6a1c3e5b7d",
  "merchant_id": "mch_acme_store",
  "customer_id": "cus_1001",
  "amount": 2599,
  "currency": "USD",
  "status": "SUCCESS",
  "payment_method": { "type": "CARD", "token": "tok_visa_success", "brand": "visa" },
  "gateway": "gateway_a",
  "gateway_reference": "gateway_a_...",
  "gateway_fee": 72,
  "platform_fee": 105,
  "refunded_amount": 0,
  "description": "Order #1001",
  "metadata": { "order_id": "1001" },
  "version": 3,
  "created_at": "2026-12-01T12:00:00.000Z",
  "updated_at": "2026-12-01T12:00:00.094Z",
  "processed_at": "2026-12-01T12:00:00.094Z"
}
```

| Status code | Meaning |
|---|---|
| **201** with `status: SUCCESS` | Captured: fees computed, ledger journal posted |
| **201** with `status: FAILED` | Declined by the issuer, blocked by fraud screening, or every gateway failed. `failure_code` says which (`insufficient_funds`, `card_declined`, `fraud_blocked`, `gateway_timeout`, ...). A decline is a valid outcome, not an API error. |
| **202** with `status: PROCESSING` | Another worker is finishing it. Retry with the same key for the final state. |
| **503** `SERVICE_UNAVAILABLE` | The outcome could not be recorded yet (database or fraud store briefly unavailable). Retry with the same key; the recovery worker also finishes it within minutes. |

Merchants: `mch_acme_store`, `mch_bluebird_travel`, `mch_nimbus_cloud`, and
`mch_suspended_demo` (always rejected). Test tokens and their outcomes:
`GET /api/v1/payment-methods`. For example `tok_visa_success`,
`tok_decline_insufficient_funds`, `tok_decline_card_declined`,
`tok_error_gateway_timeout`, `tok_upi_success`.

### Read and list

`GET /api/v1/payments/{id}` returns the payment with its `status_history`
(append-only audit trail), `attempts` (each gateway call, including
failovers), `refunds` and `fraud` assessment.

`GET /api/v1/payments` lists newest first. Filters: `status` (comma-separated),
`merchant_id`, `customer_id`, `currency`, `min_amount`, `max_amount`,
`created_from`, `created_to` (RFC 3339), `q` (payment ID, customer prefix or
description text), `limit` (1-100, default 25).

Lists use **keyset pagination**: follow `pagination.next_cursor` while
`pagination.has_more` is true. Pages stay stable while new payments arrive,
and deep pages cost the same as the first.

```json
{ "data": [ ... ], "pagination": { "limit": 25, "has_more": true, "next_cursor": "eyJ0IjoiMjAyNi0..." } }
```

### Refund

```bash
curl -s http://localhost:8088/api/v1/payments/$ID/refund \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $(uuidgen)" \
  -d '{"amount": 1000, "reason": "customer returned item"}'
```

Omit the body to refund everything still refundable. Partial refunds may
repeat until the payment is fully refunded; the payment moves to
`PARTIALLY_REFUNDED`, then `REFUNDED`. Each refund goes to the gateway that
captured the payment and posts a balancing ledger journal. An amount above
the remainder is **422**; refunding a payment that was never captured is
**409**.

## Fraud, ledger, gateways, analytics

| Endpoint | Returns |
|---|---|
| `GET /fraud/alerts` | MEDIUM and HIGH risk payments with the rules that fired and why. Filters: `level`, `merchant_id`, `customer_id`, `since`; keyset-paginated. |
| `GET /ledger/accounts` | Account balances, optionally for one `currency` |
| `GET /ledger/entries` | Ledger lines by `account`, `payment_id`, `kind` (`PAYMENT_CAPTURE`, `REFUND`), `currency`; keyset-paginated |
| `GET /ledger/reconciliation` | Seven invariant checks (journals balance, balances match entries, trial balance zero, captures and refunds booked exactly once, ...) with violation samples |
| `GET /gateways` | Each gateway's routing score breakdown, circuit breaker, live estimates and 24-hour statistics |
| `PUT /gateways/{name}/simulation` | Fault injection for a simulated gateway: `{"outage": true}`, `{"failure_rate": 0.3}`, `{"extra_latency_ms": 800}` (admin) |
| `GET /analytics/overview?hours=24` | Dashboard figures: totals, success rate, p95, per-currency volume and fees, an hourly series, gateway share, top failure codes (`hours` 1-168) |

## Live event stream

`GET /api/v1/events/stream` is a Server-Sent Events stream of
`PaymentCreated`, `PaymentProcessed`, `PaymentFailed`, `FraudDetected` and
`PaymentRefunded`, delivered from the Kafka consumer:

```
id: 01938f6e-...
event: PaymentProcessed
data: {"id":"01938f6e-...","type":"PaymentProcessed","aggregate_id":"...","occurred_at":"...","data":{...}}
```

A comment line arrives every 15 seconds as a heartbeat, and the caller's
session is re-checked at each one: after a sign-out, deactivation or role
change the stream ends, and reconnecting gets **401**. The browser's
`EventSource` cannot send an `Authorization` header, so read the stream with
`fetch()` (as the dashboard does) or `curl -N`. The stream is live only: a
reconnecting client starts from now, and Kafka plus the `event_log` table
are the durable record.

## Errors

Every error has the same shape. Branch on `code`, never on `message`:

```json
{
  "error": {
    "code": "VALIDATION_FAILED",
    "message": "request validation failed",
    "details": [{ "field": "amount", "issue": "must be an integer in minor units (e.g. 2599 for 25.99), not a decimal" }],
    "request_id": "6f1c2a9e0b..."
  }
}
```

| Code | HTTP | When |
|---|---|---|
| `INVALID_REQUEST` | 400 | Malformed JSON, bad path parameter |
| `IDEMPOTENCY_KEY_REQUIRED` / `IDEMPOTENCY_KEY_INVALID` | 400 | Missing or malformed `Idempotency-Key` |
| `UNAUTHORIZED` | 401 | Missing, expired or invalid token; failed sign-in |
| `FORBIDDEN` | 403 | The role lacks the permission |
| `NOT_FOUND` | 404 | Unknown payment, gateway or route |
| `METHOD_NOT_ALLOWED` | 405 | Wrong HTTP method for the route |
| `CONFLICT` | 409 | Refund on a payment in the wrong status; duplicate user email |
| `REQUEST_IN_PROGRESS` | 409 | The same idempotency key is still being processed |
| `PAYLOAD_TOO_LARGE` | 413 | Body over 1 MiB |
| `UNSUPPORTED_MEDIA_TYPE` | 415 | Body not sent as JSON |
| `VALIDATION_FAILED` | 422 | Field errors, listed in `details` |
| `IDEMPOTENCY_KEY_REUSED` | 422 | Key already used for a different request |
| `RATE_LIMITED` | 429 | Too many writes or sign-in failures; honour `Retry-After` |
| `INTERNAL_ERROR` | 500 | A bug. The message never includes internals; quote `request_id` |
| `SERVICE_UNAVAILABLE` | 503 | A dependency is down; retry (with the same idempotency key for writes) |

## Rate limits

Payment and refund creation are limited per user (120 per minute by default,
`WRITE_RATE_LIMIT_PER_MINUTE`). Responses carry `X-RateLimit-Limit` and
`X-RateLimit-Remaining`; a **429** adds `Retry-After` in seconds. Limits are
enforced in Redis and fail open: if Redis is unavailable, requests are
allowed rather than rejected, since every correctness guarantee lives in
PostgreSQL.

## Health

| Endpoint | Use |
|---|---|
| `GET /health/live` | Liveness: the process is serving. Never checks dependencies. |
| `GET /health` | Readiness: Postgres, Redis, Kafka and the outbox relay, checked concurrently. **503** while any is down or while the instance is draining for shutdown. |

Metrics for Prometheus are not on the API port; see `METRICS_ADDR` in the
deployment guide.
