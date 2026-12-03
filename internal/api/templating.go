package api

import (
	"context"
	"errors"

	"github.com/GirayKrcy/notifier/internal/domain"
	"github.com/GirayKrcy/notifier/internal/store"
)

// templateResolver fills a create request's channel and content from the
// template it references. Lookups are cached for the resolver's lifetime (one
// HTTP request), misses included, so a batch reusing an id hits the store once.
type templateResolver struct {
	st    templateStore
	cache map[string]templateLookup
}

type templateLookup struct {
	t   domain.Template
	err error
}

func newTemplateResolver(st templateStore) *templateResolver {
	return &templateResolver{st: st, cache: map[string]templateLookup{}}
}

func (tr *templateResolver) lookup(ctx context.Context, id string) (domain.Template, error) {
	l, ok := tr.cache[id]
	if !ok {
		l.t, l.err = tr.st.GetTemplate(ctx, id)
		tr.cache[id] = l
	}
	return l.t, l.err
}

// resolve applies the template rules to r and returns it with channel and
// content filled in. Field errors (Index unset) mean a bad request; a non-nil
// error is an unexpected store failure.
func (tr *templateResolver) resolve(ctx context.Context, r createReq) (createReq, []domain.FieldError, error) {
	fail := func(field, msg string) (createReq, []domain.FieldError, error) {
		return r, []domain.FieldError{{Field: field, Message: msg}}, nil
	}
	if r.TemplateID == "" {
		if len(r.Variables) > 0 {
			return fail("variables", "only allowed with template_id")
		}
		return r, nil, nil
	}
	if r.Content != "" {
		return fail("template_id", "provide either content or template_id, not both")
	}
	t, err := tr.lookup(ctx, r.TemplateID)
	if errors.Is(err, store.ErrNotFound) {
		return fail("template_id", "template not found")
	}
	if err != nil {
		return r, nil, err
	}
	switch {
	case r.Channel == "":
		r.Channel = string(t.Channel)
	case domain.Channel(r.Channel) != t.Channel:
		return fail("channel", "does not match template channel")
	}
	content, err := domain.Render(t.Body, r.Variables)
	var missing *domain.MissingVarsError
	if errors.As(err, &missing) {
		return fail("variables", err.Error())
	}
	if err != nil { // malformed placeholder in a template stored before bodies were validated
		return fail("template_id", err.Error())
	}
	r.Content = content
	return r, nil, nil
}
