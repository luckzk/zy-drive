// SPDX-License-Identifier: MPL-2.0
package onedrive

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

// v0.72.19 图床试点: ImageDirectLink creates the anonymous
// share (mock createLink) and rewrites its webUrl into the
// api.onedrive.com shares/u!…/root/content direct form; the
// token must decode back to the exact share URL.
func TestImageDirectLink(t *testing.T) {
	p, _ := newTestProvider(t, func(m *mockGraph) {
		m.addItem("cat.png", "root", false, []byte("png"))
	})
	ctx := context.Background()

	share, err := p.Share(ctx, "cat.png")
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	links, err := p.ImageDirectLink(ctx, "cat.png")
	if err != nil {
		t.Fatalf("ImageDirectLink: %v", err)
	}
	direct := links.DirectURL
	if links.ShareURL != share.URL {
		t.Fatalf("ShareURL=%q, want %q", links.ShareURL, share.URL)
	}
	const prefix = "https://api.onedrive.com/v1.0/shares/u!"
	const suffix = "/root/content"
	if !strings.HasPrefix(direct, prefix) || !strings.HasSuffix(direct, suffix) {
		t.Fatalf("direct=%q, want %s…%s", direct, prefix, suffix)
	}
	token := strings.TrimSuffix(strings.TrimPrefix(direct, prefix), suffix)
	if strings.ContainsAny(token, "+/=") {
		t.Fatalf("token %q is not unpadded base64url", token)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("decode token: %v", err)
	}
	if string(decoded) != share.URL {
		t.Fatalf("decoded=%q, want share URL %q", decoded, share.URL)
	}
	if !p.Caps().SupportsImageHost {
		t.Fatal("Caps.SupportsImageHost=false, want true (OneDrive pilot)")
	}
}

// v0.72.22: work/school share links live on …sharepoint.com
// and must not go through the consumer api.onedrive.com
// shares endpoint; they take download=1 on the anyone-link
// itself. Personal links keep the u! encoding.
func TestDirectContentURLSharePoint(t *testing.T) {
	share := "https://contoso-my.sharepoint.com/:i:/g/personal/zy_contoso_com/EaBcDeFgHiJk?e=xYz123"
	got := directContentURL(share)
	want := "https://contoso-my.sharepoint.com/:i:/g/personal/zy_contoso_com/EaBcDeFgHiJk?download=1&e=xYz123"
	if got != want {
		t.Fatalf("directContentURL(%q)=%q, want %q", share, got, want)
	}
	personal := directContentURL("https://1drv.ms/i/c/abc/TOKEN?e=xyz")
	if !strings.HasPrefix(personal, "https://api.onedrive.com/v1.0/shares/u!") {
		t.Fatalf("personal direct=%q, want api.onedrive.com shares form", personal)
	}
}
