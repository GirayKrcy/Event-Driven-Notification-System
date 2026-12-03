package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/GirayKrcy/notifier/internal/domain"
	"github.com/GirayKrcy/notifier/internal/store"
)

// fakeTemplates mimics the store: unique names, ErrNotFound for unknown ids.
type fakeTemplates struct {
	mu   sync.Mutex
	byID map[string]domain.Template
	gets map[string]int // GetTemplate calls per id
	err  error          // if set, GetTemplate fails with it
}

func (f *fakeTemplates) CreateTemplate(_ context.Context, t domain.Template) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, existing := range f.byID {
		if existing.Name == t.Name {
			return store.ErrTemplateNameTaken
		}
	}
	f.byID[t.ID] = t
	return nil
}

func (f *fakeTemplates) GetTemplate(_ context.Context, id string) (domain.Template, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gets == nil {
		f.gets = map[string]int{}
	}
	f.gets[id]++
	if f.err != nil {
		return domain.Template{}, f.err
	}
	t, ok := f.byID[id]
	if !ok {
		return domain.Template{}, store.ErrNotFound
	}
	return t, nil
}

var seeded = domain.Template{ID: "tpl-1", Name: "welcome", Channel: domain.SMS, Body: "Hi {{name}}",
	CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}

func newServerWithTemplates(tpls ...domain.Template) (*Server, *fakeTemplates) {
	fake := &fakeTemplates{byID: map[string]domain.Template{}}
	for _, t := range tpls {
		fake.byID[t.ID] = t
	}
	s := NewServer(nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 5)
	s.tpl = fake
	return s, fake
}

func newTemplateServer() (http.Handler, *fakeTemplates) {
	s, fake := newServerWithTemplates(seeded)
	return s.Routes(), fake
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

type errBody struct {
	Error struct {
		Code    string              `json:"code"`
		Details []domain.FieldError `json:"details"`
	} `json:"error"`
}

func TestCreateTemplate(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   string   // error code for non-2xx
		wantFields []string // failing fields for validation_error
	}{
		{"created", `{"name":"  order shipped ","channel":"email","body":"Your order {{id}} shipped"}`,
			http.StatusCreated, "", nil},
		{"validation error", `{"name":"","channel":"fax","body":""}`,
			http.StatusBadRequest, "validation_error", []string{"name", "channel", "body"}},
		{"invalid placeholder in body", `{"name":"promo","channel":"sms","body":"Hi {{first-name}}"}`,
			http.StatusBadRequest, "validation_error", []string{"body"}},
		{"unknown field", `{"name":"x","channel":"sms","body":"hi","extra":1}`,
			http.StatusBadRequest, "invalid_json", nil},
		{"name taken", `{"name":"welcome","channel":"push","body":"hi"}`,
			http.StatusConflict, "template_name_taken", nil},
		{"name taken after trimming", `{"name":" welcome ","channel":"push","body":"hi"}`,
			http.StatusConflict, "template_name_taken", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, fake := newTemplateServer()
			rec := post(h, "/api/v1/templates", tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status: got %d want %d: %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if tc.wantStatus == http.StatusCreated {
				var got domain.Template
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if got.ID == "" || got.Name != "order shipped" || got.Channel != domain.Email ||
					got.Body != "Your order {{id}} shipped" || got.CreatedAt.IsZero() {
					t.Fatalf("unexpected template: %+v", got)
				}
				if stored, ok := fake.byID[got.ID]; !ok || !stored.CreatedAt.Equal(got.CreatedAt) {
					t.Fatalf("template not stored as returned: %+v", stored)
				}
				return
			}
			var eb errBody
			if err := json.Unmarshal(rec.Body.Bytes(), &eb); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if eb.Error.Code != tc.wantCode {
				t.Fatalf("code: got %q want %q", eb.Error.Code, tc.wantCode)
			}
			var fields []string
			for _, d := range eb.Error.Details {
				fields = append(fields, d.Field)
			}
			if !slices.Equal(fields, tc.wantFields) {
				t.Fatalf("details fields: got %v want %v", fields, tc.wantFields)
			}
			if len(fake.byID) != 1 {
				t.Fatalf("nothing should be stored on error, have %d templates", len(fake.byID))
			}
		})
	}
}

func TestGetTemplate(t *testing.T) {
	h, _ := newTemplateServer()

	rec := get(h, "/api/v1/templates/"+seeded.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("existing: want 200, got %d: %s", rec.Code, rec.Body)
	}
	var got domain.Template
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.ID != seeded.ID || got.Name != seeded.Name || got.Channel != seeded.Channel ||
		got.Body != seeded.Body || !got.CreatedAt.Equal(seeded.CreatedAt) {
		t.Fatalf("got %+v want %+v", got, seeded)
	}

	rec = get(h, "/api/v1/templates/does-not-exist")
	var eb errBody
	_ = json.Unmarshal(rec.Body.Bytes(), &eb)
	if rec.Code != http.StatusNotFound || eb.Error.Code != "not_found" {
		t.Fatalf("missing: want 404 not_found, got %d: %s", rec.Code, rec.Body)
	}
}
