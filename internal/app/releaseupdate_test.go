// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func mockGitHub(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	oldBase, oldFn := githubAPIBase, releaseHTTPClientFn
	githubAPIBase = srv.URL
	releaseHTTPClientFn = func() *http.Client { return srv.Client() }
	t.Cleanup(func() { githubAPIBase, releaseHTTPClientFn = oldBase, oldFn; srv.Close() })
}

func TestFetchLatestRelease(t *testing.T) {
	binary := []byte("fake-agent-binary")
	sum := sha256.Sum256(binary)
	var srvURL string
	mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases/latest"):
			fmt.Fprintf(w, `{"tag_name":"v0.74.0","html_url":"https://example/r","assets":[
				{"name":"zy-drive-agent-0.74.0-linux-amd64","browser_download_url":"%s/dl/agent"},
				{"name":"checksums.txt","browser_download_url":"%s/dl/sums"}]}`, srvURL, srvURL)
		case r.URL.Path == "/dl/agent":
			_, _ = w.Write(binary)
		case r.URL.Path == "/dl/sums":
			fmt.Fprintf(w, "%s  zy-drive-agent-0.74.0-linux-amd64\n", hex.EncodeToString(sum[:]))
		default:
			http.NotFound(w, r)
		}
	})
	srvURL = githubAPIBase
	rel, err := fetchLatestRelease(context.Background())
	if err != nil || rel.version() != "0.74.0" {
		t.Fatalf("rel=%+v err=%v", rel, err)
	}
	sums, err := downloadAsset(context.Background(), rel.asset(checksumsAssetName).BrowserDownloadURL, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	got, err := downloadAsset(context.Background(), rel.asset(AgentAssetName("0.74.0", "amd64")).BrowserDownloadURL, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	gs := sha256.Sum256(got)
	if parseChecksums(sums)[AgentAssetName("0.74.0", "amd64")] != hex.EncodeToString(gs[:]) {
		t.Fatal("checksum mismatch in mock flow")
	}
}

func TestFetchLatestReleaseErrors(t *testing.T) {
	for code, want := range map[int]string{404: "还没有发布", 403: "限流", 500: "HTTP 500"} {
		mockGitHub(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })
		_, err := fetchLatestRelease(context.Background())
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("code %d err=%v want contains %q", code, err, want)
		}
	}
}

func TestCheckDesktopUpdate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"version":"99.0.0","url":"https://example/dl.zip","notes":"新版说明"}`)
	}))
	defer srv.Close()
	oldURL, oldFn := desktopVersionURL, releaseHTTPClientFn
	desktopVersionURL = srv.URL
	releaseHTTPClientFn = func() *http.Client { return srv.Client() }
	defer func() { desktopVersionURL, releaseHTTPClientFn = oldURL, oldFn }()
	out := (&App{}).CheckDesktopUpdate(context.Background())
	if !out.Available || !out.HasUpdate || out.LatestVersion != "99.0.0" || out.URL == "" {
		t.Fatalf("out=%+v", out)
	}
	// 404 → 暂无更新信息，不假装最新。
	srv2 := httptest.NewServer(http.NotFoundHandler())
	defer srv2.Close()
	desktopVersionURL = srv2.URL
	out = (&App{}).CheckDesktopUpdate(context.Background())
	if out.Available || out.HasUpdate || !strings.Contains(out.Message, "暂无更新信息") {
		t.Fatalf("out=%+v", out)
	}
}

func TestCompareVersions(t *testing.T) {
	if compareVersions("0.74.0", "0.73.5") <= 0 || compareVersions("0.73.5", "0.73.5") != 0 || compareVersions("0.73.4", "0.73.5") >= 0 {
		t.Fatal("compareVersions wrong")
	}
}
