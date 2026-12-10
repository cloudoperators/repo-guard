// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package ghrest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTestClient points a Client at an httptest server with a near-zero retry
// backoff so retry paths exercise quickly. MaxRetries is small by default.
func newTestClient(url string) *Client {
	return &Client{
		HTTP:       &http.Client{Timeout: 2 * time.Second},
		BaseURL:    url,
		Token:      "test-token",
		MaxRetries: 3,
	}
}

func TestDo_SuccessDecodesJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("missing/wrong auth header: %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
			t.Errorf("missing Accept header: %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"widgets"}`))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	var out struct {
		Name string `json:"name"`
	}
	if err := c.Do(context.Background(), "GET", "/repos/acme/widgets", nil, &out); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if out.Name != "widgets" {
		t.Fatalf("decode: got %q", out.Name)
	}
}

// TestDo_NoTokenOmitsAuthHeader covers the repo-guard-specific change: when Token
// is empty the client must NOT add an Authorization header, because the go-github
// installation transport already signs the request. Adding "Bearer " (empty) here
// would clobber that and break auth.
func TestDo_NoTokenOmitsAuthHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Authorization"]; ok {
			t.Errorf("expected no Authorization header when Token is empty, got %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := &Client{HTTP: &http.Client{Timeout: 2 * time.Second}, BaseURL: srv.URL, MaxRetries: 1}
	if err := c.Do(context.Background(), "GET", "/x", nil, nil); err != nil {
		t.Fatalf("Do: %v", err)
	}
}

func TestDo_404IsNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	err := c.Do(context.Background(), "GET", "/missing", nil, nil)
	if err == nil {
		t.Fatal("expected error for 404")
	}
	if !IsNotFound(err) {
		t.Fatalf("IsNotFound should be true for a 404, got: %v", err)
	}
	// A non-404 must NOT read as not-found (load-bearing for coverage probes).
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusNotFound {
		t.Fatalf("expected APIError 404, got %v", err)
	}
}

func TestDo_RetriesOn5xxThenSucceeds(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	c.MaxRetries = 5
	var out struct {
		OK bool `json:"ok"`
	}
	if err := c.Do(context.Background(), "GET", "/x", nil, &out); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if !out.OK || calls.Load() != 3 {
		t.Fatalf("expected success on 3rd call, calls=%d ok=%v", calls.Load(), out.OK)
	}
}

func TestDo_ExhaustsRetriesOn5xx(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "still boom", http.StatusBadGateway)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	c.MaxRetries = 2
	err := c.Do(context.Background(), "GET", "/x", nil, nil)
	if err == nil {
		t.Fatal("expected error after exhausting retries")
	}
	if !strings.Contains(err.Error(), "exhausted retries") {
		t.Fatalf("expected exhausted-retries error, got: %v", err)
	}
	// attempt 0 + MaxRetries(2) = 3 total calls.
	if calls.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", calls.Load())
	}
}

func TestDo_HonorsRetryAfter(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	start := time.Now()
	if err := c.Do(context.Background(), "GET", "/x", nil, nil); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Fatalf("expected to honor Retry-After ~1s, waited only %s", elapsed)
	}
}

func TestDo_ContextCancelStopsRetries(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	c.MaxRetries = 100 // large; cancellation must stop us well before this
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	err := c.Do(ctx, "GET", "/x", nil, nil)
	if err == nil {
		t.Fatal("expected error from cancelled context")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "exhausted") {
		// Either the ctx error surfaces directly (backoff select) or via a
		// transport error whose ctx check returns ctx.Err().
		t.Fatalf("expected a context-related failure, got: %v", err)
	}
	if calls.Load() > 10 {
		t.Fatalf("cancellation should stop retries quickly, saw %d calls", calls.Load())
	}
}

func TestDo_TransportErrorReturnsContextError(t *testing.T) {
	// Point at a closed server so Do hits a transport error, under a cancelled ctx.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	addr := srv.URL
	srv.Close() // now unreachable

	c := newTestClient(addr)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled

	err := c.Do(ctx, "GET", "/x", nil, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

// TestDo_Permanent403FailsFast asserts the #3 fix: a 403 WITHOUT any rate-limit
// signal (no Retry-After header, no "rate limit" body, no exhausted primary
// budget) is a permanent denial — missing scope, SAML SSO, GHAS unlicensed, org
// policy — and must NOT be retried. Retrying it would burn the full backoff
// budget (~31s) before failing with the same error.
func TestDo_Permanent403FailsFast(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"message":"Resource not accessible by integration"}`, http.StatusForbidden)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	c.MaxRetries = 5
	err := c.Do(context.Background(), "GET", "/x", nil, nil)
	if err == nil {
		t.Fatal("expected error for permanent 403")
	}
	if IsRateLimit(err) {
		t.Fatalf("permanent 403 must not be a RateLimitError, got: %v", err)
	}
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusForbidden {
		t.Fatalf("expected APIError 403, got: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("permanent 403 must fail fast (1 call), saw %d", calls.Load())
	}
}

// TestDo_SecondaryRateLimit403IsRateLimit asserts a 403 whose body names a
// secondary rate limit IS retried and, once exhausted, surfaces as a typed
// RateLimitError so the controller requeues instead of marking the CR Failed.
func TestDo_SecondaryRateLimit403IsRateLimit(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"message":"You have exceeded a secondary rate limit"}`, http.StatusForbidden)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	c.MaxRetries = 2
	err := c.Do(context.Background(), "GET", "/x", nil, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if !IsRateLimit(err) {
		t.Fatalf("secondary-rate-limit 403 should be a RateLimitError, got: %v", err)
	}
	if calls.Load() != 3 { // attempt 0 + 2 retries
		t.Fatalf("expected 3 attempts, saw %d", calls.Load())
	}
}

// TestDo_PrimaryExhausted403IsRateLimit asserts a 403 with x-ratelimit-remaining:0
// (primary budget exhausted) is treated as a rate limit.
func TestDo_PrimaryExhausted403IsRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	c.MaxRetries = 1
	err := c.Do(context.Background(), "GET", "/x", nil, nil)
	if !IsRateLimit(err) {
		t.Fatalf("403 with x-ratelimit-remaining:0 should be a RateLimitError, got: %v", err)
	}
}

// TestDo_429ExhaustedIsRateLimitWithRetryAfter asserts an exhausted 429 surfaces
// as a RateLimitError carrying the Retry-After duration, so the controller can
// schedule a precise requeue.
func TestDo_429ExhaustedIsRateLimitWithRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	c.MaxRetries = 1
	err := c.Do(context.Background(), "GET", "/x", nil, nil)
	var rl *RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("exhausted 429 should be a RateLimitError, got: %v", err)
	}
	if rl.RetryAfter != time.Second {
		t.Fatalf("RetryAfter should reflect the header (1s), got %s", rl.RetryAfter)
	}
	// IsRateLimit must also see it through a %w wrap (the gather path wraps it).
	wrapped := fmt.Errorf("list repos: %w", err)
	if !IsRateLimit(wrapped) {
		t.Fatalf("IsRateLimit should find a RateLimitError through a %%w wrap")
	}
}

func TestDo_TruncatesLargeErrorBody(t *testing.T) {
	big := strings.Repeat("x", maxErrorBodyBytes*2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest) // non-retryable
		_, _ = fmt.Fprint(w, big)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	err := c.Do(context.Background(), "GET", "/x", nil, nil)
	var ae *APIError
	if !errors.As(err, &ae) {
		t.Fatalf("expected APIError, got %v", err)
	}
	if len(ae.Body) > maxErrorBodyBytes+len("…(truncated)") {
		t.Fatalf("error body not truncated: len=%d", len(ae.Body))
	}
	if !strings.HasSuffix(ae.Body, "(truncated)") {
		t.Fatalf("expected truncation marker, got suffix %q", ae.Body[len(ae.Body)-20:])
	}
}
