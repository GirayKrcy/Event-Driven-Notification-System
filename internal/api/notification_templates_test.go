package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GirayKrcy/notifier/internal/domain"
)

var (
	tplGreet = domain.Template{ID: "greet", Name: "greet", Channel: domain.SMS, Body: "Hi {{name}}, code {{code}}"}
	tplMail  = domain.Template{ID: "mail", Name: "mail", Channel: domain.Email, Body: "Hello {{name}}"}
	tplRaw   = domain.Template{ID: "raw", Name: "raw", Channel: domain.SMS, Body: "{{text}}"}
)

const phone = "+905551234567"

func fieldErr(field, msg string) []domain.FieldError {
	return []domain.FieldError{{Field: field, Message: msg}}
}

func TestBuildWithTemplate(t *testing.T) {
	tests := []struct {
		name         string
		req          createReq
		storeErr     error
		wantChannel  domain.Channel
		wantContent  string
		wantErrs     []domain.FieldError
		wantInternal bool
	}{
		{name: "success, channel taken from template",
			req:         createReq{To: phone, TemplateID: "greet", Variables: map[string]string{"name": "Ali", "code": "42"}},
			wantChannel: domain.SMS, wantContent: "Hi Ali, code 42"},
		{name: "success, matching channel given",
			req:         createReq{To: "a@b.com", Channel: "email", TemplateID: "mail", Variables: map[string]string{"name": "Ayşe"}},
			wantChannel: domain.Email, wantContent: "Hello Ayşe"},
		{name: "content and template_id together",
			req:      createReq{To: phone, Content: "hi", TemplateID: "greet"},
			wantErrs: fieldErr("template_id", "provide either content or template_id, not both")},
		{name: "neither content nor template_id",
			req:      createReq{To: phone, Channel: "sms"},
			wantErrs: fieldErr("content", "required")},
		{name: "template not found",
			req:      createReq{To: phone, TemplateID: "nope"},
			wantErrs: fieldErr("template_id", "template not found")},
		{name: "store failure is internal",
			req:      createReq{To: phone, TemplateID: "greet"},
			storeErr: errors.New("db down"), wantInternal: true},
		{name: "channel mismatch",
			req:      createReq{To: phone, Channel: "email", TemplateID: "greet", Variables: map[string]string{"name": "x", "code": "y"}},
			wantErrs: fieldErr("channel", "does not match template channel")},
		{name: "missing variables",
			req:      createReq{To: phone, TemplateID: "greet"},
			wantErrs: fieldErr("variables", "missing template variables: code, name")},
		{name: "variables without template_id",
			req:      createReq{To: phone, Channel: "sms", Content: "hi", Variables: map[string]string{"a": "b"}},
			wantErrs: fieldErr("variables", "only allowed with template_id")},
		{name: "rendered content over channel limit",
			req:      createReq{To: phone, TemplateID: "raw", Variables: map[string]string{"text": strings.Repeat("a", 1601)}},
			wantErrs: fieldErr("content", "too long for sms: max 1600 characters, got 1601")},
		{name: "rendered request still validated",
			req:      createReq{To: "0555", TemplateID: "greet", Variables: map[string]string{"name": "x", "code": "y"}},
			wantErrs: fieldErr("to", "must be an E.164 phone number, e.g. +905551234567")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, fake := newServerWithTemplates(tplGreet, tplMail, tplRaw)
			fake.err = tc.storeErr
			n, errs, err := s.build(context.Background(), newTemplateResolver(fake), tc.req, 0, nil, "", "corr",
				time.Now().UTC())
			if tc.wantInternal {
				if !errors.Is(err, tc.storeErr) {
					t.Fatalf("want store error, got err=%v errs=%v", err, errs)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(errs, tc.wantErrs) {
				t.Fatalf("field errors: got %v want %v", errs, tc.wantErrs)
			}
			if tc.wantErrs == nil && (n.Channel != tc.wantChannel || n.Content != tc.wantContent) {
				t.Fatalf("got channel=%q content=%q, want %q %q", n.Channel, n.Content, tc.wantChannel, tc.wantContent)
			}
		})
	}
}

func TestBuildBatchResolvesEachTemplateOnce(t *testing.T) {
	s, fake := newServerWithTemplates(tplGreet)
	reqs := make([]createReq, 1000)
	for i := range reqs {
		id := "greet"
		if i%10 == 9 {
			id = "nope" // misses are cached too
		}
		reqs[i] = createReq{To: phone, TemplateID: id, Variables: map[string]string{"name": "Ali", "code": fmt.Sprint(i)}}
	}
	batchID := "b-1"
	items, errs, err := s.buildBatch(context.Background(), reqs, &batchID, "", "corr", time.Now().UTC())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(errs) != 100 || len(items) != 900 {
		t.Fatalf("got %d errors and %d items, want 100 and 900", len(errs), len(items))
	}
	if want := map[string]int{"greet": 1, "nope": 1}; !reflect.DeepEqual(fake.gets, want) {
		t.Fatalf("store lookups: got %v want %v", fake.gets, want)
	}
	if items[0].Content != "Hi Ali, code 0" || *items[0].BatchID != batchID {
		t.Fatalf("unexpected first item: %+v", items[0])
	}
}

func TestBuildBatchErrorIndex(t *testing.T) {
	s, _ := newServerWithTemplates(tplGreet)
	reqs := []createReq{
		{To: phone, TemplateID: "greet", Variables: map[string]string{"name": "a", "code": "1"}},
		{To: phone, Channel: "sms", Content: "plain"},
		{To: phone, TemplateID: "greet", Variables: map[string]string{"name": "a"}},
	}
	_, errs, err := s.buildBatch(context.Background(), reqs, nil, "", "corr", time.Now().UTC())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []domain.FieldError{{Index: 2, Field: "variables", Message: "missing template variables: code"}}
	if !reflect.DeepEqual(errs, want) {
		t.Fatalf("got %v want %v", errs, want)
	}
}

// The handlers map resolver results to HTTP responses; these paths need no notification store.
func TestTemplateErrorsOverHTTP(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		body       string
		storeErr   error
		wantStatus int
		wantCode   string
		wantDetail *domain.FieldError
	}{
		{"single: template not found", "/api/v1/notifications", `{"to":"+905551234567","template_id":"nope"}`, nil,
			http.StatusBadRequest, "validation_error", &domain.FieldError{Field: "template_id", Message: "template not found"}},
		{"single: store failure", "/api/v1/notifications", `{"to":"+905551234567","template_id":"greet"}`,
			errors.New("db down"), http.StatusInternalServerError, "internal_error", nil},
		{"batch: failing item index", "/api/v1/notifications/batch",
			`{"notifications":[{"to":"+905551234567","template_id":"greet","variables":{"name":"a","code":"1"}},` +
				`{"to":"+905551234567","template_id":"greet","variables":{"code":"1"}}]}`, nil,
			http.StatusBadRequest, "validation_error",
			&domain.FieldError{Index: 1, Field: "variables", Message: "missing template variables: name"}},
		{"batch: store failure", "/api/v1/notifications/batch",
			`{"notifications":[{"to":"+905551234567","template_id":"greet"}]}`, errors.New("db down"),
			http.StatusInternalServerError, "internal_error", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, fake := newServerWithTemplates(tplGreet)
			fake.err = tc.storeErr
			rec := post(s.Routes(), tc.path, tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status: got %d want %d: %s", rec.Code, tc.wantStatus, rec.Body)
			}
			var eb errBody
			if err := json.Unmarshal(rec.Body.Bytes(), &eb); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if eb.Error.Code != tc.wantCode {
				t.Fatalf("code: got %q want %q", eb.Error.Code, tc.wantCode)
			}
			if tc.wantDetail != nil && !reflect.DeepEqual(eb.Error.Details, []domain.FieldError{*tc.wantDetail}) {
				t.Fatalf("details: got %v want %v", eb.Error.Details, *tc.wantDetail)
			}
		})
	}
}
