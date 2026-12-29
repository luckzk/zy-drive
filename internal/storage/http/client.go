// SPDX-License-Identifier: MPL-2.0
// Package http provides the shared HTTP client for all drivers.
// It owns retry, backoff and rate-limit discipline so no driver writes
// its own: network errors retry with exponential backoff, 429s wait the
// server-declared (or driver-declared) interval, and auth expiry refreshes
// the token once before counting as a retry.
//
// Logging rule: request logs record method, path template, status and
// latency only. Authorization headers, tokens and presigned URLs are
// never logged — use RedactURL before logging any URL.
package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/netproxy"
)

// RetryPolicy is declared per driver (limits live in Caps / driver code,
// never as a global constant — Drime, for example, waits 60s and retries
// only once on 429, never loops).
type RetryPolicy struct {
	MaxRetries    int
	BaseBackoff   time.Duration // first wait, doubled each attempt
	MaxBackoff    time.Duration
	RetryOn429    bool
	Backoff429    time.Duration // fixed wait for 429 when no Retry-After
	Max429Retries int
	// Max429Wait caps any single 429 / 503-throttle wait, including a
	// server-sent Retry-After: "Retry-After: 3600" waits at most
	// this long (#15 — an uncapped wait held a search semaphore
	// slot for an hour). Zero means the 60s default. When the
	// capped wait still ends in a 429, the call gives up with a
	// rate-limited error and the caller marks the mount throttled.
	Max429Wait time.Duration
}

// max429WaitCap is the default cap for one throttle wait (see
// RetryPolicy.Max429Wait).
const max429WaitCap = 60 * time.Second

// max429Wait returns the cap for one throttle wait.
func (p RetryPolicy) max429Wait() time.Duration {
	if p.Max429Wait > 0 {
		return p.Max429Wait
	}
	return max429WaitCap
}

// DefaultPolicy is a conservative starting point for drivers that do not
// declare their own limits.
var DefaultPolicy = RetryPolicy{
	MaxRetries:    3,
	BaseBackoff:   500 * time.Millisecond,
	MaxBackoff:    30 * time.Second,
	RetryOn429:    true,
	Backoff429:    60 * time.Second,
	Max429Retries: 1,
}

// Client is a retrying HTTP client with no business state.
type Client struct {
	HTTP   *http.Client
	Policy RetryPolicy
	// OnAuthExpired is called once when a 401/403 suggests an expired
	// token; it should refresh the token. Returning an error aborts the
	// request and does not count as a retry.
	OnAuthExpired func(ctx context.Context) error
}

// New returns a Client with the given policy (DefaultPolicy when nil).
func New(policy *RetryPolicy) *Client {
	return NewWithProxy(policy, netproxy.Current())
}

// NewWithProxy is New on a transport bound to one proxy config
// (v0.18.0, per-mount proxy): drivers whose mount picked its own
// proxy build their client here instead of on the shared global
// transport. A zero proxy config falls back to the current global
// one, so drivers that do not set cfg.Proxy keep working.
func NewWithProxy(policy *RetryPolicy, proxy netproxy.Config) *Client {
	p := DefaultPolicy
	if policy != nil {
		p = *policy
	}
	return &Client{
		// Shared proxy-aware transport: every driver request
		// (Dropbox/Drive/Drime/OneDrive) follows the proxy the
		// user configured in Settings -> Network (system / manual
		// / direct), not just ProxyFromEnvironment — or, with
		// NewWithProxy, the mount's own proxy.
		HTTP:   netproxy.NewClientFor(proxy, 120),
		Policy: p,
	}
}

// Do executes req with retry discipline. The request body must be
// replayable (GetBody set, or a bytes.Reader) for retries to work;
// a request with no body needs no replay and retries as-is.
func (c *Client) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	var lastErr error
	retries429 := 0
	for attempt := 0; ; attempt++ {
		resp, err := c.HTTP.Do(req.WithContext(ctx))
		if err != nil {
			lastErr = err
			if attempt >= c.Policy.MaxRetries || ctx.Err() != nil {
				return nil, fmt.Errorf("http: %w", lastErr)
			}
			if !sleep(ctx, c.backoff(attempt)) {
				return nil, ctx.Err()
			}
			if rerr := c.replay(req); rerr != nil {
				return nil, rerr
			}
			continue
		}
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			// Auth expiry: refresh once, then retry once without
			// counting against the retry budget.
			if c.OnAuthExpired != nil && attempt == 0 {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if ferr := c.OnAuthExpired(ctx); ferr != nil {
					return nil, fmt.Errorf("http: token refresh failed: %w", ferr)
				}
				if rerr := c.replay(req); rerr != nil {
					return nil, rerr
				}
				continue
			}
			return resp, nil
		case resp.StatusCode == http.StatusTooManyRequests ||
			(resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("Retry-After") != ""):
			// Rate limiting: a plain 429, or a 503 that carries
			// Retry-After (OneDrive/Graph throttles with 503 +
			// Retry-After, S10). Both wait the server-declared
			// interval — capped (#15) — and give up as a
			// rate-limited error, never a plain 5xx.
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if !c.Policy.RetryOn429 || retries429 >= c.Policy.Max429Retries {
				return nil, fmt.Errorf("http: rate limited (%d), giving up after %d retr%s",
					resp.StatusCode, retries429, plural(retries429))
			}
			retries429++
			wait := c.Policy.Backoff429
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				if secs, err := strconv.Atoi(ra); err == nil {
					wait = time.Duration(secs) * time.Second
				}
			}
			if wait > c.Policy.max429Wait() {
				wait = c.Policy.max429Wait()
			}
			if !sleep(ctx, wait) {
				return nil, ctx.Err()
			}
			if rerr := c.replay(req); rerr != nil {
				return nil, rerr
			}
			continue
		case resp.StatusCode >= 500:
			// Keep the provider error code (Graph quotaLimitReached
			// on a 507, 2026-12-29 图床真机): discarding the body
			// left only "server error 507" and the app layer could
			// not tell quota-full from a transient 5xx. Only the
			// sanitized code is kept, never the raw body.
			code := providerErrorCode(resp.Body)
			resp.Body.Close()
			if code != "" {
				lastErr = fmt.Errorf("http: server error %d (%s)", resp.StatusCode, code)
			} else {
				lastErr = fmt.Errorf("http: server error %d", resp.StatusCode)
			}
			// 507 Insufficient Storage is a quota refusal, not a
			// transient failure: retrying it three times only
			// delays the same answer.
			if resp.StatusCode == http.StatusInsufficientStorage || attempt >= c.Policy.MaxRetries {
				return nil, lastErr
			}
			if !sleep(ctx, c.backoff(attempt)) {
				return nil, ctx.Err()
			}
			if rerr := c.replay(req); rerr != nil {
				return nil, rerr
			}
			continue
		default:
			return resp, nil
		}
	}
}

// providerErrorCode extracts the machine error code from a 5xx
// body (Graph {"error":{"code":"quotaLimitReached"}}, or a flat
// {"code":...}) for the error chain/log. Bounded read, code
// sanitized to [A-Za-z0-9._-]; anything else yields "".
func providerErrorCode(body io.Reader) string {
	raw, err := io.ReadAll(io.LimitReader(body, 4096))
	if err != nil || len(raw) == 0 {
		return ""
	}
	var nested struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
		Code string `json:"code"`
	}
	if json.Unmarshal(raw, &nested) != nil {
		return ""
	}
	code := nested.Error.Code
	if code == "" {
		code = nested.Code
	}
	if len(code) > 64 {
		return ""
	}
	for _, r := range code {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '_' || r == '-'
		if !ok {
			return ""
		}
	}
	return code
}

func (c *Client) backoff(attempt int) time.Duration {
	d := float64(c.Policy.BaseBackoff) * math.Pow(2, float64(attempt))
	if d > float64(c.Policy.MaxBackoff) {
		d = float64(c.Policy.MaxBackoff)
	}
	return time.Duration(d)
}

// replay resets the request body for the next attempt. A request
// with no body (a bodyless GET, like Drive Quota/List) has
// nothing to replay — GetBody is nil for it, and that must not
// fail the retry (2026-12-04: Drive Quota/List died here with
// "request body is not replayable, cannot retry" on every 401
// refresh). A request WITH a body but no GetBody (a one-shot
// stream) still cannot be retried, and still errors.
func (c *Client) replay(req *http.Request) error {
	if req.Body == nil || req.Body == http.NoBody {
		return nil
	}
	if req.GetBody == nil {
		return errors.New("http: request body is not replayable, cannot retry")
	}
	body, err := req.GetBody()
	if err != nil {
		return err
	}
	req.Body = body
	return nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func plural(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}

// RedactURL strips query strings (presigned URLs, tokens) for logging.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<unparseable-url>"
	}
	u.RawQuery = ""
	return u.String()
}

// RedactHeaders returns a copy of headers with Authorization removed.
func RedactHeaders(h http.Header) http.Header {
	out := h.Clone()
	out.Del("Authorization")
	return out
}

// IsRateLimited reports whether err came from a give-up after rate
// limiting: a 429, or a 503 that carried Retry-After (OneDrive /
// Graph throttles with 503 + Retry-After). This is the ONE
// rate-limit predicate every caller uses (S10): runLiveSearch,
// humanSearchError's callers, and drivers that need to tell
// throttling apart from a plain failure all read it here, so a
// new throttling shape is added in one place.
func IsRateLimited(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "rate limited") || strings.Contains(msg, "429")
}
