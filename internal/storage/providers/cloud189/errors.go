// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// Error taxonomy (plan §2.5, G7): the driver is the first
// translator — it emits Chinese human words at the source, because
// the wizard shows backend errors verbatim. A bare status code or
// bare English server string must never reach the user.

// errRefreshTokenRejected marks a refresh the server explicitly
// refused (refreshToken.do result != 0, or the retry cap hit
// after repeated UserInvalidOpenToken): the stored refresh token
// is dead and must be cleared, never retried. Transport failures
// are NOT this error — they are retryable and must not be marked
// expired.
var errRefreshTokenRejected = errors.New("cloud189: refresh token rejected by server")

// isRefreshTokenDead reports whether err means the stored refresh
// token is dead (clear it) rather than a transient failure.
func isRefreshTokenDead(err error) bool {
	return errors.Is(err, errRefreshTokenRejected)
}

// errDailyQuota is the dedicated daily-upload-quota error
// (UserDayFlowOverLimited / "flow is out"): it is never retried,
// and the message says what to do next instead of quoting a code.
// It wraps storage.ErrNonRetryable (plan §3.5 G12, scheme (a)):
// a retry 10 minutes later can only fail again — the quota
// resets tomorrow — so the Agent runner must NOT arm its single
// retry for it.
var errDailyQuota = fmt.Errorf("cloud189: 今日上传额度已用完，明天再试或换账号/会员: %w", storage.ErrNonRetryable)

// errEmptyFileUnsupported is the 0-byte upload refusal (plan
// §2.7/Phase 3): the server rejected the empty file, so the driver
// reports it in plain words instead of silently dropping the file.
// Real-server accept/reject is still a Phase 6 probe.
var errEmptyFileUnsupported = errors.New("cloud189: 天翼云盘不支持上传空文件")

// errFileTooLarge is the pre-flight refusal for a single file
// over the free account's 2 GiB cap (plan §2.10, Phase 6 small
// fix 1): the check runs in Upload/UploadResumable BEFORE any
// network call, so an oversized file fails at once with human
// words instead of dying mid-upload at the server. The cap is
// the free-account value (Caps.MaxFileSize); a paid account can
// hold larger files, but the driver cannot see the membership
// tier, so it refuses conservatively and says so.
var errFileTooLarge = errors.New("cloud189: 单个文件超过 2 GB，天翼云盘免费账号单文件上限为 2 GB，请升级会员或把文件拆小再传")

// errBatchConflict is the batch-task conflict answer (taskStatus 2):
// the target already holds a same-named file and the driver never
// overwrites on its own (plan §2.8) — the caller decides.
var errBatchConflict = errors.New("cloud189: 目标已存在同名文件")

// isDailyQuotaError reports whether a response body carries the
// daily-flow limit markers.
func isDailyQuotaError(body []byte) bool {
	return bytes.Contains(body, []byte("UserDayFlowOverLimited")) ||
		bytes.Contains(body, []byte("flow is out"))
}

// sessionInvalidMarkers are the body strings that mean the
// signing session is dead (plan §2.3): the request layer
// refreshes once and replays once on seeing them.
var sessionInvalidMarkers = []string{"userSessionBO is null", "InvalidSessionKey"}

// bodySessionInvalid reports whether body carries a session-invalid
// marker.
func bodySessionInvalid(body []byte) bool {
	for _, m := range sessionInvalidMarkers {
		if bytes.Contains(body, []byte(m)) {
			return true
		}
	}
	return false
}

// parseRespErr decodes the error envelope from a response body:
// JSON first, then the old XML form. A body with no error fields
// yields an envelope whose HasError is false.
func parseRespErr(body []byte) *RespErr {
	var e RespErr
	if len(bytes.TrimSpace(body)) == 0 {
		return &e
	}
	if err := json.Unmarshal(body, &e); err == nil {
		return &e
	}
	var xe RespErr
	if err := xml.Unmarshal(body, &xe); err == nil {
		return &xe
	}
	return &e
}

// mapAPIError turns a server error envelope into a ProviderError
// with Chinese human words (G7). The op is the driver operation
// ("cloud189.List"); the provider name stays "cloud189" so the
// error reads "storage: cloud189.List: ...".
func mapAPIError(op string, e *RespErr) error {
	msg := e.Error()
	switch {
	case strings.Contains(msg, "UserDayFlowOverLimited") || strings.Contains(msg, "flow is out"):
		return &storage.ProviderError{Op: op, Provider: "cloud189", Err: errDailyQuota}
	case strings.Contains(msg, "FileAlreadyExists"):
		return &storage.ProviderError{Op: op, Provider: "cloud189", Err: errors.New("cloud189: 同名文件已存在")}
	case e.HasError():
		return &storage.ProviderError{Op: op, Provider: "cloud189", Err: errors.New("cloud189: " + msg)}
	default:
		return &storage.ProviderError{Op: op, Provider: "cloud189", Err: errors.New("cloud189: 对方返回了无法识别的错误")}
	}
}

// human errors for the login flows (G7): each is a complete
// Chinese sentence the wizard can show verbatim. The QR-code
// expiry and the session expiry are reported as statuses /
// storage.ErrSessionExpired by their callers (PollRound returns
// QRExpired; refreshOnce wraps storage.ErrSessionExpired), so
// they need no separate sentence here.
var (
	errNeedCaptchaQR = errors.New("cloud189: 需要图形验证码，请改用扫码登录")
)

// Str is a 189 id that arrives as a JSON string or a JSON number
// (id fields are inconsistent across endpoints). It unmarshals
// both forms into the same string.
type Str string

// UnmarshalJSON accepts "123" and 123. A JSON number keeps its
// exact digits: 189 ids are ~18 digits (past float64's exact
// integer range 2^53), so decoding through float64 rounds them —
// at 2.2e17 the spacing is 32 — and the rounded id comes back
// from the server as FileNotFound (2026-12-02 真账号：/我的备份
// parentId=223961239530788512 是 32 的倍数；“我的音乐”能列出
// 13 项只是其 id 恰好能被精确表示）. OpenList's String does the
// same: keep the raw literal, only trimming quotes.
func (s *Str) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		*s = ""
		return nil
	}
	if b[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*s = Str(v)
		return nil
	}
	if isJSONInteger(b) {
		*s = Str(string(b))
		return nil
	}
	// Non-integer numbers (fraction / exponent) never occur for
	// ids; keep the old float64 rendering so the shape still
	// decodes instead of failing the whole page.
	var f float64
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	*s = Str(fmt.Sprintf("%.0f", f))
	return nil
}

// isJSONInteger reports whether b is a plain JSON integer literal
// (optional minus, digits only, no fraction or exponent).
func isJSONInteger(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	i := 0
	if b[0] == '-' {
		i++
	}
	if i == len(b) {
		return false
	}
	for ; i < len(b); i++ {
		if b[i] < '0' || b[i] > '9' {
			return false
		}
	}
	return true
}

// Time is a 189 timestamp. The server returns several shapes:
// "2006-01-02 15:04:05", "Jan 2, 2006, 3:04:05 PM" (with or
// without a zone), and AM/PM separated by a narrow no-break
// space (U+202F) or a no-break space (U+00A0). A missing zone
// means +08 (China). All are parsed into the same time.Time.
type Time time.Time

// UnmarshalJSON parses the timestamp string.
func (t *Time) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := parse189Time(s)
	if err != nil {
		return err
	}
	*t = Time(v)
	return nil
}

// UnmarshalXML parses the timestamp from an XML text node.
func (t *Time) UnmarshalXML(e *xml.Decoder, ee xml.StartElement) error {
	tok, err := e.Token()
	if err != nil {
		return err
	}
	if c, ok := tok.(xml.CharData); ok {
		v, err := parse189Time(string(c))
		if err != nil {
			return err
		}
		*t = Time(v)
	}
	return e.Skip()
}

// parse189Time tries the observed formats, with and without an
// explicit zone (default +08).
func parse189Time(s string) (time.Time, error) {
	s = strings.ReplaceAll(s, "\u202f", " ")
	s = strings.ReplaceAll(s, "\u00a0", " ")
	loc := time.FixedZone("CST", 8*3600)
	formats := []string{
		"2006-01-02 15:04:05 -07",
		"Jan 2, 2006 3:04:05 PM -07",
		"Jan 2, 2006, 3:04:05 PM -07",
	}
	var lastErr error
	for _, cand := range []string{s, s + " +08"} {
		for _, f := range formats {
			if v, err := time.ParseInLocation(f, cand, loc); err == nil {
				return v, nil
			} else {
				lastErr = err
			}
		}
	}
	return time.Time{}, fmt.Errorf("cloud189: 无法解析时间 %q: %w", s, lastErr)
}
