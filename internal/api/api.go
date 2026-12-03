package api

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/GirayKrcy/notifier/internal/domain"
	"github.com/GirayKrcy/notifier/internal/events"
	"github.com/GirayKrcy/notifier/internal/metrics"
	"github.com/GirayKrcy/notifier/internal/store"
)

//go:embed openapi.yaml
var openapiYAML []byte

const maxBatch = 1000

// templateStore is the part of the store the template handlers use; tests swap in a fake.
type templateStore interface {
	CreateTemplate(ctx context.Context, t domain.Template) error
	GetTemplate(ctx context.Context, id string) (domain.Template, error)
}

// notificationStore is the part of the store /ws and cancel use; tests swap in a fake.
type notificationStore interface {
	Get(ctx context.Context, id string) (domain.Notification, error)
	Cancel(ctx context.Context, id string) (domain.Notification, error)
}

// eventHub is what the API uses from *events.Hub: /ws subscribes, cancel publishes.
type eventHub interface {
	Subscribe(f events.Filter) (<-chan events.Event, func(), error)
	Publish(e events.Event)
}

type Server struct {
	st          *store.Store
	tpl         templateStore
	notes       notificationStore
	hub         eventHub // nil: live updates disabled, /ws answers 503
	m           *metrics.Metrics
	log         *slog.Logger
	maxAttempts int
}

func NewServer(st *store.Store, m *metrics.Metrics, log *slog.Logger, maxAttempts int) *Server {
	return &Server{st: st, tpl: st, notes: st, m: m, log: log, maxAttempts: maxAttempts}
}

// WithHub enables live status updates on /ws from h and returns s.
func (s *Server) WithHub(h *events.Hub) *Server {
	if h != nil { // keep s.hub a true nil interface rather than one holding a nil *Hub
		s.hub = h
	}
	return s
}

func (s *Server) publish(e events.Event) {
	if s.hub != nil {
		s.hub.Publish(e)
	}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/notifications", s.create)
	mux.HandleFunc("POST /api/v1/notifications/batch", s.createBatch)
	mux.HandleFunc("GET /api/v1/notifications", s.list)
	mux.HandleFunc("GET /api/v1/notifications/{id}", s.get)
	mux.HandleFunc("POST /api/v1/notifications/{id}/cancel", s.cancel)
	mux.HandleFunc("GET /api/v1/batches/{id}", s.getBatch)
	mux.HandleFunc("POST /api/v1/batches/{id}/cancel", s.cancelBatch)
	mux.HandleFunc("POST /api/v1/templates", s.createTemplate)
	mux.HandleFunc("GET /api/v1/templates/{id}", s.getTemplate)
	mux.HandleFunc("GET /api/v1/metrics", s.metrics)
	mux.HandleFunc("GET /ws", s.ws)
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(openapiYAML)
	})
	mux.HandleFunc("GET /docs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(swaggerHTML))
	})
	return s.recoverMW(s.correlationMW(s.logMW(mux)))
}

const swaggerHTML = `<!doctype html><html><head><title>API Docs</title>
<link rel="stylesheet" href="https://unpkg.com/swagger-ui-dist@5/swagger-ui.css"></head>
<body><div id="ui"></div>
<script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
<script>SwaggerUIBundle({url:'/openapi.yaml',dom_id:'#ui'})</script></body></html>`

// ---- request / response helpers -------------------------------------------

type createReq struct {
	To             string            `json:"to"`
	Channel        string            `json:"channel"`
	Content        string            `json:"content"`
	Priority       string            `json:"priority"`
	IdempotencyKey string            `json:"idempotency_key"`
	ScheduledAt    *time.Time        `json:"scheduled_at"`
	TemplateID     string            `json:"template_id"`
	Variables      map[string]string `json:"variables"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string, details any) {
	e := map[string]any{"code": code, "message": msg}
	if details != nil {
		e["details"] = details
	}
	writeJSON(w, status, map[string]any{"error": e})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", err.Error(), nil)
		return false
	}
	return true
}

// build resolves r's template (if any), validates the result and builds the
// notification. A non-nil error is an unexpected store failure.
func (s *Server) build(ctx context.Context, tr *templateResolver, r createReq, idx int, batchID *string,
	key, corr string, now time.Time) (domain.Notification, []domain.FieldError, error) {
	r, errs, err := tr.resolve(ctx, r)
	if err != nil {
		return domain.Notification{}, nil, err
	}
	if len(errs) == 0 { // content is only meaningful once the template is resolved
		errs = domain.Validate(domain.CreateRequest{
			To: r.To, Channel: r.Channel, Content: r.Content, Priority: r.Priority, ScheduledAt: r.ScheduledAt,
		}, now)
	}
	if len(key) > 255 {
		errs = append(errs, domain.FieldError{Field: "idempotency_key", Message: "max 255 characters"})
	}
	if len(errs) > 0 {
		for i := range errs {
			errs[i].Index = idx
		}
		return domain.Notification{}, errs, nil
	}
	pr := domain.Priority(r.Priority)
	if pr == "" {
		pr = domain.Normal
	}
	next := now
	if r.ScheduledAt != nil {
		next = r.ScheduledAt.UTC()
	}
	var k *string
	if key != "" {
		k = &key
	}
	return domain.Notification{
		ID: uuid.NewString(), BatchID: batchID, IdempotencyKey: k,
		To: r.To, Channel: domain.Channel(r.Channel), Content: r.Content, Priority: pr,
		Status: domain.Pending, MaxAttempts: s.maxAttempts, ScheduledAt: r.ScheduledAt,
		NextAttemptAt: next, CorrelationID: CorrelationID(ctxOf(corr)), CreatedAt: now, UpdatedAt: now,
	}, nil, nil
}

// buildBatch builds every item of a batch and collects all field errors
// (all-or-nothing). Templates are resolved once per id across the batch.
func (s *Server) buildBatch(ctx context.Context, reqs []createReq, batchID *string, hdrKey, corr string,
	now time.Time) ([]domain.Notification, []domain.FieldError, error) {
	tr := newTemplateResolver(s.tpl)
	items := make([]domain.Notification, 0, len(reqs))
	var allErrs []domain.FieldError
	for i, req := range reqs {
		key := req.IdempotencyKey
		if key == "" && hdrKey != "" {
			key = fmt.Sprintf("%s:%d", hdrKey, i)
		}
		n, errs, err := s.build(ctx, tr, req, i, batchID, key, corr, now)
		if err != nil {
			return nil, nil, err
		}
		if len(errs) > 0 {
			allErrs = append(allErrs, errs...)
			continue
		}
		items = append(items, n)
	}
	return items, allErrs, nil
}

// ---- handlers --------------------------------------------------------------

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var req createReq
	if !decode(w, r, &req) {
		return
	}
	key := req.IdempotencyKey
	if key == "" {
		key = r.Header.Get("Idempotency-Key")
	}
	n, errs, err := s.build(r.Context(), newTemplateResolver(s.tpl), req, 0, nil, key, CorrelationID(r.Context()),
		time.Now().UTC())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if len(errs) > 0 {
		writeErr(w, http.StatusBadRequest, "validation_error", "request validation failed", errs)
		return
	}
	out, err := s.st.CreateMany(r.Context(), []domain.Notification{n})
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, out[0])
}

func (s *Server) createBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Notifications []createReq `json:"notifications"`
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.Notifications) == 0 || len(body.Notifications) > maxBatch {
		writeErr(w, http.StatusBadRequest, "invalid_batch_size",
			fmt.Sprintf("batch must contain between 1 and %d notifications", maxBatch), nil)
		return
	}
	batchID := uuid.NewString()
	items, allErrs, err := s.buildBatch(r.Context(), body.Notifications, &batchID, r.Header.Get("Idempotency-Key"),
		CorrelationID(r.Context()), time.Now().UTC())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if len(allErrs) > 0 { // all-or-nothing
		writeErr(w, http.StatusBadRequest, "validation_error", "batch validation failed; nothing was created", allErrs)
		return
	}
	out, err := s.st.CreateMany(r.Context(), items)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if out[0].BatchID != nil {
		batchID = *out[0].BatchID // idempotent replay returns the original batch id
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"batch_id": batchID, "count": len(out), "notifications": out,
	})
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	n, err := s.st.Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "notification not found", nil)
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	n, err := s.notes.Cancel(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", "notification not found", nil)
	case errors.Is(err, store.ErrNotCancellable):
		writeErr(w, http.StatusConflict, "not_cancellable", err.Error(), nil)
	case err != nil:
		s.internal(w, r, err)
	default:
		s.publish(events.NotificationStatus(n)) // n is the row as stored by the cancel
		writeJSON(w, http.StatusOK, n)
	}
}

func parseListFilter(r *http.Request) (store.ListFilter, error) {
	q := r.URL.Query()
	f := store.ListFilter{Status: q.Get("status"), Channel: q.Get("channel"), BatchID: q.Get("batch_id"),
		Cursor: q.Get("cursor"), Limit: 50}
	if err := store.ValidateCursor(f.Cursor); err != nil {
		return f, err
	}
	switch domain.Status(f.Status) {
	case "", domain.Pending, domain.Processing, domain.Sent, domain.Failed, domain.Cancelled:
	default:
		return f, errors.New("invalid status")
	}
	switch domain.Channel(f.Channel) {
	case "", domain.SMS, domain.Email, domain.Push:
	default:
		return f, errors.New("invalid channel")
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			return f, errors.New("limit must be between 1 and 200")
		}
		f.Limit = n
	}
	for name, dst := range map[string]**time.Time{"from": &f.From, "to": &f.To} {
		if v := q.Get(name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return f, fmt.Errorf("%s must be RFC3339", name)
			}
			*dst = &t
		}
	}
	return f, nil
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	f, err := parseListFilter(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_query", err.Error(), nil)
		return
	}
	items, next, err := s.st.List(r.Context(), f)
	if err != nil {
		s.listFailed(w, r, err)
		return
	}
	if items == nil {
		items = []domain.Notification{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

func (s *Server) getBatch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	f, err := parseListFilter(r) // before any query: bad parameters never reach the database
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_query", err.Error(), nil)
		return
	}
	summary, err := s.st.BatchSummary(r.Context(), id)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if len(summary) == 0 {
		writeErr(w, http.StatusNotFound, "not_found", "batch not found", nil)
		return
	}
	f.BatchID, f.Status, f.Channel = id, "", ""
	items, next, err := s.st.List(r.Context(), f)
	if err != nil {
		s.listFailed(w, r, err)
		return
	}
	var total int64
	for _, c := range summary {
		total += c
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"batch_id": id, "total": total, "status_counts": summary,
		"notifications": items, "next_cursor": next,
	})
}

// cancelBatch publishes no events: the store returns only a count, not the
// cancelled rows, so /ws watchers of these notifications are not told.
// Documented on /ws in openapi.yaml.
func (s *Server) cancelBatch(w http.ResponseWriter, r *http.Request) {
	n, err := s.st.CancelBatch(r.Context(), r.PathValue("id"))
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"batch_id": r.PathValue("id"), "cancelled": n})
}

type createTemplateReq struct {
	Name    string `json:"name"`
	Channel string `json:"channel"`
	Body    string `json:"body"`
}

func (s *Server) createTemplate(w http.ResponseWriter, r *http.Request) {
	var req createTemplateReq
	if !decode(w, r, &req) {
		return
	}
	if errs := domain.ValidateTemplate(req.Name, req.Channel, req.Body); len(errs) > 0 {
		writeErr(w, http.StatusBadRequest, "validation_error", "request validation failed", errs)
		return
	}
	t := domain.Template{
		ID: uuid.NewString(), Name: strings.TrimSpace(req.Name), Channel: domain.Channel(req.Channel), Body: req.Body,
		// Postgres keeps microseconds; truncate so the 201 body matches a later GET.
		CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	err := s.tpl.CreateTemplate(r.Context(), t)
	switch {
	case errors.Is(err, store.ErrTemplateNameTaken):
		writeErr(w, http.StatusConflict, "template_name_taken", "a template with this name already exists", nil)
	case err != nil:
		s.internal(w, r, err)
	default:
		writeJSON(w, http.StatusCreated, t)
	}
}

func (s *Server) getTemplate(w http.ResponseWriter, r *http.Request) {
	t, err := s.tpl.GetTemplate(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", "template not found", nil)
	case err != nil:
		s.internal(w, r, err)
	default:
		writeJSON(w, http.StatusOK, t)
	}
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	stats, err := s.st.QueueStats(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	depth := map[string]map[string]int64{} // channel -> priority -> pending
	processing := map[string]int64{}
	for _, q := range stats {
		switch q.Status {
		case "pending":
			if depth[q.Channel] == nil {
				depth[q.Channel] = map[string]int64{}
			}
			depth[q.Channel][q.Priority] += q.Count
		case "processing":
			processing[q.Channel] += q.Count
		}
	}
	snap := s.m.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"queue_depth": depth, "in_flight": processing,
		"delivery": snap.Channels, "uptime_seconds": snap.UptimeSeconds,
		"note": "delivery counters are per instance since process start",
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.st.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy", "database": "down"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "database": "up"})
}

// listFailed answers a store.List error. parseListFilter already rejects bad
// cursors; this keeps one that slips through a client error rather than a 500.
func (s *Server) listFailed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrInvalidCursor) {
		writeErr(w, http.StatusBadRequest, "invalid_query", err.Error(), nil)
		return
	}
	s.internal(w, r, err)
}

func (s *Server) internal(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("internal error", "correlation_id", CorrelationID(r.Context()), "error", err)
	writeErr(w, http.StatusInternalServerError, "internal_error", "internal server error", nil)
}

// ---- middleware ------------------------------------------------------------

type ctxKey struct{}

func CorrelationID(ctx context.Context) string {
	v, _ := ctx.Value(ctxKey{}).(string)
	return v
}

func ctxOf(corr string) context.Context {
	return context.WithValue(context.Background(), ctxKey{}, corr)
}

func (s *Server) correlationMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Correlation-ID")
		if id == "" || len(id) > 128 {
			id = uuid.NewString()
		}
		w.Header().Set("X-Correlation-ID", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap exposes the underlying writer so http.ResponseController and the
// WebSocket library can still reach Hijack (and Flush) through the wrapper.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) logMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		s.log.Info("http request", "method", r.Method, "path", r.URL.Path, "status", sw.status,
			"duration_ms", time.Since(start).Milliseconds(), "correlation_id", CorrelationID(r.Context()))
	})
}

func (s *Server) recoverMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("panic", "error", rec, "stack", string(debug.Stack()))
				writeErr(w, http.StatusInternalServerError, "internal_error", "internal server error", nil)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
