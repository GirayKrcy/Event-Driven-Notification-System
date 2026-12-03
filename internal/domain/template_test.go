package domain

import (
	"reflect"
	"testing"
)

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
