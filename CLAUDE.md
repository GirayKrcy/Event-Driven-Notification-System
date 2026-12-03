# Project: Event-Driven Notification System (Go)

## Rules
- Standard library first; add a dependency only with a written reason.
- Every behavior change needs a test.
- Before finishing any task run `.\check.ps1` and fix everything it reports.
- Small commits, one concern each, conventional commit messages.
- Never change API shapes without updating internal/api/openapi.yaml.

## Architecture decisions (do not change without asking)
- Postgres is the queue (FOR UPDATE SKIP LOCKED), no Redis/Kafka.
- Rate limit: 100 msg/s per channel, token bucket, per instance.
- Retry: exponential backoff + jitter; transient vs permanent errors.