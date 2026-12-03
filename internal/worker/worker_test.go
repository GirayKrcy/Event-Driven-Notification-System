package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GirayKrcy/notifier/internal/domain"
	"github.com/GirayKrcy/notifier/internal/metrics"
	"github.com/GirayKrcy/notifier/internal/provider"
)

type fakeStore struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeStore) rec(s string) { f.mu.Lock(); f.calls = append(f.calls, s); f.mu.Unlock() }
func (f *fakeStore) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return ""
	}
	return f.calls[len(f.calls)-1]
}
func (f *fakeStore) Claim(context.Context, domain.Channel, int, time.Time) ([]domain.Notification, error) {
	return nil, nil
}
func (f *fakeStore) MarkSent(context.Context, string, string, time.Time) error {
	f.rec("sent")
	return nil
}
func (f *fakeStore) MarkRetry(context.Context, string, time.Time, string) error {
	f.rec("retry")
	return nil
}
func (f *fakeStore) MarkFailed(context.Context, string, string) error       { f.rec("failed"); return nil }
func (f *fakeStore) Release(context.Context, string, time.Time) error       { f.rec("release"); return nil }
func (f *fakeStore) RecoverStale(context.Context, time.Time) (int64, error) { return 0, nil }

type fakeSender struct{ err error }

func (f fakeSender) Send(context.Context, domain.Notification) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return "msg-1", nil
}

func validConfig() Config {
	return Config{
		RatePerSec: 1000, Burst: 10, Workers: 1, BatchSize: 10, Poll: time.Millisecond,
		BackoffBase: time.Millisecond, BackoffMax: time.Second, LockTimeout: time.Minute,
		BreakerThreshold: 1000, BreakerCooldown: time.Second,
	}
}

func newEngineWith(t *testing.T, cfg Config, st Store, s Sender) *Engine {
	t.Helper()
	e, err := New(cfg, st, s, metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return e
}

func newEngine(t *testing.T, st Store, s Sender) *Engine {
	t.Helper()
	return newEngineWith(t, validConfig(), st, s)
}

func note(attempts int) domain.Notification {
	return domain.Notification{ID: "1", Channel: domain.SMS, Attempts: attempts, MaxAttempts: 5, CreatedAt: time.Now()}
}

func TestProcess(t *testing.T) {
	tests := []struct {
		name string
		err  error
		n    domain.Notification
		want string
	}{
		{"success", nil, note(0), "sent"},
		{"transient error retries", &provider.Error{Status: 503, Err: errors.New("x")}, note(0), "retry"},
		{"transient error on last attempt fails", &provider.Error{Status: 503, Err: errors.New("x")}, note(4), "failed"},
		{"permanent error fails immediately", &provider.Error{Permanent: true, Status: 400, Err: errors.New("x")}, note(0), "failed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeStore{}
			newEngine(t, st, fakeSender{err: tc.err}).process(tc.n)
			if got := st.last(); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestRateLimit(t *testing.T) {
	cfg := validConfig()
	cfg.RatePerSec, cfg.Burst = 50, 1
	e := newEngineWith(t, cfg, &fakeStore{}, fakeSender{})
	start := time.Now()
	for i := 0; i < 11; i++ { // 1 immediate + 10 paced at 20ms = ~200ms
		e.process(note(0))
	}
	if el := time.Since(start); el < 180*time.Millisecond {
		t.Fatalf("rate limit not enforced, 11 sends took only %v", el)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string // substring of the error, "" = valid
	}{
		{"valid", func(*Config) {}, ""},
		{"BackoffMax equal to BackoffBase is valid", func(c *Config) { c.BackoffMax = c.BackoffBase }, ""},
		{"zero rate", func(c *Config) { c.RatePerSec = 0 }, "RatePerSec"},
		{"negative rate", func(c *Config) { c.RatePerSec = -1 }, "RatePerSec"},
		{"zero burst", func(c *Config) { c.Burst = 0 }, "Burst"},
		{"zero workers", func(c *Config) { c.Workers = 0 }, "Workers"},
		{"zero batch size", func(c *Config) { c.BatchSize = 0 }, "BatchSize"},
		{"zero backoff base", func(c *Config) { c.BackoffBase = 0 }, "BackoffBase"},
		{"backoff max below base", func(c *Config) { c.BackoffMax = c.BackoffBase / 2 }, "BackoffMax"},
		{"zero lock timeout", func(c *Config) { c.LockTimeout = 0 }, "LockTimeout"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig()
			tc.mutate(&cfg)
			e, err := New(cfg, &fakeStore{}, fakeSender{}, metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if tc.wantErr == "" {
				if err != nil || e == nil {
					t.Fatalf("expected valid config, got engine=%v err=%v", e, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error mentioning %q, got %v", tc.wantErr, err)
			}
			if e != nil {
				t.Fatal("expected nil engine on invalid config")
			}
		})
	}
}

func TestNewReportsAllConfigErrors(t *testing.T) {
	_, err := New(Config{}, &fakeStore{}, fakeSender{}, metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil {
		t.Fatal("expected error for zero config")
	}
	for _, field := range []string{"RatePerSec", "Burst", "Workers", "BatchSize", "BackoffBase", "LockTimeout"} {
		if !strings.Contains(err.Error(), field) {
			t.Errorf("error does not mention %s: %v", field, err)
		}
	}
}

func TestBackoff(t *testing.T) {
	base, max := time.Second, 10*time.Second
	for attempt := 1; attempt <= 10; attempt++ {
		d := Backoff(attempt, base, max)
		if d <= 0 || d > max {
			t.Fatalf("attempt %d: backoff %v out of range", attempt, d)
		}
	}
	if d := Backoff(1, base, max); d < 500*time.Millisecond || d > time.Second {
		t.Fatalf("attempt 1 should be in [0.5s,1s], got %v", d)
	}
}

func TestBreaker(t *testing.T) {
	b := &breaker{threshold: 2, cooldown: time.Minute}
	now := time.Now()
	b.failure(now)
	if ok, _ := b.allow(now); !ok {
		t.Fatal("should still be closed after 1 failure")
	}
	b.failure(now)
	if ok, _ := b.allow(now); ok {
		t.Fatal("should be open after 2 failures")
	}
	if ok, _ := b.allow(now.Add(2 * time.Minute)); !ok {
		t.Fatal("should close after cooldown")
	}
}
