# How I used AI on this project

## Tools

- **Claude (chat)** helped me design the system from the assessment text and wrote the first
  version of the code. Later I used it to understand the code and to sort through review findings.
- **Claude Code (in VS Code)** reviewed the code, made the review fixes, built the template system
  and the WebSocket updates, and fixed the invalid cursor error. It worked under written rules in
  `CLAUDE.md`. Its definition of done was `check.ps1`, a script that runs gofmt, go vet, build,
  the tests and golangci-lint.

## How I worked

1. I committed the first working version as a baseline and made all later changes on separate
   branches (`review/ai-audit`, `feat/templates`, `feat/websocket`), so every change shows up as
   a diff.
2. I asked Claude Code to review the code without changing anything. It returned 21 findings.
3. I went through the findings and chose a small set that I could check myself.
4. I gave Claude Code one task at a time. After each task I read `git diff`, ran `check.ps1`,
   waited for CI to turn green and made one commit.
5. I asked a second Claude session, with no knowledge of my earlier work, to review the pushed
   branch. I checked each of its findings against the repository before changing anything.

## Decisions I made

**PostgreSQL as the queue.** A notification is saved and queued in one step, and no second system
is needed. The reasons are in the README:
[Why PostgreSQL is the queue](../README.md#why-postgresql-is-the-queue).

**Retry policy.** The task left this open. Temporary errors are retried with a growing wait, other
4xx answers fail at once. Details: [Delivery and retries](../README.md#delivery-and-retries).

**Mock provider for load tests.** The free webhook.site plan allows only 50 requests. I used the
mock provider for load and retry tests and sent only a few real requests to webhook.site to prove
the integration (`docs/webhook-site.png`).

## Findings I fixed

| Finding | What I changed | How I checked it |
|---|---|---|
| The provider package had no tests, but all retry decisions depend on how it sorts provider answers. | Added table-driven tests with a local test server: status codes, `Retry-After`, connection error and request headers. | I broke the code on purpose (a 400 answer no longer permanent). The test for 400 failed. Then I reverted the change. |
| A wrong setting such as `RATE_LIMIT_BURST=0` would quietly stop all delivery. | The worker checks its main settings at startup and the server exits with an error. | A table-driven test, and a real run with `RATE_LIMIT_BURST=0` that stopped with `Burst must be >= 1, got 0`. |
| `openapi.yaml` was behind the code (missing fields, response shapes and error cases). | Updated the spec to match the real responses. No code changed. | Opened `/docs` in Swagger UI without errors and checked the example of the batch response. |
| An invalid `cursor` on the list endpoints returned 500. | The store returns `ErrInvalidCursor`. The API checks the cursor before any database call and returns 400 `invalid_query`. | Table-driven tests for cursor decoding, and API tests without a database: `?cursor=abc` on `/api/v1/notifications` and `/api/v1/batches/{id}` returns 400. |

## Problems in the AI-written code and docs

| Problem | How I found it | What I did |
|---|---|---|
| An error from `resp.Body.Close()` was not checked. | golangci-lint (errcheck) | Changed the line to `defer func() { _ = resp.Body.Close() }()`, which ignores the error on purpose. |
| Files were not gofmt-formatted because of Windows line endings after copy and paste. | `check.ps1` | Ran `gofmt -w .` and added a `.gitattributes` file that forces LF. |
| The CI lint step failed. The ready-made golangci-lint was built with an older Go than the one in `go.mod`. | CI log (exit code 3) | The linter is now built with the project's Go version. |
| The agent added a check I had not asked for (Content-Type in the provider test). | The agent's summary and the diff | I kept it. The provider expects JSON, so the check is cheap. |
| These notes mentioned a `.gitattributes` file that was not in the repository yet. | The second review | Added the file. |
| The README said that invalid worker settings stop the server, but only the main settings are checked. | The second review | Made the claim smaller and noted the gap. |
| The README did not list `PROVIDER_TIMEOUT` and `POLL_INTERVAL`. | The second review | Added both. |
| The app waits up to about 30 seconds on shutdown, but Docker kills a container after 10 seconds. | The second review | Added `stop_grace_period: 35s` to `docker-compose.yml`. |
| The README said the webhook.site answer was configured, but the screenshot does not show that. | The second review | The screenshot is now described as what it shows: the request body and headers. I configured the response later and checked `provider_message_id` through the API; there is no screenshot of that. |

## Findings I did not fix, and why

- **No lease token on claimed rows.** A stuck worker could cause a second send. Delivery is
  at-least-once by design, and the provider gets the notification ID as `Idempotency-Key`. A full
  fix needs a schema change, which was more risk than I wanted. It is written down in the README.
- **Low rate limit and lock timeout.** With `RATE_LIMIT_PER_SEC=1`, messages can wait longer than
  the lock timeout and be sent twice. The 16 MB request limit can also reject a batch of very
  large emails. Both are described in the README.
- **The recovery job does not count attempts, and workers do not recover from a panic.** I know
  about it and left it as the first follow-up.
- **Smaller points.** Error messages are cut in bytes, which could split a multi-byte character.
  A batch replay can return an old batch ID. The claim query slows down with many future-dated
  rows. These are real but have little effect at this size.

I kept this round small on purpose, so that every change could be reviewed and checked.

## Template bonus

I built the template system on a separate branch (`feat/templates`) in four small tasks, and I
reviewed each one before the next:

1. The database table and the function that fills in variables. To check the tests, I turned off
   the code that collects malformed placeholders. Five test cases failed, and they passed again
   after I reverted the change.
2. Storing and reading templates through the API.
3. Rejecting malformed placeholders such as `{{first-name}}` already when a template is saved
   (the agent suggested this).
4. Using templates when creating notifications, for single requests and for batches.

Decisions I made:

- **The template is filled in when the notification is created.** The finished text is saved with
  the notification. A later template change cannot affect queued messages, the worker needs no
  changes, and a missing variable is reported to the caller right away instead of failing later in
  the background.
- **Malformed placeholders are errors, not plain text.** Otherwise a customer could receive an SMS
  that literally says `Hi {{first-name}}`.
- **Variable names are ASCII only** (letters, digits, underscore). They are identifiers for API
  clients, not text shown to users.
- **I did not take one suggestion.** If an item has a template error, other errors of the same
  item (for example a bad phone number) are shown only after the template error is fixed. Showing
  both would have needed more code for little benefit.

Things the agent did that I had not asked for:

- It added an error type that lists the missing variables. I kept it because the API uses it to
  build the error message.
- It updated `openapi.yaml` on its own, because `CLAUDE.md` says the spec must follow every API
  change.
- It added a message for `variables` sent without `template_id`. I kept it.

How I checked it: unit tests, including one that counts database queries for a batch of 1000
items (two template IDs, one query each). Then I ran it against a real PostgreSQL. A template was
created and read back, a duplicate name returned 409, a malformed placeholder returned 400, and an
unknown ID returned 404. A notification created from a template was filled in correctly and
delivered, a missing variable returned 400 with a clear message, and a batch of three used the
same template with different values.

## WebSocket bonus

I built live status updates on a separate branch (`feat/websocket`) in three tasks:

1. An in-process event hub (`internal/events`) with filtered subscriptions.
2. The `/ws` endpoint. The log middleware hid the `Hijack` method that a WebSocket upgrade needs,
   so its response writer now has an `Unwrap` method.
3. Publishing events from the worker and from a single cancel.

Decisions I made:

- **`github.com/coder/websocket` as the library.** The standard library has no WebSocket server.
This library is small and has no dependencies of its own. The standard library has no WebSocket
server, and writing framing, ping and close handling by hand is easy to get wrong (the same
reasoning is in the comment at the top of `internal/api/ws.go`).
- **A client watches one notification or one batch.** There is no way to watch everything.
- **Subscribe first, then read the current status.** A change that happens in between is then not
  lost. At worst the client sees the same status twice.
- **An event is published only after the database write succeeded,** so it matches the stored
  row.
- **A slow client is disconnected** (close code 1013) instead of slowing down the worker. It can
  reconnect and read the status from the API.

How I checked it: with `Unwrap` removed, the `Hijack` test and the WebSocket tests failed (the
upgrade got 501 instead of 101), and they passed again with it back. I also watched a scheduled
batch live in the browser console (`docs/websocket-live.png`).

Known limits:

- Events stay inside one instance.
- Open connections are cut when the server shuts down.
- Cancelling a batch publishes no events.
- In the rare case where a write updates zero rows (a stuck worker whose row was already put back
  in the queue), an event may not match the database.

## Process notes

Some commits contain more than their message says:

- `8fb7618 feat: project skeleton and migrations` is the whole first version of the application
  (24 files, about 2200 lines), not only a skeleton.
- `e1f85f3 style: apply gofmt to all Go files` also added `CLAUDE.md` and `check.ps1`.
- `fe24a52 docs: add measured load test results to README` added the whole README.
- `ecfddc1 fix(api): return 400 instead of 500 for an invalid pagination cursor` also contains the
  README section on WebSocket updates and `docs/websocket-live.png`.

The history was already pushed, so I did not rewrite it. The other commits keep to one topic each.

## What I would do next

- Add tests for the database code against a real PostgreSQL (claim order, idempotency, cancel).
- Add a lease token for claimed rows, and recover from panics in workers.
- Add a shared rate limiter for several instances, Prometheus metrics and priority aging.
- Send WebSocket events across instances (for example with PostgreSQL `LISTEN/NOTIFY`).
- Add OpenTelemetry tracing, and endpoints to edit and delete templates.
