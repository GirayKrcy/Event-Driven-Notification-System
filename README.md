# Event-Driven Notification System

A notification system written in Go. Clients send notification requests to a REST API. The
requests are stored in PostgreSQL, and background workers deliver them through SMS, Email and
Push channels to an external provider. The system supports priorities, a rate limit per
channel, idempotency, scheduled delivery, retries and status tracking.

## Quick start

You need Docker with Compose. To run the tests you also need Go (the version in `go.mod`).

```bash
docker compose up --build        # or: docker-compose up --build
```

- API: http://localhost:8080
- Swagger UI: http://localhost:8080/docs (needs internet access, the UI is loaded from a CDN)
- OpenAPI spec: `internal/api/openapi.yaml`
- Health check: http://localhost:8080/health

By default the app sends messages to a small mock provider (`cmd/mockprovider`) that fails about
20% of requests, so retries can be seen in action. To use a real endpoint such as webhook.site,
create a `.env` file next to `docker-compose.yml`:

```
PROVIDER_URL=https://webhook.site/<your-uuid>
```

Run the tests with one command:

```bash
go test ./...
```

Local quality check: `.\check.ps1` on PowerShell, or on any system:
`gofmt -l . && go vet ./... && go test ./... && golangci-lint run`

## How it works

```
Client -> REST API -> PostgreSQL (the notifications table is the queue)
                          ^  |  workers claim due rows, highest priority first
                          |  v
                    Dispatcher (one per channel)
                          |
                          v
                    Worker pool -> Rate limiter (100/s per channel) -> Provider
                          |
                          +-> save the result: sent, retry later, or failed
```

- The API (`internal/api`) validates requests, handles idempotency, creates single and batch
  notifications, and answers queries. It replies `202 Accepted` right away. Delivery happens later.
- The store (`internal/store`) talks to PostgreSQL and applies the migrations in `migrations/` at
  startup.
- The worker engine (`internal/worker`) has one dispatcher per channel. It takes due notifications
  from the database in small batches, highest priority first, and passes them to a pool of
  workers. A token bucket limits each channel to 100 messages per second.
- The provider client (`internal/provider`) sends the HTTP request and decides whether the result
  is a success, a temporary failure or a permanent failure.
- Metrics (`internal/metrics`) are kept in memory.

### Why PostgreSQL is the queue

A notification is saved and queued in the same step, so it cannot be accepted and then lost. Status
tracking also works without a second system. Workers use `FOR UPDATE SKIP LOCKED`, so many workers
can take rows at the same time without waiting for each other. The price is a lower peak
throughput than a message broker would give. For this project that was a fair trade.

## Delivery and retries

A notification moves through these statuses: `pending`, `processing`, then `sent`, `failed` or
`cancelled`.

| Provider result | Meaning | What happens |
|---|---|---|
| 2xx | success | status becomes `sent`, the provider `messageId` is saved |
| 408, 429, 5xx, network error, timeout | temporary failure | retry later |
| any other 4xx | permanent failure | status becomes `failed` right away |

- Retries wait longer each time (2s, 4s, 8s and so on, up to 5 minutes) and add a random jitter,
  so many failed messages do not retry at the same moment. If the provider sends a `Retry-After`
  header, the worker waits at least that long.
- A notification is tried at most 5 times. After that it is marked `failed` and the last error
  stays visible in the API.
- If a channel has 10 temporary failures in a row, a circuit breaker pauses that channel for 15
  seconds. This avoids hitting a provider that is already down. Messages taken during the pause go
  back to the queue and no attempt is counted.
- If a worker crashes, its notifications stay in `processing`. A background check runs every 30
  seconds and puts notifications that have been locked for more than 2 minutes back in the queue.
- On shutdown (SIGTERM) the server stops taking new work, lets running sends finish for a short
  time, and releases the rest without counting an attempt.
- A unique index on `idempotency_key` means one key creates at most one notification. Sending the
  same key again returns the existing notification. Each provider call also carries the header
  `Idempotency-Key: <notification id>`, so the provider can detect a repeated send.

## API

The full description is in Swagger UI at `/docs`.

| Method | Path | What it does |
|---|---|---|
| POST | `/api/v1/notifications` | create one notification |
| POST | `/api/v1/notifications/batch` | create up to 1000 (if one is invalid, none are created) |
| GET | `/api/v1/notifications/{id}` | get the status by ID |
| GET | `/api/v1/batches/{id}` | get a batch summary and its notifications |
| POST | `/api/v1/notifications/{id}/cancel` | cancel a notification that is still `pending` |
| POST | `/api/v1/batches/{id}/cancel` | cancel all pending notifications of a batch |
| GET | `/api/v1/notifications` | list with filters (`status`, `channel`, `from`, `to`) and cursor pagination |
| GET | `/api/v1/metrics` | queue depth, success and failure rates, latency |
| POST | `/api/v1/templates` | create a message template |
| GET | `/api/v1/templates/{id}` | get a template by ID |
| GET | `/ws?notification_id=...` or `/ws?batch_id=...` | live status updates over WebSocket |
| GET | `/health` | health check (database) |

Validation rules: `to` must be an E.164 phone number for SMS and a valid address for email.
`content` is required. Content length limits are 1600 characters for SMS, 4096 for push and
100000 for email. `priority` is `high`, `normal` or `low`. `scheduled_at` must be in the future.

Examples:

```bash
# create one notification (safe to repeat with the same key)
curl -X POST localhost:8080/api/v1/notifications \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: order-1001' \
  -d '{"to":"+905551234567","channel":"sms","content":"Hello","priority":"high"}'

# schedule one for later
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
## Templates

A template is a message body with variables, for example `Hi {{name}}, your code is {{code}}`.
You create it once and then use it when creating notifications.

```bash
# create a template
curl -X POST localhost:8080/api/v1/templates -H 'Content-Type: application/json' \
  -d '{"name":"welcome","channel":"sms","body":"Hi {{name}}, your code is {{code}}"}'

# create a notification from it
curl -X POST localhost:8080/api/v1/notifications -H 'Content-Type: application/json' \
  -d '{"to":"+905551234567","template_id":"<template id>","variables":{"name":"Ayse","code":"4821"}}'
```

- Use either `content` or `template_id`, not both. `variables` can only be used with `template_id`.
- If `channel` is left out, the template's channel is used. If it is given, it must match.
- Variable names can contain letters, digits and underscores. `{{ name }}` with spaces is fine.
- A missing variable, a malformed placeholder such as `{{first-name}}`, or an unknown `template_id`
  returns 400. The same checks run for every item of a batch, and each template is loaded only
  once per request.
- Template names must be unique. There is no endpoint to edit or delete a template yet.
- The text is filled in when the notification is created and saved with it. This means that
  changing a template later cannot change notifications that are already queued, and the worker
  does not need to know about templates.

## Live updates (WebSocket)

Instead of asking the API again and again, a client can open a WebSocket and get a message every
time the status of a notification changes.

```js
// in the browser console of http://localhost:8080/docs
const ws = new WebSocket("ws://localhost:8080/ws?batch_id=<batch id>");
ws.onmessage = e => console.log(e.data);
```

```json
{"type":"notification.status","notification_id":"...","batch_id":"...","status":"sent","attempts":2,"updated_at":"..."}
```

- You must pass `notification_id` or `batch_id`. Without one the request is rejected with 400, and
  an unknown notification returns 404. There is no way to watch everything.
- With `notification_id`, the first message is the current status, so a client that connects late
  does not miss what already happened. With `batch_id` there is no first message.
- Events are sent after the database write succeeded: `sent`, `pending` (a retry, with
  `last_error`), `failed`, and `cancelled` (single cancel). Creating a notification and batch
  cancel do not send events.
- The server sends a ping every 30 seconds. A client that is too slow is disconnected (close code
  1013) and can reconnect and read the status from the API.
- Only connections from the same origin are accepted, so the browser console test works on the
  `/docs` page.

Screenshot of a live run: `docs/websocket-live.png`.

## Observability

- `/api/v1/metrics` shows how many notifications wait in each channel and priority, how many are
  being sent, how many were sent, failed or retried, the success and failure rate, and latency
  percentiles (p50, p95, p99) for provider calls and for the whole path from creation to delivery.
- Logs are JSON, written with `log/slog`. Every request gets a correlation ID, either from the
  `X-Correlation-ID` header or a new one. The ID is saved with the notification, written in the
  worker logs and sent to the provider.
- `/health` checks the database connection.

## Configuration

Environment variables, with defaults in brackets: `DATABASE_URL`, `PROVIDER_URL`,
`PROVIDER_TIMEOUT` (10s), `HTTP_ADDR` (`:8080`), `RATE_LIMIT_PER_SEC` (100), `RATE_LIMIT_BURST` (1),
`WORKERS_PER_CHANNEL` (20), `CLAIM_BATCH_SIZE` (50), `POLL_INTERVAL` (250ms), `MAX_ATTEMPTS` (5),
`BACKOFF_BASE` (2s), `BACKOFF_MAX` (5m), `LOCK_TIMEOUT` (2m), `BREAKER_THRESHOLD` (10),
`BREAKER_COOLDOWN` (15s), `LOG_LEVEL`.

The main worker settings (rate limit, burst, workers per channel, batch size, backoff and lock
timeout) are checked at startup. If one is invalid, the server stops with an error instead of
quietly doing nothing. Values that cannot be parsed fall back to the default, and not every
setting is range-checked yet.

## What I tested

- **Provider.** I sent requests to webhook.site and checked that they arrive with the expected
  JSON body (`to`, `channel`, `content`) and with the `Idempotency-Key` and `X-Correlation-ID`
  headers. Screenshot: `docs/webhook-site.png`.
- **Load and retries.** The free webhook.site plan allows only 50 requests, so I ran the load
  test against the mock provider, which fails about 20% of the time. A batch of 1000 SMS was
  delivered in about 35 seconds with 0 final failures. The metrics endpoint counted 238 retried
  attempts, so there were 1238 provider calls in total. At 100 messages per second these calls
  alone need at least 12.4 seconds, and the rest of the time is the wait before retries.
  During the first 12 seconds about 80 messages were delivered per second, because roughly 20 of
  the 100 calls per second were failed attempts that went back to the queue. Provider latency
  was p50 0.4 ms and p95 0.6 ms (local mock). The time from creation to delivery was p50 6.3 s
  and p95 11.8 s, mostly waiting behind the rate limit.
- **Automated tests.** There are unit tests for validation, the worker (success, temporary and
  permanent failure, last attempt, rate limit, backoff, circuit breaker, config checks), the API
  (validation and batch limits), the provider client (status handling, `Retry-After`, headers)
  and templates (variable filling, malformed placeholders, template-based creation including
  batches). There are no automated tests yet for the database code.
  - **Templates.** I created a template and used it for a single notification and for a batch of
  three against a real PostgreSQL. The text was filled in correctly, the notification was
  delivered, and a missing variable returned 400 with a clear message.
  - **WebSocket.** I scheduled a batch of 10 notifications, connected from the browser and watched
  the events arrive when the time came, including two retries (`pending` with `last_error`)
  followed by `sent`. The tests cover the event hub, the endpoint through the real middleware, and
  the events sent by the worker and by cancel.
- **CI.** GitHub Actions runs `go vet`, the tests with the race detector, and golangci-lint.

## Bonus features

| Feature | Status |
|---|---|
| Failure handling (retries, backoff, circuit breaker, failed state) | done |
| Scheduled notifications (`scheduled_at`) | done |
| GitHub Actions CI | done |
| Template system | done |
| WebSocket updates | done |
| Distributed tracing | partly: the correlation ID travels from the API to the worker and the provider, but there is no OpenTelemetry |

## Limits and trade-offs

- **Messages can be delivered twice in rare cases.** If a worker is stuck for longer than the lock
  timeout, the notification goes back to the queue and another worker may send it again. The
  provider receives the notification ID as `Idempotency-Key`, which helps it spot the repeat. A
  full fix needs a lease token on each claimed row, which means a schema change. I left it out to
  keep the claim logic simple.
- **The rate limit is per instance.** With N instances the real limit is N times 100 per second.
  A shared limiter (for example in Redis) would fix that.
- **Low rate limits and the lock timeout.** Up to about 120 messages per channel can be claimed
  while they wait for a rate limit token. If `120 / RATE_LIMIT_PER_SEC` seconds gets close to
  `LOCK_TIMEOUT` (for example `RATE_LIMIT_PER_SEC=1` gives about 120 seconds, against a 2 minute
  default), waiting messages go back to the queue and may be sent twice. Keep `LOCK_TIMEOUT`
  well above that value.
- **Metrics live in memory.** They reset when the app restarts. Queue depth is read from the
  database on each call, which is fine at this size. Prometheus would be the next step.
- **Low priority can starve.** A constant stream of high priority messages can keep low priority
  ones waiting. Raising the priority of old messages would fix that.
- **Many future-dated rows slow the claim query.** A separate index for scheduled messages would
  help.
- **Request size.** Request bodies are limited to 16 MB, so a batch of 1000 very large emails can
  be rejected even if each email is within its character limit.
- **No authentication.** It was outside the scope of this task.
- **WebSocket events stay inside one instance.** The hub lives in the process, so a client only
  receives events from the instance it is connected to. With several instances you would need
  PostgreSQL `LISTEN/NOTIFY` or Redis pub/sub. Open connections are also cut when the server shuts
  down, and in the rare case of a stuck worker (see above) an event may not match the database.
- **No events for batch cancel**, because the store only returns the number of cancelled rows.

## How I used AI

I built this with AI help and kept the decisions myself. The details are in
[`docs/AI_WORKFLOW.md`](docs/AI_WORKFLOW.md). In short:

- Claude (chat) helped me design the system from the assessment text and wrote the first version.
  The delivery and retry design, which the task left open, is the part I decided on: PostgreSQL
  as the queue, temporary versus permanent errors, and the circuit breaker.
- Claude Code worked in VS Code under written rules (`CLAUDE.md`) with one command
  (`check.ps1`) that tells when a task is done.
- I first asked Claude Code for a review without changing anything. It returned 21 findings. I
  went through them, picked three small changes I could check myself (provider tests, config
  validation, OpenAPI sync) and left the rest documented. I read every diff, ran `check.ps1` and
  made one commit per change.
  - For the template bonus I gave Claude Code small tasks, one at a time (database and rendering,
  then store and API, then using templates when creating notifications). I decided the rules
  myself, for example filling the template at creation time and rejecting malformed placeholders.
- I also asked a second, separate Claude session to review the branch. It found places where this
  documentation did not match the code, and I fixed them.
- Linting found an unchecked error in AI-written code, and CI found a version mismatch in the lint
  setup. Both were fixed in separate commits.

## Project layout

```
cmd/server          application entry point
cmd/mockprovider    mock provider with a configurable failure rate
internal/api        HTTP handlers, middleware, OpenAPI spec
internal/domain     models and validation
internal/store      PostgreSQL access and migration runner
internal/worker     processing engine (rate limit, retries, circuit breaker)
internal/provider   provider HTTP client and error handling
internal/metrics    in-memory metrics
migrations          versioned SQL migrations
docs                AI workflow notes and the webhook.site screenshot
```