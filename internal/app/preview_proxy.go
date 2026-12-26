// SPDX-License-Identifier: MPL-2.0
package app

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/transfer"
)

// preview_proxy.go — the loopback preview server for drivers that
// cannot hand the webview a direct URL (Drime, Box, MEGA, local:
// see storage.DirectURLer). It streams provider OpenRead to the
// webview, with HTTP Range support so <video> can seek.
//
// Why a custom scheme, not http://127.0.0.1: the production
// frontend loads from mygo://localhost/ (a custom scheme), and a
// plain-http subresource from it is mixed content the webview may
// refuse. So the proxy is registered as a mygo Protocol scheme
// ("zydrive-preview", cmd/desktop/mygo.go, before the window is
// created) and PreviewURL mints zydrive-preview://localhost/
// preview/<token> URLs. The same ServeHTTP works over plain HTTP
// too (tests use httptest), but the desktop never listens on a TCP
// port for it.
//
// Tokens: 16 random bytes, hex. A token is minted per PreviewURL
// call, lives 10 minutes, and is reusable inside that window —
// a <video> element makes one request per seek, so a single-use
// token would break playback after the first seek. The token
// record snapshots the provider (and the limiter) at mint time:
// the handler never touches App.mounts, so there is no concurrent
// map read/write with Add/RemoveMount. A token minted for a mount
// that is later removed still streams until it expires —
// acceptable for a 10-minute unguessable token.
//
// Range: "bytes=<start>-", "bytes=<start>-<end>" and the suffix
// form "bytes=-<N>" (last N bytes — players probe the tail of a
// non-faststart mp4/mov for the moov atom before they can start)
// are honoured. A provider implementing storage.RangedReader serves
// a range straight from the offset — no prefix re-read. Providers
// without it are served by re-opening and discarding to the offset
// (a slow seek, and the reason direct URLs are preferred where the
// driver has one); that fallback logs one line per ranged request.
// A failed ranged read also falls back to discard, with one log
// line. Discarded bytes do NOT count against the speed limiter: the
// discard is provider-side re-read overhead, not user-visible
// transfer, and throttling it would make every seek wait for the
// whole prefix to trickle through the cap. Bytes actually served
// to the webview do count (the same shared limiter transfers use).

// previewToken is one minted preview URL. kind is "preview" (the
// 10-minute in-app preview), "playback" (the 24-hour built-in
// player token with 10-minute sliding renewal, see mintPlayback)
// or "external" (handed to an external player process — Movist
// Pro / Infuse / IINA / VLC / QuickTime — with hours-long sliding
// renewal, see mintExternal: an external player paused over lunch
// must still seek when the user comes back, and unlike mpv it
// cannot ask ZyDrive for a fresh link).
type previewToken struct {
	provider storage.Provider
	limiter  *transfer.Limiter // nil = unlimited
	ref      string
	size     int64
	mime     string
	expires  time.Time
	kind     string
}

// previewProxy is the token table + HTTP handler. One instance per
// App, created lazily by App.previewProxy().
type previewProxy struct {
	mu     sync.Mutex
	tokens map[string]*previewToken
}

func newPreviewProxy() *previewProxy {
	return &previewProxy{tokens: map[string]*previewToken{}}
}

// previewTokenTTL is how long a minted preview URL works.
const previewTokenTTL = 10 * time.Minute

// playbackTokenTTL is how long a minted playback URL works when
// idle. Every successful lookup pushes the expiry forward by
// playbackSlidingExtension (see lookup), so an actively playing
// file never expires mid-movie, while an abandoned token dies 10
// minutes after its last use. Stop / session end revokes
// explicitly (see revoke).
const playbackTokenTTL = 24 * time.Hour

// playbackSlidingExtension is how far a successful playback-token
// lookup pushes the expiry forward.
const playbackSlidingExtension = 10 * time.Minute

// externalTokenTTL is how long an external-player link works
// before its first use; externalSlidingExtension is how far each
// successful lookup pushes the expiry forward. The link only ever
// points at 127.0.0.1 and dies with the App process (the token
// table is in memory), so a generous window is safe: it exists so
// a movie paused for hours in Movist/Infuse still seeks.
const externalTokenTTL = 24 * time.Hour
const externalSlidingExtension = 6 * time.Hour

// mint records a token for one file and returns its random hex.
func (p *previewProxy) mint(provider storage.Provider, limiter *transfer.Limiter, ref string, size int64, mime string) (string, error) {
	return p.mintKind(provider, limiter, ref, size, mime, "preview", previewTokenTTL)
}

// mintPlayback records a playback token: same shape as a preview
// token, but kind "playback" and a 24-hour TTL with sliding
// renewal, so a movie outlives the 10-minute preview window.
func (p *previewProxy) mintPlayback(provider storage.Provider, limiter *transfer.Limiter, ref string, size int64, mime string) (string, error) {
	return p.mintKind(provider, limiter, ref, size, mime, "playback", playbackTokenTTL)
}

// mintExternal records an external-player token: same shape as a
// playback token, but kind "external" and hours-long sliding
// renewal (see externalSlidingExtension).
func (p *previewProxy) mintExternal(provider storage.Provider, limiter *transfer.Limiter, ref string, size int64, mime string) (string, error) {
	return p.mintKind(provider, limiter, ref, size, mime, "external", externalTokenTTL)
}

func (p *previewProxy) mintKind(provider storage.Provider, limiter *transfer.Limiter, ref string, size int64, mime string, kind string, ttl time.Duration) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b[:])
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, t := range p.tokens {
		if t.expires.Before(now) {
			delete(p.tokens, k)
		}
	}
	p.tokens[tok] = &previewToken{
		provider: provider, limiter: limiter, ref: ref,
		size: size, mime: mime, expires: now.Add(ttl), kind: kind,
	}
	return tok, nil
}

// revoke drops one token immediately. Only the token itself is
// revoked: a preview token and a playback token for the same file
// never interfere (see preview_proxy_test.go).
func (p *previewProxy) revoke(tok string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.tokens, tok)
}

func (p *previewProxy) lookup(tok string) (*previewToken, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tokens[tok]
	if !ok {
		return nil, false
	}
	now := time.Now()
	if now.After(t.expires) {
		delete(p.tokens, tok)
		return nil, false
	}
	// Sliding renewal: a playback token stays alive 10 minutes
	// past its last request (mpv re-mints on failure), an
	// external token 6 hours (the external player cannot).
	// Preview tokens never slide — their 10-minute TTL is fixed.
	switch t.kind {
	case "playback":
		t.expires = now.Add(playbackSlidingExtension)
	case "external":
		t.expires = now.Add(externalSlidingExtension)
	}
	return t, true
}

// previewSchemeBase is the URL prefix PreviewURL mints for proxy
// previews. The scheme is registered in cmd/desktop/mygo.go.
const previewSchemeBase = "zydrive-preview://localhost/preview/"

// ServeHTTP streams one token's file. Only GET/HEAD; the path is
// /preview/<token> or /preview/<token>/<filename> (the scheme
// host is "localhost", ignored). The filename segment is display
// only — external players show it as the title and sniff the
// format from it — the token alone decides what is served.
func (p *previewProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/preview/")
	tok := rest
	if i := strings.Index(rest, "/"); i >= 0 {
		tok = rest[:i]
	}
	if tok == "" || rest == r.URL.Path {
		http.Error(w, "preview: bad URL", http.StatusBadRequest)
		return
	}
	t, ok := p.lookup(tok)
	if !ok {
		http.Error(w, "preview: link expired or unknown — open the preview again", http.StatusGone)
		return
	}
	start, end, ranged, unsatisfiable := parseRange(r.Header.Get("Range"), t.size)
	if unsatisfiable || (ranged && (start < 0 || start >= t.size)) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", t.size))
		http.Error(w, "preview: range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	length := t.size
	if ranged {
		length = end - start + 1
	}
	if r.Method == http.MethodHead {
		// Headers only: never open the provider stream for a
		// HEAD probe (players send one before the first GET).
		w.Header().Set("Content-Type", t.mime)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		if ranged {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, t.size))
			w.WriteHeader(http.StatusPartialContent)
		}
		return
	}
	var rc io.ReadCloser
	if ranged {
		if rr, ok := t.provider.(storage.RangedReader); ok {
			var err error
			rc, err = rr.OpenReadRange(r.Context(), t.ref, start, end-start+1)
			if err != nil {
				log.Printf("preview: ranged read failed (%v), falling back to discard", err)
				rc = nil
			}
		} else {
			log.Printf("preview: provider has no ranged reads, discarding %d bytes", start)
		}
	}
	if rc == nil {
		var err error
		rc, err = t.provider.OpenRead(r.Context(), t.ref)
		if err != nil {
			http.Error(w, fmt.Sprintf("preview: cannot open file: %v", err), http.StatusBadGateway)
			return
		}
		// Discard to the offset (slow seek — see the file header).
		// Not limiter-counted: see the header note.
		if start > 0 {
			if _, err := io.CopyN(io.Discard, rc, start); err != nil {
				_ = rc.Close()
				http.Error(w, fmt.Sprintf("preview: seek failed: %v", err), http.StatusBadGateway)
				return
			}
		}
	}
	defer rc.Close()

	body := io.Reader(rc)
	if t.limiter != nil {
		body = transfer.NewLimitedReader(rc, t.limiter)
	}
	if !ranged {
		length = t.size - start
	}
	w.Header().Set("Content-Type", t.mime)
	w.Header().Set("Accept-Ranges", "bytes")
	if ranged {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, t.size))
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	}
	// Always cap the copy at the announced length: for a closed
	// range (bytes=2-5) the stream must stop at byte 5, not run
	// to the end of the file.
	_, _ = io.Copy(w, io.LimitReader(body, length))
}

// parseRange parses "bytes=<start>-" / "bytes=<start>-<end>" /
// "bytes=-<N>" (suffix: the last N bytes) for a file of size.
// It returns (start, end, ranged, unsatisfiable). A malformed or
// multi-range header returns ranged=false and the caller serves
// the whole file with 200 (RFC 9110: ignore an invalid Range).
// A syntactically valid range that cannot be satisfied — start
// at/past EOF, suffix length 0, any range on an empty file —
// returns unsatisfiable=true and the caller answers 416.
func parseRange(h string, size int64) (start, end int64, ranged, unsatisfiable bool) {
	if !strings.HasPrefix(h, "bytes=") {
		return 0, size - 1, false, false
	}
	spec := strings.TrimPrefix(h, "bytes=")
	// Only a single range; multi-range is not served.
	if strings.Contains(spec, ",") {
		return 0, size - 1, false, false
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, size - 1, false, false
	}
	lo, hi := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if lo == "" && hi == "" {
		return 0, size - 1, false, false
	}
	if lo == "" {
		// Suffix range: last N bytes. N larger than the file
		// means the whole file (still a 206).
		n, err := strconv.ParseInt(hi, 10, 64)
		if err != nil || n < 0 {
			return 0, size - 1, false, false
		}
		if n == 0 || size <= 0 {
			return 0, size - 1, true, true
		}
		if n >= size {
			return 0, size - 1, true, false
		}
		return size - n, size - 1, true, false
	}
	s, err := strconv.ParseInt(lo, 10, 64)
	if err != nil || s < 0 {
		return 0, size - 1, false, false
	}
	if size <= 0 || s >= size {
		return s, size - 1, true, true
	}
	if hi == "" {
		return s, size - 1, true, false
	}
	e, err := strconv.ParseInt(hi, 10, 64)
	if err != nil || e < s {
		return 0, size - 1, false, false
	}
	if e >= size {
		e = size - 1
	}
	return s, e, true, false
}

// previewMime maps a file name to the Content-Type the preview
// proxy (and PreviewURL) reports. Text/code extensions are
// text/plain — the frontend renders them, it does not execute them.
// Unknown extensions are application/octet-stream: the browser
// offers a download instead of guessing.
func previewMime(name string) string {
	switch strings.ToLower(strings.TrimPrefix(path.Ext(name), ".")) {
	case "png":
		return "image/png"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	case "svg":
		return "image/svg+xml"
	case "bmp":
		return "image/bmp"
	case "ico":
		return "image/x-icon"
	case "avif":
		return "image/avif"
	case "mp4":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "mov":
		return "video/quicktime"
	case "m4v":
		return "video/x-m4v"
	case "mkv":
		return "video/x-matroska"
	case "avi":
		return "video/x-msvideo"
	case "wmv":
		return "video/x-ms-wmv"
	case "flv":
		return "video/x-flv"
	case "rm", "rmvb":
		return "application/vnd.rn-realmedia-vbr"
	case "m2ts":
		return "video/mp2t"
	case "srt":
		return "application/x-subrip"
	case "ass", "ssa":
		return "text/x-ssa"
	case "vtt":
		return "text/vtt"
	case "mp3":
		return "audio/mpeg"
	case "m4a":
		return "audio/mp4"
	case "wav":
		return "audio/wav"
	case "ogg":
		return "audio/ogg"
	case "flac":
		return "audio/flac"
	case "aac":
		return "audio/aac"
	case "pdf":
		return "application/pdf"
	case "md", "markdown":
		return "text/markdown"
	case "txt", "log", "csv", "json", "xml", "yaml", "yml", "ini", "cfg", "conf", "toml",
		"go", "js", "ts", "jsx", "tsx", "py", "rb", "rs", "java", "c", "h", "cpp", "hpp",
		"cs", "sh", "bash", "sql", "html", "css", "scss":
		return "text/plain"
	default:
		return "application/octet-stream"
	}
}

// ensure previewProxy implements http.Handler.
var _ http.Handler = (*previewProxy)(nil)
