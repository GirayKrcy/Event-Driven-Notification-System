package api

// WebSocket support uses github.com/coder/websocket: the standard library has no
// WebSocket server, and hand-rolling framing, masking, close and ping/pong
// handling is easy to get subtly wrong. The library is small and has no
// dependencies of its own.

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/GirayKrcy/notifier/internal/domain"
	"github.com/GirayKrcy/notifier/internal/events"
	"github.com/GirayKrcy/notifier/internal/store"
)

const (
	wsWriteTimeout = 5 * time.Second
	wsPingInterval = 30 * time.Second
	wsPongTimeout  = 10 * time.Second
)

// ws streams status events for one notification and/or one batch.
func (s *Server) ws(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "live updates are not enabled", nil)
		return
	}
	q := r.URL.Query()
	f := events.Filter{NotificationID: q.Get("notification_id"), BatchID: q.Get("batch_id")}
	if f.NotificationID == "" && f.BatchID == "" {
		writeErr(w, http.StatusBadRequest, "validation_error", "request validation failed",
			[]domain.FieldError{{Field: "notification_id", Message: "notification_id or batch_id is required"}})
		return
	}

	// Subscribe before reading the current state. A change that happens between
	// the two is then either already in the state we read or queued on ch, never
	// lost; at worst the client sees the same status twice.
	ch, unsubscribe, err := s.hub.Subscribe(f)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	defer unsubscribe()

	var first *events.Event
	if f.NotificationID != "" {
		n, err := s.notes.Get(r.Context(), f.NotificationID)
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "notification not found", nil)
			return
		}
		if err != nil {
			s.internal(w, r, err)
			return
		}
		e := events.NotificationStatus(n)
		first = &e
	}

	log := s.log.With("correlation_id", CorrelationID(r.Context()),
		"notification_id", f.NotificationID, "batch_id", f.BatchID)
	c, err := websocket.Accept(w, r, nil) // default options: same-origin requests only
	if err != nil {
		log.Warn("websocket upgrade failed", "error", err) // Accept already wrote the HTTP error
		return
	}
	defer func() { _ = c.CloseNow() }()

	log.Info("websocket opened")
	reason, err := streamEvents(c, ch, first)
	log.Info("websocket closed", "reason", reason, "error", err)
}

// streamEvents writes first (if any), then every event from ch, until the client
// goes away, a write fails, or the hub drops this subscriber. It returns why.
func streamEvents(c *websocket.Conn, ch <-chan events.Event, first *events.Event) (string, error) {
	// Client messages are not used, but something must keep reading so close and
	// ping/pong frames are handled. ctx ends when the connection does.
	ctx := c.CloseRead(context.Background())
	go keepAlive(ctx, c)

	write := func(e events.Event) error {
		wctx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
		defer cancel()
		return wsjson.Write(wctx, c, e)
	}
	if first != nil {
		if err := write(*first); err != nil {
			return "write failed", err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return "connection closed", nil
		case e, ok := <-ch:
			if !ok {
				return "dropped as slow consumer",
					c.Close(websocket.StatusTryAgainLater, "too slow: reconnect and re-read the status")
			}
			if err := write(e); err != nil {
				return "write failed", err
			}
		}
	}
}

// keepAlive pings every wsPingInterval and drops the connection when a pong does
// not arrive within wsPongTimeout.
func keepAlive(ctx context.Context, c *websocket.Conn) {
	t := time.NewTicker(wsPingInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, wsPongTimeout)
			err := c.Ping(pctx)
			cancel()
			if err != nil {
				_ = c.CloseNow()
				return
			}
		}
	}
}
