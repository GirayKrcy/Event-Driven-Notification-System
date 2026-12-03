package domain

import (
	"strings"
	"testing"
	"time"
)

func TestValidate(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	tests := []struct {
		name    string
		req     CreateRequest
		wantErr string // field name expected to fail, "" = valid
	}{
		{"valid sms", CreateRequest{To: "+905551234567", Channel: "sms", Content: "hi"}, ""},
		{"valid email", CreateRequest{To: "a@b.com", Channel: "email", Content: "hi", Priority: "high"}, ""},
		{"valid push", CreateRequest{To: "device-token", Channel: "push", Content: "hi"}, ""},
		{"bad channel", CreateRequest{To: "x", Channel: "fax", Content: "hi"}, "channel"},
		{"missing to", CreateRequest{Channel: "sms", Content: "hi"}, "to"},
		{"bad phone", CreateRequest{To: "0555", Channel: "sms", Content: "hi"}, "to"},
		{"bad email", CreateRequest{To: "nope", Channel: "email", Content: "hi"}, "to"},
		{"missing content", CreateRequest{To: "+905551234567", Channel: "sms"}, "content"},
		{"sms too long", CreateRequest{To: "+905551234567", Channel: "sms", Content: strings.Repeat("a", 1601)}, "content"},
		{"bad priority", CreateRequest{To: "+905551234567", Channel: "sms", Content: "hi", Priority: "urgent"}, "priority"},
		{"past schedule", CreateRequest{To: "+905551234567", Channel: "sms", Content: "hi", ScheduledAt: &past}, "scheduled_at"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := Validate(tc.req, now)
			if tc.wantErr == "" {
				if len(errs) != 0 {
					t.Fatalf("expected valid, got %v", errs)
				}
				return
			}
			for _, e := range errs {
				if e.Field == tc.wantErr {
					return
				}
			}
			t.Fatalf("expected error on %q, got %v", tc.wantErr, errs)
		})
	}
}
