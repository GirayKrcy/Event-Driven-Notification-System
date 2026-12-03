# How I used AI on this project

## Tools

- **Claude (chat)** helped me design the system from the assessment text and wrote the first
  version of the code. Later I used it to understand the code and to sort through review findings.
- **Claude Code (in VS Code)** did a review of the code and three small fixes. It worked under
  written rules in `CLAUDE.md`. Its definition of done was `check.ps1`, a script that runs gofmt,
  go vet, build, the tests and golangci-lint.

## How I worked

1. I committed the first working version as a baseline and made all later changes on a separate
   branch (`review/ai-audit`), so every change shows up as a diff.
2. I asked Claude Code to review the code without changing anything. It returned 21 findings.
3. I went through the findings and chose a small set that I could check myself.
4. I gave Claude Code one task at a time. After each task I read `git diff`, ran `check.ps1`,
   waited for CI to turn green and made one commit.
5. I asked a second Claude session, with no knowledge of my earlier work, to review the pushed
   branch. I checked each of its findings against the repository before changing anything.

## Decisions I made

**PostgreSQL as the queue.** A notification is saved and queued in one step, so it cannot be
accepted and then lost, and status tracking needs no second system. `FOR UPDATE SKIP LOCKED` lets
many workers take rows at the same time. I accepted a lower peak throughput than a message broker
because it keeps the system simple and safe. At much higher volume a broker would be the next step.

**Retry policy.** The task left this part open. Network errors, timeouts, 408, 429 and 5xx are
temporary, so they are retried with a growing wait and some random jitter, and `Retry-After` is
respected. Other 4xx answers mean the request itself is wrong, so retrying cannot help and the
notification fails right away. After 5 attempts it is marked `failed` and keeps its last error. A
circuit breaker per channel pauses sending after many temporary failures in a row, so a failing
provider is not hit even harder.

**Mock provider for load tests.** The free webhook.site plan allows only 50 requests. I used the
mock provider for load and retry tests and sent only a few real requests to webhook.site to prove
the integration (`docs/webhook-site.png`).

## Findings I fixed

| Finding | What I changed | How I checked it |
|---|---|---|
| The provider package had no tests, but all retry decisions depend on how it sorts provider answers. | Added table-driven tests with a local test server: status codes, `Retry-After`, connection error and request headers. | I broke the code on purpose (a 400 answer no longer permanent). The test for 400 failed. Then I reverted the change. |
| A wrong setting such as `RATE_LIMIT_BURST=0` would quietly stop all delivery. | The worker checks its main settings at startup and the server exits with an error. | A table-driven test, and a real run with `RATE_LIMIT_BURST=0` that stopped with `Burst must be >= 1, got 0`. |
| `openapi.yaml` was behind the code (missing fields, response shapes and error cases). | Updated the spec to match the real responses. No code changed. | Opened `/docs` in Swagger UI without errors and checked the example of the batch response. |

## Problems in the AI-written code and docs

| Problem | How I found it | What I did |
|---|---|---|
| An error from `resp.Body.Close()` was not checked. | golangci-lint (errcheck) | Added a small wrapper that ignores it on purpose. |
| Files were not gofmt-formatted because of Windows line endings after copy and paste. | `check.ps1` | Ran `gofmt -w .` and added a `.gitattributes` file that forces LF. |
| The CI lint step failed. The ready-made golangci-lint was built with an older Go than the one in `go.mod`. | CI log (exit code 3) | The linter is now built with the project's Go version. |
| The agent added a check I had not asked for (Content-Type in the provider test). | The agent's summary and the diff | I kept it. The provider expects JSON, so checking it is cheap and useful.|
| These notes mentioned a `.gitattributes` file that was not in the repository yet. | The second review | Added the file. |
| The README said that invalid worker settings stop the server, but only the main settings are checked. | The second review | Made the claim smaller and noted the gap. |
| The README did not list `PROVIDER_TIMEOUT` and `POLL_INTERVAL`. | The second review | Added both. |
| The app waits up to about 30 seconds on shutdown, but Docker kills a container after 10 seconds. | The second review | Added `stop_grace_period: 35s` to `docker-compose.yml`. |
| The README said the webhook.site answer was configured, but the screenshot does not show that. | The second review | Now it only states what the screenshot shows: the request body and headers. |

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
  change. This showed me that the written rules work.
- It added a message for `variables` sent without `template_id`. I kept it.

How I checked it: unit tests, including one that counts database queries for a batch of 1000
items (two template IDs, one query each). Then I ran it against a real PostgreSQL. A template was
created and read back, a duplicate name returned 409, a malformed placeholder returned 400, and an
unknown ID returned 404. A notification created from a template was filled in correctly and
delivered, a missing variable returned 400 with a clear message, and a batch of three used the
same template with different values.
## Process notes

Two commit messages are wider than their content. The gofmt commit also added `CLAUDE.md` and
`check.ps1`, and one docs commit added the whole README. The history was already pushed, so I did
not rewrite it. Later commits keep to one topic each.

## What I would do next

- Add tests for the database code against a real PostgreSQL (claim order, idempotency, cancel).
- Add a lease token for claimed rows, and recover from panics in workers.
- Add a shared rate limiter for several instances, Prometheus metrics and priority aging.
- Build WebSocket updates and OpenTelemetry tracing, and add endpoints to edit and delete templates.