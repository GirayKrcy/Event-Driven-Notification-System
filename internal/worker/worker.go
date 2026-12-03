package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/GirayKrcy/notifier/internal/domain"
	"github.com/GirayKrcy/notifier/internal/events"
	"github.com/GirayKrcy/notifier/internal/metrics"
	"github.com/GirayKrcy/notifier/internal/provider"
)

type Store interface {
	Claim(ctx context.Context, ch domain.Channel, limit int, now time.Time) ([]domain.Notification, error)
	MarkSent(ctx context.Context, id, providerMsgID string, at time.Time) error
	MarkRetry(ctx context.Context, id string, next time.Time, errMsg string) error
	MarkFailed(ctx context.Context, id, errMsg string) error
	Release(ctx context.Context, id string, next time.Time) error
	RecoverStale(ctx context.Context, olderThan time.Time) (int64, error)
}

type Sender interface {
	Send(ctx context.Context, n domain.Notification) (string, error)
}

// Publisher receives a status event after each delivery outcome is stored.
// *events.Hub implements it.
type Publisher interface {
	Publish(e events.Event)
}

type Config struct {
	RatePerSec       float64       // max messages per second PER CHANNEL
	Burst            int           // token bucket burst (1 = evenly paced)
	Workers          int           // concurrent senders per channel
	BatchSize        int           // rows claimed per DB round trip
	Poll             time.Duration // sleep when queue is empty
	BackoffBase      time.Duration
	BackoffMax       time.Duration
	LockTimeout      time.Duration // "processing" older than this is considered crashed
	BreakerThreshold int           // consecutive transient failures before opening
	BreakerCooldown  time.Duration
}

type Engine struct {
	cfg      Config
	st       Store
	sender   Sender
	pub      Publisher // nil: no events
	m        *metrics.Metrics
	log      *slog.Logger
	limiters map[domain.Channel]*rate.Limiter
	breakers map[domain.Channel]*breaker
	jobs     map[domain.Channel]chan domain.Notification

	dispWG, workWG sync.WaitGroup
	workCtx        context.Context
	cancelWork     context.CancelFunc
}

// validate rejects settings that would make the engine stall or spin without
// ever sending (e.g. Burst 0 makes every limiter Wait fail).
func (c Config) validate() error {
	var errs []error
	check := func(bad bool, format string, args ...any) {
		if bad {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}
	check(c.RatePerSec <= 0, "RatePerSec must be > 0, got %v", c.RatePerSec)
	check(c.Burst < 1, "Burst must be >= 1, got %d", c.Burst)
	check(c.Workers < 1, "Workers must be >= 1, got %d", c.Workers)
	check(c.BatchSize < 1, "BatchSize must be >= 1, got %d", c.BatchSize)
	check(c.BackoffBase <= 0, "BackoffBase must be > 0, got %v", c.BackoffBase)
	check(c.BackoffMax < c.BackoffBase, "BackoffMax (%v) must be >= BackoffBase (%v)", c.BackoffMax, c.BackoffBase)
	check(c.LockTimeout <= 0, "LockTimeout must be > 0, got %v", c.LockTimeout)
	return errors.Join(errs...)
}

func New(cfg Config, st Store, sender Sender, m *metrics.Metrics, log *slog.Logger) (*Engine, error) {
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("worker: invalid config: %w", err)
	}
	e := &Engine{
		cfg: cfg, st: st, sender: sender, m: m, log: log,
		limiters: map[domain.Channel]*rate.Limiter{},
		breakers: map[domain.Channel]*breaker{},
		jobs:     map[domain.Channel]chan domain.Notification{},
	}
	e.workCtx, e.cancelWork = context.WithCancel(context.Background())
	for _, ch := range domain.AllChannels {
		e.limiters[ch] = rate.NewLimiter(rate.Limit(cfg.RatePerSec), cfg.Burst)
		e.breakers[ch] = &breaker{threshold: cfg.BreakerThreshold, cooldown: cfg.BreakerCooldown}
		e.jobs[ch] = make(chan domain.Notification, cfg.BatchSize)
	}
	return e, nil
}

// WithPublisher makes the engine publish status events to p and returns e.
// Call it before Start.
func (e *Engine) WithPublisher(p Publisher) *Engine {
	e.pub = p
	return e
}

// publishStored announces n's outcome. Call it only after the outcome was
// written, so an event always matches what the database holds: n becomes the
// stored row (one more attempt, the new status and last error).
func (e *Engine) publishStored(n domain.Notification, st domain.Status, lastErr *string, at time.Time) {
	if e.pub == nil {
		return
	}
	n.Status, n.Attempts, n.LastError, n.UpdatedAt = st, n.Attempts+1, lastErr, at
	e.pub.Publish(events.NotificationStatus(n))
}

// Start launches dispatchers, workers and the stale-lock reaper.
// Cancel ctx to begin shutdown, then call Stop.
func (e *Engine) Start(ctx context.Context) {
	for _, ch := range domain.AllChannels {
		for i := 0; i < e.cfg.Workers; i++ {
			e.workWG.Add(1)
			go e.worker(ch)
		}
		e.dispWG.Add(1)
		go e.dispatch(ctx, ch)
	}
	e.dispWG.Add(1)
	go e.reaper(ctx)
}

// Stop waits for in-flight work; after `grace` it cancels outstanding sends.
func (e *Engine) Stop(grace time.Duration) {
	e.dispWG.Wait()
	for _, c := range e.jobs {
		close(c)
	}
	done := make(chan struct{})
	go func() { e.workWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		e.cancelWork()
		<-done
	}
}

func (e *Engine) dispatch(ctx context.Context, ch domain.Channel) {
	defer e.dispWG.Done()
	br := e.breakers[ch]
	for ctx.Err() == nil {
		if ok, wait := br.allow(time.Now()); !ok {
			sleep(ctx, wait)
			continue
		}
		batch, err := e.st.Claim(ctx, ch, e.cfg.BatchSize, time.Now().UTC())
		if err != nil {
			if ctx.Err() == nil {
				e.log.Error("claim failed", "channel", ch, "error", err)
			}
			sleep(ctx, time.Second)
			continue
		}
		if len(batch) == 0 {
			sleep(ctx, e.cfg.Poll)
			continue
		}
		for i, n := range batch {
			select {
			case e.jobs[ch] <- n: // blocks when workers are busy = natural back-pressure
			case <-ctx.Done():
				for _, rest := range batch[i:] {
					e.release(rest, time.Now())
				}
				return
			}
		}
	}
}

func (e *Engine) worker(ch domain.Channel) {
	defer e.workWG.Done()
	for n := range e.jobs[ch] {
		e.process(n)
	}
}

func (e *Engine) reaper(ctx context.Context) {
	defer e.dispWG.Done()
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := e.st.RecoverStale(ctx, time.Now().UTC().Add(-e.cfg.LockTimeout))
			if err != nil && ctx.Err() == nil {
				e.log.Error("recover stale failed", "error", err)
			} else if n > 0 {
				e.log.Warn("recovered stale notifications", "count", n)
			}
		}
	}
}

func (e *Engine) process(n domain.Notification) {
	log := e.log.With("notification_id", n.ID, "channel", n.Channel, "correlation_id", n.CorrelationID)
	ch := n.Channel
	br := e.breakers[ch]

	if ok, wait := br.allow(time.Now()); !ok {
		e.release(n, time.Now().Add(wait))
		return
	}
	if err := e.limiters[ch].Wait(e.workCtx); err != nil { // enforces max N msg/sec/channel
		e.release(n, time.Now())
		return
	}

	start := time.Now()
	msgID, err := e.sender.Send(e.workCtx, n)
	e.m.ObserveProvider(string(ch), time.Since(start))

	ctx, cancel := persistCtx()
	defer cancel()

	if err == nil {
		br.success()
		now := time.Now().UTC()
		if err := e.st.MarkSent(ctx, n.ID, msgID, now); err != nil {
			log.Error("mark sent failed", "error", err)
			return
		}
		e.publishStored(n, domain.Sent, nil, now)
		e.m.Sent(string(ch), now.Sub(n.CreatedAt))
		log.Info("notification sent", "attempt", n.Attempts+1, "provider_message_id", msgID)
		return
	}

	if e.workCtx.Err() != nil { // shutting down: don't burn an attempt
		e.release(n, time.Now())
		return
	}

	var perr *provider.Error
	permanent := errors.As(err, &perr) && perr.Permanent
	if !permanent {
		br.failure(time.Now())
	}
	msg := truncate(err.Error(), 500)
	attempt := n.Attempts + 1

	if permanent || attempt >= n.MaxAttempts {
		if err := e.st.MarkFailed(ctx, n.ID, msg); err != nil {
			log.Error("mark failed failed", "error", err)
			return
		}
		e.publishStored(n, domain.Failed, &msg, time.Now().UTC())
		e.m.Failed(string(ch))
		log.Error("notification failed permanently", "attempt", attempt, "permanent", permanent, "error", msg)
		return
	}

	delay := Backoff(attempt, e.cfg.BackoffBase, e.cfg.BackoffMax)
	if perr != nil && perr.RetryAfter > delay {
		delay = perr.RetryAfter
	}
	if err := e.st.MarkRetry(ctx, n.ID, time.Now().UTC().Add(delay), msg); err != nil {
		log.Error("mark retry failed", "error", err)
		return
	}
	e.publishStored(n, domain.Pending, &msg, time.Now().UTC())
	e.m.Retried(string(ch))
	log.Warn("delivery failed, will retry", "attempt", attempt, "retry_in", delay.String(), "error", msg)
}

// release publishes no event: the notification is back to pending with the same
// attempts, which is what a watcher already saw before it was claimed.
func (e *Engine) release(n domain.Notification, next time.Time) {
	ctx, cancel := persistCtx()
	defer cancel()
	if err := e.st.Release(ctx, n.ID, next.UTC()); err != nil {
		e.log.Error("release failed", "notification_id", n.ID, "error", err)
	}
}

// persistCtx is independent of shutdown so final DB writes still happen.
func persistCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Second)
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// Backoff = exponential (base * 2^(attempt-1)) capped at max, with "equal jitter"
// so that many failed messages don't all retry at the same instant.
func Backoff(attempt int, base, max time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 30 {
		attempt = 30
	}
	d := base << (attempt - 1)
	if d <= 0 || d > max {
		d = max
	}
	half := d / 2
	return half + time.Duration(rand.Int63n(int64(half)+1))
}

// breaker is a simple per-channel circuit breaker: after `threshold` consecutive
// transient failures it stays open for `cooldown`; one success resets it.
type breaker struct {
	mu        sync.Mutex
	fails     int
	openUntil time.Time
	threshold int
	cooldown  time.Duration
}

func (b *breaker) allow(now time.Time) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if now.Before(b.openUntil) {
		return false, b.openUntil.Sub(now)
	}
	return true, 0
}

func (b *breaker) success() {
	b.mu.Lock()
	b.fails = 0
	b.mu.Unlock()
}

func (b *breaker) failure(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fails++
	if b.fails >= b.threshold {
		b.openUntil = now.Add(b.cooldown)
	}
}
