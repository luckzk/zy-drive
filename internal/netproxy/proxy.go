// SPDX-License-Identifier: MPL-2.0
// Package netproxy owns every outbound HTTP proxy decision in ZyDrive.
//
// Why it exists (2026-11-25, Dropbox one-click): the browser authorizes
// fine (it uses the macOS system proxy), but the Go backend's token
// exchange failed with a network error. The first guess was "Go does
// not read the macOS system proxy" — Go's ProxyFromEnvironment only
// reads HTTP_PROXY/HTTPS_PROXY/NO_PROXY env vars, never the system
// settings. But the user then ran with those env vars set and it still
// failed, and curl proved why: `curl -x http://127.0.0.1:7890` got
// "Failed to connect to 127.0.0.1 port 7890" — there was no proxy
// listening on 7890 at all. The app DID use the proxy; the proxy
// itself was down. So this package does three things, in order:
//  1. Route every outbound request through one shared transport
//     (env vars are honoured — nothing in the codebase overrides
//     http.DefaultTransport, so DefaultClient already did that, but
//     now it is explicit and testable).
//  2. Read the macOS system proxy (scutil --proxy, incl. PAC) so the
//     backend follows the same proxy the browser uses.
//  3. Diagnose failures precisely instead of a generic "network
//     problem": proxy itself unreachable, proxy reached but the
//     target failed, or direct connection blocked — see ClassifyError.
//
// The shared transport reads the current Config on every request, so
// Configure takes effect immediately — no restart, no client rebuild.
//
// One trap this package deliberately avoids: net/http's
// ProxyFromEnvironment caches the env config on first use, so later
// env changes are silently ignored. The env fallback below reads
// through golang.org/x/net/http/httpproxy.FromEnvironment() on every
// call instead, which re-reads os.Getenv each time.
package netproxy

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// Mode selects where the proxy comes from.
type Mode string

const (
	// ModeSystem (default): use the macOS system proxy when one is
	// detected, otherwise fall back to the HTTP(S)_PROXY env vars.
	ModeSystem Mode = "system"
	// ModeManual: use the HTTP / SOCKS5 address from Config.
	ModeManual Mode = "manual"
	// ModeDirect: no proxy at all, even if env vars are set.
	ModeDirect Mode = "direct"
)

// Config is the whole proxy setting. HTTP is an HTTP proxy address
// ("host:port" or "http://host:port"); SOCKS5 is a SOCKS5 address
// ("host:port" or "socks5://host:port"). Either may be empty.
type Config struct {
	Mode   Mode
	HTTP   string
	SOCKS5 string
}

// DefaultConfig is what a fresh install gets: follow the system.
func DefaultConfig() Config { return Config{Mode: ModeSystem} }

// NormalizeAddr validates a manual proxy address and returns it with
// an explicit scheme ("http://host:port" or "socks5://host:port").
// Empty input returns "" with no error (means "not set").
func NormalizeAddr(raw, scheme string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if !strings.Contains(raw, "://") {
		raw = scheme + "://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("netproxy: 代理地址 %q 解析失败: %v", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" {
		return "", fmt.Errorf("netproxy: 代理地址 %q 的协议不受支持（只支持 http/https/socks5）", raw)
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || host == "" || port == "" {
		return "", fmt.Errorf("netproxy: 代理地址 %q 要写成 主机:端口（例如 127.0.0.1:7890）", raw)
	}
	if n, err := net.LookupPort("tcp", port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("netproxy: 代理地址 %q 的端口无效", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

// Validate checks a Config the same way SaveSettings does.
func (c Config) Validate() error {
	switch c.Mode {
	case ModeSystem, ModeManual, ModeDirect:
	default:
		return fmt.Errorf("netproxy: 未知的代理模式 %q", c.Mode)
	}
	if c.Mode == ModeManual {
		httpAddr, err := NormalizeAddr(c.HTTP, "http")
		if err != nil {
			return err
		}
		socksAddr, err := NormalizeAddr(c.SOCKS5, "socks5")
		if err != nil {
			return err
		}
		if httpAddr == "" && socksAddr == "" {
			return fmt.Errorf("netproxy: 手动代理请至少填一个地址（HTTP 或 SOCKS5）")
		}
	}
	return nil
}

// SystemProxy is what the OS reports (darwin: scutil --proxy).
// Detected is false when no proxy is configured at all.
type SystemProxy struct {
	Detected bool
	HTTP     string // "http://host:port" or ""
	HTTPS    string // "http://host:port" or ""
	SOCKS5   string // "socks5://host:port" or ""
	PACURL   string // the PAC URL when ProxyAutoConfig is on
	PACProxy string // proxy extracted from the PAC file, "" when none/unparseable
	PACError string // why the PAC could not be used, "" when n/a
	Error    string // detection itself failed, "" when ok
}

// resolved is the effective proxy for one request: the proxy URL to
// use (nil = direct) and where it came from, for logs and errors.
type resolved struct {
	proxy *url.URL
	via   string // "manual" | "system" | "env" | "none"
}

var (
	mu      sync.RWMutex
	current = DefaultConfig()

	// sysMu guards the scutil cache (a subprocess call; re-detecting
	// on every request would fork on every request).
	sysMu    sync.Mutex
	sysCache *SystemProxy

	// sharedTransport is built once; its Proxy func and DialContext
	// read Current() on every request, so Configure applies at once.
	// Per-config transports (TransportFor) are built by the same
	// buildTransport with a fixed config instead.
	sharedTransport = buildTransport(Current, false)

	// sharedForceIPv4Transport is the IPv4-pinned twin of
	// sharedTransport (TransportOrSharedForceIPv4 zero config).
	// It is a singleton for the same reason: a fresh transport
	// per call would each keep its own idle pool that Configure
	// cannot close on a proxy switch, so a kept-alive connection
	// dialled through the old proxy could be reused under the
	// new config.
	sharedForceIPv4Transport = buildTransport(Current, true)
)

// closeLiveIdleConns drops every idle connection on the two
// transports that follow Configure live. A proxy switch must
// not let the next request reuse a kept-alive connection that
// was dialled through the previous proxy (or direct): the
// pool key only distinguishes proxies the Proxy func reports,
// and a connection checked out before the switch returns to
// the pool after it. Closing idle conns at switch time plus
// reporting SOCKS5 through the Proxy func (see proxyFuncFor,
// so the pool key carries the SOCKS5 address too) makes new
// requests dial through the new proxy. In-flight requests are
// untouched — CloseIdleConnections only closes idle conns.
// Fixed per-mount transports (TransportFor) deliberately keep
// their config and pool until the mount is rebuilt.
func closeLiveIdleConns() {
	sharedTransport.CloseIdleConnections()
	sharedForceIPv4Transport.CloseIdleConnections()
}

// Configure replaces the proxy config; it takes effect immediately
// for all clients built on Transport() — no restart. An invalid
// config keeps the previous one and returns the error, so a typo
// never kills networking. A changed config also closes idle
// connections on the live transports (see closeLiveIdleConns):
// without that, keep-alive reuse would silently keep sending
// new requests through the previous proxy.
func Configure(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if cfg.Mode == ModeManual {
		httpAddr, _ := NormalizeAddr(cfg.HTTP, "http")
		socksAddr, _ := NormalizeAddr(cfg.SOCKS5, "socks5")
		cfg.HTTP, cfg.SOCKS5 = httpAddr, socksAddr
	}
	mu.Lock()
	changed := current != cfg
	current = cfg
	mu.Unlock()
	if changed {
		closeLiveIdleConns()
	}
	return nil
}

// Current returns the active config.
func Current() Config {
	mu.RLock()
	defer mu.RUnlock()
	return current
}

// Transport returns the shared RoundTripper every outbound client
// must use.
func Transport() http.RoundTripper { return sharedTransport }

// TransportFor returns a fresh transport bound to one proxy config
// (v0.18.0, per-mount proxy): unlike Transport() it does NOT follow
// later Configure calls — the config is fixed at build time, so a
// mount built under one proxy keeps using it until it is rebuilt.
// Built from the same code as the shared transport, never a
// second implementation: buildTransport is parameterized by where
// the config comes from.
func TransportFor(cfg Config) *http.Transport {
	return buildTransport(func() Config { return cfg }, false)
}

// NewClient returns an *http.Client on the shared transport.
func NewClient(timeoutSeconds int) *http.Client {
	return &http.Client{Transport: Transport(), Timeout: time.Duration(timeoutSeconds) * time.Second}
}

// NewClientFor returns an *http.Client on a transport bound to one
// proxy config (see TransportFor). A zero config means "not set":
// it falls back to the shared live transport, so drivers built
// without a per-mount proxy keep following Configure immediately,
// exactly as before v0.18.0.
func NewClientFor(cfg Config, timeoutSeconds int) *http.Client {
	if cfg == (Config{}) {
		return NewClient(timeoutSeconds)
	}
	return &http.Client{Transport: TransportFor(cfg), Timeout: time.Duration(timeoutSeconds) * time.Second}
}

// TransportOrShared returns TransportFor(cfg) when cfg is set, else
// the shared live transport (same zero-config rule as
// NewClientFor). Direct-Transport call sites (MEGA, the
// authTransport wrappers) use this so a mount without its own proxy
// keeps the old live-global behaviour.
func TransportOrShared(cfg Config) http.RoundTripper {
	if cfg == (Config{}) {
		return Transport()
	}
	return TransportFor(cfg)
}

// TransportOrSharedForceIPv4 is TransportOrShared with direct dials
// forced to IPv4 ("tcp4"). It exists for cloud189 (天翼云盘,
// 2026-12-20): from an overseas Agent the IPv6 route back to the
// domestic 189 endpoints was far slower than IPv4, so the driver
// pins direct connections to IPv4. Proxying is untouched: dialling
// the proxy itself keeps the original network (a local proxy may
// listen on ::1, and a proxy hostname must resolve however it
// resolves), an HTTP proxy still receives the target hostname in
// CONNECT, and SOCKS5 still hands the hostname to the proxy —
// target resolution stays with the proxy in both cases. Only a
// direct dial to a non-loopback hostname/IPv4 literal becomes
// tcp4. Unlike TransportOrShared the zero-config case cannot
// return the shared transport (that one is not IPv4-pinned), so
// it returns the shared IPv4-pinned transport, which still
// reads Current() per request, follows Configure live, and has
// its idle pool closed on a proxy switch like the shared one.
func TransportOrSharedForceIPv4(cfg Config) http.RoundTripper {
	if cfg == (Config{}) {
		return sharedForceIPv4Transport
	}
	return buildTransport(func() Config { return cfg }, true)
}

// ProxyForURL reports which proxy (if any) a request to target would
// use, and where it came from. Safe to log: a proxy URL with userinfo
// is stripped to host only by resolve.
func ProxyForURL(target string) (proxyAddr, via string) {
	return ProxyForURLWith(Current(), target)
}

// ProxyForURLWith is ProxyForURL under one given config instead of
// the current global one (v0.18.0: proxy tests and per-mount
// diagnostics report the proxy the mount actually uses).
func ProxyForURLWith(cfg Config, target string) (proxyAddr, via string) {
	u, err := url.Parse(target)
	if err != nil {
		return "", "none"
	}
	r := resolve(cfg, u)
	if r.proxy == nil {
		return "", "none"
	}
	return r.proxy.Host, r.via
}

// resolve picks the proxy for one URL under cfg.
func resolve(cfg Config, target *url.URL) resolved {
	if isLoopback(target.Hostname()) {
		return resolved{via: "none"}
	}
	switch cfg.Mode {
	case ModeDirect:
		return resolved{via: "none"}
	case ModeManual:
		if cfg.HTTP != "" && (target.Scheme == "http" || target.Scheme == "https") {
			if u, err := url.Parse(cfg.HTTP); err == nil {
				return resolved{proxy: u, via: "manual"}
			}
		}
		// SOCKS5 (alone, or for a non-http(s) scheme) is reported
		// as a socks5:// proxy URL; net/http dials it natively
		// (see proxyFuncFor for why it must go through Proxy).
		if cfg.SOCKS5 != "" {
			if u, err := url.Parse(cfg.SOCKS5); err == nil {
				return resolved{proxy: u, via: "manual"}
			}
		}
		return resolved{via: "none"}
	default: // ModeSystem
		sys := detectSystem()
		if sys.Detected {
			if target.Scheme == "http" && sys.HTTP != "" {
				if u, err := url.Parse(sys.HTTP); err == nil {
					return resolved{proxy: u, via: "system"}
				}
			}
			if target.Scheme == "https" && sys.HTTPS != "" {
				if u, err := url.Parse(sys.HTTPS); err == nil {
					return resolved{proxy: u, via: "system"}
				}
			}
			if sys.SOCKS5 != "" {
				if u, err := url.Parse(sys.SOCKS5); err == nil {
					return resolved{proxy: u, via: "system"}
				}
			}
			// A system proxy is configured but has no entry for
			// this scheme: fall through to the env vars rather
			// than going direct silently.
		}
		if p, err := httpproxy.FromEnvironment().ProxyFunc()(target); err == nil && p != nil {
			return resolved{proxy: p, via: "env"}
		}
		return resolved{via: "none"}
	}
}

// proxyFuncFor is the http.Transport Proxy hook under one config.
// The shared transport passes Current() on every request, so
// Configure applies immediately; a TransportFor transport passes
// its fixed config instead.
//
// SOCKS5 is reported here as a socks5:// URL, which net/http
// dials natively (target hostname handed to the proxy
// unresolved). It used to be routed inside DialContext with a
// nil Proxy instead — but then the transport's idle-pool key
// carried no proxy at all, so after a proxy switch a kept-alive
// connection dialled through the old SOCKS5 (or direct) was
// reused under the new config, silently bypassing it. With the
// socks5:// URL in the pool key, a switch to a different proxy
// (or to/from direct) can never reuse the old connection; this
// also covers transports cloned from the shared one, whose
// pools Configure cannot close directly.
func proxyFuncFor(cfg Config, req *http.Request) (*url.URL, error) {
	r := resolve(cfg, req.URL)
	if r.proxy == nil {
		return nil, nil
	}
	if r.via == "env" {
		// ProxyFromEnvironment already applies NO_PROXY.
		return r.proxy, nil
	}
	if noProxyMatch(req.URL.Hostname()) {
		return nil, nil
	}
	return r.proxy, nil
}

// buildTransport clones the default transport and wires the proxy.
// getCfg supplies the config per request: Current for the shared
// transport, a fixed config for TransportFor.
func buildTransport(getCfg func() Config, forceIPv4 bool) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// Keep cloud connections warm between small operations:
	// the default 90s idle timeout means opening a mounted
	// file a few minutes after the last one redoes TCP+TLS
	// (through the proxy, when configured) before the first
	// byte — the 「首次连接慢」 feel. 10 minutes of idle
	// keepalive costs a few sockets per host.
	t.IdleConnTimeout = 10 * time.Minute
	t.MaxIdleConnsPerHost = 4
	t.Proxy = func(req *http.Request) (*url.URL, error) { return proxyFuncFor(getCfg(), req) }
	t.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialContextFor(getCfg(), forceIPv4, nil, ctx, network, address)
	}
	return t
}

// dialFunc is the direct-dial seam (nil = net.Dialer); tests inject
// a recorder to assert which network each path dials with.
type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

func (f dialFunc) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if f != nil {
		return f(ctx, network, address)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, address)
}

// dialContextFor dials whatever address the transport hands it:
// the target itself for a direct connection, or the proxy's own
// host:port when the Proxy func reported an HTTP or SOCKS5 proxy
// (net/http then speaks CONNECT / the SOCKS5 handshake over the
// returned conn, handing the target hostname to the proxy).
// Loopback targets are always dialled direct (OAuth listener,
// Agent API; resolve never proxies them).
//
// forceIPv4 (cloud189, see TransportOrSharedForceIPv4) rewrites a
// direct "tcp" dial to "tcp4", with three exemptions, each of
// which would break or defeat proxying if forced: loopback (a
// local proxy on ::1), the proxy's own host:port (the dial the
// transport makes to reach an HTTP/SOCKS5 proxy — the target
// hostname travels inside CONNECT / the SOCKS5 request and
// resolves at the proxy), and IPv6 literals (tcp4 cannot dial
// them at all).
func dialContextFor(cfg Config, forceIPv4 bool, dial dialFunc, ctx context.Context, network, address string) (net.Conn, error) {
	host, _, splitErr := net.SplitHostPort(address)
	if splitErr == nil && isLoopback(host) {
		return dial.dial(ctx, network, address)
	}
	if forceIPv4 && network == "tcp" && splitErr == nil && !isProxyAddress(cfg, address) {
		if ip := net.ParseIP(host); ip == nil || ip.To4() != nil {
			network = "tcp4"
		}
	}
	return dial.dial(ctx, network, address)
}

// isProxyAddress reports whether address is one of the proxy
// endpoints this config could send the transport to. The
// transport dials the proxy host itself, and that dial must not
// be IPv4-pinned (see dialContextFor). Candidates cover manual,
// system and env proxies; exempting a candidate that turns out
// to be a direct target only loses the IPv4 pin for that one
// host, never connectivity.
func isProxyAddress(cfg Config, address string) bool {
	for _, candidate := range proxyCandidates(cfg) {
		if strings.EqualFold(candidate, address) {
			return true
		}
	}
	return false
}

func proxyCandidates(cfg Config) []string {
	var out []string
	add := func(raw string) {
		if raw == "" {
			return
		}
		if !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			out = append(out, u.Host)
		}
	}
	switch cfg.Mode {
	case ModeManual:
		add(cfg.HTTP)
		add(cfg.SOCKS5)
	case ModeSystem:
		if sys := detectSystem(); sys.Detected {
			add(sys.HTTP)
			add(sys.HTTPS)
			add(sys.SOCKS5)
		}
		env := httpproxy.FromEnvironment()
		add(env.HTTPProxy)
		add(env.HTTPSProxy)
	}
	return out
}

// detectSystem returns the cached OS proxy detection.
func detectSystem() *SystemProxy {
	sysMu.Lock()
	defer sysMu.Unlock()
	if sysCache == nil {
		sysCache = detectSystemOS()
	}
	return sysCache
}

// RefreshSystem clears the detection cache so the next request
// re-runs scutil (used after the user changes the system proxy).
// Idle connections are closed too: the system proxy may now be
// a different one (or gone), and kept-alive connections dialled
// through the old one must not serve new requests.
func RefreshSystem() {
	sysMu.Lock()
	sysCache = nil
	sysMu.Unlock()
	closeLiveIdleConns()
}

// DetectSystem exposes the OS detection for the Settings page.
func DetectSystem() *SystemProxy { return detectSystem() }

// isLoopback reports whether host is localhost / loopback. Loopback
// is never proxied — the OAuth loopback listener and the Agent API
// both live there.
func isLoopback(host string) bool {
	if host == "localhost" || host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// noProxyMatch applies NO_PROXY / no_proxy to a hostname (exact,
// suffix ".example.com", "*" and host:port entries). Only consulted
// for explicit (manual/system) proxies; ProxyFromEnvironment does
// its own NO_PROXY handling for the env path.
func noProxyMatch(host string) bool {
	for _, raw := range []string{os.Getenv("NO_PROXY"), os.Getenv("no_proxy")} {
		for _, entry := range strings.Split(raw, ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			if entry == "*" {
				return true
			}
			if h, _, err := net.SplitHostPort(entry); err == nil {
				entry = h
			}
			if strings.EqualFold(entry, host) || strings.HasSuffix(strings.ToLower(host), "."+strings.ToLower(entry)) {
				return true
			}
		}
	}
	return false
}

// RouteDescription summarises how a request to target would be
// routed under cfg (zero cfg = the current global config), for
// [ext-play] diagnostics: download host only, never the signed
// URL, proxy host only, never credentials.
func RouteDescription(cfg Config, target string) string {
	if cfg == (Config{}) {
		cfg = Current()
	}
	host := ""
	if u, err := url.Parse(target); err == nil {
		host = u.Host
	}
	addr, via := ProxyForURLWith(cfg, target)
	if addr == "" {
		return fmt.Sprintf("host=%s proxy=none via=%s", host, via)
	}
	return fmt.Sprintf("host=%s proxy=%s via=%s", host, addr, via)
}
