# Event-Driven Notification System

A scalable notification system in Go that accepts notification requests over a REST API,
queues them in PostgreSQL and delivers them asynchronously through SMS, Email and Push
channels to an external provider. It supports priorities, per-channel rate limiting,
idempotency, scheduled delivery, intelligent retries and real-time visibility.

## Quick start

Requirements: Docker (with Compose) and Go (version in `go.mod`) for running tests.

```bash
docker compose up --build        # or: docker-compose up --build
```

- API: http://localhost:8080
- Swagger UI: http://localhost:8080/docs (spec: `internal/api/openapi.yaml`)
- Health: http://localhost:8080/health

By default the app delivers to a bundled **mock provider** (`cmd/mockprovider`, fails ~20% of
requests to exercise retries). To use a real endpoint such as webhook.site, create a `.env`
file next to `docker-compose.yml`:

```
PROVIDER_URL=https://webhook.site/<your-uuid>
```

Run the tests (single command):

```bash
go test ./...
```

Local quality gate: `.\check.ps1` (PowerShell), or on any OS:
`gofmt -l . && go vet ./... && go test ./... && golangci-lint run`

## Architecture

```
Client ──▶ REST API ──▶ PostgreSQL (notifications table = durable queue)
                              ▲  │ claim (FOR UPDATE SKIP LOCKED, by priority)
                              │  ▼
                        Dispatcher (one per channel)
                              │ jobs channel (back-pressure)
                              ▼
                  Worker pool ──▶ Rate limiter (100/s/channel) ──▶ Provider
                              │
                              └─▶ status update: sent / retry / failed
```

- **API (`internal/api`)**: validation, idempotency, batch creation, queries, cancel, metrics,
  health, Swagger UI. Accepts requests with `202 Accepted`; delivery is asynchronous.
- **Store (`internal/store`)**: PostgreSQL access and versioned migrations (`migrations/`,
  applied at startup, guarded by an advisory lock).
- **Worker engine (`internal/worker`)**: one dispatcher per channel claims due notifications
  in batches, ordered by priority (high, normal, low) then due time, and hands them to a worker
  pool. A token-bucket limiter enforces the per-channel rate limit.
- **Provider client (`internal/provider`)**: sends the HTTP request and classifies the outcome
  as success, transient or permanent failure.
- **Metrics (`internal/metrics`)**: in-memory counters and latency percentiles.

### Why PostgreSQL as the queue

The queue and the source of truth are the same table, so a notification is never lost between
"accepted" and "queued", and status tracking needs no second system. `FOR UPDATE SKIP LOCKED`
lets many workers or instances claim rows concurrently without blocking each other. The trade-off
is lower peak throughput than a dedicated broker; see Trade-offs.

## Delivery and retry logic

Statuses: `pending` → `processing` → `sent` | `failed` | `cancelled`.

| Provider result | Classification | Action |
|---|---|---|
| 2xx | success | mark `sent`, store provider `messageId` |
| 408, 429, 5xx, network error/timeout | transient | retry with backoff |
| other 4xx | permanent | mark `failed` immediately |

- **Backoff**: exponential (`base * 2^(attempt-1)`, default base 2s, cap 5min) with jitter, so
  failed messages do not retry at the same instant. A provider `Retry-After` header is respected.
- **Max attempts**: 5 by default. After that the notification is marked `failed` and keeps the
  last error (dead-letter behavior; visible via the API).
- **Circuit breaker (Failure Handling)**: after 10 consecutive transient failures on a channel,
  the channel pauses for 15s instead of hammering a failing provider. Claimed messages are
  released without consuming an attempt.
- **Crash recovery**: a reaper re-queues notifications stuck in `processing` longer than the
  lock timeout (default 2 min), e.g. after a worker crash.
- **Graceful shutdown**: on SIGTERM the server stops claiming, finishes in-flight sends within a
  grace period and releases the rest without burning attempts.
- **Idempotency**: a unique index on `idempotency_key` guarantees a key creates at most one
  notification. The same key returns the existing notification. The provider call also carries
  `Idempotency-Key: <notification id>` so retries can be de-duplicated on the provider side.

## API

Full spec: Swagger UI at `/docs`.

| Method | Path | Purpose |
|---|---|---|
| POST | `/api/v1/notifications` | create one notification |
| POST | `/api/v1/notifications/batch` | create up to 1000 (all-or-nothing validation) |
| GET | `/api/v1/notifications/{id}` | status by ID |
| GET | `/api/v1/batches/{id}` | batch summary and notifications |
| POST | `/api/v1/notifications/{id}/cancel` | cancel while `pending` |
| POST | `/api/v1/batches/{id}/cancel` | cancel all pending in a batch |
| GET | `/api/v1/notifications` | list with filters (`status`, `channel`, `from`, `to`) and cursor pagination |
| GET | `/api/v1/metrics` | queue depth, success/failure rates, latency percentiles |
| GET | `/health` | health check (database) |

Content validation: `to` (E.164 for SMS, valid address for email), non-empty `content`,
channel-specific length limits (SMS 1600, Push 4096, Email 100000 characters),
`priority` in `high|normal|low`, `scheduled_at` must be in the future.

Examples:

```bash
# create (idempotent via header)
curl -X POST localhost:8080/api/v1/notifications \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: order-1001' \
  -d '{"to":"+905551234567","channel":"sms","content":"Hello","priority":"high"}'

# scheduled
curl -X POST localhost:8080/api/v1/notifications -H 'Content-Type: application/json' \
  -d '{"to":"a@b.com","channel":"email","content":"later","scheduled_at":"2030-01-01T10:00:00Z"}'

# status, list, cancel, metrics
curl localhost:8080/api/v1/notifications/<id>
curl "localhost:8080/api/v1/notifications?status=sent&channel=sms&limit=10"
curl -X POST localhost:8080/api/v1/notifications/<id>/cancel
curl localhost:8080/api/v1/metrics
```

PowerShell:

```powershell
$body = @{ to="+905551234567"; channel="sms"; content="Hello" } | ConvertTo-Json
Invoke-RestMethod -Method Post -Uri http://localhost:8080/api/v1/notifications `
  -ContentType "application/json" -Body $body
```

## Observability

- **Metrics** (`/api/v1/metrics`): pending queue depth per channel and priority, in-flight count,
  sent/failed/retried counts, success and failure rate, provider and end-to-end latency
  (p50/p95/p99) per channel.
- **Structured logs**: JSON via `log/slog`. Each request gets a correlation ID (taken from
  `X-Correlation-ID` or generated), stored with the notification, logged by the worker and sent
  to the provider.
- **Health**: `/health` pings the database.

## Configuration

Environment variables (defaults in parentheses): `DATABASE_URL`, `PROVIDER_URL`,
`PROVIDER_TIMEOUT` (10s), `HTTP_ADDR` (`:8080`), `RATE_LIMIT_PER_SEC` (100), `RATE_LIMIT_BURST` (1),
`WORKERS_PER_CHANNEL` (20), `CLAIM_BATCH_SIZE` (50), `POLL_INTERVAL` (250ms), `MAX_ATTEMPTS` (5),
`BACKOFF_BASE` (2s), `BACKOFF_MAX` (5m), `LOCK_TIMEOUT` (2m), `BREAKER_THRESHOLD` (10),
`BREAKER_COOLDOWN` (15s), `LOG_LEVEL`. The core worker settings (rate limit, burst, workers per
channel, batch size, backoff, lock timeout) are validated at startup: the server exits with an
error instead of silently stalling delivery. Unparseable values of other variables fall back to
their defaults, and not every setting is range-checked yet.

## Verification

- **External provider**: verified against webhook.site: requests sent by the app arrive with the
  expected JSON body (`to`, `channel`, `content`) and the `Idempotency-Key` and `X-Correlation-ID`
  headers. Screenshot: `docs/webhook-site.png`.
- **Load and retry behavior**: webhook.site's free tier allows only 50 requests, so load tests
  ran against the bundled mock provider (about 20% failure rate). A batch of 1000 SMS was
  fully delivered in about 35 seconds with 0 final failures. The metrics endpoint recorded
  238 retried attempts, 1238 provider calls in total; at the 100 msg/s limit these alone need
  at least 12.4 seconds, and the rest of the time is retry backoff for the failed attempts.
  Delivery was steady at roughly 80 successful sends per second during the first ~12 seconds
  (the other ~20 of the 100 calls per second were failed attempts that were rescheduled).
  Provider call latency was p50 0.4 ms / p95 0.6 ms (local mock); end-to-end latency
  (creation to delivery) was p50 6.3 s / p95 11.8 s, dominated by queueing behind the rate limit.
- **Tests**: unit tests for validation, worker (success, transient and permanent failure, last
  attempt, rate limit, backoff, circuit breaker), API validation and batch limits,
  provider error classification (httptest) and worker config validation.
- **CI**: GitHub Actions runs `go vet`, tests with the race detector, and golangci-lint.

## Bonus features

| Feature | Status |
|---|---|
| Failure handling (retries, backoff, circuit breaker, dead-letter state) | done |
| Scheduled notifications (`scheduled_at`) | done |
| GitHub Actions CI (tests and lint) | done |
| Template system | not implemented |
| WebSocket updates | not implemented (status is available via polling the API) |
| Distributed tracing | partial: correlation IDs propagate API → worker → provider; OpenTelemetry not added |

## Trade-offs and known limitations

- **At-least-once delivery.** If a worker stalls past the lock timeout, the reaper can hand the
  message to another worker and it may be sent twice. Mitigated by sending the notification ID as
  `Idempotency-Key` to the provider. A full fix needs a per-claim lease token (schema change);
  deliberately left out to keep the claim path simple.
- **Rate limit is per instance.** Running N instances allows N × 100 msg/s per channel. A shared
  limiter (e.g. Redis) would be needed for a global cap.
- **Metrics are in memory** and reset on restart; queue depth is computed with a SQL aggregate,
  fine at this scale. Prometheus and pre-aggregated counters would be the next step.
- **Priority starvation.** A constant flood of high-priority messages can starve low priority.
  Aging (raising priority over time) would address it.
- **Claim query vs. future-dated rows.** Very many scheduled high-priority rows make the claim
  scan more expensive; a separate scheduling index or a partitioned table would help.
- **No authentication**, out of scope for this assessment.
- **Low rate limits vs. lock timeout.** Up to ~120 messages per channel can be claimed while waiting
  for a rate-limit token (workers, job buffer and the dispatcher's batch). If
  `120 / RATE_LIMIT_PER_SEC` seconds approaches `LOCK_TIMEOUT` (e.g. `RATE_LIMIT_PER_SEC=1` is about
  120 s against the 2 min default), the reaper re-queues waiting messages and they may be sent
  twice. Keep `LOCK_TIMEOUT` well above that value.
- **Request size.** Request bodies are capped at 16 MB, so a batch of 1000 very large emails can
  be rejected even though each item is within its character limit.
## AI-assisted development

I built this with AI assistance and directed it deliberately. The full account is in
[`docs/AI_WORKFLOW.md`](docs/AI_WORKFLOW.md). In short:

- **Claude (chat)** produced the initial design and first implementation from the assessment brief.
  The delivery and retry design (a section the brief left open) was my decision area:
  PostgreSQL as queue, transient/permanent error classification, circuit breaker.
- **Claude Code** worked under a written contract (`CLAUDE.md`: architecture decisions,
  "tests required", a single `check.ps1` as the definition of done).
- I asked Claude Code for a read-only review first, triaged the 21 findings myself (with help
  from the chat assistant to understand them), and accepted only a small, verifiable set:
  provider tests, config validation and an OpenAPI sync. Each change was reviewed through
  `git diff`, verified with `check.ps1` and committed separately. Findings I considered but
  deliberately did not change (lease-token fencing, claim index, batch idempotency edge cases)
  are listed with reasons in `docs/AI_WORKFLOW.md` and in the trade-offs above.
- golangci-lint caught an unchecked `resp.Body.Close()` error in AI-written code, and CI
  caught a lint-tool/Go version mismatch; both were fixed in separate commits.

## Project layout

```
cmd/server          application entrypoint
cmd/mockprovider    mock external provider (configurable failure rate)
internal/api        HTTP handlers, middleware, OpenAPI spec
internal/domain     models and validation
internal/store      PostgreSQL access and migration runner
internal/worker     processing engine (rate limit, retry, breaker)
internal/provider   provider HTTP client and error classification
internal/metrics    in-memory metrics
migrations          versioned SQL migrations
docs                AI workflow notes, webhook.site screenshot
```