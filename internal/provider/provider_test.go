package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GirayKrcy/notifier/internal/domain"
)

func testNote() domain.Notification {
	return domain.Notification{ID: "n-1", To: "+905551234567", Channel: domain.SMS, Content: "hi", CorrelationID: "corr-1"}
}

func TestSend(t *testing.T) {
	tests := []struct {
		name           string
		handler        http.HandlerFunc // nil = server is closed before the call
		wantMsgID      string
		wantErr        bool
		wantPermanent  bool
		wantStatus     int
		wantRetryAfter time.Duration
	}{
		{
			name: "202 with messageId",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"messageId":"abc-123","status":"accepted"}`))
			},
			wantMsgID: "abc-123",
		},
		{
			name:    "202 with empty body",
			handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) },
		},
		{
			name:       "500 is transient",
			handler:    func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
			wantErr:    true,
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:       "429 is transient",
			handler:    func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) },
			wantErr:    true,
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name: "429 with Retry-After",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusTooManyRequests)
			},
			wantErr:        true,
			wantStatus:     http.StatusTooManyRequests,
			wantRetryAfter: 7 * time.Second,
		},
		{
			name:          "400 is permanent",
			handler:       func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) },
			wantErr:       true,
			wantPermanent: true,
			wantStatus:    http.StatusBadRequest,
		},
		{
			name:    "connection error is transient",
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			if tc.handler == nil {
				srv.Close()
			} else {
				defer srv.Close()
			}

			msgID, err := New(srv.URL, 2*time.Second).Send(context.Background(), testNote())

			if msgID != tc.wantMsgID {
				t.Errorf("messageId: got %q want %q", msgID, tc.wantMsgID)
			}
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			var perr *Error
			if !errors.As(err, &perr) {
				t.Fatalf("want *provider.Error, got %T: %v", err, err)
			}
			if perr.Permanent != tc.wantPermanent {
				t.Errorf("Permanent: got %v want %v", perr.Permanent, tc.wantPermanent)
			}
			if perr.Status != tc.wantStatus {
				t.Errorf("Status: got %d want %d", perr.Status, tc.wantStatus)
			}
			if perr.RetryAfter != tc.wantRetryAfter {
				t.Errorf("RetryAfter: got %v want %v", perr.RetryAfter, tc.wantRetryAfter)
			}
		})
	}
}

func TestSendSetsHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	if _, err := New(srv.URL, 2*time.Second).Send(context.Background(), testNote()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, h := range []struct{ name, want string }{
		{"Idempotency-Key", "n-1"},
		{"X-Correlation-ID", "corr-1"},
		{"Content-Type", "application/json"},
	} {
		if v := got.Get(h.name); v != h.want {
			t.Errorf("%s: got %q want %q", h.name, v, h.want)
		}
	}
}
