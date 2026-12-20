// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/netproxy"
	"github.com/luckzk/zy-drive/internal/storage"
	shttp "github.com/luckzk/zy-drive/internal/storage/http"
)

// http.go — the two clients (plan §5 Phase 1):
//
//  1. API calls reuse internal/storage/http's shared layer
//     (DefaultPolicy: network errors retry up to 3 times with
//     exponential backoff 500ms→30s; 429 waits 60s and retries
//     exactly once). The OnAuthExpired hook refreshes the session
//     once on a 401/403. The proxy comes from Config.Proxy.
//  2. Downloads do NOT use the shared layer: its http.Client has
//     a 120s total timeout, and a large file legitimately streams
//     longer than that (Drime v0.46.0 lesson). The download client
//     has no total timeout — cancellation comes from ctx. (Used
//     by OpenRead in Phase 2; built here so the shape is fixed.)
//
// Signing is attached per attempt by signingTransport (like
// Drime's auth transport): every attempt — including a shared
// client replay after a refresh — gets a fresh Date, Signature
// and X-Request-ID, and the replay carries the NEW session key,
// never a header baked in at build time. DEVICEID travels as an
// explicit Cookie header on every request to a 189 host (plan
// §4.1): Go's http.Client has no cookie jar here, and a shared
// jar would mix two 189 accounts' device ids.

// signingTransport signs requests to the 189 hosts as they go
// out. It only signs hosts that equal one of the configured base
// hosts (api/auth/web/upload, or their test overrides), so
// presigned upload URLs and other third-party hosts never get a
// 189 signature. Requests without a session (login flows) pass
// through unsigned.
type signingTransport struct {
	base http.RoundTripper
	p    *Provider
}

func (t *signingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.is189Host(req.URL.Host) {
		sess := t.p.currentSession()
		if sess.DeviceID != "" && req.Header.Get("Cookie") == "" {
			req.Header.Set("Cookie", "DEVICEID="+sess.DeviceID)
		}
		// The signing pair is the cloud's own: a family mount
		// signs with familySessionKey/Secret, a personal mount
		// with sessionKey/Secret (family.go). An empty family
		// pair fails the request with a plain-language error
		// instead of signing with an empty key. An empty
		// personal pair passes through unsigned, as before
		// (login flows carry no session yet).
		if key, secret, err := t.p.signingKeys(); err != nil {
			return nil, err
		} else if key != "" {
			params := req.URL.Query().Get("params")
			date := httpDateStr()
			req.Header.Set("Date", date)
			req.Header.Set("SessionKey", key)
			req.Header.Set("X-Request-ID", newRequestID())
			req.Header.Set("Signature", signatureOfHmac(secret, key, req.Method, req.URL.String(), date, params))
		}
	}
	return t.base.RoundTrip(req)
}

// is189Host reports whether host is one of the four 189 base
// hosts (real or test-overridden).
func (t *signingTransport) is189Host(host string) bool {
	for _, base := range []string{t.p.login.apiBase, t.p.login.authBase, t.p.login.webBase, t.p.login.uploadBase} {
		if u, err := url.Parse(base); err == nil && u.Host == host {
			return true
		}
	}
	return false
}

// transport189 is the RoundTripper every cloud189 client rides:
// the mount's proxy (or the shared global config) with direct
// dials forced to IPv4. Why (2026-12-20, user report): the sync
// Agent runs overseas and its IPv6 route back to the domestic
// 189 upload endpoints was far slower than IPv4, so API,
// download and part-PUT connections all pin IPv4. Proxying is
// unaffected — dialling the proxy itself is exempt and target
// hostnames still resolve at the proxy (see
// netproxy.TransportOrSharedForceIPv4). To roll back, swap this
// back to netproxy.TransportOrShared; nothing else changes.
func transport189(cfg storage.Config) http.RoundTripper {
	return netproxy.TransportOrSharedForceIPv4(cfg.Proxy)
}

// signedClient performs signed API calls against apiBase.
type signedClient struct {
	http *shttp.Client
	p    *Provider
}

func newSignedClient(cfg storage.Config, p *Provider) *signedClient {
	c := shttp.NewWithProxy(nil, cfg.Proxy) // DefaultPolicy, mount's proxy
	c.HTTP = &http.Client{
		Timeout:   120 * time.Second,
		Transport: &signingTransport{base: transport189(cfg), p: p},
	}
	// A 401/403 means the token is dead regardless of any
	// recorded expiry: refresh once, then the shared client
	// replays the request (which the transport re-signs with the
	// new session key).
	c.OnAuthExpired = func(ctx context.Context) error {
		return p.refreshOnce(ctx)
	}
	return &signedClient{http: c, p: p}
}

// do performs one signed call: method + path under apiBase, with
// clientSuffix + business query params + the encrypted `params`
// value. out, when non-nil, is JSON-decoded from the response
// body. The body is checked for session-invalid markers: on
// seeing one it refreshes once and replays once (plan §2.3).
// A session the refresh cannot revive fails with
// storage.ErrSessionExpired.
//
// The request body is buffered ONCE here and the same bytes are
// handed to both attempts: re-reading the caller's io.Reader on
// the replay would see an already-consumed stream (a POST replay
// bug Phase 3 caught before any POST existed).
func (c *signedClient) do(ctx context.Context, method, path string, params Params, query url.Values, body io.Reader, out any) ([]byte, error) {
	return c.doBase(ctx, c.p.login.apiBase, method, path, params, query, body, out)
}

// uploadDo is do() against uploadBase (initMultiUpload /
// getMultiUploadUrls / commitMultiUploadFile, plan §2.7): same
// signing, same session-invalid replay, same quota mapping.
func (c *signedClient) uploadDo(ctx context.Context, method, path string, params Params, query url.Values, body io.Reader, out any) ([]byte, error) {
	return c.doBase(ctx, c.p.login.uploadBase, method, path, params, query, body, out)
}

func (c *signedClient) doBase(ctx context.Context, base, method, path string, params Params, query url.Values, body io.Reader, out any) ([]byte, error) {
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = io.ReadAll(body)
		if err != nil {
			return nil, fmt.Errorf("cloud189: 读请求体失败：%w", err)
		}
	}
	raw, err := c.doOnce(ctx, base, method, path, params, query, bodyBytes, out, false)
	if bodySessionInvalid(raw) {
		// Session-invalid body: refresh once, replay once.
		// The marker check runs BEFORE the error return on
		// purpose: the real server answers InvalidSessionKey
		// as an error ENVELOPE (errorCode/res_code), and
		// doOnce maps that envelope to a ProviderError —
		// returning it here would skip the refresh entirely
		// (2026-12-04 真账号：12-02 扫码登录，12-04 启动
		// 时首次 probe 直接报 InvalidSessionKey，刷新一
		// 次没跑，挂载落在通用 error 而不是会话过期）。
		// The reference checks the raw body for the markers
		// before HasError for the same reason; the old mock
		// only covered the marker-in-a-success-body shape
		// (res_code 0 + res_message), so the tests passed
		// while the real envelope never refreshed.
		if err := c.p.refreshOnce(ctx); err != nil {
			return nil, err
		}
		raw, err = c.doOnce(ctx, base, method, path, params, query, bodyBytes, out, true)
		if err != nil {
			if bodySessionInvalid(raw) {
				return nil, fmt.Errorf("cloud189: 会话已过期，请重新扫码登录: %w", storage.ErrSessionExpired)
			}
			return nil, err
		}
		if bodySessionInvalid(raw) {
			return nil, fmt.Errorf("cloud189: 会话已过期，请重新扫码登录: %w", storage.ErrSessionExpired)
		}
		return raw, nil
	}
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// doOnce builds a fresh request (fresh Date/Signature per attempt
// come from the transport) and executes it through the shared
// retry client. alreadyRefreshed only changes the error mapping:
// after a refresh+replay a session-invalid body is terminal.
// bodyBytes is the pre-buffered request body (nil for GET): the
// same bytes serve the first attempt and the session-invalid
// replay, so a POST body is never consumed twice.
func (c *signedClient) doOnce(ctx context.Context, base, method, path string, params Params, query url.Values, bodyBytes []byte, out any, alreadyRefreshed bool) ([]byte, error) {
	_ = alreadyRefreshed
	// Business params are AES-ECB encrypted with the current
	// session secret — the cloud's own (family mounts encrypt
	// with the family secret); the transport signs over the
	// same value.
	enc := ""
	if params != nil {
		secret, err := c.p.signingSecret()
		if err != nil {
			return nil, &storage.ProviderError{Op: "cloud189.request", Provider: "cloud189", Err: err}
		}
		enc, err = EncryptParams(params, secret)
		if err != nil {
			return nil, &storage.ProviderError{Op: "cloud189.request", Provider: "cloud189", Err: err}
		}
	}
	fullURL := base + path
	u, err := url.Parse(fullURL)
	if err != nil {
		return nil, fmt.Errorf("cloud189: 无效的请求地址 %q: %w", fullURL, err)
	}
	q := u.Query()
	for k, v := range clientSuffix() {
		q.Set(k, v)
	}
	for k, vs := range query {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	if enc != "" {
		q.Set("params", enc)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("cloud189: 建请求失败：%w", err)
	}
	if len(bodyBytes) > 0 {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json;charset=UTF-8")

	resp, err := c.http.Do(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("cloud189: 请求失败：%w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("cloud189: 读响应失败：%w", err)
	}
	if isDailyQuotaError(raw) {
		return raw, &storage.ProviderError{Op: "cloud189.request", Provider: "cloud189", Err: errDailyQuota}
	}
	if e := parseRespErr(raw); e.HasError() {
		return raw, mapAPIError("cloud189.request", e)
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return raw, fmt.Errorf("cloud189: 响应解析失败：%w", err)
		}
	}
	return raw, nil
}

// get is do() for GET calls.
func (c *signedClient) get(ctx context.Context, path string, query url.Values, out any) ([]byte, error) {
	return c.do(ctx, http.MethodGet, path, nil, query, nil, out)
}

// postForm is do() for POST calls with an
// application/x-www-form-urlencoded body (batch tasks, mkdir,
// rename — plan §2.6/§2.8). The body is small and buffered once
// in doBase, so a session-invalid replay re-sends it intact.
func (c *signedClient) postForm(ctx context.Context, path string, form url.Values, out any) ([]byte, error) {
	return c.do(ctx, http.MethodPost, path, nil, nil, strings.NewReader(form.Encode()), out)
}

// postQuery is do() for POST calls whose arguments travel in the
// query string with an empty body (createFolder, renameFile /
// renameFolder — plan §2.6; the reference POSTs with query
// params only).
func (c *signedClient) postQuery(ctx context.Context, path string, query url.Values, out any) ([]byte, error) {
	return c.do(ctx, http.MethodPost, path, nil, query, nil, out)
}

// uploadGet is uploadDo() for GET calls against uploadBase with
// encrypted business params (initMultiUpload, getMultiUploadUrls,
// commitMultiUploadFile — plan §2.7).
func (c *signedClient) uploadGet(ctx context.Context, path string, params Params, out any) ([]byte, error) {
	return c.uploadDo(ctx, http.MethodGet, path, params, nil, nil, out)
}

// downloadUserAgent is the User-Agent sent with direct-link
// requests (probe + body): the reference sends one User-Agent
// header with the link, and the URL itself carries no auth, so
// the header is the only client signal the CDN sees.
const downloadUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36"

// downloadClient is the no-total-timeout client for OpenRead's
// body download (Phase 2). Cancellation comes from ctx. The
// probe client resolves the direct link's 302 hop without
// following it (plan §2.6): it only ever reads headers, so a
// 30s timeout is plenty and a stalled CDN cannot hang a preview.
type downloadClient struct {
	http  *http.Client
	probe *http.Client
}

func newDownloadClient(cfg storage.Config) *downloadClient {
	transport := transport189(cfg)
	return &downloadClient{
		http: &http.Client{Transport: transport},
		probe: &http.Client{
			Transport:     transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse },
			Timeout:       30 * time.Second,
		},
	}
}

// newPutClient is the part-PUT client for chunked uploads (plan
// §2.7): the server-issued part URLs are unsigned (the signature
// travels inside the URL), so this client must NOT go through the
// signing transport, and a part upload has no total timeout —
// cancellation comes from ctx, same as the download client.
func newPutClient(cfg storage.Config) *http.Client {
	return &http.Client{Transport: transport189(cfg)}
}
