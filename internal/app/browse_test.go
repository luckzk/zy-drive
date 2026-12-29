// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// failingListProvider is a fakeBaseProvider whose List always fails
// with a raw provider error (bare HTTP status + English text), the
// shape a real driver returns on e.g. an S3 403.
type failingListProvider struct {
	fakeBaseProvider
	err error
}

func (f *failingListProvider) List(context.Context, string) ([]domain.Node, error) {
	return nil, f.err
}

// TestBrowseColdCacheHumanError: a cold-cache Browse failure must
// reach the UI as one plain-language sentence, never the raw
// provider error ("storage: s3.List: ... StatusCode: 403").
// Regression: Browse used to wrap the raw error verbatim.
func TestBrowseColdCacheHumanError(t *testing.T) {
	a := newTestApp(t)
	p := &failingListProvider{err: errors.New("storage: s3.List: operation error S3: ListObjectsV2, https response error StatusCode: 403, AccessDenied")}
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, p)
	_, err := a.Browse(context.Background(), "m-s3", "")
	if err == nil {
		t.Fatal("Browse should fail on a cold cache + List error")
	}
	msg := err.Error()
	if strings.Contains(msg, "StatusCode") || strings.Contains(msg, "storage:") || strings.Contains(msg, "AccessDenied") {
		t.Fatalf("Browse error leaks raw provider text: %q", msg)
	}
	if !strings.Contains(msg, "S3 拒绝访问") {
		t.Fatalf("Browse error should explain the 403 in plain language, got %q", msg)
	}
}

// TestSearchHumanError: the single-mount Search path must humanise
// a live-search failure the same way SearchAll does.
func TestSearchHumanError(t *testing.T) {
	a := newTestApp(t)
	p := &fakeSearchProvider{searchErr: errors.New("storage: drive.Search: 401 invalid_grant")}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, p)
	_, _, err := a.Search(context.Background(), "m-drive", "report")
	if err == nil {
		t.Fatal("Search should fail on a provider error")
	}
	msg := err.Error()
	if strings.Contains(msg, "401") || strings.Contains(msg, "invalid_grant") {
		t.Fatalf("Search error leaks raw provider text: %q", msg)
	}
	if !strings.Contains(msg, "授权") {
		t.Fatalf("Search error should explain the auth failure in plain language, got %q", msg)
	}
}

// TestHumanCloudError: the shared mapper never echoes raw text,
// including its default branch.
func TestHumanCloudError(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"rate limited (429), giving up", "限流"},
		{"401 invalid_token", "授权"},
		{"403 AccessDenied", "没有权限"},
		{"404 itemNotFound", "找不到这个位置"},
		{"dial tcp: connection refused", "网络不通"},
		{"weird unexpected failure xyz-123", "失败，请重试"},
		// Transfer / rename signals, same mapper.
		{"open /x: no such file or directory", "找不到这个位置"},
		{"write /dst: no space left on device", "本地磁盘空间不足"},
		// Windows disk-full wording is the same signal as the
		// Linux one, not a quota failure.
		{`write C:\data\x.bin: There is not enough space on the disk`, "本地磁盘空间不足"},
		{"storage: quota exceeded: insufficient_storage", "网盘空间已满"},
		// OneDrive/Graph quota refusal (2026-12-29 图床 507):
		// bare 507 and the Graph code both read as full, but
		// 507 inside a filename does not.
		{"storage: onedrive.Mkdir: http: server error 507 (quotaLimitReached)", "网盘空间已满"},
		{"storage: onedrive.Upload: http: server error 507", "网盘空间已满"},
		{"storage: drive.Stat: open /files/507plan.pdf: unexpected EOF", "失败，请重试"},
		{"409 nameAlreadyExists", "已经有同名文件"},
		// HTTP codes inside filenames must not misfire: 401k.pdf
		// is a file, not an auth failure; 1401 is not 401.
		{"storage: drive.Stat: open /files/401k.pdf: unexpected EOF", "失败，请重试"},
		{"storage: drive.Stat: open /files/report1401.pdf: unexpected EOF", "失败，请重试"},
		// "timeout" inside a URL/filename is not a network
		// timeout; a real timeout phrase still maps.
		{"GET https://cdn.example.com/timeout.pdf: 500 internal error", "失败，请重试"},
		{"dial tcp: i/o timeout", "网络不通"},
		// Mount-lookup and local-disk signals (batch / worker paths).
		{"app: 找不到这个网盘，它可能已被删除，请重新添加后再试", "找不到这个网盘"},
		{"app: unknown mount \"m-nope\"", "找不到这个网盘"},
		{"open /x: permission denied", "没有权限"},
		{"open /x: is a directory", "目标位置是个文件夹"},
		{"mkdir /x/y: not a directory", "目标路径不对"},
		{"open /x/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa: file name too long", "文件名太长了"},
		{"rename /a /b: invalid cross-device link", "不能跨磁盘移动"},
		// OneDrive trash on a drive with no recycle-bin surface
		// (v0.33.0): the provider's plain-language error passes
		// through instead of becoming a generic retry.
		{"onedrive: 这个 OneDrive 账号不支持查看回收站: graph api 400 (BadRequest): Resource not found for the segment 'recycleBin'", "不支持查看回收站"},
	}
	for _, c := range cases {
		got := humanCloudError("打开这个文件夹", domain.ProviderDrive, errors.New(c.raw))
		if !strings.Contains(got, c.want) {
			t.Errorf("humanCloudError(%q) = %q, want it to contain %q", c.raw, got, c.want)
		}
		if strings.Contains(got, c.raw) {
			t.Errorf("humanCloudError(%q) echoes raw text: %q", c.raw, got)
		}
	}
	// S3 archived object (GLACIER/DEEP_ARCHIVE, not restored):
	// 403 InvalidObjectState must not read as bad credentials.
	got := humanCloudError("下载", domain.ProviderS3, errors.New("storage: s3.OpenRead: operation error S3: GetObject, https response error StatusCode: 403, InvalidObjectState"))
	if !strings.Contains(got, "归档") || strings.Contains(got, "AccessKey") {
		t.Errorf("S3 InvalidObjectState should explain archive restore, got %q", got)
	}
	// S3 gets its own 403 wording.
	got = humanCloudError("打开这个文件夹", domain.ProviderS3, errors.New("403 AccessDenied"))
	if !strings.Contains(got, "S3 拒绝访问") {
		t.Errorf("S3 403 should name S3 credentials, got %q", got)
	}
	// ProviderFor's already-human Chinese errors map to their
	// branches instead of echoing the mount id or the raw text.
	got = humanCloudError("下载", domain.ProviderDrive, errors.New("app: mount \"m-x\" 的授权已过期，请在设置 → 网盘里点“重新授权”"))
	if !strings.Contains(got, "授权") || strings.Contains(got, "m-x") {
		t.Errorf("expired-auth mount error should map to the auth branch, got %q", got)
	}
	got = humanCloudError("下载", domain.ProviderDrive, errors.New("app: mount \"m-x\" 未能加载（可能是网络问题），请点“重试”，不行再在设置 → 网盘里重新授权"))
	if !strings.Contains(got, "没能加载") || strings.Contains(got, "m-x") {
		t.Errorf("unloadable mount error should map to the load branch, got %q", got)
	}
}

// browseCountingListProvider counts List calls so a cold-cache Browse
// can prove it lists exactly once.
type browseCountingListProvider struct {
	fakeBaseProvider
	calls int
	err   error
}

func (c *browseCountingListProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	return c.fakeBaseProvider.List(ctx, ref)
}

// TestBrowseColdCacheListsOnce: a cold cache must do exactly one
// live List. Regression: Browse used to spawn a background
// goroutine AND list synchronously, so one failure surfaced twice
// (toast + error box) and a background/sync disagreement showed
// the wrong one.
func TestBrowseColdCacheListsOnce(t *testing.T) {
	a := newTestApp(t)
	p := &browseCountingListProvider{fakeBaseProvider: fakeBaseProvider{list: map[string][]domain.Node{
		"": {{Ref: "a", Path: "/a", Name: "a"}},
	}}}
	addTestMount(t, a, "m-l", "本地测试", domain.ProviderLocal, p)
	nodes, err := a.Browse(context.Background(), "m-l", "")
	if err != nil {
		t.Fatalf("Browse cold cache: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Ref != "a" {
		t.Fatalf("Browse cold cache returned %+v, want the one live node", nodes)
	}
	if p.calls != 1 {
		t.Fatalf("cold-cache Browse called List %d times, want exactly 1", p.calls)
	}
}

// TestBrowseColdCacheFailureListsOnce: even when the single List
// fails, it must run exactly once — no background goroutine
// retries the same failure behind the returned error.
func TestBrowseColdCacheFailureListsOnce(t *testing.T) {
	a := newTestApp(t)
	p := &browseCountingListProvider{err: errors.New("storage: s3.List: 500 boom")}
	addTestMount(t, a, "m-f", "失败测试", domain.ProviderS3, p)
	if _, err := a.Browse(context.Background(), "m-f", ""); err == nil {
		t.Fatal("Browse cold cache + List error: want an error")
	}
	if p.calls != 1 {
		t.Fatalf("cold-cache Browse failure called List %d times, want exactly 1", p.calls)
	}
}

// TestBrowseCachedLogsFailure: BrowseCached must log the raw
// failure (E6) instead of silently returning it.
func TestBrowseCachedLogsFailure(t *testing.T) {
	a := newTestApp(t)
	buf := captureLog(t)
	if _, err := a.BrowseCached("m-nope", ""); err == nil {
		t.Fatal("BrowseCached(unknown mount): want an error")
	}
	if !strings.Contains(buf.String(), "browseCached") || !strings.Contains(buf.String(), "m-nope") {
		t.Fatalf("BrowseCached failure must be logged with mount id, got %q", buf.String())
	}
}
