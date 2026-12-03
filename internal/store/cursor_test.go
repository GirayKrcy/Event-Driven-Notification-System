package store

import (
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func TestCursor(t *testing.T) {
	at := time.Date(2026, 5, 6, 7, 8, 9, 123456000, time.UTC) // microsecond precision, like Postgres

	tests := []struct {
		name      string
		cursor    string
		wantValid bool      // ValidateCursor accepts it
		wantTime  time.Time // decoded values, checked when valid and non-empty
		wantID    string
	}{
		{"round trip", encodeCursor(at, "id-1"), true, at, "id-1"},
		{"id containing the separator", encodeCursor(at, "a|b"), true, at, "a|b"},
		{"empty is the first page", "", true, time.Time{}, ""},
		{"not base64", "!!!", false, time.Time{}, ""},
		// "abc" happens to be valid unpadded base64; it fails on the missing separator.
		{"abc", "abc", false, time.Time{}, ""},
		{"base64 without separator", b64("hello"), false, time.Time{}, ""},
		{"time part not a number", b64("abc|id-1"), false, time.Time{}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateCursor(tc.cursor)
			if tc.wantValid != (err == nil) {
				t.Fatalf("ValidateCursor(%q) = %v, want valid=%v", tc.cursor, err, tc.wantValid)
			}
			if !tc.wantValid {
				if !errors.Is(err, ErrInvalidCursor) {
					t.Fatalf("want ErrInvalidCursor, got %v", err)
				}
				if _, _, derr := decodeCursor(tc.cursor); !errors.Is(derr, ErrInvalidCursor) {
					t.Fatalf("decodeCursor: want ErrInvalidCursor, got %v", derr)
				}
				return
			}
			if tc.cursor == "" {
				return
			}
			ts, id, err := decodeCursor(tc.cursor)
			if err != nil || !ts.Equal(tc.wantTime) || id != tc.wantID {
				t.Fatalf("decodeCursor = %v, %q, %v; want %v, %q", ts, id, err, tc.wantTime, tc.wantID)
			}
		})
	}
}
