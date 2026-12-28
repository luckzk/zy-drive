// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
// to the player do count against the entry limiter; interactive
// preview/playback/external entries mint with a nil limiter, so
// the sync speed limit never throttles watching (v0.73.25).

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
	// External-playback diagnostics ([ext-play] summary fields):
	// request count, cumulative bytes served, current/peak
	// concurrent requests on this token.
	reqs     atomic.Int64
	cumBytes atomic.Int64
	curConc  atomic.Int64
	peakConc atomic.Int64
	// lastUsedNano is the last successful lookup (mint time
	// until first use), for the exit summary: an external
	// player that pulled bytes moments ago is still playing
	// from its buffer, and quitting cuts its stream.
	lastUsedNano atomic.Int64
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
	t := &previewToken{
		provider: provider, limiter: limiter, ref: ref,
		size: size, mime: mime, expires: now.Add(ttl), kind: kind,
	}
	t.lastUsedNano.Store(now.UnixNano())
	p.tokens[tok] = t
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
	t.lastUsedNano.Store(now.UnixNano())
	return t, true
}

// externalStreamIdleWindow is how long after its last byte
// pull an external player still counts as playing for the exit
// confirmation. A playing player refills its buffer far more
// often than this; a movie finished or paused long ago does
// not block the quit dialog.
const externalStreamIdleWindow = 2 * time.Minute

// activeExternalStreams counts external-player video streams
// that quitting would cut: a request in flight right now, or
// one within the idle window (the player is playing from its
// buffer and will pull again). Subtitle sidecar tokens share
// the kind but are not a playback of their own — the video
// token beside them is the one counted.
func (p *previewProxy) activeExternalStreams(now time.Time) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, t := range p.tokens {
		// .rm/.rmvb carry the RealMedia application mime, not
		// video/* — they are playbacks all the same, and
		// quitting cuts them like any other.
		if t.kind != "external" ||
			(!strings.HasPrefix(t.mime, "video/") && t.mime != "application/vnd.rn-realmedia-vbr") {
			continue
		}
		if t.curConc.Load() > 0 || now.Sub(time.Unix(0, t.lastUsedNano.Load())) < externalStreamIdleWindow {
			n++
		}
	}
	return n
}

// previewSchemeBase is the URL prefix PreviewURL mints for proxy
// previews. The scheme is registered in cmd/desktop/mygo.go.
const previewSchemeBase = "zydrive-preview://localhost/preview/"

// externalOpenTimeout bounds how long an external-player
// request may wait for the provider stream to open (OneDrive
// downloadItem + downloadUrl GET can hang on a bad network path
// with no client timeout). Past it the request is cut and
// logged instead of leaving the player on 获取 URL forever.
// A var so tests can shrink it.
var externalOpenTimeout = 30 * time.Second

// uaClass buckets a User-Agent for diagnostics without logging
// the raw string.
func uaClass(ua string) string {
	ua = strings.ToLower(ua)
	for _, k := range []string{"movist", "infuse", "vlc", "iina", "quicktime", "applecoremedia", "ffmpeg", "mpv", "mozilla"} {
		if strings.Contains(ua, k) {
			return k
		}
	}
	if ua == "" {
		return "none"
	}
	return "other"
}

type countingWriter struct {
	http.ResponseWriter
	status    int
	bytes     int64
	firstByte time.Time
	writeDur  time.Duration // cumulative time blocked writing to the player (loopback segment)
}

// timedReader measures cumulative time blocked reading from the
// provider (cloud segment), so [ext-play] can split cloud rate
// from loopback rate instead of reporting only the slower of
// the two.
type timedReader struct {
	r       io.Reader
	readDur time.Duration
}

func (t *timedReader) Read(b []byte) (int, error) {
	started := time.Now()
	n, err := t.r.Read(b)
	t.readDur += time.Since(started)
	return n, err
}

func (c *countingWriter) WriteHeader(status int) {
	c.status = status
	c.ResponseWriter.WriteHeader(status)
}

func (c *countingWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	started := time.Now()
	n, err := c.ResponseWriter.Write(b)
	c.writeDur += time.Since(started)
	if n > 0 && c.firstByte.IsZero() {
		c.firstByte = time.Now()
	}
	c.bytes += int64(n)
	return n, err
}

func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// ServeHTTP streams one token's file. Only GET/HEAD; the path is
// /preview/<token> or /preview/<token>/<filename> (the scheme
// host is "localhost", ignored). The filename segment is display
// only — external players show it as the title and sniff the
// format from it — the token alone decides what is served.
//
// External-player requests are logged start-to-finish (method,
// Range, UA class, provider-open time, status, bytes; never the
// token) and get their response headers immediately, before the
// provider stream opens: a slow OneDrive open otherwise leaves
// Movist/Infuse sitting on 获取 URL with no answer at all
// (2026-12-26 real-device report, both players, 3 minutes).
func (p *previewProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/preview/")
	tok := rest
	fileName := ""
	if i := strings.Index(rest, "/"); i >= 0 {
		tok = rest[:i]
		if un, err := url.PathUnescape(rest[i+1:]); err == nil {
			fileName = un
		}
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
	external := t.kind == "external"
	cw := &countingWriter{ResponseWriter: w}
	started := time.Now()
	openDur := time.Duration(-1)
	stage := "range"
	mode := "-"
	var start, end, length int64
	tr := &timedReader{}
	if external {
		seq := t.reqs.Add(1)
		cur := t.curConc.Add(1)
		for {
			peak := t.peakConc.Load()
			if cur <= peak || t.peakConc.CompareAndSwap(peak, cur) {
				break
			}
		}
		log.Printf("[ext-play] req #%d method=%s range=%q ua=%s size=%d name=%q conc=%d",
			seq, r.Method, r.Header.Get("Range"), uaClass(r.UserAgent()), t.size, fileName, cur)
		defer func() {
			t.curConc.Add(-1)
			cum := t.cumBytes.Add(cw.bytes)
			firstByte := time.Duration(-1)
			if !cw.firstByte.IsZero() {
				firstByte = cw.firstByte.Sub(started).Round(time.Millisecond)
			}
			dur := time.Since(started)
			rate := int64(0)
			if dur > 0 {
				rate = int64(float64(cw.bytes) / dur.Seconds())
			}
			// Segment split: cloudRate = bytes / time blocked
			// reading the provider stream; loopRate = bytes /
			// time blocked writing to the player on loopback.
			// Whichever is far lower is the slow segment.
			cloudRate, loopRate := int64(0), int64(0)
			if tr.readDur > 0 {
				cloudRate = int64(float64(cw.bytes) / tr.readDur.Seconds())
			}
			if cw.writeDur > 0 {
				loopRate = int64(float64(cw.bytes) / cw.writeDur.Seconds())
			}
			slow := "none"
			switch {
			case openDur > 5*time.Second:
				slow = "provider-open"
			case cw.bytes > 0 && cloudRate > 0 && cloudRate < 2<<20 && loopRate > cloudRate*4:
				slow = "cloud"
			case cw.bytes > 0 && loopRate > 0 && loopRate < 2<<20 && cloudRate > loopRate*4:
				slow = "loopback-proxy"
			}
			limit := int64(0)
			if t.limiter != nil {
				limit = t.limiter.Rate()
			}
			log.Printf("[ext-play] done #%d method=%s range=%d-%d len=%d ua=%s status=%d bytes=%d open=%s firstbyte=%s dur=%s rate=%dB/s cloudRate=%dB/s loopRate=%dB/s slow=%s mode=%s limit=%dB/s stage=%s | summary reqs=%d cumBytes=%d peakConc=%d",
				seq, r.Method, start, end, length, uaClass(r.UserAgent()), cw.status, cw.bytes,
				openDur.Round(time.Millisecond), firstByte, dur.Round(time.Millisecond), rate, cloudRate, loopRate, slow, mode, limit, stage,
				t.reqs.Load(), cum, t.peakConc.Load())
		}()
	}
	var ranged, unsatisfiable bool
	start, end, ranged, unsatisfiable = parseRange(r.Header.Get("Range"), t.size)
	if unsatisfiable || (ranged && (start < 0 || start >= t.size)) {
		stage = "range-unsatisfiable"
		cw.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", t.size))
		http.Error(cw, "preview: range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	length = t.size - start
	if ranged {
		length = end - start + 1
	}
	status := http.StatusOK
	if ranged {
		status = http.StatusPartialContent
	}
	setHeaders := func() {
		cw.Header().Set("Content-Type", t.mime)
		cw.Header().Set("Accept-Ranges", "bytes")
		cw.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		if ranged {
			cw.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, t.size))
		}
		if external && fileName != "" {
			// Say plainly this is a media file, not a web page
			// to extract from (Movist internet-video path).
			cw.Header().Set("Content-Disposition",
				"inline; filename*=UTF-8''"+url.PathEscape(fileName))
		}
	}
	if r.Method == http.MethodHead {
		// Headers only: never open the provider stream for a
		// HEAD probe (players send one before the first GET).
		stage = "head"
		setHeaders()
		cw.WriteHeader(status)
		return
	}
	if external {
		// Headers first, provider open second (see func doc).
		// If the open then fails the body is truncated; the
		// player retries and the log says why.
		setHeaders()
		cw.WriteHeader(status)
		cw.Flush()
	}
	stage = "provider-open"
	openStarted := time.Now()
	ctx := r.Context()
	if external {
		ctx = storage.WithExternalPlayback(ctx)
	}
	cancel := context.CancelFunc(func() {})
	var timer *time.Timer
	if external {
		ctx, cancel = context.WithCancel(ctx)
		timer = time.AfterFunc(externalOpenTimeout, cancel)
	}
	rc, openMode, openErr := p.openStream(ctx, t, start, end, ranged)
	mode = openMode
	if timer != nil {
		timer.Stop()
	}
	openDur = time.Since(openStarted)
	if openErr != nil {
		cancel()
		stage = "provider-open-failed"
		if external {
			log.Printf("[ext-play] provider open failed after %s: %v", openDur.Round(time.Millisecond), openErr)
			return
		}
		http.Error(cw, fmt.Sprintf("preview: cannot open file: %v", openErr), http.StatusBadGateway)
		return
	}
	defer func() { _ = rc.Close(); cancel() }()
	stage = "streaming"
	body := io.Reader(rc)
	if t.limiter != nil {
		body = transfer.NewLimitedReader(rc, t.limiter)
	}
	if external {
		tr.r = body
		body = tr
	}
	if !external {
		setHeaders()
		cw.WriteHeader(status)
	}
	// Always cap the copy at the announced length: for a closed
	// range (bytes=2-5) the stream must stop at byte 5, not run
	// to the end of the file.
	// 256 KiB copy buffer: the 32 KiB default makes loopback
	// delivery syscall-bound on fast cloud links.
	written, copyErr := io.CopyBuffer(cw, io.LimitReader(body, length), make([]byte, 256<<10))
	if copyErr != nil {
		stage = "stream-error"
		if external {
			log.Printf("[ext-play] stream error after %d bytes: %v", written, copyErr)
		}
		return
	}
	if written < length {
		stage = "stream-short"
	} else {
		stage = "complete"
	}
}

// openStream opens the provider stream for [start, end],
// preferring a true ranged read and falling back to
// OpenRead + discard-to-offset.
// openStream also reports how the stream was opened for
// [ext-play] diagnostics: "ranged", "fallback-discard" (ranged
// read failed or unsupported, whole-file stream + discard to
// offset) or "whole".
func (p *previewProxy) openStream(ctx context.Context, t *previewToken, start, end int64, ranged bool) (io.ReadCloser, string, error) {
	mode := "whole"
	if ranged {
		mode = "fallback-discard"
		if rr, ok := t.provider.(storage.RangedReader); ok {
			rc, err := rr.OpenReadRange(ctx, t.ref, start, end-start+1)
			if err == nil {
				return rc, "ranged", nil
			}
			if ctx.Err() != nil {
				// Open timeout / client gone: a fallback open
				// would just hang or fail the same way.
				return nil, "ranged-failed", err
			}
			log.Printf("[ext-play] ranged read failed (%v), falling back to discard", err)
		} else {
			log.Printf("[ext-play] provider has no ranged reads, discarding %d bytes", start)
		}
	}
	rc, err := t.provider.OpenRead(ctx, t.ref)
	if err != nil {
		return nil, mode, err
	}
	// Discard to the offset (slow seek — see the file header).
	// Not limiter-counted: see the header note.
	if start > 0 {
		discardStarted := time.Now()
		if _, err := io.CopyN(io.Discard, rc, start); err != nil {
			_ = rc.Close()
			return nil, mode, fmt.Errorf("seek failed: %w", err)
		}
		if storage.IsExternalPlayback(ctx) {
			log.Printf("[ext-play] fallback discard %d bytes took %s", start, time.Since(discardStarted).Round(time.Millisecond))
		}
	}
	return rc, mode, nil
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
	case "mpg", "mpeg":
		return "video/mpeg"
	case "3gp":
		return "video/3gpp"
	case "vob":
		return "video/dvd"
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
