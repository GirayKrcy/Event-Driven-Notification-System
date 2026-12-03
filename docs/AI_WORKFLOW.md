# AI-assisted workflow

## Tools and roles
- **Claude (chat):** designed the architecture from the assessment brief and wrote the first
  implementation. I used it afterwards to understand the code and to triage review findings.
- **Claude Code (VS Code):** used for a read-only code review and for three small, scoped fixes.
  It worked under a written contract (`CLAUDE.md`) and a single definition of done (`check.ps1`:
  gofmt, vet, build, tests, golangci-lint).

## How I directed the agent
1. Committed the working AI-generated version as a baseline, then worked on a separate branch
   (`review/ai-audit`) so every later change is visible as a diff.
2. Asked Claude Code for a **review only** (no edits). It returned 21 findings.
3. Triaged the findings myself and accepted only a small, verifiable set (see below).
4. One task per prompt, one commit per task. After each task I read `git diff`, ran
   `check.ps1` and checked that CI was green before moving on.
5. Had a **second, independent Claude session** review the pushed branch without my context.
   It found documentation/code inconsistencies that the first review had not looked at
   (listed below). I verified each one against the repo before acting.
## Decisions I made
1. **PostgreSQL as the queue** (no Redis/Kafka): a notification is stored and queued in one
   transaction, so it can never be accepted but lost, and status tracking needs no second system.
   `FOR UPDATE SKIP LOCKED` lets many workers claim rows without blocking each other. I accepted
   lower peak throughput than a broker in exchange for simplicity and durability, which fits a
   time-boxed assessment; a broker would be the next step at much higher volume.
   
2. **Retry policy** (the brief left this open): network errors, timeouts, 408, 429 and 5xx are
   transient and retried with exponential backoff plus jitter (so retries do not arrive in
   synchronized bursts); a provider `Retry-After` is respected. Other 4xx responses mean the
   request itself is wrong, so retrying cannot help and the message fails immediately. After 5
   attempts it is marked `failed` and keeps its last error. A per-channel circuit breaker pauses
   sending after repeated transient failures so a failing provider is not hammered.

3. **Mock provider for load tests:** webhook.site's free tier allows only 50 requests, so load and
   retry behavior were tested against `cmd/mockprovider`; the real integration was verified
   separately with a few requests (`docs/webhook-site.png`).

## Findings I accepted and fixed
| Finding | Change | Verification |
|---|---|---|
| Provider package had 0% test coverage, though all retry decisions depend on its error classification | Added httptest-based table tests (status codes, Retry-After, connection error, request headers) | Mutation check: made 400 non-permanent, the `400 is permanent` case failed; reverted |
| Wrong env config (e.g. `RATE_LIMIT_BURST=0`) silently stalled all delivery | `worker.New` validates config and returns an error; server exits with code 1 | Table-driven test, plus a real run with `RATE_LIMIT_BURST=0` printing `Burst must be >= 1, got 0` |
| `openapi.yaml` lagged behind the code (missing fields, response schemas, error cases) | Synced the spec with the actual responses; no code change | Loaded the spec in Swagger UI (`/docs`) without errors, checked the 202 batch example |

## Problems I found in AI-written code
| Problem | How it surfaced | What I did |
|---|---|---|
| Unchecked `resp.Body.Close()` error | golangci-lint (errcheck) | Explicit ignore wrapper, own commit |
| Files not gofmt-formatted (line endings from copy/paste on Windows) | `check.ps1` | `gofmt -w .` and a `.gitattributes` rule enforcing LF |
| CI lint step failed: prebuilt golangci-lint was built with an older Go than `go.mod` targets | CI log (exit code 3) | Build the linter with the project's Go (`install-mode: goinstall`) |
| Agent added a check I had not asked for (Content-Type in the provider test) | Reading the agent's summary and diff | Kept it: the provider contract is JSON, so asserting it is cheap and useful |
| `AI_WORKFLOW.md` claimed a `.gitattributes` rule that did not exist in the repo | Independent second review | Added the file |
| README said invalid worker settings fail fast, but validation covers only the core settings | Independent second review | Narrowed the claim and documented that not every setting is range-checked |
| README configuration list missed `PROVIDER_TIMEOUT` and `POLL_INTERVAL` | Independent second review | Added both |
| Graceful shutdown waits up to ~30 s, but Docker's default stop timeout (10 s) kills the process earlier | Independent second review | `stop_grace_period: 35s` in `docker-compose.yml` |
| README claimed a webhook.site response configuration that the screenshot does not show | Independent second review | Reworded to what the screenshot proves (request body and headers) |
## Findings considered but not done (and why)
- **No lease token on claimed rows** (a stalled worker could send a message twice): delivery is
  at-least-once by design; the provider also receives `Idempotency-Key: <notification id>`, which
  mitigates duplicates. A full fix needs a schema change and carries more risk than I wanted to take
  at this stage. Documented as a trade-off in the README.
- **Claim index and future-dated rows, batch idempotency edge cases, API inconsistencies:** real but
  low-impact at this scale; listed in the README or left for follow-up.
- **Panic recovery in workers, UTF-8-safe error truncation, correlation-ID cleanup:** valid
  findings; I limited this round to three fixes to keep the change set reviewable. They are the
  next candidates.
- **Low rate limit vs. lock timeout** (with `RATE_LIMIT_PER_SEC=1`, waiting messages can outlive the
  2 min lock and be sent twice) and the **16 MB request cap** for very large batches: documented in
  the README trade-offs instead of changing the code.
- **Reaper does not count recovered attempts** and workers have no panic recovery: acknowledged,
  left as the first follow-up.
## Process notes
- Two commit messages are broader than their content (the gofmt commit also added `CLAUDE.md` and
  `check.ps1`; one docs commit introduced the whole README). The history was already pushed, so I
  chose not to rewrite it. Later commits follow the one-concern-per-commit rule.

## What I would do with more time
- Store integration tests against a real PostgreSQL (claim ordering, idempotency, cancel).
- Lease token / fencing for claimed rows; panic recovery in the worker.
- Shared rate limiter across instances, Prometheus metrics, priority aging.
- Template system, WebSocket updates, OpenTelemetry tracing.