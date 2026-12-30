// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/auth"
	"github.com/luckzk/zy-drive/internal/domain"
)

// oauth.go — the desktop OAuth Authorization Code flow for Dropbox,
// Google Drive, Drime, OneDrive, Box and pCloud.
//
// Flow (A, loopback callback first, manual paste as fallback):
//   1. BeginOAuth starts a temporary HTTP listener on 127.0.0.1
//      with a RANDOM port (never a fixed one) that lives only for
//      this one authorization, and builds the authorize URL with
//      redirect_uri=http://localhost:<random-port> (no path).
//      EXCEPTION — Box and pCloud require an EXACT redirect-URI
//      match, so they listen on a FIXED port instead (Box 57103,
//      pCloud 57104; the registration guides register exactly
//      http://localhost:<that port>). A fixed-port bind failure
//      is a plain error naming the port — there is no random-port
//      fallback, because the provider would reject the URI.
//      The browser authorizes and jumps back to the loopback
//      address; the listener validates `state`, catches the `code`,
//      answers a small "授权成功，可以关掉这个页面" page and
//      closes itself immediately. The frontend polls
//      PollOAuthCallback and, once the code lands, exchanges it
//      automatically — the user never copies a code by hand.
//   2. If the browser does not jump back (loopback blocked, the
//      listener could not bind, the user closed the tab), the code
//      is still visible in the browser address bar: the wizard
//      keeps the manual paste box and "换取 Token" button, and the
//      poll gives up after the wait with a plain-language message
//      ("浏览器没有跳回，请复制地址栏里的 code 粘贴到下面").
//      The paste fallback covers a failed delivery, not a rejected
//      redirect URI: if the provider itself answers
//      invalid_redirect_uri, its error page names the URI —
//      register exactly what it shows in the app console and
//      retry.
//
// Redirect URI registration (once per app, in the provider's
// console): register the bare loopback URI `http://localhost`
// (no port). Google and Microsoft accept any port on loopback
// for native/desktop clients (RFC 8252 §7.3); Dropbox accepts a
// bare `http://localhost` registration with a runtime port —
// the loopback form in its OAuth guide. The exchange must send
// the SAME redirect_uri the authorize URL carried, so the
// per-flow URI is stored with the state (not a constant).
//
// Why no bundled client secret: there is no shipped shared
// secret. The builtin one-click flow (B, internal/app/
// builtin_oauth.go) uses public clients + PKCE only — no secret
// is ever sent for those. Self-built apps (advanced fold) may
// still fill in a secret; ExchangeCode sends it only when
// non-empty. Pasting a refresh/access token directly stays
// available as a fallback for users who already have one.
//
// PKCE (RFC 7636, S256) is on for ALL four providers now, not
// just Drime/OneDrive: a public client (the builtin ZyDrive app)
// has no secret to send, and PKCE is the proof of possession
// instead. Sending a code_verifier alongside a client secret is
// accepted by all four token endpoints, so self-built apps keep
// working unchanged.
//
// Drime specifics (docs 2026-11-17): desktop apps are public
// clients, NO client secret is ever sent (Drime refuses one);
// the code is valid for 60 seconds and works once; the user must
// create the Drime application with "The whole Drive" access.
// OneDrive (Microsoft identity platform) is the same shape:
// public client ("Mobile and desktop applications"), PKCE S256,
// no secret; scopes Files.ReadWrite.All + offline_access, and
// the "common" tenant accepts personal and work/school accounts.
//
// Box specifics (developer.box.com): the authorize URL needs
// scope root_readwrite; the code exchange needs a Client Secret,
// so even a built-in Client ID could never one-click — Box is
// own-app only (the wizard says so). The redirect URI must match
// exactly, hence the fixed loopback port 57103. Box's token
// endpoint accepts the PKCE-less exchange (no code_challenge is
// sent); the scopes and the secret are the proof instead.
//
// pCloud specifics (docs.pcloud.com): TWO data centers — US
// (api.pcloud.com, authorize at my.pcloud.com) and EU
// (eapi.pcloud.com, authorize at e.pcloud.com). The wizard lets
// the user pick 自动 / 美国 / 欧洲 (BeginOAuth's region
// argument): 自动 authorizes on the US endpoint and the driver
// later probes both hosts; an EU account whose US token exchange
// fails gets a plain message telling the user to pick 欧洲
// explicitly. The authorize URL carries NO scope parameter and
// NO PKCE challenge; the token endpoint needs a Client Secret,
// so pCloud is own-app only, like Box. The redirect URI must
// match exactly, hence the fixed loopback port 57104. pCloud
// DROPS the state parameter on the callback (rclone documents
// this): the handler tolerates a missing state when exactly one
// pending flow exists and it is a pCloud flow — an ambiguous
// multi-flow callback still gets the error page.

type oauthProvider struct {
	authEndpoint string
	tokenURL     string
	scopes       []string
	extra        map[string]string // extra authorize-query params
	pkce         bool              // PKCE (RFC 7636, S256); on for every provider now
	// fixedPort is the loopback port this provider's redirect URI
	// is registered on. 0 = random port per flow (the default);
	// non-zero = Box/pCloud, whose redirect URIs must match
	// exactly (see the file header).
	fixedPort int
	// authEndpointEU / tokenURLEU are the EU data-center
	// endpoints (pCloud only; empty for everyone else).
	authEndpointEU string
	tokenURLEU     string
}

var oauthProviders = map[domain.ProviderKind]oauthProvider{
	domain.ProviderDropbox: {
		authEndpoint: "https://www.dropbox.com/oauth2/authorize",
		tokenURL:     "https://api.dropboxapi.com/oauth2/token",
		// account_info.read is NOT a file scope — but
		// /2/users/get_space_usage requires it (Dropbox docs:
		// "Get account and space usage | account_info.read").
		// Without it the token lists files fine and capacity
		// fails with 403 missing_scope, which is exactly the
		// "容量暂不可用" the user saw on 0.8.4 (the scope was
		// missing both here and in the App Console's
		// Permissions). Adding it here only affects NEW
		// authorizations: an existing token never gains a scope,
		// so the user must re-authorize after this lands.
		scopes: []string{"files.metadata.read", "files.content.read", "files.content.write", "files.metadata.write", "account_info.read"},
		extra:  map[string]string{"token_access_type": "offline"},
		pkce:   true,
	},
	domain.ProviderDrive: {
		authEndpoint: "https://accounts.google.com/o/oauth2/v2/auth",
		tokenURL:     "https://oauth2.googleapis.com/token",
		scopes:       []string{"https://www.googleapis.com/auth/drive"},
		extra:        map[string]string{"access_type": "offline", "prompt": "consent"},
		pkce:         true,
	},
	domain.ProviderDrime: {
		authEndpoint: "https://app.drime.cloud/oauth/authorize",
		tokenURL:     "https://app.drime.cloud/oauth/token",
		scopes:       []string{"files.read", "files.write", "folders.read", "folders.write", "sharing.read", "sharing.write"},
		pkce:         true,
	},
	domain.ProviderOneDrive: {
		authEndpoint: "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
		tokenURL:     "https://login.microsoftonline.com/common/oauth2/v2.0/token",
		// Files.ReadWrite.All is the file access; offline_access is
		// what makes Microsoft issue a refresh token at all.
		// Personal and work/school accounts both work ("common").
		scopes: []string{"Files.ReadWrite.All", "offline_access"},
		pkce:   true,
	},
	domain.ProviderSharePoint: {
		// SharePoint is work/school only: the "organizations"
		// tenant refuses personal Microsoft accounts up
		// front instead of letting one authorize and then
		// fail to list sites. Sites.Read.All is the least
		// privilege for tenant search / get-by-path /
		// followed sites (some tenants refuse the search
		// with only ReadWrite consented), Sites.ReadWrite.All
		// covers library file access; both are added ONLY
		// here, so
		// existing OneDrive mounts and personal-account
		// authorizations never see it (no re-consent, no
		// admin-consent surprise on the OneDrive path).
		// Token refresh redeems at the same organizations
		// endpoint (driver default, sharePointTokenURL).
		authEndpoint: "https://login.microsoftonline.com/organizations/oauth2/v2.0/authorize",
		tokenURL:     "https://login.microsoftonline.com/organizations/oauth2/v2.0/token",
		scopes:       []string{"Files.ReadWrite.All", "Sites.Read.All", "Sites.ReadWrite.All", "offline_access"},
		pkce:         true,
	},
	domain.ProviderBox: {
		authEndpoint: "https://account.box.com/api/oauth2/authorize",
		tokenURL:     "https://api.box.com/oauth2/token",
		// root_readwrite is the whole-drive scope the app must
		// also have configured in the Box console. The exchange
		// needs a Client Secret (own-app only — no one-click),
		// so PKCE is off: the secret is the authentication.
		scopes:    []string{"root_readwrite"},
		pkce:      false,
		fixedPort: 57103,
	},
	domain.ProviderPCloud: {
		authEndpoint:   "https://my.pcloud.com/oauth2/authorize",
		tokenURL:       "https://api.pcloud.com/oauth2/token",
		authEndpointEU: "https://e.pcloud.com/oauth2/authorize",
		tokenURLEU:     "https://eapi.pcloud.com/oauth2_token",
		// No scope parameter on the authorize URL, no PKCE, and
		// the exchange needs a Client Secret (own-app only).
		pkce:      false,
		fixedPort: 57104,
	},
}

// oauthPending is one in-flight authorization: the state the
// exchange must present, the PKCE verifier, the per-flow loopback
// redirect URI, and — once the browser jumps back — the caught
// code. Single-use on SUCCESS: a successful exchange deletes
// the state so a captured code URL cannot be replayed. A FAILED
// exchange keeps the state (same verifier + redirect_uri) so the
// same code can be retried inside the 10-minute expiry —
// deleting it first used to burn the flow on any token-endpoint
// failure and the retry then died with a misleading "链接已失效"
// (fixed 2026-11-25, Dropbox one-click). The listener is closed
// as soon as the code lands (or when the flow expires / is
// cancelled); the pending entry itself lives until the exchange
// consumes it or it expires, so PollOAuthCallback can keep
// reading the outcome.
type oauthPending struct {
	expiry      time.Time
	verifier    string              // PKCE code_verifier ("" when the provider has PKCE off)
	redirectURI string              // http://localhost:<port>, this flow only
	code        string              // set by the callback handler
	codeErr     string              // provider-side error (e.g. access_denied)
	provider    domain.ProviderKind // which provider this flow belongs to
	region      string              // pCloud region: "auto" | "us" | "eu" ("" = auto)
	done        chan struct{}
	listener    net.Listener
	server      *http.Server
	closeOnce   sync.Once
}

func (p *oauthPending) closeListener() {
	p.closeOnce.Do(func() {
		if p.server != nil {
			// Close (not Shutdown): the response has already been
			// written by the time this runs; there is nothing left
			// to drain, and the port must be freed at once.
			_ = p.server.Close()
		}
		// Close the listener directly too: server.Close only
		// frees listeners Serve has already registered, and the
		// Serve goroutine may not have run yet when this is
		// called (CancelOAuth right after BeginOAuth) — then the
		// port would leak until the flow expired. Closing the
		// listener is idempotent with Serve's own tracking.
		if p.listener != nil {
			_ = p.listener.Close()
		}
	})
}

var (
	oauthMu     sync.Mutex
	oauthStates = map[string]*oauthPending{}
)

// OAuthStart is what BeginOAuth returns: the URL to open + the state
// the exchange (or the poll) must present back.
type OAuthStart struct {
	AuthURL string `json:"authUrl"`
	State   string `json:"state"`
}

// OAuthTokens is what ExchangeOAuthCode returns: the tokens the wizard
// puts into the AddMount form (memory only until AddMount saves).
type OAuthTokens struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken,omitempty"`
}

// OAuthCallbackResult is what PollOAuthCallback returns. Status is
// one of "waiting" (browser has not jumped back yet), "done"
// (code caught, ready to exchange), "error" (the provider refused,
// e.g. access_denied — Message carries it in plain language) or
// "expired" (unknown / used / timed-out state).
type OAuthCallbackResult struct {
	Status  string `json:"status"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// BeginOAuth builds the authorize URL for a provider and starts the
// one-shot loopback listener that will catch the code. The user
// opens the URL in their own browser; no token is involved yet.
// region is the pCloud region ("auto" | "us" | "eu"); it is
// ignored for every other provider. "auto" authorizes on the US
// endpoint and the driver later probes both hosts (see the pCloud
// driver); an EU account whose US token exchange fails gets a
// plain message telling the user to pick 欧洲 explicitly.
func (a *App) BeginOAuth(provider domain.ProviderKind, clientID, region string) (*OAuthStart, error) {
	p, ok := oauthProviders[provider]
	if !ok {
		return nil, fmt.Errorf("app: %s 不支持 OAuth 授权流程", provider)
	}
	if strings.TrimSpace(clientID) == "" {
		return nil, fmt.Errorf("app: 需要先填 OAuth 应用的 Client ID")
	}
	state, err := auth.NewState()
	if err != nil {
		return nil, err
	}
	// PKCE only when the provider uses it (Box/pCloud do not):
	// a verifier is generated only then, and ExchangeCode only
	// sends code_verifier when it is non-empty — so a
	// PKCE-less provider never sees a stray verifier.
	var verifier string
	if p.pkce {
		verifier, err = auth.NewPKCEVerifier()
		if err != nil {
			return nil, err
		}
	}
	// One-shot loopback listener: 127.0.0.1 only (never 0.0.0.0).
	// Default: a random port, minted per flow, carried in the
	// authorize URL. Box/pCloud: a FIXED port (their redirect
	// URIs must match exactly); a bind failure there is a plain
	// error naming the port, with no random-port fallback — the
	// provider would reject any other URI.
	pending := &oauthPending{
		expiry:   time.Now().Add(10 * time.Minute),
		verifier: verifier,
		provider: provider,
		region:   strings.ToLower(strings.TrimSpace(region)),
		done:     make(chan struct{}),
	}
	if pending.region == "" {
		pending.region = "auto"
	}
	listenAddr := "127.0.0.1:0"
	if p.fixedPort > 0 {
		listenAddr = fmt.Sprintf("127.0.0.1:%d", p.fixedPort)
	}
	if ln, err := net.Listen("tcp", listenAddr); err == nil {
		port := ln.Addr().(*net.TCPAddr).Port
		pending.redirectURI = fmt.Sprintf("http://localhost:%d", port)
		pending.listener = ln
		pending.server = &http.Server{Handler: http.HandlerFunc(oauthCallbackHandler)}
		go func() {
			// Serve returns ErrServerClosed on closeListener; any
			// other error just ends this one flow.
			_ = pending.server.Serve(ln)
		}()
	} else if p.fixedPort > 0 {
		// The registered URI is exactly this port: a random port
		// would be rejected by the provider, so say so plainly
		// instead of silently falling back.
		return nil, fmt.Errorf("app: 本机 %d 端口被占用了（%s 要求重定向地址固定是 http://localhost:%d）：请关掉占用这个端口的程序，或改用手动粘贴授权码", p.fixedPort, provider, p.fixedPort)
	} else {
		// No listener: fall back to the bare loopback URI so the
		// authorize URL is still valid; the code then only ever
		// arrives by manual paste (the browser cannot jump back
		// to a listener that does not exist).
		pending.redirectURI = "http://localhost"
	}
	oauthMu.Lock()
	oauthStates[state] = pending
	oauthMu.Unlock()
	// Expiry janitor for this one flow: the state is dropped at
	// expiry at the latest, and the listener is freed then too.
	// If the code lands first, the entry stays readable until
	// expiry so Poll/Exchange can still consume it — the handler
	// already closed the listener right after its response.
	go func() {
		timer := time.NewTimer(time.Until(pending.expiry))
		defer timer.Stop()
		select {
		case <-pending.done:
			<-timer.C
		case <-timer.C:
		}
		oauthMu.Lock()
		if cur, ok := oauthStates[state]; ok && cur == pending {
			delete(oauthStates, state)
		}
		oauthMu.Unlock()
		pending.closeListener()
	}()

	// pCloud: the authorize endpoint follows the region.
	authEndpoint := p.authEndpoint
	if provider == domain.ProviderPCloud && pending.region == "eu" && p.authEndpointEU != "" {
		authEndpoint = p.authEndpointEU
	}
	q := url.Values{}
	q.Set("client_id", strings.TrimSpace(clientID))
	q.Set("response_type", "code")
	q.Set("redirect_uri", pending.redirectURI)
	if len(p.scopes) > 0 {
		q.Set("scope", strings.Join(p.scopes, " "))
	}
	q.Set("state", state)
	for k, v := range p.extra {
		q.Set(k, v)
	}
	if p.pkce {
		q.Set("code_challenge", auth.ChallengeForVerifier(verifier))
		q.Set("code_challenge_method", "S256")
	}
	return &OAuthStart{AuthURL: authEndpoint + "?" + q.Encode(), State: state}, nil
}

// oauthCallbackHandler serves the one-shot loopback listener. It
// only accepts a request whose `state` names a pending flow; the
// code (or the provider's error) is stored on that flow and the
// listener is closed right after the response is written, so the
// port lives for exactly one authorization. A request with an
// unknown state gets a plain error page and stores nothing —
// a stray browser hit or a forged redirect cannot inject a code.
func oauthCallbackHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	state := r.URL.Query().Get("state")
	oauthMu.Lock()
	pending, known := oauthStates[state]
	// pCloud DROPS the state parameter on the callback (rclone
	// documents this): when no state arrives (or it names
	// nothing), fall back to the single pending flow — but ONLY
	// when there is exactly one and it is a pCloud flow. Two
	// concurrent authorizations stay ambiguous and get the error
	// page, exactly as before.
	if !known {
		var sole *oauthPending
		count := 0
		for _, p := range oauthStates {
			count++
			sole = p
		}
		if count == 1 && sole != nil && sole.provider == domain.ProviderPCloud {
			pending, known = sole, true
		}
	}
	oauthMu.Unlock()
	if !known || time.Now().After(pending.expiry) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>授权失败</title></head><body style="font-family:sans-serif;text-align:center;padding-top:20vh"><h1>这个授权链接已经失效了</h1><p>请回到 ZyDrive，重新点一次“生成授权链接”。</p></body></html>`)
		return
	}
	if errCode := r.URL.Query().Get("error"); errCode != "" {
		desc := r.URL.Query().Get("error_description")
		msg := errCode
		if desc != "" {
			msg = errCode + "：" + desc
		}
		pending.codeErr = msg
		close(pending.done)
		_, _ = fmt.Fprint(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>授权被拒绝</title></head><body style="font-family:sans-serif;text-align:center;padding-top:20vh"><h1>授权没有完成</h1><p>对方说：`+htmlEscape(msg)+`</p><p>可以关掉这个页面，回到 ZyDrive 再试一次。</p></body></html>`)
		go func() { time.Sleep(200 * time.Millisecond); pending.closeListener() }()
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>授权失败</title></head><body style="font-family:sans-serif;text-align:center;padding-top:20vh"><h1>没有拿到授权码</h1><p>请回到 ZyDrive，重新点一次“生成授权链接”。</p></body></html>`)
		return
	}
	pending.code = code
	close(pending.done)
	_, _ = fmt.Fprint(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>授权成功</title></head><body style="font-family:sans-serif;text-align:center;padding-top:20vh"><h1>授权成功</h1><p>已拿到授权码，正在换取 Token…可以关掉这个页面，回到 ZyDrive。</p></body></html>`)
	// Give the browser a beat to read the page before the port
	// goes away; closing mid-flush would truncate the response.
	go func() { time.Sleep(200 * time.Millisecond); pending.closeListener() }()
}

// htmlEscape is the tiny escaper for the one user-controlled string
// (the provider's error_description) in the callback error page.
func htmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

// PollOAuthCallback reports whether the browser has jumped back
// with a code for this state yet. It never blocks: the frontend
// polls it while it waits. "expired" also covers a state the
// exchange already consumed — polling stops once a code is
// exchanged, so that is never a live flow.
func (a *App) PollOAuthCallback(state string) (*OAuthCallbackResult, error) {
	oauthMu.Lock()
	pending, known := oauthStates[state]
	oauthMu.Unlock()
	if !known {
		return &OAuthCallbackResult{Status: "expired", Message: "授权链接已失效或已被用过，请重新点“生成授权链接”"}, nil
	}
	if time.Now().After(pending.expiry) {
		return &OAuthCallbackResult{Status: "expired", Message: "授权链接已过期（10 分钟），请重新生成"}, nil
	}
	select {
	case <-pending.done:
		if pending.codeErr != "" {
			return &OAuthCallbackResult{Status: "error", Message: "对方拒绝了授权：" + pending.codeErr}, nil
		}
		if pending.code != "" {
			return &OAuthCallbackResult{Status: "done", Code: pending.code}, nil
		}
		return &OAuthCallbackResult{Status: "error", Message: "授权没有返回 code，请重新点“生成授权链接”"}, nil
	default:
		return &OAuthCallbackResult{Status: "waiting"}, nil
	}
}

// CancelOAuth drops a pending flow (dialog closed, user gave up)
// and frees its loopback port at once instead of waiting out the
// 10-minute expiry.
func (a *App) CancelOAuth(state string) {
	oauthMu.Lock()
	pending, known := oauthStates[state]
	if known {
		delete(oauthStates, state)
	}
	oauthMu.Unlock()
	if known {
		pending.closeListener()
	}
}

// ExchangeOAuthCode swaps an authorization code for tokens —
// either the code the loopback listener caught (auto flow) or
// one pasted by hand (fallback). tokenURL is empty in production
// (per-provider default); tests pass a mock token endpoint here.
// The state must be one BeginOAuth issued. The redirect_uri sent
// here is the one BeginOAuth minted for this flow, not a constant:
// the provider checks it matches the authorize URL exactly.
//
// Single-use, but only on SUCCESS (2026-11-25 fix): the state
// used to be deleted before the token call, so any failure at
// the token endpoint — a network blip, a provider 5xx — burned
// the flow: the code is single-use at the provider, the state
// was gone, and the user's retry with the same code died with
// the misleading "授权链接已失效或已被用过". Now a failed
// exchange KEEPS the state (same verifier + redirect_uri, still
// inside the 10-minute expiry), so the same code can be retried;
// only a successful exchange consumes the state, and a second
// exchange after success still reports it as used.
func (a *App) ExchangeOAuthCode(provider domain.ProviderKind, clientID, clientSecret, code, state, tokenURL, proxyRef string) (*OAuthTokens, error) {
	p, ok := oauthProviders[provider]
	if !ok {
		return nil, fmt.Errorf("app: %s 不支持 OAuth 授权流程", provider)
	}
	if strings.TrimSpace(code) == "" {
		return nil, fmt.Errorf("app: 需要粘贴授权码（code）")
	}
	oauthMu.Lock()
	pending, known := oauthStates[state]
	oauthMu.Unlock()
	if !known {
		return nil, fmt.Errorf("app: 授权链接已失效或已被用过，请重新点“生成授权链接”")
	}
	// The exchange ends the loopback listener either way: free
	// the port now (a manual paste never touched it, an auto flow
	// already closed it after the response — Close is idempotent).
	// The STATE, however, is only consumed on success (see above).
	pending.closeListener()
	if time.Now().After(pending.expiry) {
		return nil, fmt.Errorf("app: 授权链接已过期（10 分钟），请重新生成")
	}
	if tokenURL == "" {
		tokenURL = p.tokenURL
		// pCloud: the token endpoint follows the region the
		// flow authorized on (EU authorizations exchange on
		// the EU host).
		if provider == domain.ProviderPCloud && pending.region == "eu" && p.tokenURLEU != "" {
			tokenURL = p.tokenURLEU
		}
	}
	// Consistency log (never the code itself): the two things a
	// provider checks besides the code — the PKCE verifier that
	// must match the authorize URL's challenge, and the
	// redirect_uri that must match the authorize URL exactly.
	// If an exchange fails, this line is what proves (or rules
	// out) a verifier/redirect mismatch without leaking secrets.
	log.Printf("oauth exchange: provider=%s verifier_len=%d redirect_uri=%s", provider, len(pending.verifier), pending.redirectURI)
	// The exchange travels through the proxy the mount will use
	// (v0.18.0, per-mount proxy): the wizard passes its chosen
	// ProxyRef — "" follows the global setting, "direct" goes
	// direct, an id uses that proxy-list entry. A mount whose
	// token endpoint is only reachable through its own proxy
	// could otherwise never be authorized at all.
	proxyCfg := a.resolveMountProxyConfig(proxyRef)
	access, refresh, err := auth.ExchangeCode(context.Background(), &auth.OAuthConfig{
		ClientID:     strings.TrimSpace(clientID),
		ClientSecret: clientSecret,
		TokenURL:     tokenURL,
		RedirectURI:  pending.redirectURI,
		CodeVerifier: pending.verifier,
		Proxy:        &proxyCfg,
	}, strings.TrimSpace(code))
	if err != nil {
		log.Printf("oauth exchange: provider=%s failed (%v), state kept for retry", provider, err)
		return nil, humanExchangeError(err)
	}
	// Success consumes the flow: the code is spent, and the state
	// must not be replayed.
	oauthMu.Lock()
	if cur, ok := oauthStates[state]; ok && cur == pending {
		delete(oauthStates, state)
	}
	oauthMu.Unlock()
	return &OAuthTokens{AccessToken: access, RefreshToken: refresh}, nil
}

// proxyKindRe matches the [proxy-kind=... proxy=...] marker the
// token-exchange request error carries (see internal/auth/oauth.go
// ExchangeCode): it is what lets the UI tell the three network
// failures apart instead of one vague "网络问题".
var proxyKindRe = regexp.MustCompile(`\[proxy-kind=([a-z-]+) proxy=([^\]]*)\]`)

// humanExchangeError turns a token-endpoint failure into plain
// language. The raw error carries the provider's own code
// (invalid_grant, redirect_uri_mismatch, ...); the user gets the
// Chinese meaning and what to do next, never the raw English
// "auth: token exchange failed: ..." string.
func humanExchangeError(err error) error {
	msg := err.Error()
	// Strip the raw auth-layer prefix: the user must never see
	// "auth: token exchange failed: ..." verbatim.
	msg = strings.TrimPrefix(msg, "auth: token exchange failed: ")
	msg = strings.TrimPrefix(msg, "auth: ")
	// Three-way network distinction first (the marker survives
	// the prefix strip above): proxy-down = the proxy itself is
	// not listening (2026-11-25: the user's 7890 proxy was not
	// running at all — curl proved it); proxy-target = the proxy
	// is up but cannot reach the provider; direct = no proxy was
	// used and the direct connection was blocked. Each names the
	// one next action; none of them asks for a re-authorization.
	if m := proxyKindRe.FindStringSubmatch(msg); m != nil {
		switch kind, addr := m[1], m[2]; kind {
		case "proxy-down":
			if addr != "" {
				return fmt.Errorf("app: 连不上本机代理（%s）：请检查代理软件是否在运行、端口是否正确；代理恢复后点“重新换取”，不用重新授权", addr)
			}
			return fmt.Errorf("app: 连不上本机代理：请检查代理软件是否在运行、端口是否正确；代理恢复后点“重新换取”，不用重新授权")
		case "proxy-target":
			return fmt.Errorf("app: 代理已连上，但通过代理连不上对方的换取接口：请检查代理节点或规则，之后点“重新换取”，不用重新授权")
		case "direct":
			return fmt.Errorf("app: 直连对方的换取接口被挡：请在设置 → 网络里打开代理（跟随系统代理，或手动填代理地址），保存后点“重新换取”，不用重新授权")
		}
	}
	switch {
	case strings.Contains(msg, "invalid_grant"):
		return fmt.Errorf("app: 授权码已用过、已过期，或与本次授权不匹配（换了链接、换了应用都会这样）：请重新点“生成授权链接”，用新链接授权一次")
	case strings.Contains(msg, "redirect_uri_mismatch"), strings.Contains(msg, "redirect_uri"):
		return fmt.Errorf("app: 重定向地址与应用里注册的不一致：请检查应用控制台里注册的 redirect URI 是不是 http://localhost，再重新点“生成授权链接”")
	case strings.Contains(msg, "invalid_client"):
		return fmt.Errorf("app: Client ID 不对（或这个应用被删了）：请检查一键授权用的官方应用，或改用“自己的应用”重新生成链接")
	case strings.Contains(msg, "client_secret"):
		// 2026-12-01, user log: Google's built-in app is treated
		// as a confidential client — its token endpoint demands a
		// client_secret, but the one-click (public client) flow
		// never sends one (internal/auth/oauth.go only sets it
		// when non-empty). Regenerating the link cannot fix this:
		// the user already tried three times with the same error.
		// They must switch to "自己的应用" and fill in the
		// Client Secret from the provider console, then generate
		// a new link. No %s echo: the raw description stays in
		// the oauth exchange log.
		return fmt.Errorf("app: 这个应用需要 Client Secret 才能换取 Token，一键授权不发 Secret，光重新生成链接也没用：请改用“自己的应用”，在应用控制台里填入 Client Secret，再重新点“生成授权链接”")
	case strings.Contains(msg, "invalid_request"):
		// No %s echo: msg is the provider's raw English
		// description, already in the oauth exchange log.
		return fmt.Errorf("app: 换取请求被对方拒绝了：请重新点“生成授权链接”再试一次")
	case strings.Contains(msg, "request: "), strings.Contains(msg, "timeout"), strings.Contains(msg, "connection"), strings.Contains(msg, "network"):
		return fmt.Errorf("app: 连不上对方的换取接口（网络问题），授权码还没用掉：请检查网络或代理设置（设置 → 网络）后点“重新换取”再试一次，不用重新授权")
	default:
		// No %s echo: msg is the provider's raw English
		// code/description, already in the oauth exchange log.
		return fmt.Errorf("app: 换取 Token 失败（授权码还没用掉，可以点“换取 Token”再试一次；不行就重新点“生成授权链接”）")
	}
}
