// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/luckzk/zy-drive/internal/storage"
)

// getDownloadURL fetches a fresh direct download link for a file
// id (plan §2.6): GET {API}/getFileDownloadUrl.action with
// fileId + dt=3 + flag=1, returning DownResp{fileDownloadUrl}.
// The URL is normalised the way the reference does it: `&amp;`
// back to `&`, a leading `http://` upgraded to `https://`. Then
// one no-redirect probe resolves a 302 hop — the Location header
// is the final URL (the reference's Link does the same).
//
// The link is short-lived and its lifetime is unknown (G9: the
// reference's expiry parsing is commented out; the Phase 6
// real-account probe measures it). Callers must fetch it per
// download/preview and never cache or reuse it.
func (p *Provider) getDownloadURL(ctx context.Context, fileID string) (string, error) {
	q := url.Values{"fileId": {fileID}}
	downloadPath := "/getFileDownloadUrl.action"
	if p.family {
		// Family: /family/file/getFileDownloadUrl.action with
		// familyId, and no dt/flag (plan §2.6).
		downloadPath = "/family/file/getFileDownloadUrl.action"
		q.Set("familyId", p.familyID)
	} else {
		q.Set("dt", "3")
		q.Set("flag", "1")
	}
	var resp struct {
		FileDownloadUrl string `json:"fileDownloadUrl"`
	}
	if _, err := p.api.get(ctx, downloadPath, q, &resp); err != nil {
		return "", err
	}
	u := normalizeDownloadURL(resp.FileDownloadUrl)
	if u == "" {
		return "", fmt.Errorf("cloud189: 对方没有返回下载地址")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", fmt.Errorf("cloud189: 建请求失败：%w", err)
	}
	req.Header.Set("User-Agent", downloadUserAgent)
	probe, err := p.dl.probe.Do(req)
	if err != nil {
		return "", fmt.Errorf("cloud189: 取下载地址失败：%w", err)
	}
	defer probe.Body.Close()
	if probe.StatusCode >= 300 && probe.StatusCode < 400 {
		if loc := probe.Header.Get("Location"); loc != "" {
			return loc, nil
		}
	}
	return u, nil
}

// normalizeDownloadURL unescapes a server-issued direct link
// and upgrades http:// to https://, the way the reference does.
// Loopback hosts are left alone: a local (test) server has no
// TLS, and a real 189 CDN link is never loopback.
func normalizeDownloadURL(u string) string {
	u = strings.ReplaceAll(u, "&amp;", "&")
	if !strings.HasPrefix(u, "http://") {
		return u
	}
	rest := u[len("http://"):]
	hostport := rest
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		hostport = rest[:i]
	}
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	if host == "localhost" {
		return u
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil && ip.IsLoopback() {
		return u
	}
	return "https://" + rest
}

// for a logical path, fetched on every preview (plan §3.2 —
// never cached or reused). A business error on a cached file id
// drops the entry and re-walks once, like OpenRead.
func (p *Provider) DirectURL(ctx context.Context, ref string) (string, error) {
	id, err := p.resolve(ctx, "DirectURL", ref)
	if err != nil {
		return "", err
	}
	u, err := p.getDownloadURL(ctx, id)
	if err != nil && isBusinessError(err) {
		p.invalidate(cleanRef(ref))
		if id2, rerr := p.resolve(ctx, "DirectURL", ref); rerr == nil {
			u, err = p.getDownloadURL(ctx, id2)
		}
	}
	if err != nil {
		return "", p.wrap("DirectURL", err)
	}
	return u, nil
}

// Compile-time check: DirectURL is only advertised through Caps
// when the interface is really there (contracttest pins it).
var _ storage.DirectURLer = (*Provider)(nil)
