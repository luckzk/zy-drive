// SPDX-License-Identifier: MPL-2.0
// Package logredact masks credentials out of log text
// (2026-12-18). Provider errors routinely embed live
// secrets: OneDrive deltaLink / Google Drive pageToken /
// Dropbox cursor URLs, presigned-URL signatures, OAuth
// token-endpoint bodies, Authorization headers in dumped
// requests. The desktop and FP helper log files are exactly
// the files a user pastes into a bug report, so every
// binary's standard logger runs through Writer (desktop,
// fphelper, agent, cli; mpv's own stdout/stderr too) and
// error text persisted to the DB goes through Redact at the
// cache layer (watchstate / fp domain / feed state / sync
// run+items+detail / staging / transfer errors). Functional
// tokens stored beside those errors (delta cursors, domain
// token) are not error text and are stored as-is.
//
// What is masked, keeping the diagnostic skeleton (scheme,
// host, path, parameter names, error codes):
//
//   - every URL query-parameter value, not just known
//     sensitive names — providers invent new token parameter
//     names faster than an allowlist tracks them, and a
//     query value is rarely the diagnostic payload (the
//     parameter name plus status/error text is). Same for
//     fragment parameters (OAuth implicit flow) and for the
//     userinfo in authority (proxy URLs). Long opaque path
//     segments (>= 48 chars, no dot) are masked too:
//     download/upload session URLs carry the credential in
//     the path. Pure-hex path segments of >= 32 chars are
//     masked too: that is a 128-bit token in the path (the
//     player's loopback /preview/<32-hex> URL is exactly
//     this shape, and mpv echoes it into its log).
//   - Authorization / Proxy-Authorization / Cookie /
//     Set-Cookie / X-Api-Key style headers (cookie names
//     kept, values masked).
//   - JSON ("access_token":"..."), form
//     (access_token=...) and colon (password: ...) forms
//     whose key names a credential (token/secret/password/
//     signature/cursor/... — see sensitiveKey).
//   - bare "Bearer <token>" and bare JWTs.
//
// Deliberately NOT masked: plain "key="/"code="/"state="
// outside a URL (S3 object keys, OAuth/Graph error codes and
// domain states are core diagnostics; inside a URL their
// values are masked like everything else), file names and
// provider item IDs in paths, mount IDs, error codes.
// Redact is idempotent: masking an already-masked line is a
// no-op.
package logredact

import (
	"bytes"
	"io"
	"regexp"
	"strings"
	"sync"
)

// mask replaces every secret value. Short and greppable, so
// a reader can tell redaction happened (vs. an empty value).
const mask = "***"

var (
	// Authorization:[Bearer abc] — Go http.Header map dump.
	authMapRe = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization\s*:\s*\[)[^\]]*(\])`)
	// Authorization: Bearer abc / Basic dXNlcjpwYXNz / Digest ...
	authHeaderRe = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization\s*:\s*(?:bearer|basic|digest|token|apikey|hmac)?[ \t]*)([^\s,;\]"'\[*][^\s,;\]"']*)`)
	// Cookie: a=b; c=d (value runs to end of line or the
	// closing bracket of a header-map dump).
	cookieRe = regexp.MustCompile(`(?i)\b((?:set-)?cookie\s*:\s*)([^\r\n\]]+)`)
	// X-Api-Key: abc and friends.
	apiKeyHeaderRe = regexp.MustCompile(`(?i)\b((?:x-api-key|api-key|x-auth-token|x-access-token)\s*:\s*)[^\s,;\]"'\[*][^\s,;\]"']*`)
	// "access_token":"abc" — also the %q-escaped form
	// \"access_token\":\"abc\" inside a quoted error, and
	// unquoted JSON values ("access_token":12345).
	jsonPairRe = regexp.MustCompile(`(\\?")([A-Za-z0-9_.@\- ]+)(\\?"\s*:\s*)(?:(\\?")((?:[^"\\]|\\.)*?)(\\?")|([^\s,}\]]+))`)
	// 'access_token': 'abc' — Python-dict-shaped dumps.
	singleQuotePairRe = regexp.MustCompile(`(')([A-Za-z0-9_.@\- ]+)('\s*:\s*')([^']*)(')`)
	// access_token=abc / access_token="a b" form bodies.
	formPairRe = regexp.MustCompile(`(^|[^A-Za-z0-9_.\-])([A-Za-z][A-Za-z0-9_.\-]*)=("[^"]*"|'[^']*'|[^\s&;,"'\)\]}]+)`)
	// password: hunter2 — space after the colon required so
	// times and host:port never match.
	colonPairRe = regexp.MustCompile(`(^|[^A-Za-z0-9_.\-])([A-Za-z][A-Za-z0-9_.\-]*)\s*:\s+("[^"]*"|'[^']*'|[^\s,;\]"']+)`)
	// "api key: abc" / "secret-key=abc" phrase forms, where
	// the bare word "key" alone is not sensitive (S3 keys).
	keyPhraseRe = regexp.MustCompile(`(?i)\b((?:api|secret|access|private)[ \-_]?key\s*[:=]\s*)[^\s,;\]"'\[*][^\s,;\]"']*`)
	// Bare Bearer token (header form handled above).
	bearerRe = regexp.MustCompile(`(?i)\b(bearer[ \t]+)([A-Za-z0-9\-._~+/=]{8,})`)
	// Bare JWT.
	jwtRe = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\b`)
	// URL start; the rest is scanned by hand (redactURLs).
	urlStartRe = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.\-]*://`)
)

// sensitiveKey reports whether a JSON/form/colon key names a
// credential. Matching is on the normalized key (lowercase,
// separators stripped) so access_token, accessToken,
// X-Amz-Signature and deltaToken all land. Substring rules
// cover the productive families (anything *token*,
// *secret*, ...); equality rules cover short names that
// would false-positive as substrings (auth vs author, sig
// vs signal, key/code/state are excluded entirely — see the
// package comment).
func sensitiveKey(key string) bool {
	n := strings.Map(func(r rune) rune {
		switch r {
		case '_', '-', '.':
			return -1
		}
		return r
	}, strings.ToLower(key))
	// Length/count metadata about a credential is the safe
	// diagnostic form code already logs on purpose
	// (verifier_len=43): never mask the number.
	for _, suffix := range []string{"len", "length", "count", "size"} {
		if strings.HasSuffix(n, suffix) && len(n) > len(suffix)+2 {
			return false
		}
	}
	for _, sub := range []string{
		"token", "secret", "password", "passwd", "signature",
		"credential", "apikey", "privatekey", "accesskey",
		"cursor", "cookie", "session", "verifier",
	} {
		if strings.Contains(n, sub) {
			return true
		}
	}
	switch n {
	case "sig", "auth", "authentication", "authorization",
		"proxyauthorization", "otp", "pwd":
		return true
	}
	return false
}

// Redact returns s with credential values masked. Text with
// no credential shapes passes through unchanged.
func Redact(s string) string {
	if s == "" {
		return s
	}
	s = authMapRe.ReplaceAllString(s, "${1}"+mask+"${2}")
	s = authHeaderRe.ReplaceAllStringFunc(s, func(m string) string {
		g := authHeaderRe.FindStringSubmatch(m)
		// Already masked ("Authorization: Bearer ***"): the
		// regexp backtracks past the scheme and offers
		// "Bearer" itself as the credential. Leave it.
		switch strings.ToLower(g[2]) {
		case "bearer", "basic", "digest", "token", "apikey", "hmac":
			return m
		}
		return g[1] + mask
	})
	s = cookieRe.ReplaceAllStringFunc(s, redactCookieHeader)
	s = apiKeyHeaderRe.ReplaceAllString(s, "${1}"+mask)
	s = jsonPairRe.ReplaceAllStringFunc(s, redactJSONPair)
	s = singleQuotePairRe.ReplaceAllStringFunc(s, func(m string) string {
		g := singleQuotePairRe.FindStringSubmatch(m)
		if !sensitiveKey(g[2]) {
			return m
		}
		return g[1] + g[2] + g[3] + mask + g[5]
	})
	s = keyPhraseRe.ReplaceAllString(s, "${1}"+mask)
	s = redactURLs(s)
	s = formPairRe.ReplaceAllStringFunc(s, func(m string) string {
		g := formPairRe.FindStringSubmatch(m)
		if !sensitiveKey(g[2]) {
			return m
		}
		return g[1] + g[2] + "=" + maskValue(g[3])
	})
	s = colonPairRe.ReplaceAllStringFunc(s, func(m string) string {
		g := colonPairRe.FindStringSubmatch(m)
		// Authorization/Cookie headers were handled above;
		// re-matching here would eat the scheme word
		// ("Authorization: Bearer ***" -> mask "Bearer").
		switch strings.ToLower(g[2]) {
		case "authorization", "proxy-authorization", "cookie", "set-cookie":
			return m
		}
		if !sensitiveKey(g[2]) {
			return m
		}
		// Keep the original spacing: rebuild from the match
		// up to the value.
		return m[:len(m)-len(g[3])] + maskValue(g[3])
	})
	s = bearerRe.ReplaceAllStringFunc(s, func(m string) string {
		g := bearerRe.FindStringSubmatch(m)
		if !looksLikeToken(g[2]) {
			return m // "Bearer authentication failed" stays readable
		}
		return g[1] + mask
	})
	s = jwtRe.ReplaceAllString(s, mask)
	return s
}

// maskValue masks a possibly-quoted value, keeping quotes.
// Trailing sentence punctuation on an unquoted value
// ("...Signature=***: 403", "password: hunter2.") belongs to
// the sentence and survives.
func maskValue(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[:1] + mask + v[len(v)-1:]
	}
	trimmed := strings.TrimRight(v, ".,;:!?")
	if trimmed == "" {
		return v
	}
	return mask + v[len(trimmed):]
}

// looksLikeToken distinguishes a credential from an English
// word after "Bearer": real tokens carry digits/punctuation
// or are long; "authentication" is neither.
func looksLikeToken(v string) bool {
	if len(v) >= 24 {
		return true
	}
	for _, r := range v {
		if (r >= '0' && r <= '9') || strings.ContainsRune("-._~+/=", r) {
			return true
		}
	}
	return false
}

func redactJSONPair(m string) string {
	g := jsonPairRe.FindStringSubmatch(m)
	if !sensitiveKey(g[2]) {
		return m
	}
	if g[4] != "" { // quoted value
		return g[1] + g[2] + g[3] + g[4] + mask + g[6]
	}
	return g[1] + g[2] + g[3] + mask
}

// redactCookieHeader keeps cookie/attribute names and masks
// values; Set-Cookie attributes that are pure diagnostics
// (Path, Expires, ...) keep their values.
func redactCookieHeader(m string) string {
	g := cookieRe.FindStringSubmatch(m)
	parts := strings.Split(g[2], ";")
	for i, p := range parts {
		name, _, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok {
			if len(strings.TrimSpace(p)) >= 16 {
				parts[i] = " " + mask
			}
			continue
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "path", "domain", "expires", "max-age", "samesite":
			continue
		}
		parts[i] = " " + strings.TrimSpace(name) + "=" + mask
	}
	return g[1] + strings.TrimSpace(strings.Join(parts, ";"))
}

// redactURLs masks userinfo, every query/fragment parameter
// value and long opaque path segments in each scheme:// URL
// in s. Scanning by hand (not one big regexp) so trailing
// sentence punctuation and %q-escaped quotes around the URL
// stay outside the match.
func redactURLs(s string) string {
	locs := urlStartRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for _, loc := range locs {
		if loc[0] < pos {
			continue // inside a URL already consumed
		}
		end := loc[1]
		for end < len(s) && !strings.ContainsRune(" \t\r\n\"'<>`\\", rune(s[end])) {
			end++
		}
		// Trailing punctuation belongs to the sentence, not
		// the URL: (see https://h/p?token=x). — the closing
		// paren/dot must survive unmasked and in place.
		trim := end
		for trim > loc[1] && strings.ContainsRune(".,;:!?)]}", rune(s[trim-1])) {
			trim--
		}
		b.WriteString(s[pos:loc[0]])
		b.WriteString(redactURL(s[loc[0]:trim]))
		b.WriteString(s[trim:end])
		pos = end
	}
	b.WriteString(s[pos:])
	return b.String()
}

func redactURL(u string) string {
	schemeEnd := strings.Index(u, "://") + 3
	rest := u[schemeEnd:]
	// Authority ends at the first /, ? or #.
	authEnd := len(rest)
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		authEnd = i
	}
	authority, tail := rest[:authEnd], rest[authEnd:]
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		authority = mask + authority[at:]
	}
	// Split tail into path / query / fragment.
	fragment := ""
	if i := strings.Index(tail, "#"); i >= 0 {
		fragment, tail = tail[i+1:], tail[:i]
		if strings.Contains(fragment, "=") {
			fragment = maskParams(fragment)
		} else if len(fragment) >= 20 && isOpaque(fragment) {
			fragment = mask
		}
		fragment = "#" + fragment
	}
	query := ""
	path := tail
	if i := strings.Index(tail, "?"); i >= 0 {
		path, query = tail[:i], "?"+maskParams(tail[i+1:])
	}
	return u[:schemeEnd] + authority + maskPathSegments(path) + query + fragment
}

// maskParams masks every parameter value, keeping names and
// separators (& and ;). A bare long parameter with no name
// is a token wearing a trench coat: mask it whole. Empty
// values stay empty (nothing to hide, and "token=" in a log
// is itself the diagnostic).
func maskParams(q string) string {
	var b strings.Builder
	b.Grow(len(q))
	start := 0
	flush := func(part string) {
		name, value, ok := strings.Cut(part, "=")
		switch {
		case ok && value != "":
			b.WriteString(name + "=" + mask)
		case ok:
			b.WriteString(part)
		case len(part) >= 16:
			b.WriteString(mask)
		default:
			b.WriteString(part)
		}
	}
	for i := 0; i < len(q); i++ {
		if q[i] == '&' || q[i] == ';' {
			flush(q[start:i])
			b.WriteByte(q[i])
			start = i + 1
		}
	}
	flush(q[start:])
	return b.String()
}

// maskPathSegments masks path segments that look like
// embedded credentials: >= 48 chars of opaque alphabet, no
// dot (file names keep theirs), letters and digits mixed,
// or a >= 32-char pure-hex segment (isHexToken). Provider
// item IDs (Drive ~44 chars, base64url) stay visible.
func maskPathSegments(path string) string {
	if len(path) < 32 {
		return path
	}
	parts := strings.Split(path, "/")
	for i, p := range parts {
		if (len(p) >= 48 && isOpaque(p)) || isHexToken(p) {
			parts[i] = mask
		}
	}
	return strings.Join(parts, "/")
}

// isHexToken reports whether a path segment is a pure-hex
// string of >= 32 chars (128 bits): a token, not a name.
// Provider item IDs are base64url (mixed case, - and _), file
// names carry a dot or a prefix, UUIDs carry hyphens — none
// of those match.
func isHexToken(p string) bool {
	if len(p) < 32 {
		return false
	}
	for _, r := range p {
		isDigit := r >= '0' && r <= '9'
		isLower := r >= 'a' && r <= 'f'
		isUpper := r >= 'A' && r <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

// isOpaque reports whether v is one unbroken credential-
// shaped string: base64url-ish alphabet, letter+digit mix.
func isOpaque(v string) bool {
	letter, digit := false, false
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z':
			letter = true
		case r >= '0' && r <= '9':
			digit = true
		case strings.ContainsRune("_~%+=-", r):
		default:
			return false
		}
	}
	return letter && digit
}

// maxBufferedLine caps the partial-line buffer. The standard
// logger always terminates lines, so this only guards
// against a writer that never sends '\n': past the cap the
// buffered chunk is flushed (redacted) rather than growing
// without bound. A credential split exactly across that
// 1MiB boundary could leak a fragment — accepted, versus
// unbounded memory in a logging path.
const maxBufferedLine = 1 << 20

// Writer is an io.Writer that redacts complete lines before
// passing them to the underlying writer. Input may split a
// line (or a credential) across any number of Write calls;
// a partial line is held until its '\n' arrives or Flush is
// called. Safe for concurrent use; writes to the underlying
// writer are serialized, so wrapping an io.MultiWriter also
// keeps its branches from interleaving mid-line.
type Writer struct {
	mu  sync.Mutex
	w   io.Writer
	buf []byte // partial line, no '\n' yet
}

// NewWriter wraps w with line-buffered redaction.
func NewWriter(w io.Writer) *Writer {
	return &Writer{w: w}
}

// Write buffers p, redacts and forwards every complete line
// in it, and holds the trailing partial line. It reports
// len(p) consumed even when the underlying writer fails
// (the error is still returned): the bytes were accepted
// into the buffer, and a short count would make callers
// like log retry the same line into a second copy.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	var err error
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := string(w.buf[:i])
		w.buf = append(w.buf[:0], w.buf[i+1:]...)
		if _, e := io.WriteString(w.w, Redact(line)+"\n"); e != nil && err == nil {
			err = e
		}
	}
	if len(w.buf) > maxBufferedLine {
		if _, e := io.WriteString(w.w, Redact(string(w.buf))); e != nil && err == nil {
			err = e
		}
		w.buf = w.buf[:0]
	}
	return len(p), err
}

// Flush forwards any held partial line (redacted, no newline
// added). The standard logger never leaves one — log.Output
// appends '\n' — so this is for shutdown paths and tests.
func (w *Writer) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) == 0 {
		return nil
	}
	_, err := io.WriteString(w.w, Redact(string(w.buf)))
	w.buf = w.buf[:0]
	return err
}
