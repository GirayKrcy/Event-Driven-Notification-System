package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GirayKrcy/notifier/internal/domain"
)

var (
	ErrNotFound          = errors.New("not found")
	ErrNotCancellable    = errors.New("notification can only be cancelled while pending")
	ErrTemplateNameTaken = errors.New("template name already taken")
	ErrInvalidCursor     = errors.New("invalid cursor")
)

type Store struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

var colNames = []string{
	"id", "batch_id", "idempotency_key", "recipient", "channel", "content", "priority", "status",
	"attempts", "max_attempts", "scheduled_at", "next_attempt_at", "provider_message_id",
	"last_error", "correlation_id", "created_at", "updated_at", "sent_at",
}

var (
	cols  = strings.Join(colNames, ", ")
	ncols = "n." + strings.Join(colNames, ", n.")
)

func scan(row pgx.Row) (domain.Notification, error) {
	var n domain.Notification
	var ch, pr, st string
	err := row.Scan(&n.ID, &n.BatchID, &n.IdempotencyKey, &n.To, &ch, &n.Content, &pr, &st,
		&n.Attempts, &n.MaxAttempts, &n.ScheduledAt, &n.NextAttemptAt, &n.ProviderMessageID,
		&n.LastError, &n.CorrelationID, &n.CreatedAt, &n.UpdatedAt, &n.SentAt)
	n.Channel, n.Priority, n.Status = domain.Channel(ch), domain.Priority(pr), domain.Status(st)
	return n, err
}

var insertSQL = `
INSERT INTO notifications
  (id, batch_id, idempotency_key, recipient, channel, content, priority, priority_rank, status,
   max_attempts, scheduled_at, next_attempt_at, correlation_id, created_at, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'pending',$9,$10,$11,$12,$13,$13)
ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
RETURNING ` + cols

// CreateMany inserts all notifications in one transaction / one round trip.
// If an item's idempotency key already exists, the existing row is returned
// in its place (no duplicate is created).
func (s *Store) CreateMany(ctx context.Context, items []domain.Notification) ([]domain.Notification, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	b := &pgx.Batch{}
	for _, n := range items {
		b.Queue(insertSQL, n.ID, n.BatchID, n.IdempotencyKey, n.To, string(n.Channel), n.Content,
			string(n.Priority), n.Priority.Rank(), n.MaxAttempts, n.ScheduledAt, n.NextAttemptAt,
			n.CorrelationID, n.CreatedAt)
	}
	br := tx.SendBatch(ctx, b)
	out := make([]domain.Notification, len(items))
	var dup []int
	for i := range items {
		n, err := scan(br.QueryRow())
		if errors.Is(err, pgx.ErrNoRows) {
			dup = append(dup, i)
			continue
		}
		if err != nil {
			_ = br.Close()
			return nil, err
		}
		out[i] = n
	}
	if err := br.Close(); err != nil {
		return nil, err
	}
	for _, i := range dup {
		n, err := scan(tx.QueryRow(ctx, "SELECT "+cols+" FROM notifications WHERE idempotency_key = $1", *items[i].IdempotencyKey))
		if err != nil {
			return nil, err
		}
		out[i] = n
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) Get(ctx context.Context, id string) (domain.Notification, error) {
	n, err := scan(s.pool.QueryRow(ctx, "SELECT "+cols+" FROM notifications WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return n, ErrNotFound
	}
	return n, err
}

func (s *Store) Cancel(ctx context.Context, id string) (domain.Notification, error) {
	n, err := scan(s.pool.QueryRow(ctx,
		`UPDATE notifications SET status='cancelled', updated_at=$2
		 WHERE id=$1 AND status='pending' RETURNING `+cols, id, time.Now().UTC()))
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gerr := s.Get(ctx, id); errors.Is(gerr, ErrNotFound) {
			return n, ErrNotFound
		}
		return n, ErrNotCancellable
	}
	return n, err
}

// CancelBatch cancels every still-pending notification of a batch.
func (s *Store) CancelBatch(ctx context.Context, batchID string) (int64, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE notifications SET status='cancelled', updated_at=$2 WHERE batch_id=$1 AND status='pending'`,
		batchID, time.Now().UTC())
	return tag.RowsAffected(), err
}

func (s *Store) BatchSummary(ctx context.Context, batchID string) (map[string]int64, error) {
	rows, err := s.pool.Query(ctx, `SELECT status, count(*) FROM notifications WHERE batch_id=$1 GROUP BY status`, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var st string
		var c int64
		if err := rows.Scan(&st, &c); err != nil {
			return nil, err
		}
		out[st] = c
	}
	return out, rows.Err()
}

type ListFilter struct {
	Status  string
	Channel string
	BatchID string
	From    *time.Time
	To      *time.Time
	Limit   int
	Cursor  string
}

// List uses keyset pagination (created_at, id) which stays fast on millions of rows.
func (s *Store) List(ctx context.Context, f ListFilter) ([]domain.Notification, string, error) {
	var where []string
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, fmt.Sprintf(cond, len(args)))
	}
	if f.Status != "" {
		add("status = $%d", f.Status)
	}
	if f.Channel != "" {
		add("channel = $%d", f.Channel)
	}
	if f.BatchID != "" {
		add("batch_id = $%d", f.BatchID)
	}
	if f.From != nil {
		add("created_at >= $%d", *f.From)
	}
	if f.To != nil {
		add("created_at < $%d", *f.To)
	}
	if f.Cursor != "" {
		ts, id, err := decodeCursor(f.Cursor)
		if err != nil {
			return nil, "", err
		}
		args = append(args, ts, id)
		where = append(where, fmt.Sprintf("(created_at, id) < ($%d, $%d)", len(args)-1, len(args)))
	}
	q := "SELECT " + cols + " FROM notifications"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	args = append(args, f.Limit+1)
	q += fmt.Sprintf(" ORDER BY created_at DESC, id DESC LIMIT $%d", len(args))

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []domain.Notification
	for rows.Next() {
		n, err := scan(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > f.Limit {
		out = out[:f.Limit]
		last := out[len(out)-1]
		next = encodeCursor(last.CreatedAt, last.ID)
	}
	return out, next, nil
}

func encodeCursor(t time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d|%s", t.UnixMicro(), id)))
}

// decodeCursor reverses encodeCursor. Every failure is ErrInvalidCursor: which
// part was malformed does not help a client holding an opaque cursor.
func decodeCursor(c string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", ErrInvalidCursor
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return time.Time{}, "", ErrInvalidCursor
	}
	us, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return time.Time{}, "", ErrInvalidCursor
	}
	return time.UnixMicro(us), parts[1], nil
}

// ValidateCursor checks a pagination cursor without touching the database, so
// callers can reject a bad one up front. An empty cursor (first page) is valid.
func ValidateCursor(c string) error {
	if c == "" {
		return nil
	}
	_, _, err := decodeCursor(c)
	return err
}

// ---- worker side -----------------------------------------------------------

// Claim atomically moves up to `limit` due notifications of a channel to
// "processing". SKIP LOCKED lets many workers/instances claim concurrently
// without blocking each other. Order: priority first, then oldest due time.
func (s *Store) Claim(ctx context.Context, ch domain.Channel, limit int, now time.Time) ([]domain.Notification, error) {
	rows, err := s.pool.Query(ctx, `
WITH picked AS (
  SELECT id FROM notifications
  WHERE status = 'pending' AND channel = $1 AND next_attempt_at <= $2
  ORDER BY priority_rank, next_attempt_at
  LIMIT $3
  FOR UPDATE SKIP LOCKED
)
UPDATE notifications n
SET status = 'processing', locked_at = $2, updated_at = $2
FROM picked
WHERE n.id = picked.id
RETURNING `+ncols, string(ch), now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Notification
	for rows.Next() {
		n, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if ri, rj := out[i].Priority.Rank(), out[j].Priority.Rank(); ri != rj {
			return ri < rj
		}
		return out[i].NextAttemptAt.Before(out[j].NextAttemptAt)
	})
	return out, nil
}

func (s *Store) MarkSent(ctx context.Context, id, providerMsgID string, at time.Time) error {
	_, err := s.pool.Exec(ctx, `
UPDATE notifications SET status='sent', attempts=attempts+1, provider_message_id=NULLIF($2,''),
  sent_at=$3, updated_at=$3, last_error=NULL, locked_at=NULL
WHERE id=$1 AND status='processing'`, id, providerMsgID, at)
	return err
}

func (s *Store) MarkRetry(ctx context.Context, id string, next time.Time, errMsg string) error {
	_, err := s.pool.Exec(ctx, `
UPDATE notifications SET status='pending', attempts=attempts+1, next_attempt_at=$2,
  last_error=$3, locked_at=NULL, updated_at=now()
WHERE id=$1 AND status='processing'`, id, next, errMsg)
	return err
}

func (s *Store) MarkFailed(ctx context.Context, id, errMsg string) error {
	_, err := s.pool.Exec(ctx, `
UPDATE notifications SET status='failed', attempts=attempts+1, last_error=$2,
  locked_at=NULL, updated_at=now()
WHERE id=$1 AND status='processing'`, id, errMsg)
	return err
}

// Release puts a claimed notification back without consuming an attempt
// (used on shutdown and while the circuit breaker is open).
func (s *Store) Release(ctx context.Context, id string, next time.Time) error {
	_, err := s.pool.Exec(ctx, `
UPDATE notifications SET status='pending', next_attempt_at=$2, locked_at=NULL, updated_at=now()
WHERE id=$1 AND status='processing'`, id, next)
	return err
}

// RecoverStale re-queues notifications stuck in "processing" (e.g. crashed worker).
func (s *Store) RecoverStale(ctx context.Context, olderThan time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
UPDATE notifications SET status='pending', locked_at=NULL, updated_at=now()
WHERE status='processing' AND locked_at < $1`, olderThan)
	return tag.RowsAffected(), err
}

func (s *Store) QueueStats(ctx context.Context) ([]domain.QueueStat, error) {
	rows, err := s.pool.Query(ctx, `
SELECT channel, priority, status, count(*) FROM notifications
WHERE status IN ('pending','processing') GROUP BY 1,2,3`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.QueueStat
	for rows.Next() {
		var q domain.QueueStat
		if err := rows.Scan(&q.Channel, &q.Priority, &q.Status, &q.Count); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}
