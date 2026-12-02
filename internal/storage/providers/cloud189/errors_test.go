// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Four error forms (plan §2.5), one example each.
func TestParseRespErrFourForms(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string // substring of Error()
	}{
		{"res_code int", `{"res_code": -1, "res_message": "bad session"}`, "res_code: -1"},
		{"res_code string", `{"res_code": "UserInvalidOpenToken", "res_message": "token invalid"}`, "UserInvalidOpenToken"},
		{"code+msg", `{"code": "InvalidSessionKey", "msg": "session key invalid"}`, "InvalidSessionKey"},
		{"errorCode", `{"errorCode": "E123", "errorMsg": "something broke"}`, "E123"},
		{"error field", `{"error": "access_denied", "message": "nope"}`, "access_denied"},
		{"xml form", `<error><code>InvalidSessionKey</code><message>bad</message></error>`, "InvalidSessionKey"},
	}
	for _, c := range cases {
		e := parseRespErr([]byte(c.body))
		if !e.HasError() {
			t.Fatalf("%s: HasError false for %s", c.name, c.body)
		}
		if !strings.Contains(e.Error(), c.want) {
			t.Fatalf("%s: Error() = %q, want substring %q", c.name, e.Error(), c.want)
		}
	}
	// Success envelopes are not errors.
	for _, body := range []string{
		`{"res_code": 0, "res_message": "success"}`,
		`{"res_code": "0"}`,
		`{"code": "SUCCESS"}`,
		`{}`,
	} {
		if e := parseRespErr([]byte(body)); e.HasError() {
			t.Fatalf("success body %s parsed as error: %q", body, e.Error())
		}
	}
}

// res_code 0 (int) and "0" (string) are both success.
func TestRespErrResCodeZeroForms(t *testing.T) {
	if e := parseRespErr([]byte(`{"res_code": 0}`)); e.HasError() {
		t.Fatal("int 0 must not be an error")
	}
	if e := parseRespErr([]byte(`{"res_code": "0"}`)); e.HasError() {
		t.Fatal("string 0 must not be an error")
	}
}

// Human errors (G7): the quota error, the session error and the
// already-exists error must be Chinese sentences, never a bare
// code or bare English.
func TestMapAPIErrorHumanWords(t *testing.T) {
	quota := mapAPIError("cloud189.Upload", parseRespErr([]byte(`{"res_code": -1, "res_message": "UserDayFlowOverLimited"}`)))
	if !strings.Contains(quota.Error(), "今日上传额度已用完") {
		t.Fatalf("quota error must say 今日上传额度已用完, got %q", quota.Error())
	}
	if !strings.Contains(quota.Error(), "明天再试") {
		t.Fatalf("quota error must say what to do next, got %q", quota.Error())
	}
	exists := mapAPIError("cloud189.Rename", parseRespErr([]byte(`{"res_code": "FileAlreadyExists", "res_message": "exists"}`)))
	if !strings.Contains(exists.Error(), "同名文件已存在") {
		t.Fatalf("already-exists error must be human, got %q", exists.Error())
	}
	if strings.Contains(quota.Error(), "UserDayFlowOverLimited") {
		t.Fatalf("quota error leaks the raw code: %q", quota.Error())
	}
}

// Daily-quota body markers.
func TestIsDailyQuotaError(t *testing.T) {
	if !isDailyQuotaError([]byte(`{"res_message": "UserDayFlowOverLimited"}`)) {
		t.Fatal("UserDayFlowOverLimited must be a quota error")
	}
	if !isDailyQuotaError([]byte(`flow is out of range`)) {
		t.Fatal("flow is out must be a quota error")
	}
	if isDailyQuotaError([]byte(`{"res_code": 0}`)) {
		t.Fatal("success must not be a quota error")
	}
}

// Session-invalid body markers (plan §2.3).
func TestBodySessionInvalid(t *testing.T) {
	if !bodySessionInvalid([]byte(`{"res_message": "userSessionBO is null"}`)) {
		t.Fatal("userSessionBO is null must be session-invalid")
	}
	if !bodySessionInvalid([]byte(`{"code": "InvalidSessionKey"}`)) {
		t.Fatal("InvalidSessionKey must be session-invalid")
	}
	if bodySessionInvalid([]byte(`{"res_code": 0}`)) {
		t.Fatal("success must not be session-invalid")
	}
}

// Time parsing: the three observed formats, with and without a
// zone, plus the narrow no-break space (U+202F) and no-break
// space (U+00A0) before AM/PM. A missing zone means +08.
func TestParse189Time(t *testing.T) {
	cases := []struct {
		in   string
		want string // RFC3339 in +08
	}{
		{"2026-12-02 14:15:16", "2026-12-02T14:15:16+08:00"},
		{"2026-12-02 14:15:16 +08", "2026-12-02T14:15:16+08:00"},
		{"Aug 11, 2026, 10:37:18 PM", "2026-08-11T22:37:18+08:00"},
		{"Aug 11, 2026, 10:37:18 PM +08", "2026-08-11T22:37:18+08:00"},
		{"Aug 11, 2026 10:37:18 PM", "2026-08-11T22:37:18+08:00"},
		{"Aug 11, 2026,\u202f10:37:18 PM", "2026-08-11T22:37:18+08:00"},
		{"Aug 11, 2026,\u00a010:37:18 PM", "2026-08-11T22:37:18+08:00"},
	}
	for _, c := range cases {
		v, err := parse189Time(c.in)
		if err != nil {
			t.Fatalf("parse189Time(%q): %v", c.in, err)
		}
		if got := v.Format(time.RFC3339); got != c.want {
			t.Fatalf("parse189Time(%q) = %s, want %s", c.in, got, c.want)
		}
	}
	if _, err := parse189Time("not a time"); err == nil {
		t.Fatal("garbage must fail to parse")
	}
}

// Str accepts a JSON string id and a JSON number id.
func TestStrUnmarshal(t *testing.T) {
	var s Str
	if err := json.Unmarshal([]byte(`"12345"`), &s); err != nil || s != "12345" {
		t.Fatalf("string id: got %q, err %v", s, err)
	}
	if err := json.Unmarshal([]byte(`12345`), &s); err != nil || s != "12345" {
		t.Fatalf("number id: got %q, err %v", s, err)
	}
	// 18-digit ids must survive exactly: past float64's integer
	// range (2^53) the old "%.0f" rendering rounded them to the
	// nearest multiple of 32 (2026-12-02 真账号：/我的备份
	// parentId=223961239530788512 → FileNotFound).
	if err := json.Unmarshal([]byte(`223961239530788513`), &s); err != nil || s != "223961239530788513" {
		t.Fatalf("18-digit id: got %q, err %v", s, err)
	}
	if err := json.Unmarshal([]byte(`223961239530788512`), &s); err != nil || s != "223961239530788512" {
		t.Fatalf("18-digit id (multiple of 32): got %q, err %v", s, err)
	}
	if err := json.Unmarshal([]byte(`null`), &s); err != nil || s != "" {
		t.Fatalf("null id: got %q, err %v", s, err)
	}
}
