package api

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Validation failures happen before any DB access, so a nil store is fine here.
func newTestServer() http.Handler {
	return NewServer(nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 5).Routes()
}

func post(h http.Handler, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestCreateValidation(t *testing.T) {
	h := newTestServer()
	rec := post(h, "/api/v1/notifications", `{"to":"bad","channel":"sms","content":"hi"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d: %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("X-Correlation-ID") == "" {
		t.Fatal("missing correlation id header")
	}
}

func TestBatchLimits(t *testing.T) {
	h := newTestServer()
	if rec := post(h, "/api/v1/notifications/batch", `{"notifications":[]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty batch: want 400, got %d", rec.Code)
	}
	var sb strings.Builder
	sb.WriteString(`{"notifications":[`)
	for i := 0; i < 1001; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`{"to":"+905551234567","channel":"sms","content":"x"}`)
	}
	sb.WriteString(`]}`)
	if rec := post(h, "/api/v1/notifications/batch", sb.String()); rec.Code != http.StatusBadRequest {
		t.Fatalf("1001 items: want 400, got %d", rec.Code)
	}
}

func TestBatchValidationIsAllOrNothing(t *testing.T) {
	h := newTestServer()
	body := `{"notifications":[{"to":"+905551234567","channel":"sms","content":"ok"},{"to":"x","channel":"sms","content":"bad"}]}`
	rec := post(h, "/api/v1/notifications/batch", body)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"index":1`) {
		t.Fatalf("want 400 pointing at index 1, got %d: %s", rec.Code, rec.Body)
	}
}
