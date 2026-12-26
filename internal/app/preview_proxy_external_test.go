// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// slowRangeProvider blocks OpenReadRange until released (or ctx
// dies), simulating a OneDrive downloadItem + downloadUrl GET
// that hangs on a bad network path.
type slowRangeProvider struct {
	*countingProvider
	release chan struct{}
}

func (s *slowRangeProvider) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	select {
	case <-s.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.countingProvider.OpenReadRange(ctx, ref, offset, length)
}

func externalTestProxy(t *testing.T, prov *countingProvider) (*previewProxy, string) {
	t.Helper()
	prov.put("movie.mov", []byte("0123456789"), time.Now())
	px := newPreviewProxy()
	tok, err := px.mintExternal(prov, nil, "movie.mov", 10, "video/quicktime")
	if err != nil {
		t.Fatalf("mintExternal: %v", err)
	}
	return px, tok
}

// External requests get response headers before the provider
// stream opens, so a slow OneDrive open does not leave the
// player staring at 获取 URL with no answer.
func TestExternalHeadersBeforeProviderOpen(t *testing.T) {
	slow := &slowRangeProvider{
		countingProvider: &countingProvider{memProvider: newMemProvider()},
		release:          make(chan struct{}),
	}
	px, tok := externalTestProxy(t, slow.countingProvider)
	// mintExternal snapshots the provider; swap in the slow one.
	px.mu.Lock()
	px.tokens[tok].provider = slow
	px.mu.Unlock()
	srv := httptest.NewServer(px)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/preview/"+tok+"/movie.mov", nil)
	req.Header.Set("Range", "bytes=0-")
	req.Header.Set("User-Agent", "Movist Pro")
	client := &http.Client{Timeout: 5 * time.Second}
	type result struct {
		resp *http.Response
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		resp, err := client.Do(req)
		resCh <- result{resp, err}
	}()
	var resp *http.Response
	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("GET: %v", res.err)
		}
		resp = res.resp
	case <-time.After(2 * time.Second):
		t.Fatal("response headers did not arrive while provider open was blocked")
	}
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", resp.StatusCode)
	}
	if resp.ContentLength != 10 {
		t.Fatalf("Content-Length = %d, want 10", resp.ContentLength)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "movie.mov") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	close(slow.release)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != "0123456789" {
		t.Fatalf("body = %q err = %v", body, err)
	}
}

// A provider open that never answers is cut at the external
// open timeout and logged with its stage, token never logged.
func TestExternalOpenTimeoutLogged(t *testing.T) {
	old := externalOpenTimeout
	externalOpenTimeout = 50 * time.Millisecond
	defer func() { externalOpenTimeout = old }()

	var logBuf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldOut)

	slow := &slowRangeProvider{
		countingProvider: &countingProvider{memProvider: newMemProvider()},
		release:          make(chan struct{}), // never released
	}
	px, tok := externalTestProxy(t, slow.countingProvider)
	px.mu.Lock()
	px.tokens[tok].provider = slow
	px.mu.Unlock()
	srv := httptest.NewServer(px)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/preview/"+tok+"/movie.mov", nil)
	req.Header.Set("Range", "bytes=0-")
	req.Header.Set("User-Agent", "Infuse")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if len(body) != 0 {
		t.Fatalf("body = %q, want truncated empty", body)
	}
	logs := logBuf.String()
	for _, want := range []string{"extplay: request", "ua=infuse", "provider open failed", "stage=provider-open-failed"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log missing %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, tok) {
		t.Fatalf("log leaked token:\n%s", logs)
	}
}

// The request sequence players actually send: HEAD probe, open
// range, suffix (moov-at-tail) probe, tiny head probe.
func TestExternalPlayerRequestSequence(t *testing.T) {
	prov := &countingProvider{memProvider: newMemProvider()}
	px, tok := externalTestProxy(t, prov)
	srv := httptest.NewServer(px)
	defer srv.Close()
	url := srv.URL + "/preview/" + tok + "/movie.mov"

	cases := []struct {
		method, rangeHdr string
		wantStatus       int
		wantBody         string
	}{
		{http.MethodHead, "", 200, ""},
		{http.MethodGet, "bytes=0-", 206, "0123456789"},
		{http.MethodGet, "bytes=-3", 206, "789"},
		{http.MethodGet, "bytes=0-1", 206, "01"},
		{http.MethodGet, "bytes=8-", 206, "89"},
		{http.MethodGet, "bytes=99-", 416, ""},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(c.method, url, nil)
		if c.rangeHdr != "" {
			req.Header.Set("Range", c.rangeHdr)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", c.method, c.rangeHdr, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != c.wantStatus {
			t.Fatalf("%s %s status = %d, want %d", c.method, c.rangeHdr, resp.StatusCode, c.wantStatus)
		}
		if c.method == http.MethodGet && c.wantStatus == 206 && string(body) != c.wantBody {
			t.Fatalf("%s %s body = %q, want %q", c.method, c.rangeHdr, body, c.wantBody)
		}
	}
	if prov.openReadCalls != 0 {
		t.Fatalf("OpenRead calls = %d, want 0 (all ranged)", prov.openReadCalls)
	}
}
