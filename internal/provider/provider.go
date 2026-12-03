package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/GirayKrcy/notifier/internal/domain"
)

// Error classifies a failed delivery. Permanent errors are never retried.
type Error struct {
	Permanent  bool
	Status     int
	RetryAfter time.Duration
	Err        error
}

func (e *Error) Error() string {
	return fmt.Sprintf("provider error (status=%d permanent=%v): %v", e.Status, e.Permanent, e.Err)
}
func (e *Error) Unwrap() error { return e.Err }

type Client struct {
	url string
	hc  *http.Client
}

func New(url string, timeout time.Duration) *Client {
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        200,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Client{url: url, hc: &http.Client{Timeout: timeout, Transport: tr}}
}

// Send delivers one notification and returns the provider's messageId.
func (c *Client) Send(ctx context.Context, n domain.Notification) (string, error) {
	body, _ := json.Marshal(map[string]string{
		"to": n.To, "channel": string(n.Channel), "content": n.Content,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return "", &Error{Permanent: true, Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", n.ID) // provider can de-duplicate our retries
	req.Header.Set("X-Correlation-ID", n.CorrelationID)

	resp, err := c.hc.Do(req)
	if err != nil {
		return "", &Error{Err: err} // network/timeout => transient
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	switch code := resp.StatusCode; {
	case code >= 200 && code < 300:
		var out struct {
			MessageID string `json:"messageId"`
		}
		_ = json.Unmarshal(data, &out) // body is optional; webhook.site may return empty
		return out.MessageID, nil
	case code == http.StatusTooManyRequests || code == http.StatusRequestTimeout || code >= 500:
		return "", &Error{Status: code, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			Err: fmt.Errorf("provider returned %d", code)}
	default:
		return "", &Error{Permanent: true, Status: code, Err: fmt.Errorf("provider rejected request with %d", code)}
	}
}

func parseRetryAfter(v string) time.Duration {
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}
