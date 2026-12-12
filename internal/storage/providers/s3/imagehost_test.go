// SPDX-License-Identifier: MPL-2.0
package s3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

func TestS3ImageDirectLink(t *testing.T) {
	p, err := New(storage.Config{
		Endpoint:  "https://acct.r2.cloudflarestorage.com",
		AccessKey: "ak", SecretKey: "sk",
		Extra: map[string]string{
			"bucket": "photos", "prefix": "img",
			"public_domain": "pub-abc.r2.dev/",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	prov := p.(*Provider)
	if !prov.Caps().SupportsImageHost {
		t.Fatal("Caps.SupportsImageHost = false")
	}
	links, err := prov.ImageDirectLink(context.Background(), "ZyDrive图床/my pic.png")
	if err != nil {
		t.Fatal(err)
	}
	want := "https://pub-abc.r2.dev/img/ZyDrive%E5%9B%BE%E5%BA%8A/my%20pic.png"
	if links.DirectURL != want {
		t.Errorf("DirectURL = %q, want %q", links.DirectURL, want)
	}
	// No public domain: sentinel, no invented link.
	p2, err := New(storage.Config{
		AccessKey: "ak", SecretKey: "sk",
		Extra: map[string]string{"bucket": "photos"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p2.(*Provider).ImageDirectLink(context.Background(), "a.png"); !errors.Is(err, storage.ErrImageHostNeedsPublicDomain) {
		t.Errorf("no-domain err = %v", err)
	}
	if err := p2.(*Provider).ImageHostReady(); !errors.Is(err, storage.ErrImageHostNeedsPublicDomain) {
		t.Errorf("ImageHostReady err = %v", err)
	}
}

// TestEnsureImageHostExpiryMergesRules: the bucket already has
// an unrelated rule and our older rule for the same prefix at
// a different lifetime; the merge must keep the unrelated one
// verbatim, replace ours, and scope expiration to the prefix.
func TestEnsureImageHostExpiryMergesRules(t *testing.T) {
	var putBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.URL.Query()["lifecycle"]; !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Rule>
    <ID>keep-me</ID>
    <Filter><Prefix>archive/</Prefix></Filter>
    <Status>Enabled</Status>
    <Expiration><Days>365</Days></Expiration>
  </Rule>
  <Rule>
    <ID>zydrive-imagehost-expire-1d-oldhash</ID>
    <Filter><Prefix>img/ZyDrive图床/expire-7d/</Prefix></Filter>
    <Status>Enabled</Status>
    <Expiration><Days>1</Days></Expiration>
  </Rule>
</LifecycleConfiguration>`)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			putBody = string(body)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()
	p, err := New(storage.Config{
		Endpoint: srv.URL, Region: "us-east-1",
		AccessKey: "ak", SecretKey: "sk",
		Extra: map[string]string{
			"bucket": "photos", "prefix": "img", "pathStyle": "true",
			"public_domain": "https://img.example.com",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.(*Provider).EnsureImageHostExpiry(context.Background(), "ZyDrive图床/expire-7d", 7); err != nil {
		t.Fatalf("EnsureImageHostExpiry: %v", err)
	}
	for _, want := range []string{
		"<ID>keep-me</ID>", "archive/", "<Days>365</Days>",
		"img/ZyDrive图床/expire-7d/", "<Days>7</Days>",
	} {
		if !strings.Contains(putBody, want) {
			t.Errorf("PUT body missing %q:\n%s", want, putBody)
		}
	}
	if strings.Contains(putBody, "oldhash") || strings.Contains(putBody, "<Days>1</Days>") {
		t.Errorf("old own rule not replaced:\n%s", putBody)
	}
	if n := strings.Count(putBody, "<Rule>"); n != 2 {
		t.Errorf("rules = %d, want 2:\n%s", n, putBody)
	}
}

func TestEnsureImageHostExpiryPermission(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
	}))
	defer srv.Close()
	p, err := New(storage.Config{
		Endpoint: srv.URL, Region: "us-east-1",
		AccessKey: "ak", SecretKey: "sk",
		Extra: map[string]string{"bucket": "photos", "pathStyle": "true"},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = p.(*Provider).EnsureImageHostExpiry(context.Background(), "ZyDrive图床/expire-1d", 1)
	if !errors.Is(err, storage.ErrImageHostExpiryPermission) {
		t.Fatalf("err = %v, want ErrImageHostExpiryPermission", err)
	}
}

// Date-folder expiry rules (v0.72.28) are pruned once the
// folder's objects are long expired; anything else stays.
func TestStaleDateRule(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.Local)
	cases := []struct {
		prefix string
		want   bool
	}{
		{"ZyDrive图床/2026-11-01/expire-7d/", true},  // expired + grace passed
		{"ZyDrive图床/2026-12-10/expire-7d/", false}, // still live
		{"ZyDrive图床/2026-12-01/expire-30d/", false},
		{"ZyDrive图床/expire-7d/", false}, // pre-date-folder shape
		{"backups/2026-01-01/keep/", false},
		{"", false},
	}
	for _, c := range cases {
		if got := staleDateRule(c.prefix, now); got != c.want {
			t.Errorf("staleDateRule(%q) = %v, want %v", c.prefix, got, c.want)
		}
	}
}

// TestS3UploadImageContentType (v0.72.29): image uploads carry
// their MIME type so a public 图床 link displays instead of
// downloading as application/octet-stream; non-images keep the
// unset behaviour. Both the single-part and multipart
// (transfer manager) paths are pinned.
func TestS3UploadImageContentType(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)

	small := []byte("png-bytes")
	if _, err := p.Upload(context.Background(), "ZyDrive图床/pic.PNG", bytes.NewReader(small), int64(len(small))); err != nil {
		t.Fatalf("Upload png: %v", err)
	}
	fake.mu.Lock()
	got := fake.lastPutContentType
	fake.mu.Unlock()
	if got != "image/png" {
		t.Errorf("single-part png Content-Type = %q, want image/png", got)
	}

	large := bytes.Repeat([]byte("x"), minPartSize+1)
	if _, err := p.Upload(context.Background(), "big.svg", bytes.NewReader(large), int64(len(large))); err != nil {
		t.Fatalf("Upload svg: %v", err)
	}
	fake.mu.Lock()
	got = fake.lastCreateContentType
	fake.mu.Unlock()
	if got != "image/svg+xml" {
		t.Errorf("multipart svg Content-Type = %q, want image/svg+xml", got)
	}

	if _, err := p.Upload(context.Background(), "page.html", bytes.NewReader(small), int64(len(small))); err != nil {
		t.Fatalf("Upload html: %v", err)
	}
	fake.mu.Lock()
	got = fake.lastPutContentType
	fake.mu.Unlock()
	if got == "text/html" {
		t.Errorf("html upload must not be typed text/html, got %q", got)
	}
}
