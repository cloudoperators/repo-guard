// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

// Package ghrest is a generic GitHub REST client with retry/backoff, ported from
// ruleset-reconciler's internal/github. It exists so the fact-gathering probes
// (internal/facts) can keep their precise 404-vs-other error contract. The
// controller feeds it the *http.Client returned by go-github's
// (*github.Client).Client(), which already carries the installation token — so
// Token is left empty here and no auth header is minted (see Do).
package ghrest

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
)

// Client is a generic GitHub REST client with retry/backoff. When Token is set it
// signs requests with a GitHub App installation token; when Token is empty it
// assumes HTTP already authenticates (the go-github installation transport does),
// so no Authorization header is added. Callers that are org-scoped build the org
// into the request path themselves; the Client does not carry org state.
type Client struct {
	HTTP       *http.Client
	BaseURL    string // GitHub API base; cloud https://api.github.com or GHES https://<host>/api/v3
	Token      string // optional installation token; empty => HTTP transport authenticates
	MaxRetries int    // per-request retries on 429/5xx (0 => default)
}

// APIError carries the HTTP status so callers can distinguish a genuine 404
// (resource absent) from a transient/auth failure (which must NOT be read as
// "absent"). This distinction is load-bearing for coverage probes.
type APIError struct {
	Status int
	Method string
	Path   string
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s -> %d: %s", e.Method, e.Path, e.Status, e.Body)
}

// IsNotFound reports whether err is a genuine HTTP 404. Only a 404 means "the
// resource does not exist"; every other error means "could not determine".
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

// RateLimitError wraps the final error of a request that failed because of a
// GitHub (primary or secondary) rate limit. It is a typed sentinel so callers
// can distinguish a transient rate limit — which should requeue — from a hard
// failure, WITHOUT string-matching the error text. RetryAfter is the server's
// advertised backoff when a Retry-After header was present (0 otherwise), so a
// caller can schedule a precise requeue.
type RateLimitError struct {
	RetryAfter time.Duration // from the Retry-After header; 0 if none was sent
	Err        error         // the underlying *APIError (exhausted-retries chain)
}

func (e *RateLimitError) Error() string {
	return "github rate limited: " + e.Err.Error()
}

func (e *RateLimitError) Unwrap() error { return e.Err }

// IsRateLimit reports whether err (or anything it wraps) is a RateLimitError.
func IsRateLimit(err error) bool {
	var rl *RateLimitError
	return errors.As(err, &rl)
}

// retryable reports whether a non-2xx response warrants a backoff+retry. A 429
// and transient 5xx always qualify. A 403 is ambiguous on GitHub — a secondary
// rate limit surfaces as 403, but so do permanent denials (missing scope, SAML
// SSO enforcement, GHAS unlicensed, org policy). We retry a 403 ONLY when it
// carries a rate-limit signal (a Retry-After header or a secondary-rate-limit
// body); a permanent 403 fails fast instead of burning the full backoff budget.
func retryable(resp *http.Response, body string) bool {
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return true
	case resp.StatusCode >= 500 && resp.StatusCode <= 599:
		return true
	case resp.StatusCode == http.StatusForbidden:
		return isRateLimit403(resp, body)
	default:
		return false
	}
}

// isRateLimit403 reports whether a 403 is a (secondary) rate limit rather than a
// permanent denial. GitHub signals a rate-limited 403 with a Retry-After header,
// an exhausted primary budget (x-ratelimit-remaining: 0), or a body mentioning a
// (secondary) rate limit. Everything else is treated as permanent.
func isRateLimit403(resp *http.Response, body string) bool {
	if resp.Header.Get("Retry-After") != "" {
		return true
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		return true
	}
	lowered := strings.ToLower(body)
	return strings.Contains(lowered, "rate limit") || strings.Contains(lowered, "secondary rate")
}

// isRateLimitStatus reports whether a status code is inherently a rate limit
// (429); used when deciding whether an exhausted-retries error is a rate limit.
func isRateLimitStatus(status int) bool {
	return status == http.StatusTooManyRequests
}

func (c *Client) retries() int {
	if c.MaxRetries > 0 {
		return c.MaxRetries
	}
	return 5
}

// Do performs a single GitHub REST call with retry/backoff. body (if non-nil) is
// JSON-encoded; a 2xx response is decoded into out (if non-nil). When Token is
// set an Authorization: Bearer header is added; otherwise the underlying HTTP
// transport is trusted to authenticate.
func (c *Client) Do(ctx context.Context, method, path string, body any, out any) error {
	var bodyBytes []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal body: %w", err)
		}
		bodyBytes = b
	}

	var lastErr error
	var lastRateLimited bool          // last failure was a rate limit (429 / rl-403)
	var lastRetryAfter time.Duration  // Retry-After from the last rate-limited response
	for attempt := 0; attempt <= c.retries(); attempt++ {
		if attempt > 0 {
			// Exponential backoff, honoring Retry-After when the last error carried one.
			wait := backoffDelay(attempt, lastErr)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}

		var rdr io.Reader
		if bodyBytes != nil {
			rdr = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rdr)
		if err != nil {
			return err
		}
		// The go-github installation transport already signs requests, so only add
		// an explicit Authorization header when a token was supplied directly.
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.HTTP.Do(req)
		if err != nil {
			// A cancelled/expired context surfaces as a transport error; don't
			// burn the remaining retries on it — return promptly.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Transport error (timeout, connection reset) — retryable.
			lastErr = err
			continue
		}
		data, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			ae := &APIError{
				Status: resp.StatusCode,
				Method: method,
				Path:   path,
				Body:   truncateBody(string(data)),
			}
			if retryable(resp, string(data)) {
				ae.Body = retryAfterMarker(resp) + ae.Body
				lastErr = ae
				// Track rate-limit state so an exhausted-retries failure can be
				// surfaced as a typed RateLimitError (caller requeues, not Fails).
				lastRateLimited = isRateLimitStatus(resp.StatusCode) || isRateLimit403(resp, string(data))
				lastRetryAfter = retryAfterDuration(resp)
				continue
			}
			return ae // non-retryable (incl. 404 and permanent 403): return immediately
		}
		if readErr != nil {
			return fmt.Errorf("read %s %s body: %w", method, path, readErr)
		}
		if out != nil && len(data) > 0 {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("decode %s: %w", path, err)
			}
		}
		return nil
	}
	exhausted := fmt.Errorf("%s %s: exhausted retries: %w", method, path, lastErr)
	if lastRateLimited {
		return &RateLimitError{RetryAfter: lastRetryAfter, Err: exhausted}
	}
	return exhausted
}

// maxErrorBodyBytes caps how much of a non-2xx response body we retain on an
// APIError. The body ends up in logs; an unbounded (or hostile) error body
// should not bloat them. Trimmed and truncated with an explicit marker.
const maxErrorBodyBytes = 1024

// truncateBody trims whitespace and caps the retained error body length.
func truncateBody(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxErrorBodyBytes {
		return s[:maxErrorBodyBytes] + "…(truncated)"
	}
	return s
}

// retryAfterMarker encodes a Retry-After header (seconds) into the error body so
// backoffDelay can recover it on the next attempt. Prefixed and parsed internally.
func retryAfterMarker(resp *http.Response) string {
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && secs > 0 {
			return fmt.Sprintf("[retry-after=%d]", secs)
		}
	}
	return ""
}

// retryAfterDuration parses the Retry-After header (seconds) into a Duration,
// returning 0 when it is absent or unparseable.
func retryAfterDuration(resp *http.Response) time.Duration {
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return 0
}

// backoffDelay computes the wait before the next attempt: honor an explicit
// Retry-After if present, else exponential backoff capped at 30s.
func backoffDelay(attempt int, lastErr error) time.Duration {
	var ae *APIError
	if errors.As(lastErr, &ae) {
		if idx := strings.Index(ae.Body, "[retry-after="); idx >= 0 {
			rest := ae.Body[idx+len("[retry-after="):]
			if end := strings.IndexByte(rest, ']'); end > 0 {
				if secs, err := strconv.Atoi(rest[:end]); err == nil {
					return time.Duration(secs) * time.Second
				}
			}
		}
	}
	d := time.Duration(1<<uint(attempt-1)) * time.Second
	return min(d, 30*time.Second)
}
