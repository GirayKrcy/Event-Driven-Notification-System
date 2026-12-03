package events

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/GirayKrcy/notifier/internal/domain"
)

func ptr(s string) *string { return &s }

// tryRecv reports whether an event is waiting. Publish is synchronous, so after
// it returns a delivered event is already in the buffer.
func tryRecv(ch <-chan Event) (Event, bool) {
	select {
	case e, ok := <-ch:
		return e, ok
	default:
		return Event{}, false
	}
}

func subCount(h *Hub) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

func TestFilter(t *testing.T) {
	tests := []struct {
		name   string
		filter Filter
		event  Event
		want   bool
	}{
		{"id matches", Filter{NotificationID: "n1"}, Event{NotificationID: "n1"}, true},
		{"id differs", Filter{NotificationID: "n1"}, Event{NotificationID: "n2"}, false},
		{"batch matches", Filter{BatchID: "b1"}, Event{NotificationID: "n9", BatchID: ptr("b1")}, true},
		{"batch differs", Filter{BatchID: "b1"}, Event{NotificationID: "n9", BatchID: ptr("b2")}, false},
		{"event without batch", Filter{BatchID: "b1"}, Event{NotificationID: "n9"}, false},
		{"both set, id matches", Filter{NotificationID: "n1", BatchID: "b1"}, Event{NotificationID: "n1"}, true},
		{"both set, batch matches", Filter{NotificationID: "n1", BatchID: "b1"},
			Event{NotificationID: "n2", BatchID: ptr("b1")}, true},
		{"both set, neither matches", Filter{NotificationID: "n1", BatchID: "b1"},
			Event{NotificationID: "n2", BatchID: ptr("b2")}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHub()
			ch, cancel, err := h.Subscribe(tc.filter)
			if err != nil {
				t.Fatalf("subscribe: %v", err)
			}
			defer cancel()
			tc.event.Type = TypeNotificationStatus
			h.Publish(tc.event)
			got, ok := tryRecv(ch)
			if ok != tc.want {
				t.Fatalf("delivered = %v, want %v", ok, tc.want)
			}
			if ok && got.NotificationID != tc.event.NotificationID {
				t.Fatalf("got %+v want %+v", got, tc.event)
			}
		})
	}
}

func TestSubscribeRejectsEmptyFilter(t *testing.T) {
	h := NewHub()
	ch, cancel, err := h.Subscribe(Filter{})
	if !errors.Is(err, ErrEmptyFilter) || ch != nil || cancel != nil {
		t.Fatalf("got ch=%v cancel=%v err=%v, want ErrEmptyFilter", ch, cancel != nil, err)
	}
	if n := subCount(h); n != 0 {
		t.Fatalf("subscriber registered despite error: %d", n)
	}
}

func TestCancel(t *testing.T) {
	h := NewHub()
	ch, cancel, _ := h.Subscribe(Filter{NotificationID: "n1"})
	cancel()
	if _, ok := <-ch; ok {
		t.Fatal("channel should be closed after cancel")
	}
	h.Publish(Event{NotificationID: "n1"}) // must not send on the closed channel
	cancel()                               // second call is a no-op
	if n := subCount(h); n != 0 {
		t.Fatalf("subscriber still registered: %d", n)
	}
}

func TestSlowSubscriberIsDropped(t *testing.T) {
	h := NewHub()
	slow, cancelSlow, _ := h.Subscribe(Filter{NotificationID: "n1"})
	fast, cancelFast, _ := h.Subscribe(Filter{BatchID: "b1"})
	defer cancelFast()

	var fastGot int
	for i := 0; i < bufferSize+1; i++ {
		h.Publish(Event{NotificationID: "n1", BatchID: ptr("b1"), Attempts: i})
		if _, ok := tryRecv(fast); ok { // fast keeps up
			fastGot++
		}
	}
	if fastGot != bufferSize+1 {
		t.Fatalf("fast subscriber got %d events, want %d", fastGot, bufferSize+1)
	}

	// The slow one keeps the events that fit, then sees its channel closed.
	for i := 0; i < bufferSize; i++ {
		e, ok := <-slow
		if !ok || e.Attempts != i {
			t.Fatalf("slow event %d: got %+v ok=%v", i, e, ok)
		}
	}
	if _, ok := <-slow; ok {
		t.Fatal("slow subscriber's channel should be closed")
	}
	if n := subCount(h); n != 1 {
		t.Fatalf("want only the fast subscriber left, have %d", n)
	}
	cancelSlow() // already evicted: must not close twice

	h.Publish(Event{NotificationID: "n1", BatchID: ptr("b1")})
	if _, ok := tryRecv(fast); !ok {
		t.Fatal("fast subscriber should still receive events")
	}
}

func TestNotificationStatus(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	n := domain.Notification{ID: "n1", BatchID: ptr("b1"), Status: domain.Failed, Attempts: 3,
		LastError: ptr("boom"), UpdatedAt: at, Content: "not part of the event"}
	want := Event{Type: TypeNotificationStatus, NotificationID: "n1", BatchID: ptr("b1"), Status: "failed",
		Attempts: 3, LastError: ptr("boom"), UpdatedAt: at}
	if got := NotificationStatus(n); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestPublishOnNilHub(t *testing.T) {
	var h *Hub
	h.Publish(Event{NotificationID: "n1"}) // must not panic
}

// TestConcurrentUse is meant to run under `go test -race`.
func TestConcurrentUse(t *testing.T) {
	const subscribers, publishers, perPublisher = 40, 8, 300
	h := NewHub()
	done := make(chan struct{})
	var subWG, pubWG sync.WaitGroup

	for i := range subscribers {
		subWG.Add(1)
		go func() {
			defer subWG.Done()
			f := Filter{NotificationID: fmt.Sprintf("n%d", i%4)}
			if i%2 == 0 {
				f.BatchID = "b"
			}
			ch, cancel, err := h.Subscribe(f)
			if err != nil {
				t.Error(err)
				return
			}
			defer cancel() // after an earlier cancel or eviction this must be a no-op
			received := 0
			for {
				select {
				case _, ok := <-ch:
					if !ok { // cancelled below or evicted as slow
						return
					}
					if received++; i%3 == 0 && received == 5 {
						cancel()
					}
				case <-done:
					cancel()
					for range ch { // drain until closed
					}
					return
				}
			}
		}()
	}
	for p := range publishers {
		pubWG.Add(1)
		go func() {
			defer pubWG.Done()
			for j := range perPublisher {
				e := Event{Type: TypeNotificationStatus, NotificationID: fmt.Sprintf("n%d", j%4), Attempts: j}
				if (p+j)%2 == 0 {
					e.BatchID = ptr("b")
				}
				h.Publish(e)
			}
		}()
	}

	pubWG.Wait()
	close(done)
	subWG.Wait()
	if n := subCount(h); n != 0 {
		t.Fatalf("subscribers leaked: %d", n)
	}
}
