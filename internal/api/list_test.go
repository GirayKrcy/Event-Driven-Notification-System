package api

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GirayKrcy/notifier/internal/store"
)

// The store is nil, so these pass only if the cursor is rejected before any database call.
func TestInvalidCursorIsBadRequest(t *testing.T) {
	h := newTestServer()
	for _, path := range []string{
		"/api/v1/notifications?cursor=abc",
		"/api/v1/batches/x?cursor=abc",
	} {
		t.Run(path, func(t *testing.T) {
			rec := get(h, path)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("want 400, got %d: %s", rec.Code, rec.Body)
			}
			var eb struct {
				Error struct{ Code, Message string } `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &eb); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if eb.Error.Code != "invalid_query" || eb.Error.Message != "invalid cursor" {
				t.Fatalf("got %+v, want invalid_query / invalid cursor", eb.Error)
			}
		})
	}
}

func TestListFailedMapsInvalidCursor(t *testing.T) {
	s := NewServer(nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 5)
	tests := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{"invalid cursor", fmt.Errorf("list: %w", store.ErrInvalidCursor), http.StatusBadRequest},
		{"other error", fmt.Errorf("db down"), http.StatusInternalServerError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			s.listFailed(rec, httptest.NewRequest(http.MethodGet, "/", nil), tc.err)
			if rec.Code != tc.wantStatus {
				t.Fatalf("want %d, got %d: %s", tc.wantStatus, rec.Code, rec.Body)
			}
		})
	}
}
