// Package events fans out notification status changes to in-process
// subscribers that watch a specific notification or batch.
package events

import (
	"errors"
	"sync"
	"time"

	"github.com/GirayKrcy/notifier/internal/domain"
)

// TypeNotificationStatus is the type of an event describing a notification's new status.
const TypeNotificationStatus = "notification.status"

// NotificationStatus describes n's current status as an event.
func NotificationStatus(n domain.Notification) Event {
	return Event{
		Type: TypeNotificationStatus, NotificationID: n.ID, BatchID: n.BatchID, Status: string(n.Status),
		Attempts: n.Attempts, LastError: n.LastError, UpdatedAt: n.UpdatedAt,
	}
}

type Event struct {
	Type           string    `json:"type"`
	NotificationID string    `json:"notification_id"`
	BatchID        *string   `json:"batch_id,omitempty"`
	Status         string    `json:"status"`
	Attempts       int       `json:"attempts"`
	LastError      *string   `json:"last_error,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Filter selects events by notification id and/or batch id. When both are set,
// an event matching either one is delivered. At least one must be set: there is
// deliberately no "watch everything" mode.
type Filter struct {
	NotificationID string
	BatchID        string
}

func (f Filter) matches(e Event) bool {
	return (f.NotificationID != "" && e.NotificationID == f.NotificationID) ||
		(f.BatchID != "" && e.BatchID != nil && *e.BatchID == f.BatchID)
}

var ErrEmptyFilter = errors.New("events: filter needs a notification id or a batch id")

// bufferSize is how many undelivered events a subscriber may fall behind by.
const bufferSize = 16

type subscriber struct {
	f  Filter
	ch chan Event
}

// Hub is safe for concurrent use. A nil *Hub accepts Publish and ignores it, so
// publishers can hold an optional hub without nil checks.
type Hub struct {
	mu   sync.Mutex
	subs map[*subscriber]struct{}
}

func NewHub() *Hub { return &Hub{subs: map[*subscriber]struct{}{}} }

// Subscribe registers f and returns a channel of matching events plus a cancel
// function. Cancel may be called any number of times; the channel is closed
// exactly once, either by cancel or by the hub dropping a slow subscriber.
func (h *Hub) Subscribe(f Filter) (<-chan Event, func(), error) {
	if f.NotificationID == "" && f.BatchID == "" {
		return nil, nil, ErrEmptyFilter
	}
	s := &subscriber{f: f, ch: make(chan Event, bufferSize)}
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s.ch, func() { h.remove(s) }, nil
}

// Publish delivers e to every matching subscriber without blocking.
//
// A subscriber whose buffer is full is disconnected: it is removed and its
// channel closed. One slow consumer must never stall the publisher (the worker)
// or other subscribers, and silently skipping events would leave the client
// with a wrong picture. A closed channel tells it to reconnect and re-read the
// current state from the API.
func (h *Hub) Publish(e Event) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if !s.f.matches(e) {
			continue
		}
		select {
		case s.ch <- e:
		default:
			h.removeLocked(s)
		}
	}
}

func (h *Hub) remove(s *subscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removeLocked(s)
}

// removeLocked closes s's channel only if s is still registered, so cancel and
// slow-consumer eviction can race without closing a channel twice. Sends happen
// under the same lock, so nothing is ever sent on a closed channel.
func (h *Hub) removeLocked(s *subscriber) {
	if _, ok := h.subs[s]; ok {
		delete(h.subs, s)
		close(s.ch)
	}
}
