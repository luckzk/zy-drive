// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
	shttp "github.com/luckzk/zy-drive/internal/storage/http"
)

// Auth flows (plan §2.2/§2.3). The LoginClient owns the login
// endpoints (unifyLoginForPC, appConf, encryptConf, needcaptcha,
// loginSubmit, getUUID, qrcodeLoginState, sendSmsCodeForSecondAuth,
// submitForSecondAuth, getSessionForPC, refreshToken) and the
// session-refresh chain. It is used two ways:
//   - by the Provider (New/refreshOnce) for session restore and
//     on-demand refresh;
//   - by the app's login manager (internal/app/cloud189.go) for
//     the interactive QR-code and password logins, which hold
//     their attempt state (lt/reqId/paramId/RSA key, QR uuid) in
//     memory across rounds — the -133 SMS round must reuse the
//     SAME login params, never re-fetch them (plan §2.2.1).
//
// The login client does NOT retry: a retried loginSubmit could
// double-submit, and a retried SMS send could send twice. Network
// errors surface immediately; the caller decides whether to try
// again. (The signed API client keeps the shared DefaultPolicy.)

// Session is the full login session the app persists encrypted at
// rest: the tokens, the signing keys and the device identity. It
// is also what the refresh write-back callback reports (plan
// §4.2, scheme B). The family cloud rides on the same login:
// getSessionForPC returns a second signing pair
// (familySessionKey/familySessionSecret) alongside the personal
// one — a family mount reuses the account's tokens and only
// swaps the signing keys (family.go).
type Session struct {
	AccessToken   string
	RefreshToken  string
	SessionKey    string
	SessionSecret string
	// Family cloud signing keys (empty when the account has no
	// family space — the family mount then fails at New with a
	// plain-language error, never with a bare signing failure).
	FamilySessionKey    string
	FamilySessionSecret string
	DeviceID            string
	UserFinger          string
	LoginName           string
}

// sessionFromExtra restores a session from a driver Config: the
// access token from cfg.Token, the rest from cfg.Extra (memory
// only, injected by the app from the encrypted blob).
func sessionFromExtra(cfg storage.Config) Session {
	extra := cfg.Extra
	if extra == nil {
		extra = map[string]string{}
	}
	return Session{
		AccessToken:         cfg.Token,
		RefreshToken:        extra["refresh_token"],
		SessionKey:          extra["cloud189_session_key"],
		SessionSecret:       extra["cloud189_session_secret"],
		FamilySessionKey:    extra["cloud189_family_session_key"],
		FamilySessionSecret: extra["cloud189_family_session_secret"],
		DeviceID:            extra["cloud189_device_id"],
		UserFinger:          extra["cloud189_user_finger"],
		LoginName:           extra["cloud189_login_name"],
	}
}

// loginPolicy is the retry discipline for login calls: no retries
// at all (see the package note above). A 429 is returned as an
// error for the caller to surface, not waited out inside a login.
var loginPolicy = &shttp.RetryPolicy{
	MaxRetries:    0,
	RetryOn429:    false,
	Max429Retries: 0,
}

// LoginClient is the login-endpoint client. Bases are overridable
// through cfg.Extra (tests only): cloud189_api_base,
// cloud189_auth_base, cloud189_web_base, cloud189_upload_base.
type LoginClient struct {
	apiBase    string
	authBase   string
	webBase    string
	uploadBase string
	http       *shttp.Client

	deviceID   string
	userFinger string
}

// NewLoginClient builds a login client from a driver Config: the
// proxy from cfg.Proxy (zero = global), the device identity from
// cfg.Extra. A missing user-finger is minted fresh here and
// carried in the returned Session, so the app can persist it.
func NewLoginClient(cfg storage.Config) *LoginClient {
	extra := cfg.Extra
	if extra == nil {
		extra = map[string]string{}
	}
	base := func(key, def string) string {
		if v := strings.TrimSpace(extra[key]); v != "" {
			return strings.TrimSuffix(v, "/")
		}
		return def
	}
	finger := strings.TrimSpace(extra["cloud189_user_finger"])
	if finger == "" {
		finger = userFingerValue()
	}
	loginHTTP := shttp.NewWithProxy(loginPolicy, cfg.Proxy)
	// Login rides the same IPv4-pinned transport as the data
	// clients (transport189 in http.go); NewWithProxy only sets
	// the retry policy and timeout here.
	loginHTTP.HTTP.Transport = transport189(cfg)
	return &LoginClient{
		apiBase:    base("cloud189_api_base", defaultAPIBase),
		authBase:   base("cloud189_auth_base", defaultAuthBase),
		webBase:    base("cloud189_web_base", defaultWebBase),
		uploadBase: base("cloud189_upload_base", defaultUploadBase),
		http:       loginHTTP,
		deviceID:   strings.TrimSpace(extra["cloud189_device_id"]),
		userFinger: finger,
	}
}

// loginHeaders are the logbox request headers: REQID + lt
// identify the login attempt, user-finger identifies the device,
// Referer is the login page (missing it marks the device unknown
// and invites -133).
func (c *LoginClient) loginHeaders(param BaseLoginParam) map[string]string {
	referer := param.Referer
	if referer == "" {
		referer = c.authBase
	}
	return map[string]string{
		"REQID":       param.ReqId,
		"lt":          param.Lt,
		"user-finger": c.userFinger,
		"Referer":     referer,
	}
}

// postForm POSTs a form to base+path with headers, returning the
// response body. A non-200 status is an error. A DEVICEID cookie
// in the response is captured for the next requests (the server
// issues it after a successful second-device verification, and
// reusing it skips the verification next time).
func (c *LoginClient) postForm(ctx context.Context, base, path string, form url.Values, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("cloud189: 建请求失败：%w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	c.addDeviceCookie(req)
	resp, err := c.http.Do(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("cloud189: 请求失败：%w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("cloud189: 读响应失败：%w", err)
	}
	c.captureDeviceID(resp)
	if resp.StatusCode != http.StatusOK {
		return body, fmt.Errorf("cloud189: 对方返回 HTTP %d", resp.StatusCode)
	}
	return body, nil
}

// getPage GETs base+path and returns the final URL (after
// redirects) and the body. Used by initBaseParams, where the
// login parameters live on the redirect address.
func (c *LoginClient) getPage(ctx context.Context, base, path string, query url.Values) (finalURL *url.URL, body []byte, err error) {
	u := base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("cloud189: 建请求失败：%w", err)
	}
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	c.addDeviceCookie(req)
	resp, err := c.http.Do(ctx, req)
	if err != nil {
		return nil, nil, fmt.Errorf("cloud189: 请求失败：%w", err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("cloud189: 读响应失败：%w", err)
	}
	c.captureDeviceID(resp)
	if resp.StatusCode != http.StatusOK {
		return resp.Request.URL, body, fmt.Errorf("cloud189: 对方返回 HTTP %d", resp.StatusCode)
	}
	return resp.Request.URL, body, nil
}

// addDeviceCookie sends the stored DEVICEID explicitly (Go has no
// cookie jar here, and a shared jar would mix two accounts).
func (c *LoginClient) addDeviceCookie(req *http.Request) {
	if c.deviceID != "" && req.Header.Get("Cookie") == "" {
		req.Header.Set("Cookie", "DEVICEID="+c.deviceID)
	}
}

// captureDeviceID saves a DEVICEID the server set, for the next
// requests (and, via the Session, for the credential blob).
func (c *LoginClient) captureDeviceID(resp *http.Response) {
	for _, cookie := range resp.Cookies() {
		if cookie.Name == "DEVICEID" && cookie.Value != "" && cookie.Value != c.deviceID {
			c.deviceID = cookie.Value
			return
		}
	}
}

// initBaseParams fetches the login page and extracts lt/reqId
// (+paramId). The current login page puts lt/reqId on the redirect
// address; the old page writes them into page variables — both
// are supported. When the redirect carries lt/reqId but no
// paramId, appConf.do is asked for it.
func (c *LoginClient) initBaseParams(ctx context.Context) (*BaseLoginParam, error) {
	q := url.Values{
		"appId":      {appID},
		"clientType": {passwordLogin},
		"returnURL":  {returnURL},
		"timeStamp":  {fmt.Sprint(time.Now().UTC().UnixMilli())},
	}
	finalURL, body, err := c.getPage(ctx, c.webBase, "/api/portal/unifyLoginForPC.action", q)
	if err != nil {
		return nil, err
	}
	param, err := parseBaseParamFromRedirect(finalURL)
	if err != nil {
		param, err = c.parseBaseParamFromPage(string(body))
		if err != nil {
			return nil, err
		}
		return param, nil
	}
	var appConf AppConfResp
	body, err = c.postForm(ctx, c.authBase, "/api/logbox/oauth2/appConf.do",
		url.Values{"version": {"2.0"}, "appKey": {appID}},
		c.loginHeaders(*param))
	if err != nil {
		return nil, err
	}
	if err := jsonUnmarshalBody(body, &appConf); err != nil {
		return nil, err
	}
	if !appConf.Succeeded() || appConf.Data.ParamId == "" {
		return nil, fmt.Errorf("cloud189: 获取登录参数失败：%s", appConf.Msg)
	}
	param.ParamId = appConf.Data.ParamId
	return param, nil
}

// parseBaseParamFromRedirect extracts lt/reqId from the login
// page redirect address, using that address as the Referer.
func parseBaseParamFromRedirect(finalURL *url.URL) (*BaseLoginParam, error) {
	if finalURL == nil {
		return nil, errors.New("cloud189: 登录页没有跳转地址")
	}
	q := finalURL.Query()
	lt, reqID := q.Get("lt"), q.Get("reqId")
	if lt == "" || reqID == "" {
		return nil, errors.New("cloud189: 登录页跳转地址里没有 lt/reqId")
	}
	return &BaseLoginParam{Lt: lt, ReqId: reqID, Referer: finalURL.String()}, nil
}

// parseBaseParamFromPage extracts lt/reqId/paramId from the old
// login page's inline variables, building the Referer from them.
func (c *LoginClient) parseBaseParamFromPage(body string) (*BaseLoginParam, error) {
	lt, err := matchLoginParam(body, `lt = "(.+?)"`, "lt")
	if err != nil {
		return nil, err
	}
	reqID, err := matchLoginParam(body, `reqId = "(.+?)"`, "reqId")
	if err != nil {
		return nil, err
	}
	paramID, err := matchLoginParam(body, `paramId = "(.+?)"`, "paramId")
	if err != nil {
		return nil, err
	}
	captchaToken, _ := matchLoginParam(body, `'captchaToken' value='(.+?)'`, "captchaToken")
	param := &BaseLoginParam{
		CaptchaToken: captchaToken,
		Lt:           lt,
		ParamId:      paramID,
		ReqId:        reqID,
	}
	encryptURL, _ := matchLoginParam(body, `encryptUrl = "(.+?)"`, "encryptUrl")
	param.Referer = c.authBase + "/api/logbox/separate/web/index.html?" + strings.Join([]string{
		"appId=" + url.QueryEscape(appID),
		"lt=" + url.QueryEscape(param.Lt),
		"reqId=" + url.QueryEscape(param.ReqId),
	}, "&")
	if encryptURL != "" {
		param.Referer += "&encryptUrl=" + url.QueryEscape(encryptURL)
	}
	return param, nil
}

// matchLoginParam extracts one login-page variable or fails with
// a readable error instead of panicking.
func matchLoginParam(body, pattern, name string) (string, error) {
	m := regexp.MustCompile(pattern).FindStringSubmatch(body)
	if len(m) < 2 {
		return "", fmt.Errorf("cloud189: 登录页里找不到 %s", name)
	}
	return m[1], nil
}

// deviceParams are the getSessionForPC query extras: returnType
// JSON always; clientSn/jgOpenId only when the user captured them
// from the official client (v1: never set).
func (c *LoginClient) deviceParams() url.Values {
	return url.Values{"returnType": {"JSON"}}
}

// ExchangeSession exchanges a login redirect URL for a session
// (POST getSessionForPC.action). The query carries clientSuffix +
// deviceParams + redirectURL; the only header is a fresh
// X-Request-ID. res_code must be 0.
func (c *LoginClient) ExchangeSession(ctx context.Context, redirectURL string) (Session, error) {
	q := url.Values{}
	for k, v := range clientSuffix() {
		q.Set(k, v)
	}
	for k, vs := range c.deviceParams() {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	q.Set("redirectURL", redirectURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/getSessionForPC.action?"+q.Encode(), nil)
	if err != nil {
		return Session{}, fmt.Errorf("cloud189: 建请求失败：%w", err)
	}
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	req.Header.Set("X-Request-ID", newRequestID())
	c.addDeviceCookie(req)
	resp, err := c.http.Do(ctx, req)
	if err != nil {
		return Session{}, fmt.Errorf("cloud189: 换取会话失败：%w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Session{}, fmt.Errorf("cloud189: 读响应失败：%w", err)
	}
	c.captureDeviceID(resp)
	if e := parseRespErr(body); e.HasError() {
		return Session{}, mapAPIError("cloud189.login", e)
	}
	var tokenInfo AppSessionResp
	if err := jsonUnmarshalBody(body, &tokenInfo); err != nil {
		return Session{}, err
	}
	if tokenInfo.ResCode != 0 {
		return Session{}, fmt.Errorf("cloud189: 换取会话失败：%s", tokenInfo.ResMessage)
	}
	return Session{
		AccessToken:         tokenInfo.AccessToken,
		RefreshToken:        tokenInfo.RefreshToken,
		SessionKey:          tokenInfo.SessionKey,
		SessionSecret:       tokenInfo.SessionSecret,
		FamilySessionKey:    tokenInfo.FamilySessionKey,
		FamilySessionSecret: tokenInfo.FamilySessionSecret,
		DeviceID:            c.deviceID,
		UserFinger:          c.userFinger,
		LoginName:           tokenInfo.LoginName,
	}, nil
}

// RefreshSession refreshes the signing session from the access
// token (GET getSessionForPC.action). When the server answers
// UserInvalidOpenToken it falls through to the refresh-token
// chain. The retry cap (3 token refreshes) is enforced by the
// chain, mirroring the reference.
func (c *LoginClient) RefreshSession(ctx context.Context, sess Session) (Session, error) {
	return c.refreshSessionWithRetry(ctx, sess, 0)
}

func (c *LoginClient) refreshSessionWithRetry(ctx context.Context, sess Session, retry int) (Session, error) {
	q := url.Values{}
	for k, v := range clientSuffix() {
		q.Set(k, v)
	}
	for k, vs := range c.deviceParams() {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	q.Set("appId", appID)
	q.Set("accessToken", sess.AccessToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+"/getSessionForPC.action?"+q.Encode(), nil)
	if err != nil {
		return Session{}, fmt.Errorf("cloud189: 建请求失败：%w", err)
	}
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	req.Header.Set("X-Request-ID", newRequestID())
	c.addDeviceCookie(req)
	resp, err := c.http.Do(ctx, req)
	if err != nil {
		return Session{}, fmt.Errorf("cloud189: 刷新会话失败：%w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Session{}, fmt.Errorf("cloud189: 读响应失败：%w", err)
	}
	c.captureDeviceID(resp)
	if e := parseRespErr(body); e.HasError() {
		// A dead access token surfaces as
		// UserInvalidOpenToken — and, on the same endpoint,
		// as a session-invalid body (InvalidSessionKey /
		// userSessionBO is null): either way the token path
		// cannot mint a session, so escalate to the
		// refresh-token chain instead of returning a generic
		// error that the mount loader would file as a plain
		// failure rather than "session expired, re-scan".
		if resCodeString(e) == "UserInvalidOpenToken" || bodySessionInvalid(body) {
			return c.refreshTokenWithRetry(ctx, sess, retry)
		}
		return Session{}, mapAPIError("cloud189.refresh", e)
	}
	var userSession UserSessionResp
	if err := jsonUnmarshalBody(body, &userSession); err != nil {
		return Session{}, err
	}
	if userSession.ResCode != 0 {
		return Session{}, fmt.Errorf("cloud189: 刷新会话失败：%s", userSession.ResMessage)
	}
	sess.SessionKey = userSession.SessionKey
	sess.SessionSecret = userSession.SessionSecret
	// The refresh answers the family keys too (same login, same
	// response shape as the exchange): keep them in step, or a
	// family mount would keep signing with a rotated-away pair.
	// An empty family pair on refresh means the account has no
	// family space — leave the stored pair alone instead of
	// blanking it on a personal-only refresh answer.
	if userSession.FamilySessionKey != "" {
		sess.FamilySessionKey = userSession.FamilySessionKey
	}
	if userSession.FamilySessionSecret != "" {
		sess.FamilySessionSecret = userSession.FamilySessionSecret
	}
	sess.DeviceID = c.deviceID
	sess.UserFinger = c.userFinger
	if userSession.LoginName != "" {
		sess.LoginName = userSession.LoginName
	}
	return sess, nil
}

// RefreshTokenChain exchanges the refresh token for a new token
// pair, then refreshes the session with it (the reference's
// refreshToken -> refreshSessionWithRetry(retry+1) step).
func (c *LoginClient) RefreshTokenChain(ctx context.Context, sess Session) (Session, error) {
	return c.refreshTokenWithRetry(ctx, sess, 0)
}

func (c *LoginClient) refreshTokenWithRetry(ctx context.Context, sess Session, retry int) (Session, error) {
	// Cap the chain: 3 token refreshes, then the stored refresh
	// token is dead — the caller clears it and asks for a fresh
	// login. Never an unbounded loop.
	if retry >= 3 {
		return Session{}, fmt.Errorf("cloud189: 刷新 token 多次失败：%w", errRefreshTokenRejected)
	}
	// The trap: a failed refresh still answers HTTP 200 with
	// result/msg — the body must be checked, never the status.
	body, err := c.postForm(ctx, c.authBase, "/api/oauth2/refreshToken.do",
		url.Values{
			"clientId":     {appID},
			"refreshToken": {sess.RefreshToken},
			"grantType":    {"refresh_token"},
			"format":       {"json"},
		}, nil)
	if err != nil {
		return Session{}, err
	}
	var tokenInfo RefreshTokenResp
	if err := jsonUnmarshalBody(body, &tokenInfo); err != nil {
		return Session{}, err
	}
	if tokenInfo.HasError() {
		return Session{}, fmt.Errorf("cloud189: %s: %w", tokenInfo.Error(), errRefreshTokenRejected)
	}
	sess.AccessToken = tokenInfo.AccessToken
	sess.RefreshToken = tokenInfo.RefreshToken
	sess.DeviceID = c.deviceID
	sess.UserFinger = c.userFinger
	return c.refreshSessionWithRetry(ctx, sess, retry+1)
}

// resCodeString renders a RespErr's res_code as a string for the
// UserInvalidOpenToken comparison (the field is int or string).
func resCodeString(e *RespErr) string {
	switch v := e.ResCode.(type) {
	case string:
		return v
	case float64:
		return fmt.Sprintf("%.0f", v)
	default:
		return ""
	}
}

// jsonUnmarshalBody decodes a JSON body into v.
func jsonUnmarshalBody(body []byte, v any) error {
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("cloud189: 响应解析失败：%w", err)
	}
	return nil
}

// ErrNeedSMSCode marks a password login that hit the -133 device
// second verification: the SMS has been sent and the returned
// PasswordLogin is pending the user's code. The caller (app login
// manager) keeps the pending login in memory and shows the SMS
// box; it must NOT re-run the login (the login params are bound
// to the SMS that was sent).
var ErrNeedSMSCode = errors.New("cloud189: 需要短信验证：验证码已发送，请填写后重试")

// QRStatus is one PollRound outcome.
type QRStatus int

const (
	// QRWaiting: not scanned yet (or the round timed out while
	// waiting) — the frontend loops with the next round.
	QRWaiting QRStatus = iota
	// QRScanned: scanned, waiting for the user to confirm on
	// their phone — the frontend loops with the next round.
	QRScanned
	// QRConfirmed: confirmed — PollRound also returns the
	// Session; the app holds it for the G5 handoff.
	QRConfirmed
	// QRExpired: the code expired (-11001) — the frontend
	// fetches a fresh code.
	QRExpired
)

// QR poll timing (plan §2.2.2): 2s between polls, 20s per round.
// Vars, not consts, so tests can shrink them without waiting out
// the real round.
var (
	qrPollInterval = 2 * time.Second
	qrPollTimeout  = 20 * time.Second
)

// QRLogin is one in-progress QR-code login: the attempt params +
// the uuid from getUUID.do. It lives in the app's login manager
// across PollRound calls (one 20s round each) until a terminal
// state. There is no QR PNG in Phase 1: the manager returns the
// uuid and the frontend renders the code (no qrcode library in
// go.mod; plan §6 decision for Phase 5).
type QRLogin struct {
	client *LoginClient
	param  *BaseLoginParam
	uuid   string
	encry  string
}

// UUID is the QR-code content (what the user scans).
func (q *QRLogin) UUID() string { return q.uuid }

// BeginQR starts a QR-code login: initBaseParams, then getUUID.do.
// The caller keeps the returned QRLogin and polls it.
func (c *LoginClient) BeginQR(ctx context.Context) (*QRLogin, error) {
	base, err := c.initBaseParams(ctx)
	if err != nil {
		return nil, err
	}
	body, err := c.postForm(ctx, c.authBase, "/api/logbox/oauth2/getUUID.do",
		url.Values{"appId": {appID}}, c.loginHeaders(*base))
	if err != nil {
		return nil, err
	}
	var param QRLoginParam
	if err := jsonUnmarshalBody(body, &param); err != nil {
		return nil, err
	}
	if param.UUID == "" {
		return nil, fmt.Errorf("cloud189: 获取二维码失败（没有返回 uuid）")
	}
	param.BaseLoginParam = *base
	return &QRLogin{client: c, param: base, uuid: param.UUID, encry: param.EncryUUID}, nil
}

// PollRound polls the QR state for one 20s round (2s interval,
// plan §2.2.2) and returns the round outcome. A round that times
// out returns the last non-terminal status (Waiting/Scanned) so
// the frontend loops with the next round; the QRLogin stays
// usable. Only a terminal state (Confirmed/Expired/error) ends
// the login.
func (q *QRLogin) PollRound(ctx context.Context) (QRStatus, *Session, error) {
	deadline := time.Now().Add(qrPollTimeout)
	var lastStatus QRStatus // zero value is QRWaiting
	for {
		state, err := q.checkState(ctx)
		if err != nil {
			return QRWaiting, nil, fmt.Errorf("cloud189: 查询扫码状态失败：%w", err)
		}
		switch state.Status {
		case qrStatusSuccess:
			sess, err := q.client.ExchangeSession(ctx, state.RedirectURL)
			if err != nil {
				return QRWaiting, nil, err
			}
			return QRConfirmed, &sess, nil
		case qrStatusWaiting:
			lastStatus = QRWaiting
		case qrStatusScanned:
			lastStatus = QRScanned
		case qrStatusExpired:
			return QRExpired, nil, nil
		default:
			return QRWaiting, nil, fmt.Errorf("cloud189: 扫码登录失败（状态 %d）：%s", state.Status, state.Msg)
		}
		if time.Now().Add(qrPollInterval).After(deadline) {
			return lastStatus, nil, nil
		}
		select {
		case <-ctx.Done():
			return lastStatus, nil, ctx.Err()
		case <-time.After(qrPollInterval):
		}
	}
}

// checkState is one qrcodeLoginState.do call. The form must match
// the official PC client exactly, or the server returns no auth
// result (plan §2.2.2).
func (q *QRLogin) checkState(ctx context.Context) (*QRCodeState, error) {
	now := time.Now()
	body, err := q.client.postForm(ctx, q.client.authBase, "/api/logbox/oauth2/qrcodeLoginState.do",
		url.Values{
			"appId":       {appID},
			"clientType":  {qrLogin},
			"returnUrl":   {returnURL},
			"paramId":     {q.param.ParamId},
			"uuid":        {q.uuid},
			"encryuuid":   {q.encry},
			"cb_SaveName": {"3"},
			"isOauth2":    {"false"},
			"state":       {""},
			"date":        {formatQRDate(now)},
			"timeStamp":   {fmt.Sprint(now.UTC().UnixMilli())},
		}, q.client.loginHeaders(*q.param))
	if err != nil {
		return nil, err
	}
	var state QRCodeState
	if err := jsonUnmarshalBody(body, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

// PasswordLogin is one in-progress password login. After a -133
// the SMS has been sent and the whole attempt (lt/reqId/paramId/
// RSA key + second-auth mobile) is kept here for SubmitSMS — the
// wizard must keep it in memory, never destroy and rebuild it
// (plan §2.2.1).
type PasswordLogin struct {
	client *LoginClient
	param  *LoginParam
}

// LoginPassword runs a password login: initLoginParam (RSA key +
// captcha check), then loginSubmit.do. It returns (nil, session,
// nil) on success; (pending, nil, ErrNeedSMSCode) on -133 (the
// SMS has been sent — the caller keeps the pending login and
// asks the user for the code); (nil, nil, err) on any other
// failure.
func (c *LoginClient) LoginPassword(ctx context.Context, account, password string) (*PasswordLogin, *Session, error) {
	param, err := c.initLoginParam(ctx, account, password)
	if err != nil {
		return nil, nil, err
	}
	pending := &PasswordLogin{client: c, param: param}
	body, err := c.postForm(ctx, c.authBase, "/api/logbox/oauth2/loginSubmit.do",
		url.Values{
			"version":      {"v2.0"},
			"apToken":      {""},
			"appKey":       {appID},
			"pageKey":      {"normal"},
			"accountType":  {accountType},
			"userName":     {param.RsaUsername},
			"password":     {param.RsaPassword},
			"epd":          {param.RsaPassword},
			"validateCode": {""},
			"captchaToken": {param.CaptchaToken},
			"returnUrl":    {returnURL},
			"dynamicCheck": {"FALSE"},
			"clientType":   {passwordLogin},
			"cb_SaveName":  {"1"},
			"isOauth2":     {"false"},
			"state":        {""},
			"paramId":      {param.ParamId},
		}, c.loginHeaders(param.BaseLoginParam))
	if err != nil {
		return nil, nil, err
	}
	var loginresp LoginResp
	if err := jsonUnmarshalBody(body, &loginresp); err != nil {
		return nil, nil, err
	}
	if loginresp.Result == qrSecondDeviceAuth {
		// Device second verification: keep the whole attempt
		// and send the SMS now; the user fills the code next.
		if loginresp.Mobile != "" {
			param.SecondAuthMobile = loginresp.Mobile
		}
		if param.SecondAuthMobile == "" {
			return nil, nil, errors.New("cloud189: 需要设备二次验证，但没有返回手机号")
		}
		if err := c.sendSecondAuthSMS(ctx, param); err != nil {
			return nil, nil, err
		}
		return pending, nil, ErrNeedSMSCode
	}
	if loginresp.Result != 0 {
		return nil, nil, fmt.Errorf("cloud189: 登录失败：%s", loginresp.Msg)
	}
	if loginresp.ToUrl == "" {
		return nil, nil, fmt.Errorf("cloud189: 登录失败，没有返回跳转地址：%s", loginresp.Msg)
	}
	sess, err := c.ExchangeSession(ctx, loginresp.ToUrl)
	if err != nil {
		return nil, nil, err
	}
	return nil, &sess, nil
}

// SubmitSMS completes a -133 login with the user's SMS code.
// Note the quirk: submitForSecondAuth.do has no SMS-code field —
// the encrypted code goes in `epd` (where the password went).
func (p *PasswordLogin) SubmitSMS(ctx context.Context, smsCode string) (*Session, error) {
	epd, err := p.param.encryptSecret(smsCode)
	if err != nil {
		return nil, err
	}
	body, err := p.client.postForm(ctx, p.client.authBase, "/api/logbox/oauth2/submitForSecondAuth.do",
		url.Values{
			"mobile":      {p.param.SecondAuthMobile},
			"appKey":      {appID},
			"userName":    {p.param.RsaUsername},
			"epd":         {epd},
			"accountType": {accountType},
			"returnUrl":   {returnURL},
			"isOauth2":    {"false"},
			"cb_SaveName": {"1"},
			"state":       {""},
			"paramId":     {p.param.ParamId},
		}, p.client.loginHeaders(p.param.BaseLoginParam))
	if err != nil {
		return nil, err
	}
	var authResp LoginResp
	if err := jsonUnmarshalBody(body, &authResp); err != nil {
		return nil, err
	}
	if authResp.Result != 0 {
		return nil, fmt.Errorf("cloud189: 短信验证失败：%s", authResp.Msg)
	}
	if authResp.ToUrl == "" {
		return nil, fmt.Errorf("cloud189: 短信验证失败，没有返回跳转地址：%s", authResp.Msg)
	}
	sess, err := p.client.ExchangeSession(ctx, authResp.ToUrl)
	if err != nil {
		return nil, err
	}
	return &sess, nil
}

// sendSecondAuthSMS sends the second-device verification SMS.
func (c *LoginClient) sendSecondAuthSMS(ctx context.Context, param *LoginParam) error {
	body, err := c.postForm(ctx, c.authBase, "/api/logbox/oauth2/sendSmsCodeForSecondAuth.do",
		url.Values{
			"mobile": {param.SecondAuthMobile},
			"appKey": {appID},
		}, c.loginHeaders(param.BaseLoginParam))
	if err != nil {
		return err
	}
	var smsResp LoginResp
	if err := jsonUnmarshalBody(body, &smsResp); err != nil {
		return err
	}
	if smsResp.Result != 0 {
		return fmt.Errorf("cloud189: 发送短信验证码失败：%s", smsResp.Msg)
	}
	return nil
}

// initLoginParam prepares a password login: base params, the RSA
// public key (encryptConf.do), the RSA-encrypted username and
// password, and the captcha check (needcaptcha.do). A captcha
// requirement fails with a "use QR code instead" error — v1 has
// no captcha image UI (plan §5 Phase 5).
func (c *LoginClient) initLoginParam(ctx context.Context, account, password string) (*LoginParam, error) {
	base, err := c.initBaseParams(ctx)
	if err != nil {
		return nil, err
	}
	param := &LoginParam{BaseLoginParam: *base}
	body, err := c.postForm(ctx, c.authBase, "/api/logbox/config/encryptConf.do",
		url.Values{"appId": {appID}}, nil)
	if err != nil {
		return nil, err
	}
	var encryptConf EncryptConfResp
	if err := jsonUnmarshalBody(body, &encryptConf); err != nil {
		return nil, err
	}
	param.rsaKey = fmt.Sprintf("-----BEGIN PUBLIC KEY-----\n%s\n-----END PUBLIC KEY-----", encryptConf.Data.PubKey)
	param.rsaPrefix = encryptConf.Data.Pre
	if param.RsaUsername, err = param.encryptSecret(account); err != nil {
		return nil, err
	}
	if param.RsaPassword, err = param.encryptSecret(password); err != nil {
		return nil, err
	}
	body, err = c.postForm(ctx, c.authBase, "/api/logbox/oauth2/needcaptcha.do",
		url.Values{
			"appKey":      {appID},
			"accountType": {accountType},
			"userName":    {param.RsaUsername},
		}, c.loginHeaders(param.BaseLoginParam))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(body)) != "0" {
		return nil, errNeedCaptchaQR
	}
	return param, nil
}
