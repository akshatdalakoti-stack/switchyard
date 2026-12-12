# GoPayCore runbook

What each alert means and what to do about it, plus routine operations.
Commands assume the production setup from [deployment.md](deployment.md),
run from the repository directory with `COMPOSE_FILE` and `COMPOSE_PROFILES`
exported. `psql` below means:

```bash
docker compose exec postgres sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB"'
```

First stops for any incident:

- **Grafana** (`/grafana/`, dashboard "GoPayCore"): payments, gateways,
  fraud, API and the event pipeline on one page.
- **Readiness:** `curl -s https://$DOMAIN/health` names the dependency that is down.
- **Logs:** `docker compose logs --since 15m api | grep -E '"level":"(ERROR|WARN)"'`.
  Every request line carries `request_id`, which clients also receive in
  `X-Request-ID` and in error bodies.

## Alerts

Alerts are defined in `infra/prometheus/alerts.yml` and listed at
`http://localhost:9090/alerts`; Alertmanager groups and delivers them (email
and Slack, once configured: [deployment.md](deployment.md#alerts)) and shows
them with their silences at `http://localhost:9093`. Both are reached
through the SSH tunnel.

To silence an alert during planned work (a gateway taken out on purpose),
create a silence in Alertmanager's UI or in Grafana under Alerting →
Silences, choosing the Alertmanager data source. Give it an end time and a
comment saying why.

### GoPayCoreAPIDown (critical)

No API instance has answered a scrape for a minute.

1. `docker compose ps api`: is it running, restarting, unhealthy?
2. `docker compose logs --tail 100 api`. A configuration error at start-up
   is printed as `gopaycore: invalid configuration: ...` with every problem
   listed; fix `.env` and `docker compose up -d`.
3. If the API is up but Prometheus cannot reach it, check
   `docker compose ps prometheus` and the target page
   (`/targets`). The `host` target is expected to be down on a server.

Clients retrying with the same `Idempotency-Key` are safe throughout.

### HighServerErrorRate (critical)

More than 5% of requests are failing with 5xx for 5 minutes.

1. Grafana, "API requests by status class" and "API latency p95 by route":
   which route?
2. `curl -s https://$DOMAIN/health`: a 503 there names the dependency
   (`postgres`, `redis`, `kafka`, `outbox`).
3. Logs at ERROR level give the cause; `INTERNAL_ERROR` responses are bugs
   and the log line with the same `request_id` has the detail.

`SERVICE_UNAVAILABLE` (503) on writes means the outcome could not be
recorded yet: the payment stays PENDING or PROCESSING and the recovery
worker finishes it within `PAYMENT_RECOVERY_AFTER` (2 minutes) once the
dependency is back. No manual repair is needed.

### GatewayTechnicalFailures (warning)

Over 20% of one gateway's calls end in an error or timeout.

Routing already reacts: the gateway's score falls and the circuit breaker
opens if it keeps failing, so traffic fails over to the others. Declines
are not counted here, since they are the issuer's answer, not a fault.

1. Grafana, "Technical failure rate" and "Gateway latency p95".
2. `GET /api/v1/gateways` shows the breaker and whether fault injection
   (`simulation`) is switched on. On a demo server someone may have left an
   outage simulation enabled; clear it with
   `PUT /api/v1/gateways/{name}/simulation` and `{"outage": false, "failure_rate": 0, "extra_latency_ms": 0}`.

### GatewayCircuitOpen (warning) and AllGatewaysOpen (critical)

One breaker is open: that gateway gets no traffic except one probe every
15 seconds, and recovers automatically when a probe succeeds. Nothing to do
unless it stays open.

All breakers open: payments cannot be charged. They fail with
`gateway_error` and are not charged (no money moves, so retrying later is
safe). Check the gateways as above; once one recovers, routing resumes on
its own.

### OutboxBacklog (warning)

Events have been waiting more than 60 seconds to be published to Kafka.
Payments are unaffected (events are safe in the `outbox_events` table, in
the same transactions as the payments), but the live dashboard and the
event log are behind.

1. `curl -s https://$DOMAIN/health`: is `kafka` down?
2. `docker compose logs --since 10m api | grep outbox`: the relay logs each
   failed publish with its error and backs off up to 30 seconds.
3. Is a relay leader elected? Exactly one instance logs
   `outbox relay: elected leader`; if that instance is stuck, restarting it
   hands leadership to another (`docker compose restart api` on a single
   server).

When Kafka returns, the backlog drains in order, oldest first.

**Dead-lettered events.** An event Kafka permanently rejects 5 times is set
aside so it stops blocking the queue:

```sql
SELECT id, event_type, attempts, last_error, created_at
FROM outbox_events WHERE dead_at IS NOT NULL ORDER BY seq;
-- after fixing the cause, requeue one:
UPDATE outbox_events SET dead_at = NULL, attempts = 0 WHERE id = '...';
```

On the consumer side, messages that cannot be processed go to the
`gopaycore.payment-events.dlq` topic (see Grafana, "Kafka consumer").

### AlertmanagerDown (critical) and AlertDeliveryFailing (critical)

Alerts are not reaching anyone. These show on Prometheus's Alerts page and
in Grafana, not by email or Slack, because the thing that would send them is
what failed.

1. `docker compose ps alertmanager` and `docker compose logs --since 30m alertmanager`.
2. For delivery failures the log names the integration (`email`, `slack`)
   and the error. Usual causes: an expired or rotated SMTP password, a Slack
   webhook that was revoked. Update the file in `deploy/secrets/`, then
   `docker compose restart alertmanager`.
3. Check the config after any edit:
   `docker run --rm -v "$PWD/deploy:/cfg:ro" --entrypoint amtool prom/alertmanager:v0.35.1 check-config /cfg/alertmanager.yml`.

### SlowPayments (warning)

p95 time from creation to final status has exceeded 2 seconds for 10
minutes. Normal is well under a second; the gateways themselves take 40-400 ms.

1. Grafana, "Gateway latency p95": a slow gateway (or injected
   `extra_latency_ms`)? Routing shifts traffic away from slow gateways
   within minutes, since speed is part of the score.
2. "Processing time" p99 near 3 seconds means attempts are hitting the
   per-attempt gateway timeout and failing over.
3. Postgres: `SELECT count(*) FROM pg_stat_activity WHERE state <> 'idle';`
   and `docker stats` for CPU or memory pressure.

## Routine operations

### Create, change or deactivate users

As an admin, through the API (or Swagger at `/swagger/`). Roles are
`ADMIN`, `OPERATOR` and `VIEWER`.

- Create: `POST /api/v1/users` with email, password and role.
- Change role or deactivate: `PATCH /api/v1/users/{id}` with
  `{"role":"VIEWER"}` or `{"active":false}`. Every session the user has
  ends on their next request; an open console is returned to sign-in within
  15 seconds.
- A token may have leaked: `POST /api/v1/users/{id}/revoke-sessions` ends
  every session of that user and nothing else.

Admins cannot change their own account; ask another admin. To cut off
everyone at once, rotate the JWT secret (below).

### Rotate the JWT secret

Set a new `JWT_SECRET` in `.env` (`openssl rand -hex 32`) and
`docker compose up -d api`. Every existing token stops working; users sign
in again.

### Payments stuck in PENDING or PROCESSING

They should not stay there: the recovery worker resumes any payment older
than 2 minutes, re-sending the charge with the payment ID as the gateway's
idempotency key (a charge that already happened is reported back, never
repeated). To see them:

```sql
SELECT id, status, created_at, updated_at FROM payments
WHERE status IN ('PENDING', 'PROCESSING') ORDER BY created_at;
```

Rows older than a few minutes mean the worker cannot finish them: look for
`payment_recovery` in the logs. Do not change their status by hand; the
ledger and the audit trail depend on transitions made by the service.

### Reconcile the books

`GET /api/v1/ledger/reconciliation` (the Ledger page in the dashboard runs
it) checks seven invariants and returns sample violations. The database
already refuses unbalanced journals, so a failure here means a bug: keep
the output and the affected payment IDs, and do not edit ledger rows (they
are append-only, and the database rejects updates and deletes).

### Restore from backup

See [deployment.md, section 6](deployment.md#6-backups). Check the dump into
a scratch database first; replace the live database only when that passes.

### Restart or redeploy without dropping payments

`docker compose restart api` or `docker compose up -d --build`. On SIGTERM
the API marks itself not ready, closes live dashboard streams, finishes
in-flight requests (up to 20 seconds), stops its workers and exits 0.
Clients that retry with the same `Idempotency-Key` during the restart get
the original result.
