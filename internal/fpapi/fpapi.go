// SPDX-License-Identifier: MPL-2.0
// Package fpapi is the File Provider daemon API (v0.73.0,
// architecture §3.2, plan §2): loopback HTTP, per-domain
// bearer token, metadata over HTTP and file bytes through
// staging files in the shared container — bytes never pass
// through the extension process. It is a protocol adapter
// only: file operations go through internal/fileops, change
// discovery through internal/changefeed, persistence
// through internal/cache.
package fpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/changefeed"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/fileops"
	"github.com/luckzk/zy-drive/internal/storage"
)

// Protocol is the fpapi wire version (plan §2.1).
const Protocol = 1

// MountInfo is what fpapi needs to know about a mount,
// supplied by the app layer.
type MountInfo struct {
	DisplayName string
	Provider    domain.ProviderKind
	Status      domain.MountStatus
	Caps        domain.Caps
	RootRef     string
}

// Deps wires the server to the app.
type Deps struct {
	DB          *cache.DB
	ProviderFor func(mountID string) (storage.Provider, error)
	MountInfo   func(mountID string) (MountInfo, error)
	// MountWritable reports whether writes through one
	// mount's domain are allowed right now (count gate,
	// internal/app/fpmountgate.go): Pro-entitled = every
	// mount writable; free tier = the first 3 enabled
	// mounts writable, beyond that read-only. A refused
	// write returns pro_expired (wire code kept for the
	// extension; the message carries the current wording).
	// Nil means no gate (tests / embedded dev use).
	MountWritable func(mountID string) bool
	Feed          *changefeed.Feed
	// StagingRoot is the shared-container root; staging files
	// live under StagingRoot/staging/<domainId>/.
	StagingRoot string
	Version     string
	// SignalEnumerator, when set, asks the system to
	// re-enumerate a domain (debounced by the caller).
	SignalEnumerator func(domainID string)
	// VaultPaths returns the registered vault folder refs
	// on one mount; content under them never enters the
	// plaintext content cache (contentcache.go). Nil means
	// no vaults known (tests) — the vault header file name
	// is still excluded unconditionally.
	VaultPaths func(mountID string) []string
}

// Server is the fpapi HTTP server (loopback only).
type Server struct {
	deps  Deps
	ops   *fileops.Service
	http  *http.Server
	ln    net.Listener
	sems  sync.Map // domainID -> *domainSems
	tasks sync.Map // taskID -> context.CancelFunc
	// uploadLocks serialises uploads (and renames) of the
	// same item: rapid editor saves can reach the daemon
	// as concurrent modifyItem calls carrying the same
	// baseVersion, and without serialisation the second
	// conditional write fails against the first save's new
	// version and lands as a spurious conflict copy
	// (2026-12-24 audit). Entries are refcounted and
	// deleted when the last holder releases — the helper
	// runs for months and a lock per file ever edited
	// would grow without bound.
	uploadMu    sync.Mutex
	uploadLocks map[string]*uploadLockEntry

	// Directory-metadata cache + prefetch (dircache.go,
	// prefetch.go) and the content cache + small-file
	// prefetch (contentcache.go).
	prefetch *prefetcher
	content  *contentCache
	// userDownloads counts in-flight user materialisations;
	// content prefetch yields while it is non-zero.
	userDownloads atomic.Int32
	cacheStat     cacheStats
	refreshMu     sync.Mutex
	refreshing    map[string]chan struct{}

	// Change generations (audit item 5): dirGen bumps when
	// a change touches a known folder, domainGen when a
	// change cannot be attributed to a folder (or the whole
	// tree is marked stale for calibration). refreshDir
	// captures both before listing; if either advanced, its
	// snapshot predates the change and the folder stays
	// stale + re-queued instead of the change being
	// swallowed. The DB stale_gen column is the persistent
	// half of the same guard (cross-process marks).
	genMu     sync.Mutex
	dirGen    map[string]uint64
	domainGen map[string]uint64
}

type domainSems struct {
	meta, download, upload chan struct{}
}

func New(deps Deps) *Server {
	s := &Server{deps: deps, ops: fileops.New(deps.ProviderFor),
		uploadLocks: map[string]*uploadLockEntry{}}
	s.content = newContentCache(s)
	return s
}

type uploadLockEntry struct {
	mu   sync.Mutex
	refs int
}

// Start binds 127.0.0.1 on an ephemeral port and serves.
// It also sweeps leftover staging tasks/files (plan §3.3).
func (s *Server) Start() error {
	if err := os.MkdirAll(filepath.Join(s.deps.StagingRoot, "staging"), 0o700); err != nil {
		return fmt.Errorf("fpapi: staging root: %w", err)
	}
	if paths, err := s.deps.DB.SweepFPStaging(); err == nil {
		for _, rel := range paths {
			_ = os.Remove(filepath.Join(s.deps.StagingRoot, rel))
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("fpapi: listen: %w", err)
	}
	s.ln = ln
	mux := http.NewServeMux()
	mux.HandleFunc("/fp/v1/", s.handle)
	s.http = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.http.Serve(ln) }()
	// Directory-cache invalidation rides the change feed
	// unless the caller wired its own hook.
	if s.deps.Feed != nil && s.deps.Feed.OnEntries == nil {
		s.deps.Feed.OnEntries = s.InvalidateForChanges
	}
	s.prefetch = newPrefetcher(s)
	s.prefetch.start()
	s.content.start()
	// A dead delta cursor means changes were missed: one
	// full calibration round, then channel maintenance
	// resumes on the re-baselined cursor.
	if s.deps.Feed != nil && s.deps.Feed.OnCursorInvalid == nil {
		s.deps.Feed.OnCursorInvalid = s.prefetch.calibrate
	}
	return nil
}

// Port is the bound loopback port (0 before Start).
func (s *Server) Port() int {
	if s.ln == nil {
		return 0
	}
	return s.ln.Addr().(*net.TCPAddr).Port
}

// Close stops the server and cancels running tasks.
func (s *Server) Close() {
	if s.content != nil {
		s.content.stop()
	}
	if s.prefetch != nil {
		s.prefetch.stop()
	}
	s.tasks.Range(func(_, v any) bool {
		v.(context.CancelFunc)()
		return true
	})
	if s.http != nil {
		_ = s.http.Close()
	}
}

// --- wire types (plan §2.6) ---

type Item struct {
	ID       string `json:"id"`
	ParentID string `json:"parentId"`
	Name     string `json:"name"`
	IsDir    bool   `json:"isDir"`
	Size     int64  `json:"size"`
	ModTime  string `json:"modTime,omitempty"`
	Hash     string `json:"hash,omitempty"`
	HashKind string `json:"hashKind,omitempty"`
	Mime     string `json:"mime,omitempty"`
	Version  string `json:"version,omitempty"`
	ReadOnly bool   `json:"readOnly"`
	Deleted  bool   `json:"deleted"`
}

type errorBody struct {
	Error struct {
		Code          string `json:"code"`
		Message       string `json:"message"`
		Retryable     bool   `json:"retryable"`
		RequestID     string `json:"requestId"`
		RetryAfterSec int    `json:"retryAfterSec,omitempty"`
	} `json:"error"`
}

// apiError is a protocol error with its HTTP status.
type apiError struct {
	code      string
	status    int
	message   string
	retryable bool
	retrySecs int
}

func (e *apiError) Error() string { return e.code + ": " + e.message }

var (
	errNotFound = &apiError{"not_found", 404, "文件已不存在", false, 0}
	errBadReq   = &apiError{"bad_request", 400, "请求参数不对", false, 0}
	errBusy     = &apiError{"busy", 503, "正在处理其他操作，稍后自动重试", true, 0}
	errInternal = &apiError{"internal", 500, "操作失败，请重试", true, 0}
)

func errAlreadyExists(msg string) *apiError {
	if msg == "" {
		msg = "已有同名文件"
	}
	return &apiError{"already_exists", 409, msg, false, 0}
}

func errInvalidName(reason string) *apiError {
	return &apiError{"invalid_name", 400, reason, false, 0}
}

// mapProviderError translates driver errors into protocol
// codes with human messages (plan §2.2/§12.2). Unknown
// errors become internal; the original is logged, never
// sent to Finder verbatim.
func mapProviderError(err error, mountName string) *apiError {
	if err == nil {
		return nil
	}
	var ne *fileops.NameError
	if errors.As(err, &ne) {
		return errInvalidName(ne.Reason)
	}
	if errors.Is(err, storage.ErrConflict) {
		return &apiError{"conflict", 409, "文件在其他设备上也被修改", false, 0}
	}
	msg := strings.ToLower(err.Error())
	switch {
	case fileops.IsNotFound(err):
		return errNotFound
	case strings.Contains(msg, "不允许的字符") || strings.Contains(msg, "路径太长"):
		// Provider-side name/path rejection that slipped
		// past ValidateName (OneDrive checkPath on a deep
		// existing-file save): invalid_name, never
		// internal (2026-12-19 audit).
		return errInvalidName("文件名或路径不被该网盘接受，请改短或改名后重试")
	case strings.Contains(msg, "401") || strings.Contains(msg, "unauthorized") ||
		strings.Contains(msg, "invalid_grant") || strings.Contains(msg, "授权已过期") ||
		strings.Contains(msg, "重新授权") || strings.Contains(msg, "未能加载") ||
		strings.Contains(msg, "access token or refresh token is required"):
		return &apiError{"auth_expired", 401,
			mountName + " 授权已过期，请在 ZyDrive 设置里重新授权", false, 0}
	case strings.Contains(msg, "429") || strings.Contains(msg, "rate") ||
		strings.Contains(msg, "too many") || strings.Contains(msg, "quota") &&
		strings.Contains(msg, "403"):
		return &apiError{"rate_limited", 429,
			mountName + " 操作太频繁，稍后会自动重试", true, 30}
	case strings.Contains(msg, "403"):
		// Google Drive daily-upload quota surfaces as 403
		// (plan §8.2); other 403s are permission-shaped but
		// the human action is the same: wait / check account.
		return &apiError{"rate_limited", 429,
			mountName + " 操作太频繁或已达当日限额，稍后会自动重试", true, 60}
	case strings.Contains(msg, "507") || strings.Contains(msg, "insufficient") ||
		strings.Contains(msg, "quota"):
		return &apiError{"quota_exceeded", 507, mountName + " 空间不足，文件没有上传", false, 0}
	case strings.Contains(msg, "409") || strings.Contains(msg, "already exists") ||
		strings.Contains(msg, "namealreadyexists"):
		return errAlreadyExists("")
	}
	log.Printf("fpapi: provider error: %v", err)
	return errInternal
}

// --- request plumbing ---

type requestCtx struct {
	domain    *cache.FPDomain
	mount     MountInfo
	requestID string
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	reqID := r.Header.Get("X-Request-Id")
	if reqID == "" {
		reqID = newID()
	}
	path := strings.TrimPrefix(r.URL.Path, "/fp/v1/")
	parts := strings.Split(strings.Trim(path, "/"), "/")

	// health / domains: any known domain token authenticates.
	if len(parts) == 1 && (parts[0] == "health" || parts[0] == "domains") {
		dom, err := s.authenticateAny(r)
		if err != nil {
			s.writeErr(w, reqID, err)
			return
		}
		if parts[0] == "health" {
			s.writeJSON(w, map[string]any{
				"ok": true, "version": s.deps.Version,
				"protocol": Protocol, "minProtocol": Protocol,
			})
			return
		}
		info, _ := s.deps.MountInfo(dom.MountID)
		s.writeJSON(w, map[string]any{"domains": []map[string]any{{
			"domainId": dom.DomainID, "mountId": dom.MountID,
			"displayName": dom.DisplayName, "provider": string(info.Provider),
			"status": dom.State,
		}}})
		return
	}

	if len(parts) < 2 {
		s.writeErr(w, reqID, errNotFound)
		return
	}
	dom, err := s.authenticate(r, parts[0])
	if err != nil {
		s.writeErr(w, reqID, err)
		return
	}
	info, merr := s.deps.MountInfo(dom.MountID)
	if merr != nil {
		s.writeErr(w, reqID, errNotFound)
		return
	}
	rc := &requestCtx{domain: dom, mount: info, requestID: reqID}
	action := parts[1]

	// Finder activity raises the mount's change-feed
	// cadence (adaptive polling): enumeration and
	// materialisation mean a user is looking at the drive,
	// so remote changes should surface in seconds, not
	// half a minute. Task polling is not activity.
	switch action {
	case "root", "children":
		// Opening the mounted folder also kicks an
		// immediate incremental check (async, coalesced):
		// if the cloud changed, the signal refreshes
		// Finder moments after the folder opens.
		if s.deps.Feed != nil {
			s.deps.Feed.KickOnEnumerate(dom.MountID)
		}
	case "item", "changes", "download",
		"upload", "mkdir", "rename", "delete", "thumbnail",
		"refresh":
		if s.deps.Feed != nil {
			s.deps.Feed.Touch(dom.MountID)
		}
	}

	// Concurrency caps (plan §2.1): over-limit is busy, the
	// extension backs off instead of queueing.
	sem := s.semFor(dom.DomainID, action)
	if sem != nil {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			s.writeErr(w, reqID, errBusy)
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	var aerr *apiError
	switch action {
	case "root":
		aerr = s.handleRoot(w, rc)
	case "children":
		aerr = s.handleChildren(ctx, w, r, rc)
	case "item":
		aerr = s.handleItem(w, r, rc)
	case "changes":
		aerr = s.handleChanges(w, r, rc)
	case "download":
		aerr = s.handleDownload(w, r, rc)
	case "upload":
		aerr = s.handleUpload(w, r, rc)
	case "mkdir":
		aerr = s.handleMkdir(ctx, w, r, rc)
	case "rename":
		aerr = s.handleRename(ctx, w, r, rc)
	case "delete":
		aerr = s.handleDelete(ctx, w, r, rc)
	case "thumbnail":
		aerr = s.handleThumbnail(ctx, w, r, rc)
	case "refresh":
		if s.deps.Feed != nil {
			s.deps.Feed.Signal(dom.MountID)
		}
		s.writeJSON(w, map[string]any{"ok": true})
	case "tasks":
		if len(parts) == 3 {
			aerr = s.handleTask(w, rc, parts[2])
		} else if len(parts) == 4 && parts[3] == "ack" {
			aerr = s.handleTaskAck(w, rc, parts[2])
		} else {
			aerr = errNotFound
		}
	default:
		aerr = errNotFound
	}
	if aerr != nil {
		s.writeErr(w, reqID, aerr)
	}
}

func (s *Server) semFor(domainID, action string) chan struct{} {
	sems := s.semsFor(domainID)
	switch action {
	case "download":
		return nil // task model: cap enforced at task start
	case "upload":
		return nil
	case "tasks", "health":
		return nil // polling must never be busy-rejected
	default:
		return sems.meta
	}
}

func (s *Server) semsFor(domainID string) *domainSems {
	v, _ := s.sems.LoadOrStore(domainID, &domainSems{
		meta: make(chan struct{}, 4), download: make(chan struct{}, 2),
		upload: make(chan struct{}, 2),
	})
	return v.(*domainSems)
}

// acquireTaskSlot enforces the per-domain download/upload
// concurrency cap (plan §2.1: 2 each, over-limit is busy
// and the extension backs off). The channels existed since
// v0.73.0 but nothing ever acquired them — Finder copying
// a folder out of the mount started unbounded concurrent
// transfers against the provider (2026-12-25 audit).
// Returns nil when full.
func (s *Server) acquireTaskSlot(domainID, direction string) func() {
	sems := s.semsFor(domainID)
	ch := sems.download
	if direction == "upload" {
		ch = sems.upload
	}
	select {
	case ch <- struct{}{}:
		return func() { <-ch }
	default:
		return nil
	}
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	return strings.TrimPrefix(h, "Bearer ")
}

func (s *Server) authenticate(r *http.Request, domainID string) (*cache.FPDomain, *apiError) {
	dom, err := s.deps.DB.FPDomainByID(domainID)
	if err != nil || dom == nil {
		return nil, errNotFound
	}
	if dom.State == "off" {
		return nil, &apiError{"auth_expired", 401, "这个网盘的 Finder 挂载已关闭", false, 0}
	}
	tok := bearerToken(r)
	if dom.Token == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(dom.Token)) != 1 {
		return nil, &apiError{"auth_expired", 401, "挂载组件鉴权失败，请在 ZyDrive 里重新开启挂载", false, 0}
	}
	return dom, nil
}

func (s *Server) authenticateAny(r *http.Request) (*cache.FPDomain, *apiError) {
	tok := bearerToken(r)
	domains, err := s.deps.DB.ListFPDomains()
	if err != nil {
		return nil, errInternal
	}
	for _, d := range domains {
		if d.Token != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(d.Token)) == 1 {
			return d, nil
		}
	}
	return nil, &apiError{"auth_expired", 401, "挂载组件鉴权失败", false, 0}
}

func (s *Server) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) writeErr(w http.ResponseWriter, reqID string, e *apiError) {
	var body errorBody
	body.Error.Code = e.code
	body.Error.Message = e.message
	body.Error.Retryable = e.retryable
	body.Error.RequestID = reqID
	body.Error.RetryAfterSec = e.retrySecs
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(body)
}

func decodeBody(r *http.Request, v any) *apiError {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(body) == 0 {
		return errBadReq
	}
	if err := json.Unmarshal(body, v); err != nil {
		return errBadReq
	}
	return nil
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// RootID is the fixed surrogate ID of a domain root.
func RootID(domainID string) string { return "root:" + domainID }

func (s *Server) handleRoot(w http.ResponseWriter, rc *requestCtx) *apiError {
	s.writeJSON(w, Item{
		ID: RootID(rc.domain.DomainID), ParentID: "",
		Name: rc.domain.DisplayName, IsDir: true, Size: -1,
	})
	return nil
}

// ensureItem allocates or reuses the surrogate ID for a node
// and upserts its fp_items row, preserving base_version /
// base_hash / known_scope of an existing row.
func (s *Server) ensureItem(dom *cache.FPDomain, node domain.Node, parentID, parentRef string) (*cache.FPItem, error) {
	// Stable-ID match includes tombstones: the same file
	// reappearing (trash restore, move upsert after its
	// delete-old tombstone) must resurrect its surrogate ID,
	// not mint a second row carrying the same stable ID —
	// later changes lookups by stable ID would then pick a
	// row arbitrarily. The ref fallback below stays
	// live-only: a different file recreated at the same
	// path must not inherit the old file's base version.
	existing, err := s.deps.DB.FPItemByStableIDAny(dom.DomainID, node.StableID)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		existing, err = s.deps.DB.FPItemByRef(dom.DomainID, node.Ref)
		if err != nil {
			return nil, err
		}
	}
	it := &cache.FPItem{
		DomainID: dom.DomainID, ParentID: parentID,
		StableID: node.StableID, Ref: node.Ref, ParentRef: parentRef,
		Name: node.Name, IsDir: node.IsDir, Size: node.Size,
		Hash: node.Hash, HashKind: node.HashKind, Mime: node.Mime,
		Version: node.Version, KnownScope: "enumerated",
	}
	if !node.ModTime.IsZero() {
		it.ModTime = node.ModTime.UTC().Format(time.RFC3339)
	}
	if existing != nil {
		it.ItemID = existing.ItemID
		it.BaseVersion = existing.BaseVersion
		it.BaseHash = existing.BaseHash
		it.KnownScope = existing.KnownScope
		// A listing that proves the cloud version moved
		// invalidates any cached copy at once, even before
		// the change feed names it (contentcache.go).
		if (existing.Version != "" && it.Version != "" && existing.Version != it.Version) ||
			(existing.Hash != "" && it.Hash != "" && !strings.EqualFold(existing.Hash, it.Hash)) ||
			(existing.Size > 0 && it.Size > 0 && existing.Size != it.Size) {
			s.dropContentCacheEntry(dom.DomainID, existing.ItemID)
		}
		// A listing that finds the item at a new ref/parent
		// may have found it moved into a vault: drop any
		// plaintext copy now instead of at next hit. (Only
		// on a move — checking every enumerated item would
		// put a vault-list query on the listing path.)
		if !it.IsDir && (existing.Ref != it.Ref || existing.ParentID != parentID) &&
			s.vaultExcluded(dom, it) {
			s.dropContentCacheEntry(dom.DomainID, existing.ItemID)
		}
	} else {
		it.ItemID = newID()
	}
	if err := s.deps.DB.UpsertFPItem(it); err != nil {
		return nil, err
	}
	return it, nil
}

// itemDTO converts a stored item to the wire shape. Native
// Google documents display their export name (plan §8.2).
func itemDTO(it *cache.FPItem, displayName string) Item {
	name := it.Name
	if displayName != "" {
		name = displayName
	}
	return Item{
		ID: it.ItemID, ParentID: it.ParentID, Name: name,
		IsDir: it.IsDir, Size: it.Size, ModTime: it.ModTime,
		Hash: it.Hash, HashKind: it.HashKind, Mime: it.Mime,
		Version: it.Version, ReadOnly: isNativeMime(it.Mime),
		Deleted: it.Deleted,
	}
}

func isNativeMime(mime string) bool {
	return strings.HasPrefix(mime, "application/vnd.google-apps.") &&
		mime != "application/vnd.google-apps.folder"
}

var exportExtByMime = map[string]string{
	"application/vnd.google-apps.document":     ".docx",
	"application/vnd.google-apps.spreadsheet":  ".xlsx",
	"application/vnd.google-apps.presentation": ".pptx",
	"application/vnd.google-apps.drawing":      ".png",
}

// displayNameFor applies the native-export extension and
// same-name suffix rules (plan §9.1). taken tracks names
// already used in this listing (case-insensitive, NFC).
func displayNameFor(it *cache.FPItem, taken map[string]int) string {
	name := it.Name
	if ext, ok := exportExtByMime[it.Mime]; ok &&
		!strings.HasSuffix(strings.ToLower(name), ext) {
		name += ext
	}
	key := strings.ToLower(name)
	if n := taken[key]; n > 0 {
		suffix := fmt.Sprintf(" (%d)", n+1)
		if i := strings.LastIndex(name, "."); i > 0 && !it.IsDir {
			name = name[:i] + suffix + name[i:]
		} else {
			name += suffix
		}
	}
	taken[key]++
	return name
}

// resolveParent maps a parent surrogate ID to its ref.
// "" and the root ID mean the mount root.
func (s *Server) resolveParent(rc *requestCtx, parentID string) (ref string, item *cache.FPItem, aerr *apiError) {
	if parentID == "" || parentID == RootID(rc.domain.DomainID) {
		return rc.mount.RootRef, nil, nil
	}
	it, err := s.deps.DB.FPItemByID(rc.domain.DomainID, parentID)
	if err != nil || it == nil || it.Deleted {
		return "", nil, errNotFound
	}
	return it.Ref, it, nil
}

// handleChildren enumerates one folder. A cached listing
// (fp_dir_cache) is served immediately — fresh, or stale
// with a top-priority background refresh queued
// (stale-while-revalidate) — so opening a folder never
// waits for the provider API once it has been seen or
// prefetched. Only a never-cached folder lists
// synchronously. Either way the folder's subfolders queue
// for prefetch, warming the next level.
func (s *Server) handleChildren(ctx context.Context, w http.ResponseWriter, r *http.Request, rc *requestCtx) *apiError {
	started := time.Now()
	parentID := r.URL.Query().Get("parentId")
	pageToken := r.URL.Query().Get("pageToken")
	parentRef, parentItem, aerr := s.resolveParent(rc, parentID)
	if aerr != nil {
		return aerr
	}
	_ = parentItem
	offset := 0
	if pageToken != "" {
		tok, err := decodePageToken(pageToken)
		if err != nil || tok.DomainID != rc.domain.DomainID || tok.ParentID != parentID {
			return &apiError{"page_expired", 410, "目录已变化，正在重新加载", false, 0}
		}
		offset = tok.Offset
	}
	normParent := cache.NormalizeFPParentID(rc.domain.DomainID, parentID)
	var items []Item
	var enumKids []*cache.FPItem
	cached := false
	if row, _ := s.deps.DB.FPDirCacheGet(rc.domain.DomainID, normParent); row != nil {
		kids, err := s.deps.DB.FPChildren(rc.domain.DomainID, normParent)
		if err == nil {
			cached = true
			enumKids = kids
			items = childrenDTOs(kids)
			if row.Stale || time.Since(row.CachedAt) >= DirCacheTTL {
				// The user is looking at this folder: its
				// refresh jumps every queue.
				s.enqueuePrefetch(rc.domain, normParent, prioUser,
					s.depthOf(rc.domain.DomainID, normParent))
				s.logEnum(rc.domain, normParent, "stale", len(items), time.Since(started))
			} else {
				s.logEnum(rc.domain, normParent, "hit", len(items), time.Since(started))
			}
			s.enqueueChildren(rc.domain, normParent, kids, prioChildren,
				s.depthOf(rc.domain.DomainID, normParent))
		}
	}
	if !cached {
		kids, err := s.refreshDir(ctx, rc.domain, normParent, parentRef)
		if err != nil {
			return mapProviderError(err, rc.mount.DisplayName)
		}
		enumKids = kids
		items = childrenDTOs(kids)
		s.logEnum(rc.domain, normParent, "miss", len(items), time.Since(started))
		s.enqueueChildren(rc.domain, normParent, kids, prioChildren,
			s.depthOf(rc.domain.DomainID, normParent))
	}
	const pageSize = 200
	next := ""
	end := offset + pageSize
	if end < len(items) {
		tail, _ := s.deps.DB.ChangeLogTail(rc.domain.MountID)
		next = encodePageToken(pageTokenData{
			Kind: "children", DomainID: rc.domain.DomainID,
			ParentID: parentID, Offset: end, SnapshotSeq: tail,
			IssuedAt: time.Now().Unix(),
		})
	} else {
		end = len(items)
	}
	if offset > len(items) {
		offset = len(items)
	}
	if offset == 0 && enumKids != nil {
		// The user opened this folder: warm its small files
		// in the background (contentcache.go). First page
		// only — later pages are the same folder.
		s.enqueueContentPrefetch(rc.domain, enumKids)
	}
	s.writeJSON(w, map[string]any{
		"items": items[offset:end], "nextPageToken": next, "cached": cached,
	})
	return nil
}

func (s *Server) handleItem(w http.ResponseWriter, r *http.Request, rc *requestCtx) *apiError {
	id := r.URL.Query().Get("id")
	if id == RootID(rc.domain.DomainID) {
		return s.handleRoot(w, rc)
	}
	it, err := s.deps.DB.FPItemByID(rc.domain.DomainID, id)
	if err != nil || it == nil {
		return errNotFound
	}
	s.writeJSON(w, itemDTO(it, ""))
	return nil
}

// translateRefPrefix rewrites ref's oldRef prefix to
// newRef (exact or segment-boundary prefix), returning ref
// unchanged when it does not sit under oldRef.
func translateRefPrefix(ref, oldRef, newRef string) string {
	if ref == oldRef {
		return newRef
	}
	if strings.HasPrefix(ref, oldRef+"/") {
		return newRef + ref[len(oldRef):]
	}
	return ref
}

// rewriteDescendantRefs moves known descendants' stored
// refs/parent refs from a renamed/moved folder's old ref
// prefix to its new one. Path-ref drives (Dropbox, and
// OneDrive despite IDBased=true) need this immediately: a
// materialised child edited in an app uploads by surrogate
// ID before any re-enumeration or delta round would heal
// it, and a stale path makes the save fail, conflict-copy
// into (resurrecting) the old folder, or delete report
// idempotent success against a file that still exists.
// ID-ref drives (Google Drive) never prefix-match — child
// refs are file IDs and parent refs the folder's unchanged
// ID — so this is a no-op there and needs no IDBased gate
// (the gate is what left OneDrive children stale,
// 2026-12-19 audit).
func (s *Server) rewriteDescendantRefs(domainID, excludeItemID, oldRef, newRef string) {
	if oldRef == "" || newRef == "" || oldRef == newRef {
		return
	}
	known, err := s.deps.DB.FPKnownItems(domainID)
	if err != nil {
		return
	}
	for _, child := range known {
		if child.ItemID == excludeItemID {
			continue
		}
		ref := translateRefPrefix(child.Ref, oldRef, newRef)
		parentRef := translateRefPrefix(child.ParentRef, oldRef, newRef)
		if ref == child.Ref && parentRef == child.ParentRef {
			continue
		}
		child.Ref, child.ParentRef = ref, parentRef
		_ = s.deps.DB.UpsertFPItem(child)
	}
}

// findKnownParent locates a change entry's parent folder
// in known scope. The entry's parent ref is a display
// path; on ID-ref drives (Google Drive) the parent row's
// ref is its file ID, so a ref lookup alone misses a
// folder Finder has enumerated and the moved item kept
// reporting its old parent (2026-12-19 audit). Fall back
// to matching the display path rebuilt from known rows'
// parent chains; ambiguous (same-name sibling folders)
// returns nil rather than guessing.
func (s *Server) findKnownParent(domainID, parentRef string) *cache.FPItem {
	if parent, _ := s.deps.DB.FPItemByRefAny(domainID, parentRef); parent != nil {
		return parent
	}
	known, err := s.deps.DB.FPKnownItems(domainID)
	if err != nil {
		return nil
	}
	byID := map[string]*cache.FPItem{}
	for _, it := range known {
		byID[it.ItemID] = it
	}
	displayPath := func(it *cache.FPItem) (string, bool) {
		var parts []string
		seen := map[string]bool{}
		for cur := it; cur != nil; {
			if seen[cur.ItemID] {
				return "", false
			}
			seen[cur.ItemID] = true
			parts = append([]string{cur.Name}, parts...)
			if cur.ParentID == "" || cur.ParentID == RootID(domainID) {
				return strings.Join(parts, "/"), true
			}
			cur = byID[cur.ParentID]
		}
		return "", false // parent outside known scope
	}
	var found *cache.FPItem
	for _, it := range known {
		if !it.IsDir {
			continue
		}
		if display, ok := displayPath(it); ok && display == parentRef {
			if found != nil {
				return nil // ambiguous same-name folders
			}
			found = it
		}
	}
	return found
}

func (s *Server) handleChanges(w http.ResponseWriter, r *http.Request, rc *requestCtx) *apiError {
	anchorStr := r.URL.Query().Get("anchor")
	tail, err := s.deps.DB.ChangeLogTail(rc.domain.MountID)
	if err != nil {
		return errInternal
	}
	if anchorStr == "" {
		// From now, no history replay (plan §5.3).
		_ = s.deps.DB.SetConsumerOffset(rc.domain.MountID, "fp:"+rc.domain.DomainID, tail)
		s.writeJSON(w, map[string]any{"items": []Item{}, "newAnchor": strconv.FormatInt(tail, 10)})
		return nil
	}
	anchor, err := strconv.ParseInt(anchorStr, 10, 64)
	if err != nil {
		return &apiError{"anchor_expired", 410, "正在重新同步目录", false, 0}
	}
	var entries []cache.ChangeEntry
	if s.deps.Feed != nil {
		entries, tail, err = s.deps.Feed.Changes(rc.domain.MountID, anchor, 500)
		if errors.Is(err, changefeed.ErrAnchorExpired) {
			return &apiError{"anchor_expired", 410, "正在重新同步目录", false, 0}
		}
		if err != nil {
			return errInternal
		}
	} else {
		entries, tail, err = s.deps.DB.ChangesAfter(rc.domain.MountID, anchor, 500)
		if err != nil {
			return errInternal
		}
	}
	// Only known-scope changes are pushed; the rest just
	// advance the anchor (lazy enumeration, plan §5.3).
	seen := map[string]Item{}
	var order []string
	// Folder renames applied in this batch (old ref prefix
	// -> new): a later delete entry still naming the old
	// path (Dropbox delete-old, or a child deleted inside a
	// remotely renamed folder) is translated through them
	// so it still finds the row the rewrite just moved.
	var rewrites [][2]string
	for _, e := range entries {
		it, err := s.deps.DB.FPItemByStableIDAny(rc.domain.DomainID, e.StableID)
		if err == nil && it == nil {
			it, _ = s.deps.DB.FPItemByRefAny(rc.domain.DomainID, e.Ref)
		}
		if it == nil && e.Kind == "delete" {
			for _, rw := range rewrites {
				translated := translateRefPrefix(e.Ref, rw[0], rw[1])
				if translated == e.Ref {
					continue
				}
				if it, _ = s.deps.DB.FPItemByRefAny(rc.domain.DomainID, translated); it != nil {
					break
				}
			}
		}
		if it == nil {
			continue // outside known scope
		}
		if e.Kind == "delete" {
			it.Deleted = true
			_ = s.deps.DB.UpsertFPItem(it)
			dto := itemDTO(it, "")
			dto.Deleted = true
			if _, ok := seen[it.ItemID]; !ok {
				order = append(order, it.ItemID)
			}
			seen[it.ItemID] = dto
			continue
		}
		// Replaced file: the ref now belongs to a different
		// stable ID (remote delete + recreate at the same
		// path). Mint a fresh surrogate instead of
		// resurrecting the old row with its stale base
		// version/hash (2026-12-19 audit).
		if e.StableID != "" && it.StableID != "" && it.StableID != e.StableID {
			if !it.Deleted {
				it.Deleted = true
				_ = s.deps.DB.UpsertFPItem(it)
				dto := itemDTO(it, "")
				dto.Deleted = true
				if _, ok := seen[it.ItemID]; !ok {
					order = append(order, it.ItemID)
				}
				seen[it.ItemID] = dto
			}
			it = &cache.FPItem{DomainID: rc.domain.DomainID, ItemID: newID(),
				ParentID: RootID(rc.domain.DomainID),
				StableID: e.StableID, IsDir: e.IsDir, KnownScope: "enumerated"}
		}
		if it.StableID == "" {
			it.StableID = e.StableID
		}
		// Upsert: refresh stored fields, keep base_* intact.
		oldRef, wasDir := it.Ref, it.IsDir || e.IsDir
		it.Name, it.Size, it.Hash, it.HashKind = e.Name, e.Size, e.Hash, e.HashKind
		it.Mime, it.Version, it.ModTime = e.Mime, e.Version, e.ModTime
		// pathUnknown entries carry a degraded ref (OneDrive:
		// the bare name) and no trustworthy parent: keep the
		// known ref/parent, only the content fields move.
		// Collapsing unknown to "" re-parented the item to
		// the Finder root and the next save uploaded there
		// (2026-12-25 audit).
		pathUnknown := e.ParentRef == cache.ParentRefUnknown
		if e.Ref != "" && !pathUnknown {
			it.Ref = e.Ref
		}
		// Remote move/rename: follow the parent too, or the
		// item keeps reporting its old folder to Finder
		// (path-based drives like Dropbox report a move as
		// delete-old + upsert-new with the same stable ID).
		if !pathUnknown && e.ParentRef != it.ParentRef {
			it.ParentRef = e.ParentRef
			if e.ParentRef == "" {
				it.ParentID = RootID(rc.domain.DomainID)
			} else if parent := s.findKnownParent(rc.domain.DomainID, e.ParentRef); parent != nil {
				it.ParentID = parent.ItemID
				if parent.Ref != "" {
					// Store the parent's own ref shape
					// (file ID on Google Drive, path
					// elsewhere), not the entry's
					// display path.
					it.ParentRef = parent.Ref
				}
			}
			// Parent folder not in known scope: keep the old
			// ParentID; enumeration of the new parent will
			// re-parent via ensureItem.
		}
		it.Deleted = false
		_ = s.deps.DB.UpsertFPItem(it)
		// Remote folder rename/move: Graph/Drive delta
		// reports the folder, not each descendant, so known
		// descendants' path refs must follow here or a
		// materialised child saves/downloads/deletes by the
		// stale path (OneDrive refs are display paths
		// despite IDBased=true; Drive ID refs never
		// prefix-match, so this is a no-op there —
		// 2026-12-19 audit).
		if wasDir && oldRef != "" && it.Ref != "" && oldRef != it.Ref {
			s.rewriteDescendantRefs(rc.domain.DomainID, it.ItemID, oldRef, it.Ref)
			rewrites = append(rewrites, [2]string{oldRef, it.Ref})
		}
		if _, ok := seen[it.ItemID]; !ok {
			order = append(order, it.ItemID)
		}
		seen[it.ItemID] = itemDTO(it, "")
	}
	items := make([]Item, 0, len(order))
	for _, id := range order {
		items = append(items, seen[id])
	}
	_ = s.deps.DB.SetConsumerOffset(rc.domain.MountID, "fp:"+rc.domain.DomainID, tail)
	resp := map[string]any{
		"items": items, "newAnchor": strconv.FormatInt(tail, 10),
	}
	if len(entries) == 500 {
		// Full page: more entries may follow. The extension
		// loops on nextPageToken with the new anchor until a
		// short page; without this the rest waited for the
		// next signal — and before the safe-anchor fix they
		// were skipped entirely (2026-12-25 audit).
		resp["nextPageToken"] = "more"
	}
	s.writeJSON(w, resp)
	return nil
}

// --- tasks (download / upload) ---

type taskDTO struct {
	TaskID      string `json:"taskId"`
	State       string `json:"state"`
	BytesDone   int64  `json:"bytesDone"`
	BytesTotal  int64  `json:"bytesTotal"`
	StagingPath string `json:"stagingPath,omitempty"`
	Skipped     bool   `json:"skipped"`
	Item        *Item  `json:"item,omitempty"`
}

func (s *Server) handleTask(w http.ResponseWriter, rc *requestCtx, taskID string) *apiError {
	t, err := s.deps.DB.FPStagingTaskByID(taskID)
	if err != nil || t == nil || t.DomainID != rc.domain.DomainID {
		return errNotFound
	}
	if t.State == "failed" {
		// Terminal: retryable=false even for internal /
		// rate_limited. The extension's generic request
		// retry re-polled the same dead task for 1+4+15s
		// before surfacing the failure, so every failed
		// download hung in Finder "下载中" an extra 20
		// seconds (2026-12-25 audit). A fresh fetch/save
		// creates a fresh task; that is the retry.
		return &apiError{t.ErrorCode, statusForCode(t.ErrorCode), t.ErrorMessage,
			false, 0}
	}
	dto := taskDTO{TaskID: t.TaskID, State: t.State, BytesDone: t.BytesDone,
		BytesTotal: t.BytesTotal, Skipped: t.Skipped}
	if t.State == "done" && t.Direction == "download" {
		// The .done file must still exist when the extension
		// polls: ack-delayed delete, the 24h sweep, or a
		// staging-root change can remove it under a done row.
		// Report a retryable failure (and log it) instead of
		// handing over a path that no longer exists.
		abs, ok := s.stagingAbs(t.StagingPath)
		if !ok {
			log.Printf("[fp-fetch] task=%s result=missing-done stage=path", shortTaskID(t.TaskID))
			return &apiError{"internal", 500, "下载暂存已失效，请重试", false, 0}
		}
		if _, err := os.Stat(abs); err != nil {
			log.Printf("[fp-fetch] task=%s result=missing-done stage=stat", shortTaskID(t.TaskID))
			return &apiError{"internal", 500, "下载暂存已失效，请重试", false, 0}
		}
	}
	if t.State == "done" {
		dto.StagingPath = t.StagingPath
		if t.ItemID != "" {
			if it, _ := s.deps.DB.FPItemByID(rc.domain.DomainID, t.ItemID); it != nil {
				item := itemDTO(it, "")
				dto.Item = &item
			}
		}
	}
	s.writeJSON(w, dto)
	return nil
}

func statusForCode(code string) int {
	switch code {
	case "not_found":
		return 404
	case "already_exists", "conflict":
		return 409
	case "auth_expired":
		return 401
	case "rate_limited":
		return 429
	case "quota_exceeded", "disk_full":
		return 507
	case "too_large":
		return 413
	case "read_only_native", "pro_expired":
		return 403
	case "invalid_name", "bad_request":
		return 400
	case "anchor_expired", "page_expired":
		return 410
	case "busy":
		return 503
	default:
		return 500
	}
}

func (s *Server) handleTaskAck(w http.ResponseWriter, rc *requestCtx, taskID string) *apiError {
	t, err := s.deps.DB.FPStagingTaskByID(taskID)
	if err != nil || t == nil || t.DomainID != rc.domain.DomainID {
		return errNotFound
	}
	if t.StagingPath != "" {
		if abs, ok := s.stagingAbs(t.StagingPath); ok {
			// Delayed delete: the extension acks after handing
			// the .done URL to the system, but the system may
			// still be copying it; deleting immediately can
			// lose the materialisation (plan §4.2, M1 to
			// verify). The 24h terminal sweep is the backstop
			// if the daemon restarts inside the window.
			time.AfterFunc(10*time.Minute, func() { _ = os.Remove(abs) })
		}
	}
	s.writeJSON(w, map[string]any{"ok": true})
	return nil
}

// stagingAbs validates a staging-relative path stays inside
// the domain's staging directory and is not a symlink
// (plan §4.4). The daemon never trusts extension paths:
// callers pass registry paths or task-derived names.
func (s *Server) stagingAbs(rel string) (string, bool) {
	clean := filepath.Clean("/" + rel)
	abs := filepath.Join(s.deps.StagingRoot, clean)
	root := filepath.Join(s.deps.StagingRoot, "staging")
	if abs != root && !strings.HasPrefix(abs, root+string(filepath.Separator)) {
		return "", false
	}
	if fi, err := os.Lstat(abs); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	return abs, true
}

func freeDiskSpace(path string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

func (s *Server) failTask(t *cache.FPStagingTask, e *apiError) {
	t.State = "failed"
	t.ErrorCode, t.ErrorMessage = e.code, e.message
	_ = s.deps.DB.UpdateFPStagingTask(t)
}

// Materialisation stall guards (2026-12-24 user report: a
// 1 KB Drive file sat in Finder "downloading" forever with
// nothing in desktop.log). The download goroutine ran on
// context.Background() and the Drive download client has
// no total timeout by design (large files), so any stall
// — proxy half-open, server stops sending — wedged the
// task in "running" permanently, and the dedupe in
// handleDownload then handed every retry the same dead
// task. Three defences: log every fetch outcome, cancel
// a transfer with no byte progress for fpFetchStallAfter,
// and reclaim a "running" row whose goroutine is gone and
// whose row has not been touched for fpFetchStaleAfter.
var (
	fpFetchStallAfter = 120 * time.Second
	fpFetchStaleAfter = 2 * time.Minute
	// Upload progress granularity is coarser (some drivers
	// report per chunk, a few only at completion), so the
	// upload stall window is wider.
	fpUploadStallAfter = 10 * time.Minute
)

// stallWatch cancels ctx when touch() has not been called
// for the stall window. Progress callbacks touch it; the
// pre-first-byte phase (stat / open) counts from start.
type stallWatch struct {
	last    atomic.Int64 // unix nano of last progress
	stalled atomic.Bool
	done    chan struct{}
}

func watchStall(ctx context.Context, after time.Duration) (context.Context, *stallWatch, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	w := &stallWatch{done: make(chan struct{})}
	w.touch()
	go func() {
		tick := after / 10
		if tick < 10*time.Millisecond {
			tick = 10 * time.Millisecond
		}
		if tick > 10*time.Second {
			tick = 10 * time.Second
		}
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-w.done:
				return
			case <-ctx.Done():
				return
			case now := <-t.C:
				if now.Sub(time.Unix(0, w.last.Load())) >= after {
					w.stalled.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	stop := func() {
		close(w.done)
		cancel()
	}
	return ctx, w, stop
}

func (w *stallWatch) touch() { w.last.Store(time.Now().UnixNano()) }

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request, rc *requestCtx) *apiError {
	var body struct {
		ID string `json:"id"`
	}
	if aerr := decodeBody(r, &body); aerr != nil {
		return aerr
	}
	it, err := s.deps.DB.FPItemByID(rc.domain.DomainID, body.ID)
	if err != nil || it == nil || it.Deleted {
		log.Printf("[fp-fetch] mount=%q kind=%s result=reject code=not_found",
			rc.mount.DisplayName, rc.mount.Provider)
		return errNotFound
	}
	if it.IsDir {
		return errBadReq
	}
	idem := r.Header.Get("Idempotency-Key")
	if prev, _ := s.deps.DB.FPStagingTaskByIdempotencyKey(rc.domain.DomainID, idem); prev != nil {
		s.writeJSON(w, taskDTO{TaskID: prev.TaskID, State: prev.State,
			BytesDone: prev.BytesDone, BytesTotal: prev.BytesTotal})
		return nil
	}
	if running, _ := s.deps.DB.FPRunningDownload(rc.domain.DomainID, it.ItemID); running != nil {
		// Join the in-flight task only while it is plausibly
		// alive: its goroutine runs in this process, or its
		// row was touched recently (progress writes). A row
		// left "running" by a dead process that the startup
		// sweep missed must not capture every retry forever.
		_, alive := s.tasks.Load(running.TaskID)
		if alive || time.Since(running.UpdatedAt) < fpFetchStaleAfter {
			log.Printf("[fp-fetch] mount=%q kind=%s size=%d task=%s result=dedupe bytes=%d",
				rc.mount.DisplayName, rc.mount.Provider, it.Size,
				shortTaskID(running.TaskID), running.BytesDone)
			s.writeJSON(w, taskDTO{TaskID: running.TaskID, State: "running",
				BytesDone: running.BytesDone, BytesTotal: running.BytesTotal})
			return nil
		}
		log.Printf("[fp-fetch] mount=%q kind=%s size=%d task=%s result=reclaimed stale=%s",
			rc.mount.DisplayName, rc.mount.Provider, it.Size,
			shortTaskID(running.TaskID),
			time.Since(running.UpdatedAt).Round(time.Second))
		s.failTask(running, &apiError{"internal", 500, "操作中断，请重试", true, 0})
	}
	// Content-cache hit: a provably-current local copy
	// exists (prefetched or materialised earlier), so no
	// provider call and no download slot — copy it into
	// staging as the task's .done. The copy runs in the
	// task goroutine so a large cached file does not block
	// the HTTP reply; small files are done by first poll.
	if src, meta, ok := s.contentCacheLookupOpen(rc.domain, it); ok {
		task := &cache.FPStagingTask{
			TaskID: newID(), DomainID: rc.domain.DomainID, ItemID: it.ItemID,
			Direction: "download", BytesTotal: meta.Bytes, IdempotencyKey: idem,
		}
		task.StagingPath = filepath.Join("staging", rc.domain.DomainID, task.TaskID+".done")
		if err := s.deps.DB.InsertFPStagingTask(task); err != nil {
			_ = src.Close()
			return errInternal
		}
		ctx, cancel := context.WithCancel(context.Background())
		s.tasks.Store(task.TaskID, cancel)
		log.Printf("[fp-fetch] mount=%q kind=%s size=%d task=%s result=cache-hit bytes=%d",
			rc.mount.DisplayName, rc.mount.Provider, it.Size,
			shortTaskID(task.TaskID), meta.Bytes)
		go s.runCacheHitDownload(ctx, rc, it, task, src, meta)
		s.writeJSON(w, taskDTO{TaskID: task.TaskID, State: "running", BytesTotal: meta.Bytes})
		return nil
	}
	// Disk precheck (plan §4.3).
	if it.Size > 0 {
		if free := freeDiskSpace(s.deps.StagingRoot); free >= 0 &&
			free < it.Size+256<<20 {
			return &apiError{"disk_full", 507, "本地磁盘空间不足，无法下载这个文件", false, 0}
		}
	}
	release := s.acquireTaskSlot(rc.domain.DomainID, "download")
	if release == nil {
		log.Printf("[fp-fetch] mount=%q kind=%s size=%d result=busy",
			rc.mount.DisplayName, rc.mount.Provider, it.Size)
		return errBusy
	}
	task := &cache.FPStagingTask{
		TaskID: newID(), DomainID: rc.domain.DomainID, ItemID: it.ItemID,
		Direction: "download", BytesTotal: it.Size, IdempotencyKey: idem,
	}
	task.StagingPath = filepath.Join("staging", rc.domain.DomainID, task.TaskID+".done")
	if err := s.deps.DB.InsertFPStagingTask(task); err != nil {
		release()
		return errInternal
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.tasks.Store(task.TaskID, cancel)
	log.Printf("[fp-fetch] mount=%q kind=%s size=%d task=%s result=start",
		rc.mount.DisplayName, rc.mount.Provider, it.Size, shortTaskID(task.TaskID))
	s.userDownloads.Add(1)
	go func() {
		defer release()
		defer s.userDownloads.Add(-1)
		s.runDownload(ctx, rc, it, task)
	}()
	s.writeJSON(w, taskDTO{TaskID: task.TaskID, State: "running", BytesTotal: it.Size})
	return nil
}

// runCacheHitDownload copies a cached file into staging
// as the download task's .done and stamps the item row
// exactly like a network materialisation (base version =
// the cached fingerprint, which lookup just proved equals
// the current cloud version). src was opened under the
// entry lock at lookup time, so the bytes copied are the
// bytes the fingerprint describes even if a store / drop
// lands during the copy. If the row moved to another
// version in the meantime, the copy is refused (retry
// re-downloads the new version) rather than materialising
// a version the row no longer names.
func (s *Server) runCacheHitDownload(ctx context.Context, rc *requestCtx, it *cache.FPItem, task *cache.FPStagingTask, src *os.File, meta *contentMeta) {
	defer s.tasks.Delete(task.TaskID)
	defer func() { _ = src.Close() }()
	stillCurrent := func() (*cache.FPItem, bool) {
		fresh, err := s.deps.DB.FPItemByID(rc.domain.DomainID, it.ItemID)
		if err != nil || fresh == nil || fresh.Deleted {
			return nil, false
		}
		return fresh, meta.fingerprintMatches(fresh) &&
			!s.vaultExcluded(rc.domain, fresh)
	}
	if _, ok := stillCurrent(); !ok {
		s.dropContentCacheEntry(rc.domain.DomainID, it.ItemID)
		s.failTask(task, &apiError{"internal", 500, "本地缓存已失效，请重试", true, 0})
		return
	}
	dir := filepath.Join(s.deps.StagingRoot, "staging", rc.domain.DomainID)
	_ = os.MkdirAll(dir, 0o700)
	partPath := filepath.Join(dir, task.TaskID+".part")
	donePath := filepath.Join(dir, task.TaskID+".done")
	dst, err := os.OpenFile(partPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		s.failTask(task, errInternal)
		return
	}
	_, copyErr := io.Copy(dst, src)
	_ = dst.Close()
	if copyErr != nil || ctx.Err() != nil {
		_ = os.Remove(partPath)
		s.failTask(task, &apiError{"internal", 500, "本地缓存读取失败，请重试", true, 0})
		return
	}
	fresh, ok := stillCurrent()
	if !ok {
		_ = os.Remove(partPath)
		s.dropContentCacheEntry(rc.domain.DomainID, it.ItemID)
		s.failTask(task, &apiError{"internal", 500, "本地缓存已失效，请重试", true, 0})
		return
	}
	if err := os.Rename(partPath, donePath); err != nil {
		_ = os.Remove(partPath)
		s.failTask(task, errInternal)
		return
	}
	// LRU touch: this entry was just used.
	now := time.Now()
	_ = os.Chtimes(src.Name(), now, now)
	fresh.BaseVersion = meta.Version
	fresh.BaseHash = meta.Hash
	fresh.KnownScope = "materialized"
	_ = s.deps.DB.UpsertFPItem(fresh)
	task.BytesDone, task.BytesTotal = meta.Bytes, meta.Bytes
	task.State = "done"
	_ = s.deps.DB.UpdateFPStagingTask(task)
}

// shortTaskID keeps fetch logs correlatable without
// printing whole task IDs.
func shortTaskID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func (s *Server) runDownload(ctx context.Context, rc *requestCtx, it *cache.FPItem, task *cache.FPStagingTask) {
	defer s.tasks.Delete(task.TaskID)
	started := time.Now()
	// Invalidation generation + row fingerprint at start:
	// a change landing mid-download must not be overwritten
	// by this materialisation or resurrected into the
	// content cache (contentcache.go).
	gen := s.contentGeneration(rc.domain.DomainID, it.ItemID)
	enumerated := *it
	ctx, watch, stop := watchStall(ctx, fpFetchStallAfter)
	defer stop()
	dir := filepath.Join(s.deps.StagingRoot, "staging", rc.domain.DomainID)
	_ = os.MkdirAll(dir, 0o700)
	partPath := filepath.Join(dir, task.TaskID+".part")
	donePath := filepath.Join(dir, task.TaskID+".done")
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("[fp-fetch] mount=%q kind=%s size=%d task=%s result=failed code=internal stage=staging dur=%s",
			rc.mount.DisplayName, rc.mount.Provider, it.Size,
			shortTaskID(task.TaskID), time.Since(started).Round(time.Millisecond))
		s.failTask(task, errInternal)
		return
	}
	// Progress rows are throttled: the extension polls at
	// most every 50ms→2s and Finder progress does not need
	// a DB write per 256KiB chunk. The final state write
	// below is unconditional.
	var lastProgressWrite time.Time
	node, timing, err := s.ops.Download(ctx, rc.domain.MountID, it.Ref, f,
		func(done, total int64) {
			watch.touch()
			task.BytesDone = done
			if total > 0 {
				task.BytesTotal = total
			}
			if time.Since(lastProgressWrite) >= 250*time.Millisecond {
				lastProgressWrite = time.Now()
				_ = s.deps.DB.UpdateFPStagingTask(task)
			}
		})
	_ = f.Close()
	if err != nil {
		_ = os.Remove(partPath)
		aerr := mapProviderError(err, rc.mount.DisplayName)
		if watch.stalled.Load() {
			aerr = &apiError{"internal", 500,
				"下载长时间无进展，已中断，请重试", true, 0}
		}
		log.Printf("[fp-fetch] mount=%q kind=%s size=%d task=%s result=failed code=%s stalled=%v bytes=%d stat=%s open=%s firstByte=%s dur=%s",
			rc.mount.DisplayName, rc.mount.Provider, it.Size,
			shortTaskID(task.TaskID), aerr.code, watch.stalled.Load(),
			task.BytesDone, timing.Stat.Round(time.Millisecond),
			timing.Open.Round(time.Millisecond), timing.FirstByte.Round(time.Millisecond),
			time.Since(started).Round(time.Millisecond))
		s.failTask(task, aerr)
		return
	}
	// Empty-body guard: a provider returning 200 with no
	// bytes for a non-empty file must fail the task, never
	// hand the system a 0-byte .done (Sublime would open an
	// empty file while Finder keeps the downloading badge).
	// The comparison is against node.Size — the fresh Stat
	// fileops.Download just did — not the enumerated
	// it.Size: a file legitimately emptied remotely since
	// enumeration downloads as 0 bytes and must succeed,
	// or every retry fails the same way until the change
	// feed happens to refresh the row (2026-12-24 audit).
	// Size mismatch above zero is allowed: native-document
	// export legitimately differs from the enumerated size,
	// and a size-unknown (0) file with content passes.
	if node.Size > 0 {
		if st, serr := os.Stat(partPath); serr == nil && st.Size() == 0 {
			_ = os.Remove(partPath)
			log.Printf("[fp-fetch] mount=%q kind=%s size=%d task=%s result=failed code=internal stage=empty-body dur=%s",
				rc.mount.DisplayName, rc.mount.Provider, node.Size,
				shortTaskID(task.TaskID), time.Since(started).Round(time.Millisecond))
			s.failTask(task, &apiError{"internal", 500, "下载到的文件为空，请重试", true, 0})
			return
		}
	}
	if err := os.Rename(partPath, donePath); err != nil {
		log.Printf("[fp-fetch] mount=%q kind=%s size=%d task=%s result=failed code=internal stage=rename dur=%s",
			rc.mount.DisplayName, rc.mount.Provider, it.Size,
			shortTaskID(task.TaskID), time.Since(started).Round(time.Millisecond))
		s.failTask(task, errInternal)
		return
	}
	// Materialisation point: base_version/base_hash update
	// here (plan §3.2), known_scope becomes materialized.
	// fileops.Download proved the bytes are node's
	// version, so the base is node's fingerprint. But if
	// the row moved to a newer version while downloading
	// (change feed), its current-version fields stay —
	// regressing them to node would make these older bytes
	// look current and serve them from cache next open.
	row := it
	if fresh, ferr := s.deps.DB.FPItemByID(rc.domain.DomainID, it.ItemID); ferr == nil && fresh != nil {
		row = fresh
	}
	rowMoved := itemFingerprintMoved(&enumerated, row) &&
		fingerprintConflicts(row, node)
	row.BaseVersion = node.Version
	row.BaseHash = node.Hash
	if !rowMoved {
		row.Version = node.Version
		row.Hash, row.HashKind = node.Hash, node.HashKind
		if node.Size >= 0 {
			row.Size = node.Size
		}
		if !node.ModTime.IsZero() {
			row.ModTime = node.ModTime.UTC().Format(time.RFC3339)
		}
	}
	row.KnownScope = "materialized"
	_ = s.deps.DB.UpsertFPItem(row)
	it = row
	if st, err := os.Stat(donePath); err == nil {
		task.BytesDone, task.BytesTotal = st.Size(), st.Size()
	}
	task.State = "done"
	_ = s.deps.DB.UpdateFPStagingTask(task)
	// Keep the materialised copy in the content cache so
	// the next open is a hit. Small copies store inline;
	// large ones copy in the background (the .done file
	// lives at least until the ack-delayed delete).
	if task.BytesDone <= contentStoreSyncMaxBytes {
		s.storeContentCopyGen(rc.domain, it, node, donePath, gen, true)
	} else {
		go s.storeContentCopyGen(rc.domain, it, node, donePath, gen, true)
	}
	// Segment timing (stat/open/firstByte): small files are
	// all latency — this line says whether the wait was the
	// metadata round-trip, the download-address/connect
	// phase, or the body. System materialisation after
	// done is outside our clock.
	log.Printf("[fp-fetch] mount=%q kind=%s size=%d task=%s result=done bytes=%d stat=%s open=%s firstByte=%s dur=%s",
		rc.mount.DisplayName, rc.mount.Provider, it.Size,
		shortTaskID(task.TaskID), task.BytesDone,
		timing.Stat.Round(time.Millisecond), timing.Open.Round(time.Millisecond),
		timing.FirstByte.Round(time.Millisecond),
		time.Since(started).Round(time.Millisecond))
}

type uploadBody struct {
	ID             string `json:"id"`
	ParentID       string `json:"parentId"`
	Name           string `json:"name"`
	StagingRelPath string `json:"stagingRelPath"`
	Size           int64  `json:"size"`
	Mtime          string `json:"mtime"`
	BaseVersion    string `json:"baseVersion"`
	LinkMode       string `json:"linkMode"`
}

// proWriteGate refuses writes on a mount outside the
// writable set (free tier beyond the first 3 enabled
// mounts; Pro is unlimited). Reads are never gated. The
// wire code stays pro_expired — the Swift extension maps
// it — while the message states the count-gate wording.
func (s *Server) proWriteGate(rc *requestCtx) *apiError {
	if s.deps.MountWritable != nil && !s.deps.MountWritable(rc.domain.MountID) {
		return &apiError{"pro_expired", 403,
			"这个网盘当前只读：免费版前 3 个已开启的挂载可读写，升级 Pro 后不限挂载、全部可写（设置 → Pro）；文件仍可查看和下载", false, 0}
	}
	return nil
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request, rc *requestCtx) *apiError {
	if aerr := s.proWriteGate(rc); aerr != nil {
		return aerr
	}
	var body uploadBody
	if aerr := decodeBody(r, &body); aerr != nil {
		return aerr
	}
	abs, ok := s.stagingAbs(body.StagingRelPath)
	if !ok {
		return errBadReq
	}
	if _, err := os.Stat(abs); err != nil {
		return errBadReq
	}
	idem := r.Header.Get("Idempotency-Key")
	if prev, _ := s.deps.DB.FPStagingTaskByIdempotencyKey(rc.domain.DomainID, idem); prev != nil {
		s.writeJSON(w, taskDTO{TaskID: prev.TaskID, State: prev.State,
			BytesDone: prev.BytesDone, BytesTotal: prev.BytesTotal, Skipped: prev.Skipped})
		return nil
	}

	var it *cache.FPItem
	var ref, parentID, parentRef, name string
	// tombstoned: the cloud copy was deleted and the row is
	// already a tombstone, but a materialised local edit is
	// being saved. Refusing with not_found stranded that
	// edit in the editor (the system retries the same save
	// forever); the established rule is to preserve it as a
	// conflict copy (fileops ForceConflictCopy). A deleted
	// folder has nothing to preserve.
	tombstoned := false
	if body.ID != "" {
		var err error
		it, err = s.deps.DB.FPItemByID(rc.domain.DomainID, body.ID)
		if err != nil || it == nil || (it.Deleted && it.IsDir) {
			return errNotFound
		}
		tombstoned = it.Deleted
		if isNativeMime(it.Mime) {
			return &apiError{"read_only_native", 403,
				"这是 Google 原生文档，只能查看；如需编辑请在浏览器中打开", false, 0}
		}
		// Upload refs are parent+name, never the bare stored
		// ref: Google Drive items store the file ID as ref,
		// and the driver reads a bare ID as a root file named
		// <ID>, silently creating a stray file instead of
		// overwriting (real-account test 2026-12-17). The
		// ID-rooted "<parentID>/name" shape resolves in both
		// Drive and OneDrive drivers.
		ref, parentID, parentRef, name = joinRef(it.ParentRef, it.Name), it.ParentID, it.ParentRef, it.Name
	} else {
		// New file under a parent.
		if err := fileops.ValidateName(rc.mount.Caps, body.Name); err != nil {
			return mapProviderError(err, rc.mount.DisplayName)
		}
		resolvedRef, _, aerr := s.resolveParent(rc, body.ParentID)
		if aerr != nil {
			return aerr
		}
		parentRef = resolvedRef
		if err := fileops.ValidatePathLen(rc.mount.Caps, joinRef(parentRef, body.Name)); err != nil {
			return mapProviderError(err, rc.mount.DisplayName)
		}
		// Same-name create is rejected on every drive in FP
		// (user decision for Google Drive, plan §8.2; Finder
		// semantics elsewhere already forbid it).
		if aerr := s.checkSameName(r.Context(), rc, parentRef, body.Name, "", ""); aerr != nil {
			return aerr
		}
		ref = joinRef(parentRef, body.Name)
		parentID, name = body.ParentID, body.Name
	}
	if rc.mount.Caps.MaxFileSize > 0 && body.Size > rc.mount.Caps.MaxFileSize {
		return &apiError{"too_large", 413, "文件超过该网盘的单文件上限", false, 0}
	}

	release := s.acquireTaskSlot(rc.domain.DomainID, "upload")
	if release == nil {
		log.Printf("[fp-upload] mount=%q kind=%s size=%d result=busy",
			rc.mount.DisplayName, rc.mount.Provider, body.Size)
		return errBusy
	}
	task := &cache.FPStagingTask{
		TaskID: newID(), DomainID: rc.domain.DomainID, Direction: "upload",
		StagingPath: body.StagingRelPath, BytesTotal: body.Size,
		IdempotencyKey: idem,
	}
	if it != nil {
		task.ItemID = it.ItemID
	}
	if err := s.deps.DB.InsertFPStagingTask(task); err != nil {
		release()
		return errInternal
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.tasks.Store(task.TaskID, cancel)
	log.Printf("[fp-upload] mount=%q kind=%s size=%d task=%s result=start",
		rc.mount.DisplayName, rc.mount.Provider, body.Size, shortTaskID(task.TaskID))
	go func() {
		defer release()
		s.runUpload(ctx, rc, it, ref, parentID, parentRef, name, abs, body, task, tombstoned)
	}()
	s.writeJSON(w, taskDTO{TaskID: task.TaskID, State: "running", BytesTotal: body.Size})
	return nil
}

// uploadLockKey keys serialisation by surrogate item ID
// when there is one: a rename or conflict copy between two
// queued saves changes the ref, and ref-keyed locks would
// let those saves run concurrently against the same file.
// Brand-new files have no item yet and key by target ref.
func uploadLockKey(domainID string, it *cache.FPItem, ref string) string {
	if it != nil && it.ItemID != "" {
		return domainID + "\x00item\x00" + it.ItemID
	}
	return domainID + "\x00ref\x00" + ref
}

// lockUpload serialises uploads/renames of one item (see
// uploadLocks). The returned release deletes the entry
// when the last holder/waiter is done.
func (s *Server) lockUpload(key string) func() {
	s.uploadMu.Lock()
	if s.uploadLocks == nil {
		s.uploadLocks = map[string]*uploadLockEntry{}
	}
	e := s.uploadLocks[key]
	if e == nil {
		e = &uploadLockEntry{}
		s.uploadLocks[key] = e
	}
	e.refs++
	s.uploadMu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		s.uploadMu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(s.uploadLocks, key)
		}
		s.uploadMu.Unlock()
	}
}

// effectiveBaseVersion picks the conditional-write base for
// an upload. The extension echoes the item's contentVersion
// back as baseVersion, but contentVersion falls back to the
// content hash (or size-mtime) when the provider gave no
// version — feeding that back as an ETag would make every
// save look like a remote change and conflict-copy. When
// the echoed value is recognisably not a version, keep the
// stored materialisation base instead.
func effectiveBaseVersion(it *cache.FPItem, echoed string) string {
	if it != nil && it.BaseVersion != "" {
		// The stored base is authoritative: remote changes
		// never move it (handleChanges keeps base_* intact),
		// while our own previous save does — so a queued
		// second save echoing the pre-save version must not
		// override it and conflict against itself.
		return it.BaseVersion
	}
	if it != nil && (echoed == it.BaseHash || echoed == it.Hash ||
		echoed == fmt.Sprintf("%d-%s", it.Size, it.ModTime)) {
		return ""
	}
	return echoed
}

func (s *Server) runUpload(ctx context.Context, rc *requestCtx, it *cache.FPItem,
	ref, parentID, parentRef, name, abs string, body uploadBody, task *cache.FPStagingTask,
	tombstoned bool) {
	defer s.tasks.Delete(task.TaskID)
	defer func() { _ = os.Remove(abs) }()
	unlock := s.lockUpload(uploadLockKey(rc.domain.DomainID, it, ref))
	defer unlock()
	// Re-read the item row after queueing: a save that ran
	// ahead of this one updated base_version/base_hash, and
	// this save must compare against that, not the stale
	// row captured in handleUpload. A rename or conflict
	// copy ahead in the queue also changed name/parent, so
	// the target ref is recomputed from the fresh row —
	// uploading to the captured old ref would recreate the
	// old name on path drives.
	if it != nil {
		if fresh, err := s.deps.DB.FPItemByID(rc.domain.DomainID, it.ItemID); err == nil && fresh != nil {
			it = fresh
			ref, parentID, parentRef, name = joinRef(it.ParentRef, it.Name), it.ParentID, it.ParentRef, it.Name
			// Deleted (cloud or Finder) while this save was
			// queued behind another: same preservation rule
			// as a tombstone seen at the door.
			if fresh.Deleted {
				tombstoned = true
			}
		}
	}
	started := time.Now()
	ctx, watch, stop := watchStall(ctx, fpUploadStallAfter)
	defer stop()
	opts := fileops.UploadOpts{
		Progress: func(done, total int64) {
			watch.touch()
			task.BytesDone = done
			_ = s.deps.DB.UpdateFPStagingTask(task)
		},
	}
	if it != nil {
		opts.BaseVersion = effectiveBaseVersion(it, body.BaseVersion)
		opts.BaseHash = it.BaseHash
		opts.HashKind = it.HashKind
	}
	opts.ForceConflictCopy = tombstoned
	if body.Mtime != "" {
		if t, err := time.Parse(time.RFC3339, body.Mtime); err == nil {
			opts.PreserveModTime = t
		}
	}
	var gen uint64
	genCheck := it != nil
	if it != nil {
		gen = s.contentGeneration(rc.domain.DomainID, it.ItemID)
	}
	res, err := s.ops.UploadFile(ctx, rc.domain.MountID, ref, abs, body.Size, opts)
	if err != nil {
		aerr := mapProviderError(err, rc.mount.DisplayName)
		if watch.stalled.Load() {
			aerr = &apiError{"internal", 500,
				"上传长时间无进展，已中断，请重试", true, 0}
		}
		log.Printf("[fp-upload] mount=%q kind=%s size=%d task=%s result=failed code=%s stalled=%v bytes=%d dur=%s",
			rc.mount.DisplayName, rc.mount.Provider, body.Size,
			shortTaskID(task.TaskID), aerr.code, watch.stalled.Load(),
			task.BytesDone, time.Since(started).Round(time.Millisecond))
		s.failTask(task, aerr)
		return
	}
	node := res.Node
	if node.Name == "" {
		node.Name = name
	}
	// parentRef is the one the upload actually targeted,
	// captured in handleUpload — never re-derived from
	// parentID here: after a remote move into a folder
	// Finder has not enumerated, ParentID still points at
	// the old folder while ParentRef already names the new
	// one, and re-resolving would write the old parent ref
	// back, sending the next save to the old path (a
	// conflict copy resurrecting it on path-based drives).
	if res.ConflictCopy && it != nil {
		// Keep the surrogate ID the system already knows:
		// modifyItem's completion item must be the same item,
		// now carrying the conflict copy's name/ref/version
		// so Finder renames the local file to the copy and
		// the editor keeps editing the preserved version.
		// Returning a freshly minted ID for the copy (the
		// old ensureItem path) risks the system rejecting
		// the modify and retrying into more copies. The
		// remote original reappears as its own item on the
		// next enumeration/change round. Any pre-existing
		// row for the copy (retry) is tombstoned so two
		// rows never share the copy's stable ID.
		if dup, _ := s.deps.DB.FPItemByStableIDAny(rc.domain.DomainID, node.StableID); dup != nil && dup.ItemID != it.ItemID {
			dup.Deleted = true
			_ = s.deps.DB.UpsertFPItem(dup)
		}
		it.Name, it.Ref, it.StableID = node.Name, node.Ref, node.StableID
		it.Size, it.Hash, it.HashKind = node.Size, node.Hash, node.HashKind
		it.Version = node.Version
		it.BaseVersion, it.BaseHash = node.Version, node.Hash
		it.KnownScope = "materialized"
		it.Deleted = false
		if !node.ModTime.IsZero() {
			it.ModTime = node.ModTime.UTC().Format(time.RFC3339)
		}
		_ = s.deps.DB.UpsertFPItem(it)
		task.ItemID = it.ItemID
	} else if res.Skipped && tombstoned {
		// Unchanged content against a tombstone: the delete
		// stands. ensureItem would resurrect the row (and
		// Finder would show the deleted file again).
		task.ItemID = it.ItemID
	} else if res.Skipped && res.RemoteChanged && it != nil {
		// Hash-skip against a cloud version that moved on:
		// the local bytes are the OLD version and nothing
		// was uploaded. The row's current-version fields
		// follow the cloud, but the base stays where the
		// local copy belongs — advancing it to node (the
		// old ensureItem path) would let the next save
		// overwrite the newer cloud version with these old
		// bytes, and storing them under node's fingerprint
		// would serve them as current from the cache.
		it.Size, it.Hash, it.HashKind = node.Size, node.Hash, node.HashKind
		it.Version = node.Version
		if !node.ModTime.IsZero() {
			it.ModTime = node.ModTime.UTC().Format(time.RFC3339)
		}
		it.Deleted = false
		_ = s.deps.DB.UpsertFPItem(it)
		task.ItemID = it.ItemID
		s.dropContentCacheEntry(rc.domain.DomainID, it.ItemID)
	} else if stored, err := s.ensureItem(rc.domain, node, parentID, parentRef); err == nil {
		stored.BaseVersion = node.Version
		stored.BaseHash = node.Hash
		stored.KnownScope = "materialized"
		_ = s.deps.DB.UpsertFPItem(stored)
		task.ItemID = stored.ItemID
	}
	// The just-saved bytes are the current cloud version:
	// keep them in the content cache so re-opening the file
	// does not re-download what the user just wrote. Copy,
	// never link — upload staging may share an inode with
	// the user's editable materialised copy. Large saves
	// skip the synchronous copy rather than delay the
	// completion Finder waits on.
	// A hash-skip whose remote moved on stores nothing:
	// the staged bytes are the old version, node is the
	// new one (see above). Every other path's bytes are
	// node's version — uploaded just now, or hash-proven
	// identical to it.
	if task.ItemID != "" && body.Size <= contentStoreSyncMaxBytes &&
		!res.RemoteChanged && (!res.Skipped || !tombstoned) {
		if stored, err := s.deps.DB.FPItemByID(rc.domain.DomainID, task.ItemID); err == nil && stored != nil {
			s.storeContentCopyGen(rc.domain, stored, node, abs, gen, genCheck && stored.ItemID == it.ItemID)
		}
	}
	task.State = "done"
	task.Skipped = res.Skipped
	task.BytesDone = body.Size
	_ = s.deps.DB.UpdateFPStagingTask(task)
	log.Printf("[fp-upload] mount=%q kind=%s size=%d task=%s result=done skipped=%v conflict=%v dur=%s",
		rc.mount.DisplayName, rc.mount.Provider, body.Size,
		shortTaskID(task.TaskID), res.Skipped, res.ConflictCopy,
		time.Since(started).Round(time.Millisecond))
	if s.deps.Feed != nil && !res.Skipped {
		_, _ = s.deps.Feed.RecordLocal(rc.domain.MountID,
			changefeed.EntryFromNode(node, "fp"))
	}
	if s.deps.SignalEnumerator != nil {
		s.deps.SignalEnumerator(rc.domain.DomainID)
	}
}

// checkSameName lists the parent and rejects an existing
// same-name sibling (case-insensitive). The item being
// renamed is exempted by stable ID, falling back to its
// ref (path identity) when the stored row has no stable ID
// — otherwise a case-only rename reports the item as its
// own same-name sibling.
func (s *Server) checkSameName(ctx context.Context, rc *requestCtx, parentRef, name, excludeStableID, excludeRef string) *apiError {
	nodes, err := s.ops.List(ctx, rc.domain.MountID, parentRef)
	if err != nil {
		return mapProviderError(err, rc.mount.DisplayName)
	}
	for _, n := range nodes {
		self := (excludeStableID != "" && n.StableID == excludeStableID) ||
			(excludeRef != "" && n.Ref == excludeRef)
		if strings.EqualFold(n.Name, name) && !self {
			if rc.mount.Provider == domain.ProviderDrive {
				return errAlreadyExists("已有同名文件，Google Drive 挂载里不能新建同名文件，请换个名字")
			}
			return errAlreadyExists("")
		}
	}
	return nil
}

func joinRef(parentRef, name string) string {
	if parentRef == "" {
		return name
	}
	return strings.Trim(parentRef, "/") + "/" + name
}

func (s *Server) handleMkdir(ctx context.Context, w http.ResponseWriter, r *http.Request, rc *requestCtx) *apiError {
	if aerr := s.proWriteGate(rc); aerr != nil {
		return aerr
	}
	var body struct {
		ParentID string `json:"parentId"`
		Name     string `json:"name"`
	}
	if aerr := decodeBody(r, &body); aerr != nil {
		return aerr
	}
	if err := fileops.ValidateName(rc.mount.Caps, body.Name); err != nil {
		return mapProviderError(err, rc.mount.DisplayName)
	}
	parentRef, _, aerr := s.resolveParent(rc, body.ParentID)
	if aerr != nil {
		return aerr
	}
	if err := fileops.ValidatePathLen(rc.mount.Caps, joinRef(parentRef, body.Name)); err != nil {
		return mapProviderError(err, rc.mount.DisplayName)
	}
	// Result-idempotent: existing same-name folder returns
	// the existing item; same-name file conflicts (plan §2.5).
	nodes, err := s.ops.List(ctx, rc.domain.MountID, parentRef)
	if err != nil {
		return mapProviderError(err, rc.mount.DisplayName)
	}
	for _, n := range nodes {
		if strings.EqualFold(n.Name, body.Name) {
			if !n.IsDir {
				return errAlreadyExists("")
			}
			it, err := s.ensureItem(rc.domain, n, body.ParentID, parentRef)
			if err != nil {
				return errInternal
			}
			s.writeJSON(w, itemDTO(it, ""))
			return nil
		}
	}
	ref := joinRef(parentRef, body.Name)
	if err := s.ops.Mkdir(ctx, rc.domain.MountID, ref); err != nil {
		return mapProviderError(err, rc.mount.DisplayName)
	}
	node, err := s.ops.Stat(ctx, rc.domain.MountID, ref)
	if err != nil {
		node = domain.Node{Ref: ref, Name: body.Name, IsDir: true, Size: -1}
	}
	it, err := s.ensureItem(rc.domain, node, body.ParentID, parentRef)
	if err != nil {
		return errInternal
	}
	if s.deps.Feed != nil {
		_, _ = s.deps.Feed.RecordLocal(rc.domain.MountID, changefeed.EntryFromNode(node, "fp"))
	}
	s.writeJSON(w, itemDTO(it, ""))
	return nil
}

func (s *Server) handleRename(ctx context.Context, w http.ResponseWriter, r *http.Request, rc *requestCtx) *apiError {
	if aerr := s.proWriteGate(rc); aerr != nil {
		return aerr
	}
	var body struct {
		ID          string `json:"id"`
		NewName     string `json:"newName"`
		NewParentID string `json:"newParentId"`
	}
	if aerr := decodeBody(r, &body); aerr != nil {
		return aerr
	}
	it, err := s.deps.DB.FPItemByID(rc.domain.DomainID, body.ID)
	if err != nil || it == nil || it.Deleted {
		return errNotFound
	}
	// Same lock as uploads of this item: a save queued
	// behind a rename must upload to the new ref (it
	// re-reads the row after queueing), and a rename
	// queued behind a save must not move the file out
	// from under the conditional write — on path drives
	// the save would recreate the old name.
	unlock := s.lockUpload(uploadLockKey(rc.domain.DomainID, it, ""))
	defer unlock()
	if fresh, ferr := s.deps.DB.FPItemByID(rc.domain.DomainID, body.ID); ferr == nil && fresh != nil && !fresh.Deleted {
		it = fresh
	}
	// Vault membership before the move: renaming the vault
	// folder itself (or moving a file out) makes the
	// registered path stop matching, so the post-move
	// check alone would miss the plaintext copies.
	wasVault := s.vaultExcluded(rc.domain, it)
	newName := body.NewName
	if newName == "" {
		newName = it.Name
	}
	if err := fileops.ValidateName(rc.mount.Caps, newName); err != nil {
		return mapProviderError(err, rc.mount.DisplayName)
	}
	newParentID := body.NewParentID
	if newParentID == "" {
		newParentID = it.ParentID
	}
	// Move into own subtree is rejected (plan §10).
	if it.IsDir {
		for pid := newParentID; pid != "" && pid != RootID(rc.domain.DomainID); {
			if pid == it.ItemID {
				return errInvalidName("不能把文件夹移到它自己里面")
			}
			parent, _ := s.deps.DB.FPItemByID(rc.domain.DomainID, pid)
			if parent == nil {
				break
			}
			pid = parent.ParentID
		}
	}
	newParentRef, _, aerr := s.resolveParent(rc, newParentID)
	if aerr != nil {
		return aerr
	}
	if err := fileops.ValidatePathLen(rc.mount.Caps, joinRef(newParentRef, newName)); err != nil {
		return mapProviderError(err, rc.mount.DisplayName)
	}
	// Heal a no-stable-ID row (mkdir Stat-failure fallback)
	// before the same-name check: its stored ref is the
	// create ref, which on ID-ref drives (Google Drive)
	// never equals the listed node's ID ref, so a case-only
	// rename reported the item as its own same-name sibling
	// (2026-12-19 audit). The pre-heal ref is kept for the
	// descendant rewrite below: children may still carry
	// parent refs built from it.
	oldRefs := []string{it.Ref}
	if it.StableID == "" {
		if node, serr := s.ops.Stat(ctx, rc.domain.MountID, it.Ref); serr == nil {
			if node.Ref != "" && node.Ref != it.Ref {
				oldRefs = append(oldRefs, node.Ref)
				it.Ref = node.Ref
			}
			it.StableID = node.StableID
		}
	}
	if newName != it.Name || newParentID != it.ParentID {
		if aerr := s.checkSameName(ctx, rc, newParentRef, newName, it.StableID, it.Ref); aerr != nil {
			return aerr
		}
	}
	dstRef := joinRef(newParentRef, newName)
	pathShapedRef := it.Ref == joinRef(it.ParentRef, it.Name)
	if dstRef != it.Ref {
		if err := s.ops.Rename(ctx, rc.domain.MountID, it.Ref, dstRef); err != nil {
			return mapProviderError(err, rc.mount.DisplayName)
		}
	}
	// Surrogate ID survives the rename (plan §3.2).
	it.Name, it.ParentID, it.ParentRef = newName, newParentID, newParentRef
	// Refresh the stored ref from the provider: IDBased does
	// not guarantee an ID-shaped ref (OneDrive nodes carry
	// display paths despite IDBased=true), so keeping the
	// old ref after a rename/move left a stale path and the
	// next move/delete 404'd (real-account test 2026-12-17).
	if node, err := s.ops.Stat(ctx, rc.domain.MountID, dstRef); err == nil {
		if node.Ref != "" {
			it.Ref = node.Ref
		}
		if node.StableID != "" {
			it.StableID = node.StableID
		}
		it.Version, it.Hash, it.HashKind = node.Version, node.Hash, node.HashKind
	} else if pathShapedRef {
		// Stat failed but the ref is path-shaped (Dropbox,
		// OneDrive, or a create-ref fallback row): dstRef
		// is the new ref. ID-shaped refs keep the old ID,
		// which a rename does not change.
		it.Ref = dstRef
	}
	// Renaming/moving a folder changes every descendant's
	// path on path-ref drives (Dropbox; OneDrive despite
	// IDBased=true): known descendants follow now, before
	// a materialised child saves by surrogate ID. The
	// delta feed's delete-old/upsert-new entries for
	// descendants stay harmless: handleChanges translates
	// delete-old refs through the batch's rewrites, and
	// upsert-new matches by stable ID.
	if it.IsDir {
		for _, oldRef := range oldRefs {
			s.rewriteDescendantRefs(rc.domain.DomainID, it.ItemID, oldRef, it.Ref)
		}
	}
	_ = s.deps.DB.UpsertFPItem(it)
	// Moved into (or out of, or renamed) a vault: plaintext
	// copies go now, not at next hit. Otherwise keep the
	// sidecars' refs current for desktop invalidation.
	s.dropContentForVaultMove(rc.domain, it, wasVault)
	if !wasVault && !s.vaultExcluded(rc.domain, it) {
		s.refreshContentMetaRefs(rc.domain,
			append([]*cache.FPItem{it}, s.contentDescendants(rc.domain, it)...))
	}
	if s.deps.Feed != nil {
		node := domain.Node{Ref: it.Ref, StableID: it.StableID, Name: newName,
			IsDir: it.IsDir, Size: it.Size, Hash: it.Hash, HashKind: it.HashKind,
			Mime: it.Mime, Version: it.Version, Path: "/" + dstRef}
		_, _ = s.deps.Feed.RecordLocal(rc.domain.MountID, changefeed.EntryFromNode(node, "fp"))
	}
	s.writeJSON(w, itemDTO(it, ""))
	return nil
}

func (s *Server) handleDelete(ctx context.Context, w http.ResponseWriter, r *http.Request, rc *requestCtx) *apiError {
	if aerr := s.proWriteGate(rc); aerr != nil {
		return aerr
	}
	var body struct {
		ID string `json:"id"`
	}
	if aerr := decodeBody(r, &body); aerr != nil {
		return aerr
	}
	it, err := s.deps.DB.FPItemByID(rc.domain.DomainID, body.ID)
	if err != nil || it == nil {
		return errNotFound
	}
	if it.Deleted {
		s.writeJSON(w, map[string]any{"ok": true}) // result-idempotent
		return nil
	}
	// Same lock as uploads/renames of this item: deleting
	// while a save is in flight let the upload land after
	// the delete and resurrect the file the user just
	// removed (or conflict-copy it back into view). Queue
	// behind the save, then delete what it actually wrote.
	unlock := s.lockUpload(uploadLockKey(rc.domain.DomainID, it, ""))
	defer unlock()
	if fresh, ferr := s.deps.DB.FPItemByID(rc.domain.DomainID, body.ID); ferr == nil && fresh != nil {
		it = fresh
		if it.Deleted {
			s.writeJSON(w, map[string]any{"ok": true}) // result-idempotent
			return nil
		}
	}
	// Heal a no-stable-ID row before tombstoning it, or a
	// trash restore reappearing with its stable ID mints a
	// second surrogate identity (2026-12-19 audit).
	if it.StableID == "" {
		if node, serr := s.ops.Stat(ctx, rc.domain.MountID, it.Ref); serr == nil {
			it.StableID = node.StableID
			if node.Ref != "" {
				it.Ref = node.Ref
			}
		}
	}
	if err := s.ops.Delete(ctx, rc.domain.MountID, it.Ref); err != nil {
		if !fileops.IsNotFound(err) {
			return mapProviderError(err, rc.mount.DisplayName)
		}
	}
	it.Deleted = true
	_ = s.deps.DB.UpsertFPItem(it)
	s.dropContentTree(rc.domain, it)
	if s.deps.Feed != nil {
		node := domain.Node{Ref: it.Ref, StableID: it.StableID, Name: it.Name,
			Extra: map[string]string{"removed": "true"}}
		_, _ = s.deps.Feed.RecordLocal(rc.domain.MountID, changefeed.EntryFromNode(node, "fp"))
	}
	s.writeJSON(w, map[string]any{"ok": true})
	return nil
}

func (s *Server) handleThumbnail(ctx context.Context, w http.ResponseWriter, r *http.Request, rc *requestCtx) *apiError {
	id := r.URL.Query().Get("id")
	it, err := s.deps.DB.FPItemByID(rc.domain.DomainID, id)
	if err != nil || it == nil || it.Deleted || it.IsDir {
		return errNotFound
	}
	p, err := s.deps.ProviderFor(rc.domain.MountID)
	if err != nil {
		return mapProviderError(err, rc.mount.DisplayName)
	}
	if !rc.mount.Caps.SupportsThumbnail {
		return errNotFound
	}
	// Byte-form thumbnails first (Dropbox get_thumbnail_v2,
	// Box): the official endpoint returns authenticated
	// bytes, relayed as-is. Dropbox used to answer the URL
	// form with a get_temporary_link to the ORIGINAL file —
	// Finder downloaded whole photos for a thumbnail.
	if tb, ok := p.(storage.ThumbnailByter); ok {
		body, ct, err := tb.ThumbnailBytes(ctx, it.Ref, 320)
		if err != nil {
			return errNotFound
		}
		defer func() { _ = body.Close() }()
		if ct == "" {
			ct = "image/jpeg"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "private, max-age=3600")
		_, _ = io.Copy(w, io.LimitReader(body, 8<<20))
		return nil
	}
	thumb, ok := p.(storage.Thumber)
	if !ok {
		return errNotFound
	}
	url, err := thumb.Thumbnail(ctx, it.Ref)
	if err != nil || url == "" {
		return errNotFound
	}
	// The thumbnail URL is short-lived and provider-issued;
	// fetch and relay the bytes so the extension never sees
	// a signed URL.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return errNotFound
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return errNotFound
	}
	defer func() { _ = resp.Body.Close() }()
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 8<<20))
	return nil
}

// --- page tokens (plan §2.3) ---

type pageTokenData struct {
	Kind        string `json:"kind"`
	DomainID    string `json:"domainId"`
	ParentID    string `json:"parentId"`
	Offset      int    `json:"offset"`
	SnapshotSeq int64  `json:"snapshotSeq"`
	IssuedAt    int64  `json:"issuedAt"`
}

func encodePageToken(t pageTokenData) string {
	raw, _ := json.Marshal(t)
	return "v1." + base64.RawURLEncoding.EncodeToString(raw)
}

func decodePageToken(s string) (pageTokenData, error) {
	var t pageTokenData
	if !strings.HasPrefix(s, "v1.") {
		return t, fmt.Errorf("bad page token")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, "v1."))
	if err != nil {
		return t, err
	}
	if err := json.Unmarshal(raw, &t); err != nil {
		return t, err
	}
	if time.Since(time.Unix(t.IssuedAt, 0)) > 10*time.Minute {
		return t, fmt.Errorf("page token expired")
	}
	return t, nil
}
