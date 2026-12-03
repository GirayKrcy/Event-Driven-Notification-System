package api

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"github.com/GirayKrcy/notifier/internal/domain"
	"github.com/GirayKrcy/notifier/internal/events"
)

// recordingHub records published events; subscribing is not needed here.
type recordingHub struct {
	mu  sync.Mutex
	evs []events.Event
}

func (h *recordingHub) Subscribe(events.Filter) (<-chan events.Event, func(), error) {
	return nil, nil, errors.New("not used")
}

func (h *recordingHub) Publish(e events.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.evs = append(h.evs, e)
}

func TestCancelPublishesEvent(t *testing.T) {
	tests := []struct {
		name       string
		id         string
		noHub      bool
		wantStatus int
		wantEvent  bool
	}{
		{name: "cancelled", id: "pending-1", wantStatus: http.StatusOK, wantEvent: true},
		{name: "not found", id: "missing", wantStatus: http.StatusNotFound},
		{name: "not cancellable", id: "sent-1", wantStatus: http.StatusConflict},
		{name: "cancelled without a hub", id: "pending-1", noHub: true, wantStatus: http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 5)
			s.notes = fakeNotes{
				"pending-1": {ID: "pending-1", BatchID: strPtr("b1"), Status: domain.Pending, Attempts: 1},
				"sent-1":    {ID: "sent-1", Status: domain.Sent, Attempts: 1},
			}
			hub := &recordingHub{}
			if !tc.noHub {
				s.hub = hub
			}

			rec := post(s.Routes(), "/api/v1/notifications/"+tc.id+"/cancel", "")
			if rec.Code != tc.wantStatus {
				t.Fatalf("status: got %d want %d: %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if !tc.wantEvent {
				if len(hub.evs) != 0 {
					t.Fatalf("want no event, got %+v", hub.evs)
				}
				return
			}
			if len(hub.evs) != 1 {
				t.Fatalf("want one event, got %+v", hub.evs)
			}
			e := hub.evs[0]
			if e.Type != events.TypeNotificationStatus || e.NotificationID != tc.id || e.Status != "cancelled" ||
				e.Attempts != 1 || e.BatchID == nil || *e.BatchID != "b1" || e.UpdatedAt.IsZero() {
				t.Fatalf("unexpected event %+v", e)
			}
		})
	}
}
