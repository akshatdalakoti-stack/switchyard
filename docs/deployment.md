# Deploying GoPayCore

GoPayCore runs on one Linux server with Docker Compose: Caddy in front for
HTTPS, the dashboard and API behind it, PostgreSQL, Redis and Kafka on an
internal network, and Prometheus plus Grafana for monitoring. Everything in
this guide was rehearsed locally with `DOMAIN=localhost` (see
[Rehearsing locally](#rehearsing-locally)).

```mermaid
flowchart LR
    U[Users] -->|HTTPS :443| C[Caddy<br/>Let's Encrypt]
    C -->|/| N[nginx<br/>dashboard + proxy]
    C -->|/grafana| G[Grafana]
    N --> A[API]
    A --> PG[(PostgreSQL)] & R[(Redis)] & K[[Kafka]]
    P[Prometheus<br/>127.0.0.1 only] -. scrape .-> A
    G --> P
```

> **This is a simulation.** It moves no money and must never receive real
> card data. Deploy it to demonstrate the system, not to process payments.

## 1. Server

| | Minimum | Comfortable |
|---|---|---|
| CPU | 2 vCPU | 4 vCPU |
| Memory | 4 GB | 8 GB |
| Disk | 20 GB SSD | 40 GB SSD |
| OS | Any Linux with Docker Engine 27+ and the Compose plugin v2.24+ (for example Ubuntu 24.04 LTS) | |

The memory limits in `docker-compose.prod.yml` add up to about 3.7 GB, and
the whole stack peaked at about 1.1 GB during the local rehearsal under load
(Kafka about 450 MB, Postgres 210 MB, Grafana 210 MB, the API 53 MB).

Install Docker (Ubuntu):

```bash
curl -fsSL https://get.docker.com | sh
sudo usermod -aG docker $USER   # sign out and back in
docker compose version          # needs v2.24+ for the !reset tag
```

Open only SSH, HTTP and HTTPS:

```bash
sudo ufw allow OpenSSH && sudo ufw allow 80/tcp && sudo ufw allow 443/tcp && sudo ufw allow 443/udp
sudo ufw enable
```

Docker publishes container ports through its own iptables rules, which ufw
does not see. That is why the production overlay publishes nothing except
Caddy's 80 and 443 (and Prometheus on 127.0.0.1).

## 2. DNS

Create an `A` record (and `AAAA` for IPv6) for your domain, for example
`payments.example.com`, pointing at the server. Caddy requests the
certificate on first start, so DNS must resolve before step 4.

## 3. Code and configuration

```bash
sudo mkdir -p /opt/gopaycore && sudo chown $USER /opt/gopaycore
# Copy the repository there (git clone from your remote, or rsync from your machine).
cd /opt/gopaycore
cp deploy/env.production.example .env
chmod 600 .env
```

Edit `.env` and fill every value marked REQUIRED. Generate fresh secrets on
the server:

```bash
openssl rand -hex 32      # JWT_SECRET
openssl rand -base64 24   # POSTGRES_PASSWORD, BOOTSTRAP_ADMIN_PASSWORD, GRAFANA_ADMIN_PASSWORD
```

Never reuse development values. `.env` is ignored by git and excluded from
the Docker build context.

## 4. Start

```bash
docker compose -f docker-compose.yml -f docker-compose.prod.yml \
  --profile app --profile monitoring up -d --build
```

Order of start-up: Postgres, Redis and Kafka become healthy; the `migrate`
job applies the schema and exits; the API starts (and creates the bootstrap
admin while the users table is empty); nginx starts once the API is healthy;
Caddy obtains the certificate. To save typing, put the file list in the
environment once:

```bash
export COMPOSE_FILE=docker-compose.yml:docker-compose.prod.yml COMPOSE_PROFILES=app,monitoring
docker compose up -d --build
```

The rest of this guide assumes those two variables are set.

## 5. Check it

```bash
docker compose ps                                  # every service running; healthy where it has a check
curl -fsS https://payments.example.com/health      # {"status":"ok", ...} with all dependencies "up"
curl -sI https://payments.example.com/ | grep -i strict-transport-security
```

Then:

1. Open `https://payments.example.com`, sign in as the bootstrap admin.
2. Create named accounts for your team (`POST /api/v1/users`, or Swagger at
   `/swagger/`), then remove `BOOTSTRAP_ADMIN_EMAIL` and
   `BOOTSTRAP_ADMIN_PASSWORD` from `.env`. They are only used while the
   users table is empty.
3. Optionally load demo traffic from your machine:
   `go run ./cmd/seed -url https://payments.example.com` (it signs in with
   the bootstrap credentials from your local `.env`, or `-email`/`-password`).

Grafana is at `https://payments.example.com/grafana/` (user `admin`).
Prometheus is not public; reach it through an SSH tunnel:

```bash
ssh -L 9090:127.0.0.1:9090 you@server   # then open http://localhost:9090
```

## 6. Backups

`deploy/backup.sh` writes a compressed `pg_dump` to `backups/`, checks it is
readable, and deletes dumps older than 14 days. Schedule it:

```bash
crontab -e
30 2 * * * cd /opt/gopaycore && deploy/backup.sh >> backups/backup.log 2>&1
```

Copy `backups/` off the server (object storage, another machine): a backup
on the same disk is lost with the disk.

**Test the backups**, not just the job. This restores a dump into a scratch
database and checks the ledger there, without touching production:

```bash
deploy/restore.sh backups/gopaycore-20261201T023000Z.dump
```

To roll the live database back to a dump (the API is stopped while it runs):

```bash
COMPOSE_PROD=1 deploy/restore.sh backups/gopaycore-20261201T023000Z.dump --replace
```

PostgreSQL is the only state that matters. Redis holds rate-limit counters
and short locks (deliberately not persisted); Kafka's messages are all
recorded in the outbox and `event_log` tables. Payments in flight during a
restore are finished by the recovery worker.

## 7. Updating

```bash
cd /opt/gopaycore
# bring in the new code, then:
sed -i 's/^GOPAYCORE_VERSION=.*/GOPAYCORE_VERSION=1.1.0/' .env
docker compose up -d --build
```

Images are tagged with `GOPAYCORE_VERSION`, so the previous version's images
stay on the server. Migrations run in the `migrate` job before the new API
starts, and the API drains in-flight requests on SIGTERM (verified: 0.15 s
under load, nothing left half-processed), so an update drops no payments;
clients see a few seconds of 502 from nginx while the single API container
restarts, and their retries with the same `Idempotency-Key` are safe.

**Rollback:** set `GOPAYCORE_VERSION` back and run `docker compose up -d`
(no `--build`). Migrations are forward-only, so a rollback across a schema
change needs the old code to tolerate the new schema; migrations in this
project only add tables, columns and constraints for that reason. Restore a
backup if it does not.

## 8. Operating it

- Alerts and what to do about each: [runbook.md](runbook.md).
- Logs: `docker compose logs -f api` (JSON, one line per request with the
  request ID). Docker rotates them at 10 MB × 5 files per container.
- Restart one service: `docker compose restart api`. Stopping takes at most
  `HTTP_SHUTDOWN_TIMEOUT` (20 s), within the 30 s grace period.
- Disk: Prometheus keeps 30 days; Postgres grows with payments. Watch `df -h`.

## Alerts

Without this step alerts are evaluated and visible, but nobody is told.

```bash
cp deploy/alertmanager.example.yml deploy/alertmanager.yml
# edit: smtp_smarthost, smtp_from, smtp_auth_username, the "to" address and
# the Slack channel; delete the receiver you do not use
mkdir -p deploy/secrets && chmod 700 deploy/secrets
printf '%s' 'the-smtp-password' > deploy/secrets/smtp_password
printf '%s' 'https://hooks.slack.com/services/...' > deploy/secrets/slack_webhook_url
chmod 600 deploy/secrets/*
echo 'ALERTMANAGER_CONFIG=./deploy/alertmanager.yml' >> .env
docker run --rm -v "$PWD/deploy:/cfg:ro" --entrypoint amtool \
  prom/alertmanager:v0.35.1 check-config /cfg/alertmanager.yml
docker compose up -d alertmanager
```

Send a test alert to check delivery end to end (it resolves itself after
five minutes):

```bash
docker compose exec alertmanager amtool alert add DeliveryTest severity=warning \
  --annotation=summary="Test alert from $(hostname)" --alertmanager.url=http://localhost:9093
```

Alertmanager's UI is at `http://localhost:9093` through the same SSH tunnel
as Prometheus (`ssh -L 9090:localhost:9090 -L 9093:localhost:9093 ...`).
Both files in `deploy/secrets/` and `deploy/alertmanager.yml` are
git-ignored.

## Security checklist

- [ ] `.env` is `chmod 600`, owned by the deploying user, and holds only
      fresh secrets.
- [ ] Only ports 22, 80 and 443 are reachable from outside
      (`ss -tlnp` on the server; `nmap` from elsewhere).
- [ ] SSH uses keys only (`PasswordAuthentication no`).
- [ ] The bootstrap admin has been replaced by named accounts.
- [ ] Backups run nightly, are copied off the server, and a restore check
      has passed.
- [ ] Alerts reach a person: `ALERTMANAGER_CONFIG` is set and the test
      alert above arrived.
- [ ] `https://` works and `http://` redirects (Caddy does this
      automatically).

## Rehearsing locally

The whole production setup runs on a workstation with `DOMAIN=localhost`.
Caddy then issues a certificate from its own local CA instead of Let's
Encrypt (use `curl -k`, or accept the browser warning):

```bash
# in the repo, with the local .env (which already has every secret)
DOMAIN=localhost docker compose -f docker-compose.yml -f docker-compose.prod.yml \
  --profile app --profile monitoring up -d --build
curl -k https://localhost/health
```

Stop it with the same files: `docker compose -f docker-compose.yml -f
docker-compose.prod.yml --profile app --profile monitoring down` (add `-v`
only if you mean to delete the data volumes).

## What this setup is not

A single server is one failure domain: Postgres, Kafka and the API each run
once. That is the right size for a demonstration and for learning from the
system; for real traffic you would move Postgres to a managed service with
point-in-time recovery, run Kafka with three brokers, and run several API
instances behind a load balancer. The application is already built for
that: instances share nothing in memory, the outbox relay elects one
leader, consumers share a group, migrations run as a separate step, and
every write is idempotent.
