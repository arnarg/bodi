// Package norish is a hand-written client for the parts of the norish API
// mealer uses (meals spec §4). The public REST API lives under /api/v1; two
// internal tRPC procedures are wrapped in internal.go.
//
// Every request goes through one rate limiter sized below norish's
// 500 requests/hour per API key, and 429 responses are retried after the
// server's Retry-After.
package norish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

// Client talks to one norish server with one API key.
type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
	limiter *rate.Limiter

	// maxRetries bounds 429 retries per request.
	maxRetries int
	// sleep is replaceable in tests.
	sleep func(ctx context.Context, d time.Duration) error
}

// Options configures a Client.
type Options struct {
	BaseURL         string // e.g. http://127.0.0.1:3031 (no /api/v1)
	APIKey          string
	RequestsPerHour int // ≤ 500; 0 means unlimited (tests)
	Timeout         time.Duration
	HTTPClient      *http.Client
}

// New returns a client.
func New(o Options) *Client {
	hc := o.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: o.Timeout}
		if o.Timeout == 0 {
			hc.Timeout = 30 * time.Second
		}
	}
	lim := rate.NewLimiter(rate.Inf, 1)
	if o.RequestsPerHour > 0 {
		// A small burst keeps interactive calls snappy; the sustained rate
		// stays under the hourly budget.
		lim = rate.NewLimiter(rate.Limit(float64(o.RequestsPerHour)/3600), 10)
	}
	return &Client{
		baseURL:    strings.TrimRight(o.BaseURL, "/"),
		apiKey:     o.APIKey,
		http:       hc,
		limiter:    lim,
		maxRetries: 3,
		sleep:      sleepCtx,
	}
}

// APIError is a non-2xx response.
type APIError struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *APIError) Error() string {
	body := e.Body
	if len(body) > 300 {
		body = body[:300] + "…"
	}
	return fmt.Sprintf("norish %s %s: HTTP %d: %s", e.Method, e.Path, e.Status, body)
}

// IsNotFound reports whether err is a 404 from norish.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

// IsUnauthorized reports whether err is a 401/403 from norish.
func IsUnauthorized(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && (ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden)
}

// do sends a JSON request to path (relative to the server root) and
// decodes a JSON response into out (if non-nil).
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return fmt.Errorf("encode %s %s: %w", method, path, err)
		}
	}
	for attempt := 0; ; attempt++ {
		if err := c.limiter.Wait(ctx); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("x-api-key", c.apiKey)
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return fmt.Errorf("norish %s %s: %w", method, path, err)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("norish %s %s: read body: %w", method, path, err)
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt < c.maxRetries {
			if err := c.sleep(ctx, retryAfter(resp.Header.Get("Retry-After"))); err != nil {
				return err
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return &APIError{Method: method, Path: path, Status: resp.StatusCode, Body: string(body)}
		}
		if out == nil || len(body) == 0 {
			return nil
		}
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("norish %s %s: decode: %w", method, path, err)
		}
		return nil
	}
}

func bodyReader(b []byte) io.Reader {
	if b == nil {
		return nil
	}
	return bytes.NewReader(b)
}

func retryAfter(h string) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(h)); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 60 * time.Second
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Live checks GET /api/v1/health/live (no auth needed).
func (c *Client) Live(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/api/v1/health/live", nil, nil)
}
