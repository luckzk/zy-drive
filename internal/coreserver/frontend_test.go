// SPDX-License-Identifier: MPL-2.0
package coreserver

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// TestFrontendCachePolicy: 入口文档绝不进缓存（固定端口
// origin 下 WKWebView 启发式缓存旧 index.html，更新后页面
// 还跑旧版前端，2026-12-30 实测前端停在 0.73.47），哈希
// assets 长缓存，其余重验证。
func TestFrontendCachePolicy(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{"index.html", "assets/index-AbCd1234.js", "logo.svg"} {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h := frontendHandler(dir)
	cases := map[string]string{
		"/":                         "no-store",
		"/index.html":               "no-store",
		"/assets/index-AbCd1234.js": "public, max-age=31536000, immutable",
		"/logo.svg":                 "no-cache",
	}
	for path, want := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if got := rec.Header().Get("Cache-Control"); got != want {
			t.Errorf("GET %s Cache-Control=%q, want %q", path, got, want)
		}
		if rec.Code != http.StatusOK && path != "/index.html" {
			// FileServer 把 /index.html 重定向到 ./，头仍须带上。
			t.Errorf("GET %s status=%d, want 200", path, rec.Code)
		}
	}
}
