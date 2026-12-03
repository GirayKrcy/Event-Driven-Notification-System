package domain

import (
	"reflect"
	"strings"
	"testing"
)

func TestValidateTemplate(t *testing.T) {
	tests := []struct {
		name       string
		tplName    string
		channel    string
		body       string
		wantFields []string // fields expected to fail, in order; nil = valid
		wantMsg    string   // if set, the exact message of the last error
	}{
		{"valid sms", "welcome", "sms", "Hi {{name}}", nil, ""},
		{"valid email", "welcome", "email", "Hi", nil, ""},
		{"valid push", "welcome", "push", "Hi", nil, ""},
		{"empty name", "", "sms", "Hi", []string{"name"}, ""},
		{"whitespace-only name", "   ", "sms", "Hi", []string{"name"}, ""},
		{"name of 100 multi-byte characters", strings.Repeat("ş", 100), "sms", "Hi", nil, ""},
		{"name of 101 characters", strings.Repeat("a", 101), "sms", "Hi", []string{"name"}, ""},
		{"surrounding whitespace not counted", "  " + strings.Repeat("a", 100) + "  ", "sms", "Hi", nil, ""},
		{"unknown channel", "welcome", "fax", "Hi", []string{"channel"}, ""},
		{"empty channel", "welcome", "", "Hi", []string{"channel"}, ""},
		{"empty body", "welcome", "sms", "", []string{"body"}, ""},
		{"sms body at limit counts runes", "welcome", "sms", strings.Repeat("ğ", 1600), nil, ""},
		{"sms body over limit", "welcome", "sms", strings.Repeat("a", 1601), []string{"body"}, ""},
		{"push body over limit", "welcome", "push", strings.Repeat("a", 4097), []string{"body"}, ""},
		{"length not checked for unknown channel", "welcome", "fax", strings.Repeat("a", 5000), []string{"channel"}, ""},
		{"all fields invalid", "", "fax", "", []string{"name", "channel", "body"}, ""},

		// placeholders in the body
		{"placeholder with hyphen", "welcome", "sms", "Hi {{first-name}}", []string{"body"},
			"invalid placeholders: {{first-name}}"},
		{"empty placeholder", "welcome", "sms", "Hi {{}}", []string{"body"}, "invalid placeholders: {{}}"},
		{"invalid placeholders listed alphabetically once", "welcome", "sms", "{{}} {{first-name}} {{}} {{ok}}",
			[]string{"body"}, "invalid placeholders: {{first-name}}, {{}}"},
		{"valid placeholders need no values", "welcome", "sms", "Hi {{name}} / {{ name }}", nil, ""},
		{"single braces are text", "welcome", "sms", "Hi {x}", nil, ""},
		{"unclosed placeholder is text", "welcome", "sms", "Hi {{name", nil, ""},
		{"placeholders checked for unknown channel too", "welcome", "fax", "Hi {{first-name}}",
			[]string{"channel", "body"}, "invalid placeholders: {{first-name}}"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := ValidateTemplate(tc.tplName, tc.channel, tc.body)
			var got []string
			for _, e := range errs {
				got = append(got, e.Field)
			}
			if !reflect.DeepEqual(got, tc.wantFields) {
				t.Fatalf("failed fields: got %v want %v", got, tc.wantFields)
			}
			if tc.wantMsg != "" && errs[len(errs)-1].Message != tc.wantMsg {
				t.Fatalf("message: got %q want %q", errs[len(errs)-1].Message, tc.wantMsg)
			}
		})
	}
}

func TestRender(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		vars    map[string]string
		want    string
		wantErr error  // expected error value (type and fields), nil = no error
		wantMsg string // exact error message when wantErr is set
	}{
		{name: "simple", body: "Hi {{name}}!", vars: map[string]string{"name": "Ayşe"}, want: "Hi Ayşe!"},
		{name: "multiple variables", body: "{{greeting}} {{name}}, code {{code_1}}",
			vars: map[string]string{"greeting": "Hello", "name": "Ali", "code_1": "42"}, want: "Hello Ali, code 42"},
		{name: "same variable twice", body: "{{name}} and {{name}}", vars: map[string]string{"name": "Ali"},
			want: "Ali and Ali"},
		{name: "spaces inside braces", body: "Hi {{ name }} / {{name }} / {{  name}}",
			vars: map[string]string{"name": "Ali"}, want: "Hi Ali / Ali / Ali"},
		{name: "missing variables listed alphabetically once", body: "{{zeta}} {{alpha}} {{zeta}} {{mid}} {{ok}}",
			vars:    map[string]string{"ok": "x"},
			wantErr: &MissingVarsError{Names: []string{"alpha", "mid", "zeta"}},
			wantMsg: "missing template variables: alpha, mid, zeta"},
		{name: "extra variables ignored", body: "Hi {{name}}", vars: map[string]string{"name": "Ali", "unused": "x"},
			want: "Hi Ali"},
		{name: "no placeholders", body: "Plain text", want: "Plain text"},
		{name: "value containing a placeholder is not expanded", body: "{{a}} {{b}}",
			vars: map[string]string{"a": "{{b}}", "b": "B"}, want: "{{b}} B"},
		{name: "empty value", body: "[{{name}}]", vars: map[string]string{"name": ""}, want: "[]"},

		// malformed placeholders
		{name: "invalid name with hyphen", body: "Hi {{first-name}}",
			wantErr: &InvalidPlaceholderError{Placeholders: []string{"{{first-name}}"}},
			wantMsg: "invalid template placeholders: {{first-name}}"},
		{name: "empty placeholder", body: "Hi {{}}",
			wantErr: &InvalidPlaceholderError{Placeholders: []string{"{{}}"}},
			wantMsg: "invalid template placeholders: {{}}"},
		{name: "space inside name", body: "Hi {{ a b }}", vars: map[string]string{"a": "x", "b": "y"},
			wantErr: &InvalidPlaceholderError{Placeholders: []string{"{{ a b }}"}},
			wantMsg: "invalid template placeholders: {{ a b }}"},
		{name: "invalid placeholders listed alphabetically once", body: "{{}} {{first-name}} {{}} {{name}}",
			vars:    map[string]string{"name": "Ali"},
			wantErr: &InvalidPlaceholderError{Placeholders: []string{"{{first-name}}", "{{}}"}},
			wantMsg: "invalid template placeholders: {{first-name}}, {{}}"},
		{name: "invalid takes precedence over missing", body: "{{missing}} {{first-name}}",
			wantErr: &InvalidPlaceholderError{Placeholders: []string{"{{first-name}}"}},
			wantMsg: "invalid template placeholders: {{first-name}}"},

		// not placeholders: stay as text
		{name: "single braces stay", body: "{x} {{name}}", vars: map[string]string{"name": "Ali"}, want: "{x} Ali"},
		{name: "unclosed placeholder stays", body: "{{name}} and {{name", vars: map[string]string{"name": "Ali"},
			want: "Ali and {{name"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Render(tc.body, tc.vars)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got != tc.want {
					t.Fatalf("got %q want %q", got, tc.want)
				}
				return
			}
			if !reflect.DeepEqual(err, tc.wantErr) {
				t.Fatalf("error: got %#v want %#v", err, tc.wantErr)
			}
			if err.Error() != tc.wantMsg {
				t.Fatalf("message: got %q want %q", err.Error(), tc.wantMsg)
			}
			if got != "" {
				t.Fatalf("expected empty output on error, got %q", got)
			}
		})
	}
}
