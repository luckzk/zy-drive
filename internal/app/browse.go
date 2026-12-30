// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// browseRefreshInflight tracks background refreshes already running
// for a (mount, ref): Browse is called on every navigation and on
// every browse.refreshed event, so without this one directory can
// have N concurrent refresh goroutines publishing N duplicate
// refreshed/error events (each error event becomes one toast, each
// refreshed event one loadQuiet round trip). A second Browse for
// the same directory while one refresh is in flight just reuses
// the in-flight one's event.
var (
	browseRefreshMu       sync.Mutex
	browseRefreshInflight = map[string]struct{}{}
)

func browseRefreshKey(mountID, ref string) string { return mountID + "\x00" + ref }

// Browse returns the cached listing of a directory immediately, then
// refreshes it in the background and pushes the update through the
// event bus. The user perceives "fast" because the cache answers first,
// not because the network is faster.
//
// The returned slice is the cache snapshot; callers must not mutate it.
func (a *App) Browse(ctx context.Context, mountID, ref string) ([]domain.Node, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return nil, err
	}
	kind := providerKindOf(a, mountID)
	cached, _ := a.DB.ListCached(mountID, ref)
	if cached == nil {
		// Cold cache: exactly ONE live List, synchronously, so the
		// first open is not an empty folder. No background
		// goroutine runs alongside it: the old code spawned one
		// and then listed again, so one failure surfaced twice
		// (toast + error box), a background failure toasted even
		// when the sync List succeeded, and a background success
		// was covered by a sync error box afterwards.
		nodes, err := p.List(ctx, ref)
		if err != nil {
			log.Printf("browse: mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
			return nil, fmt.Errorf("app: %s", humanCloudError("打开这个文件夹", kind, err))
		}
		_ = a.DB.UpsertNodes(mountID, ref, nodes)
		return nodes, nil
	}
	// Warm cache: the cached listing answers immediately; a
	// background refresh replaces it and notifies the UI. Errors
	// are reported as events, not as failures of this call — the
	// user already sees the cached listing. Only one refresh per
	// (mount, ref) runs at a time (see browseRefreshInflight):
	// a duplicate Browse while one is running reuses its event
	// instead of publishing a second error/refreshed pair.
	key := browseRefreshKey(mountID, ref)
	browseRefreshMu.Lock()
	if _, running := browseRefreshInflight[key]; running {
		browseRefreshMu.Unlock()
		return cached, nil
	}
	browseRefreshInflight[key] = struct{}{}
	browseRefreshMu.Unlock()
	go func() {
		defer func() {
			browseRefreshMu.Lock()
			delete(browseRefreshInflight, key)
			browseRefreshMu.Unlock()
		}()
		nodes, err := p.List(context.Background(), ref)
		if err != nil {
			log.Printf("browse: mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
			a.Events().Publish(Event{Type: EventBrowseError, MountID: mountID, Ref: ref, Message: humanCloudError("打开这个文件夹", kind, err)})
			return
		}
		if err := a.DB.UpsertNodes(mountID, ref, nodes); err != nil {
			log.Printf("browse: mount=%s ref=%s: cache write failed: %v", mountID, logRef(mountID, ref), err)
			a.Events().Publish(Event{Type: EventBrowseError, MountID: mountID, Ref: ref, Message: "打开这个文件夹失败：本地缓存写不进去，请重试"})
			return
		}
		a.Events().Publish(Event{Type: EventBrowseRefreshed, MountID: mountID, Ref: ref})
	}()
	return cached, nil
}

// BrowseCached returns the cached listing of a directory without
// triggering a background refresh. It is the read the UI does when
// a browse.refreshed event arrives: calling Browse again here
// would spawn another refresh, whose event would reload again —
// an unbounded refresh loop, one cloud List per round trip. The
// cache is already fresh at that point (the event fires only after
// the refresh wrote it), so a plain cache read is the correct
// reload. An unknown mount still errors, like Browse.
func (a *App) BrowseCached(mountID, ref string) ([]domain.Node, error) {
	if _, err := a.ProviderFor(mountID); err != nil {
		log.Printf("browse: browseCached mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return nil, err
	}
	nodes, err := a.DB.ListCached(mountID, ref)
	if err != nil {
		log.Printf("browse: browseCached mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return nil, err
	}
	return nodes, nil
}

// Mkdir creates one folder on a mount (upload target picker). S3
// writes a zero-byte placeholder object; other drivers create a real
// folder. An empty ref is rejected: the mount root always exists.
func (a *App) Mkdir(ctx context.Context, mountID, ref string) error {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(ref) == "" {
		return fmt.Errorf("app: 请先选一个文件夹")
	}
	if err := p.Mkdir(ctx, ref); err != nil {
		log.Printf("browse: mkdir mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return fmt.Errorf("app: %s", humanCloudError("新建文件夹", providerKindOf(a, mountID), err))
	}
	return nil
}

// Search prefers server-side search when the provider implements
// storage.Searcher; otherwise it searches the local cache index and
// the results are labelled "本地结果" by the UI.
func (a *App) Search(ctx context.Context, mountID, query string) ([]domain.Node, bool, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return nil, false, err
	}
	if s, ok := p.(storage.Searcher); ok {
		nodes, err := s.Search(ctx, query)
		if err != nil {
			log.Printf("browse: search mount=%s query=%s: %v", mountID, query, err)
			return nil, false, fmt.Errorf("app: %s", humanCloudError("搜索", providerKindOf(a, mountID), err))
		}
		return nodes, false, nil
	}
	nodes, err := a.DB.SearchLocal(mountID, query, 50)
	return nodes, true, err
}

// Stat returns metadata for one node.
func (a *App) Stat(ctx context.Context, mountID, ref string) (domain.Node, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return domain.Node{}, err
	}
	return p.Stat(ctx, ref)
}

// providerKindOf reports a mount's provider kind for human error
// wording; unknown mounts (including the local pseudo-mount) report
// "" so the wording stays generic instead of guessing.
func providerKindOf(a *App, mountID string) domain.ProviderKind {
	if _, ok := parseVaultMountID(mountID); ok {
		return domain.ProviderKind("vault")
	}
	if h, ok := a.Mount(mountID); ok && h.Mount != nil {
		return h.Mount.Provider
	}
	return ""
}

// humanCloudError turns a provider failure into one plain-language
// sentence for the UI. It never echoes the raw error: provider
// errors carry bare HTTP statuses and English text (e.g.
// "storage: s3.List: ... StatusCode: 403"), which the user must
// never see. what names the action the user attempted, e.g.
// "打开这个文件夹". The mapping mirrors humanSearchError /
// humanProbeError (same status signals, same S3 wording); the
// default is a generic retry prompt with no raw detail —
// diagnosis stays in the logs, not on the screen. HTTP codes
// (429/401/403/404) only match as standalone tokens, never
// inside a filename (…/401k.pdf), and "timeout" only counts
// inside a real timeout phrase — a bare substring misread
// those as auth/not-found/network failures.
//
// Transfer / preview / rename failures reuse the same mapper: a
// mid-transfer disk-full or quota error and a rename name clash
// are the same signals here, so they get their own branches
// instead of a second mapper. The "already exists" branch is
// deliberately narrow (no bare 409: a OneDrive chunk PUT can 409
// while the file actually landed, v0.12.0) and "no such file"
// joins the 404 branch (a local source deleted mid-queue reads
// the same as a cloud object that is gone). Mount-lookup failures
// (ProviderFor: unknown mount, expired auth, unloadable mount)
// and local-disk failures (permission, is-a-directory, name too
// long, cross-device rename) are mapped here too, so the queued
// worker and the batch/file-op paths share one wording.
// containsHTTPCode reports whether msg carries code as a
// standalone token, not as part of a longer word or a filename:
// "StatusCode: 401," matches, but "…/401k.pdf" and "1401" do
// not — a bare substring match misread those as auth/not-found
// failures. A code counts when neither neighbour is a letter or
// a digit.
func containsHTTPCode(msg, code string) bool {
	for i := 0; i+len(code) <= len(msg); i++ {
		if msg[i:i+len(code)] != code {
			continue
		}
		if i > 0 && isCodeChar(msg[i-1]) {
			continue
		}
		if i+len(code) < len(msg) && isCodeChar(msg[i+len(code)]) {
			continue
		}
		return true
	}
	return false
}

func isCodeChar(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func humanCloudError(what string, provider domain.ProviderKind, err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "这个 OneDrive 账号不支持"), strings.Contains(msg, "这个 SharePoint 文档库不支持"):
		// Provider-supplied plain-language error (OneDrive trash on a
		// drive with no recycle-bin surface, v0.33.0): pass the human
		// sentence through verbatim instead of rewriting it as a
		// generic retry. The raw Graph error stays chained in the
		// log; the UI only needs the sentence before the ": " that
		// separates it from the chained error.
		marker := "这个 OneDrive 账号不支持"
		if !strings.Contains(msg, marker) {
			marker = "这个 SharePoint 文档库不支持"
		}
		rest := msg[strings.Index(msg, marker):]
		if j := strings.Index(rest, ": "); j >= 0 {
			return rest[:j]
		}
		return rest
	case strings.Contains(msg, "rate limited (429)"), containsHTTPCode(msg, "429"):
		return what + "失败：对方限流了，请等一会儿再试，不要频繁重试——限流后可能封一段时间，越试越久"
	case containsHTTPCode(msg, "401"), strings.Contains(msg, "invalid_access_token"),
		strings.Contains(msg, "invalid_token"), strings.Contains(msg, "unauthorized"),
		strings.Contains(msg, "token expired"), strings.Contains(msg, "invalid_grant"),
		strings.Contains(msg, "授权已过期"):
		return what + "失败：授权已过期或无效，请重新授权后再试"
	case strings.Contains(msg, "InvalidObjectState"):
		// S3 归档类（GLACIER / DEEP_ARCHIVE）未恢复时 GetObject
		// 报 403 InvalidObjectState（v0.72.10）：必须排在 403
		// 分支前，否则误报成 AccessKey 不对。ZyDrive 不发起
		// 恢复，只说清要先去 S3 控制台恢复。
		return what + "失败：这个文件在 S3 归档存储里，还没恢复，不能直接读取，请先在 S3 控制台发起恢复、等恢复完成后再试"
	case containsHTTPCode(msg, "403"), strings.Contains(msg, "SignatureDoesNotMatch"),
		strings.Contains(msg, "InvalidAccessKeyId"), strings.Contains(msg, "AccessDenied"):
		if provider == domain.ProviderS3 {
			return what + "失败：S3 拒绝访问，AccessKey/SecretKey 不对，或该账号没有这个桶的权限"
		}
		return what + "失败：没有权限，请检查账号授权范围是否包含读取文件"
	case containsHTTPCode(msg, "404"), strings.Contains(msg, "NoSuchBucket"),
		strings.Contains(msg, "not_found"), strings.Contains(msg, "path/not_found"),
		strings.Contains(msg, "itemNotFound"), strings.Contains(msg, "no such file"):
		return what + "失败：找不到这个位置，该文件可能已被删除或移动"
	case strings.Contains(msg, "unknown mount"), strings.Contains(msg, "找不到这个网盘"):
		return what + "失败：找不到这个网盘，它可能已被删除，请重新添加后再试"
	case strings.Contains(msg, "未能加载"):
		return what + "失败：网盘没能加载，可能是网络问题，请重试，不行再重新授权"
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "i/o timeout"), strings.Contains(msg, "client.timeout"),
		strings.Contains(msg, "deadline exceeded"), strings.Contains(msg, "timed out"),
		strings.Contains(msg, "request timeout"), strings.Contains(msg, "operation timed out"),
		strings.Contains(msg, "network is unreachable"):
		// No bare "timeout": a filename like timeout.pdf in the
		// error text is not a network timeout — only the timeout
		// phrases above count.
		return what + "失败：网络不通，请检查网络或代理设置后再试"
	case strings.Contains(msg, "permission denied"):
		return what + "失败：没有权限，请检查文件或文件夹的权限后再试"
	case strings.Contains(msg, "is a directory"):
		return what + "失败：目标位置是个文件夹，请换个位置再试"
	case strings.Contains(msg, "not a directory"):
		return what + "失败：目标路径不对，请换个位置再试"
	case strings.Contains(msg, "file name too long"):
		return what + "失败：文件名太长了，请改短一点再试"
	case strings.Contains(msg, "invalid cross-device link"):
		return what + "失败：不能跨磁盘移动，请换个同盘位置再试"
	case strings.Contains(msg, "no space left on device"),
		strings.Contains(strings.ToLower(msg), "not enough space on the disk"):
		// Linux "no space left on device" and the Windows
		// "There is not enough space on the disk" are the same
		// local-disk-full signal. This branch must stay ahead
		// of the quota branch below: the Windows wording also
		// contains "not enough space".
		return what + "失败：本地磁盘空间不足，请清理后再试"
	case strings.Contains(msg, "insufficient_storage"), strings.Contains(msg, "insufficient_space"),
		strings.Contains(msg, "storage quota"), strings.Contains(msg, "not enough space"),
		containsHTTPCode(msg, "507"), strings.Contains(msg, "quotaLimitReached"),
		strings.Contains(msg, "Insufficient Storage"):
		// 507 是 OneDrive/Graph 的配额已满（quotaLimitReached，
		// 2026-12-29 图床真机）：建文件夹这种几乎不占字节的
		// 操作也被挡。裸 507 必须按独立 token 匹配，文件名里
		// 的 507 不算。
		return what + "失败：网盘空间已满，请清理后再试（回收站也占空间）"
	case strings.Contains(msg, "already exists"), strings.Contains(msg, "nameAlreadyExists"),
		strings.Contains(msg, "name already exists"):
		return what + "失败：已经有同名文件了，请换个名字再试"
	default:
		return what + "失败，请重试"
	}
}
