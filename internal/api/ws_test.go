package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/GirayKrcy/notifier/internal/domain"
	"github.com/GirayKrcy/notifier/internal/events"
	"github.com/GirayKrcy/notifier/internal/store"
)

type fakeNotes map[string]domain.Notification

func (f fakeNotes) Get(_ context.Context, id string) (domain.Notification, error) {
	n, ok := f[id]
	if !ok {
		return n, store.ErrNotFound
	}
	return n, nil
}

// Cancel mimics store.Cancel: only pending notifications can be cancelled.
func (f fakeNotes) Cancel(_ context.Context, id string) (domain.Notification, error) {
	n, ok := f[id]
	if !ok {
		return domain.Notification{}, store.ErrNotFound
	}
	if n.Status != domain.Pending {
		return domain.Notification{}, store.ErrNotCancellable
	}
	n.Status, n.UpdatedAt = domain.Cancelled, time.Now().UTC()
	f[id] = n
	return n, nil
}

// fakeSource hands every subscriber the same channel, which the test controls.
type fakeSource struct{ ch chan events.Event }

func (f fakeSource) Subscribe(events.Filter) (<-chan events.Event, func(), error) {
	return f.ch, func() {}, nil
}

func (fakeSource) Publish(events.Event) {}

// syncBuffer collects log output written by server goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func strPtr(s string) *string { return &s }

var wsNote = domain.Notification{ID: "n1", BatchID: strPtr("b1"), Status: domain.Pending, Attempts: 1,
	LastError: strPtr("provider returned 503"), UpdatedAt: time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)}

// newWSServer runs the full handler chain (middleware included) on a real HTTP server.
func newWSServer(t *testing.T, hub eventHub, logOut io.Writer) *httptest.Server {
	t.Helper()
	if logOut == nil {
		logOut = io.Discard
	}
	s := NewServer(nil, nil, slog.New(slog.NewJSONHandler(logOut, nil)), 5)
	s.notes = fakeNotes{wsNote.ID: wsNote}
	s.hub = hub
	ts := httptest.NewServer(s.Routes())
	t.Cleanup(ts.Close)
	return ts
}

func dialWS(t *testing.T, ts *httptest.Server, query string, opts *websocket.DialOptions) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/ws?"+query, opts)
	if c != nil {
		t.Cleanup(func() { _ = c.CloseNow() })
	}
	return c, resp, err
}

func mustDial(t *testing.T, ts *httptest.Server, query string) *websocket.Conn {
	t.Helper()
	c, _, err := dialWS(t, ts, query, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return c
}

func readEvent(t *testing.T, c *websocket.Conn) events.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var e events.Event
	if err := wsjson.Read(ctx, c, &e); err != nil {
		t.Fatalf("read: %v", err)
	}
	return e
}

func TestWSRejectedBeforeUpgrade(t *testing.T) {
	tests := []struct {
		name       string
		hub        eventHub
		query      string
		wantStatus int
		wantCode   string
	}{
		{"no notification_id or batch_id", events.NewHub(), "", http.StatusBadRequest, "validation_error"},
		{"unknown notification", events.NewHub(), "notification_id=missing", http.StatusNotFound, "not_found"},
		{"hub not configured", nil, "notification_id=n1", http.StatusServiceUnavailable, "unavailable"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts := newWSServer(t, tc.hub, nil)
			_, resp, err := dialWS(t, ts, tc.query, nil)
			if err == nil {
				t.Fatal("expected the upgrade to be refused")
			}
			if resp == nil || resp.StatusCode != tc.wantStatus {
				t.Fatalf("want HTTP %d, got %v (err %v)", tc.wantStatus, resp, err)
			}
			var eb errBody
			if err := json.NewDecoder(resp.Body).Decode(&eb); err != nil || eb.Error.Code != tc.wantCode {
				t.Fatalf("want error code %q, got %+v (decode err %v)", tc.wantCode, eb, err)
			}
		})
	}
}

func TestWSSendsCurrentStateFirst(t *testing.T) {
	logs := &syncBuffer{}
	ts := newWSServer(t, events.NewHub(), logs)
	c, _, err := dialWS(t, ts, "notification_id=n1",
		&websocket.DialOptions{HTTPHeader: http.Header{"X-Correlation-ID": {"corr-ws-1"}}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if got, want := readEvent(t, c), events.NotificationStatus(wsNote); !reflect.DeepEqual(got, want) {
		t.Fatalf("first message: got %+v want %+v", got, want)
	}
	// "opened" is logged before the first message is written.
	if l := logs.String(); !strings.Contains(l, `"msg":"websocket opened"`) || !strings.Contains(l, `"correlation_id":"corr-ws-1"`) {
		t.Fatalf("open not logged with correlation id:\n%s", l)
	}
}

func TestWSForwardsOnlyMatchingEvents(t *testing.T) {
	hub := events.NewHub()
	c := mustDial(t, newWSServer(t, hub, nil), "notification_id=n1")
	readEvent(t, c) // current state

	hub.Publish(events.Event{Type: events.TypeNotificationStatus, NotificationID: "n2", Status: "sent"})
	hub.Publish(events.Event{Type: events.TypeNotificationStatus, NotificationID: "n1", Status: "sent", Attempts: 2})
	// Events arrive in order, so if n2's had been forwarded it would come first.
	if e := readEvent(t, c); e.NotificationID != "n1" || e.Status != "sent" || e.Attempts != 2 {
		t.Fatalf("got %+v, want the n1 sent event", e)
	}
}

func TestWSBatchSubscription(t *testing.T) {
	hub := events.NewHub()
	c := mustDial(t, newWSServer(t, hub, nil), "batch_id=b1")

	hub.Publish(events.Event{NotificationID: "n8", BatchID: strPtr("b2"), Status: "sent"})
	hub.Publish(events.Event{NotificationID: "n7", BatchID: strPtr("b1"), Status: "failed"})
	// No current-state message for batches: the first message is the b1 event.
	if e := readEvent(t, c); e.NotificationID != "n7" || e.Status != "failed" {
		t.Fatalf("got %+v, want the b1 event for n7", e)
	}
}

func TestWSClosesWhenDroppedAsSlowConsumer(t *testing.T) {
	src := fakeSource{ch: make(chan events.Event)}
	c := mustDial(t, newWSServer(t, src, nil), "notification_id=n1")
	readEvent(t, c)

	close(src.ch) // what the hub does to a subscriber whose buffer is full
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusTryAgainLater {
		t.Fatalf("want close status %v, got %v (err %v)", websocket.StatusTryAgainLater, got, err)
	}
}

// Without statusWriter.Unwrap, logMW would hide the connection's Hijack method.
func TestLogMiddlewareKeepsHijack(t *testing.T) {
	s := NewServer(nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 5)
	hijackErr := make(chan error, 1)
	ts := httptest.NewServer(s.logMW(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
		hijackErr <- err
	})))
	defer ts.Close()

	if resp, err := http.Get(ts.URL); err == nil { // the hijacked connection is closed without a response
		_ = resp.Body.Close()
	}
	if err := <-hijackErr; err != nil {
		t.Fatalf("hijack through logMW failed: %v", err)
	}
}
