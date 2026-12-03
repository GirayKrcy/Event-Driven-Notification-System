package domain

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type Template struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Channel   Channel   `json:"channel"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

const maxTemplateName = 100

// ValidateTemplate checks a template before it is stored. The name is measured
// after trimming surrounding whitespace; body length uses the channel's content
// limit, and the body must not contain malformed placeholders. Missing variables
// are not checked here: values are supplied at render time.
func ValidateTemplate(name, channel, body string) []FieldError {
	var errs []FieldError
	add := func(field, msg string) { errs = append(errs, FieldError{Field: field, Message: msg}) }

	if n := utf8.RuneCountInString(strings.TrimSpace(name)); n < 1 || n > maxTemplateName {
		add("name", fmt.Sprintf("must be 1-%d characters", maxTemplateName))
	}

	ch := Channel(channel)
	validChannel := ch.valid()
	if !validChannel {
		add("channel", "must be one of: sms, email, push")
	}

	if body == "" {
		add("body", "required")
	} else if validChannel {
		if n := utf8.RuneCountInString(body); n > maxContent[ch] {
			add("body", fmt.Sprintf("too long for %s: max %d characters, got %d", ch, maxContent[ch], n))
		}
	}
	// Rendering with no vars applies exactly Render's placeholder rules; the
	// *MissingVarsError it reports for valid placeholders is irrelevant here.
	var invalid *InvalidPlaceholderError
	if _, err := Render(body, nil); errors.As(err, &invalid) {
		add("body", "invalid placeholders: "+strings.Join(invalid.Placeholders, ", "))
	}
	return errs
}

var (
	// placeholder matches any {{...}} without nested braces; single braces and
	// an unclosed {{ are plain text.
	placeholder = regexp.MustCompile(`\{\{([^{}]*)\}\}`)
	// varName is the valid content of a placeholder: an ASCII letter/digit/underscore
	// name, optionally surrounded by whitespace ({{ name }}).
	varName = regexp.MustCompile(`^\s*([A-Za-z0-9_]+)\s*$`)
)

// MissingVarsError lists the variables a body uses but the caller did not supply.
type MissingVarsError struct {
	Names []string // sorted, unique
}

func (e *MissingVarsError) Error() string {
	return "missing template variables: " + strings.Join(e.Names, ", ")
}

// InvalidPlaceholderError lists {{...}} expressions whose content is not a valid
// variable name, verbatim as they appear in the body.
type InvalidPlaceholderError struct {
	Placeholders []string // sorted, unique
}

func (e *InvalidPlaceholderError) Error() string {
	return "invalid template placeholders: " + strings.Join(e.Placeholders, ", ")
}

// Render replaces every placeholder in body with its value from vars in a single
// pass, so placeholders inside substituted values are not expanded. Extra vars
// are ignored. Malformed placeholders produce an *InvalidPlaceholderError, which
// takes precedence over the *MissingVarsError for unsupplied variables.
func Render(body string, vars map[string]string) (string, error) {
	var sb strings.Builder
	invalid := map[string]bool{}
	missing := map[string]bool{}
	last := 0
	for _, m := range placeholder.FindAllStringSubmatchIndex(body, -1) {
		sub := varName.FindStringSubmatch(body[m[2]:m[3]])
		if sub == nil {
			invalid[body[m[0]:m[1]]] = true
			continue
		}
		v, ok := vars[sub[1]]
		if !ok {
			missing[sub[1]] = true
			continue
		}
		sb.WriteString(body[last:m[0]])
		sb.WriteString(v)
		last = m[1]
	}
	if len(invalid) > 0 {
		return "", &InvalidPlaceholderError{Placeholders: slices.Sorted(maps.Keys(invalid))}
	}
	if len(missing) > 0 {
		return "", &MissingVarsError{Names: slices.Sorted(maps.Keys(missing))}
	}
	sb.WriteString(body[last:])
	return sb.String(), nil
}
