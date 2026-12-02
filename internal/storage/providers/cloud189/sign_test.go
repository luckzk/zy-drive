// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

// AES-ECB + PKCS7 known vectors, computed with openssl
// (key "0123456789abcdef"):
//
//	"fileId=123&folderId=-11" -> 368190D7DCA72FA73A6A50F84BD0BAA2536B453526CA2E5F28467AB69FE06C3A
//	"hello"                   -> 674C7EF38E78CABD9CEC9C125823A639
func TestAesECBEncryptKnownVectors(t *testing.T) {
	key := "0123456789abcdef"
	cases := []struct {
		plain string
		want  string
	}{
		{"fileId=123&folderId=-11", "368190D7DCA72FA73A6A50F84BD0BAA2536B453526CA2E5F28467AB69FE06C3A"},
		{"hello", "674C7EF38E78CABD9CEC9C125823A639"},
		{"", "377222E061A924C591CD9C27EA163ED4"},
	}
	for _, c := range cases {
		got, err := AesECBEncrypt(c.plain, key)
		if err != nil {
			t.Fatalf("AesECBEncrypt(%q): %v", c.plain, err)
		}
		if got != c.want {
			t.Fatalf("AesECBEncrypt(%q) = %s, want %s", c.plain, got, c.want)
		}
	}
}

// The empty-plaintext vector above is the PKCS7 full-block case:
// openssl gives 377222E061A924C591CD9C27EA163ED4 for it.
func TestAesECBEncryptEmptyVector(t *testing.T) {
	got, err := AesECBEncrypt("", "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if got != "377222E061A924C591CD9C27EA163ED4" {
		t.Fatalf("empty plaintext: got %s", got)
	}
}

// EncryptParams uses only the first 16 chars of the session
// secret as the AES key, and a nil params map encrypts to "".
func TestEncryptParamsKeyTruncation(t *testing.T) {
	enc, err := EncryptParams(Params{"b": "2", "a": "1"}, "0123456789abcdefLONGERSECRET")
	if err != nil {
		t.Fatal(err)
	}
	// Same plaintext encrypted with the truncated key must match
	// a direct AES-ECB call with the 16-char key.
	want, err := AesECBEncrypt("a=1&b=2", "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if enc != want {
		t.Fatalf("EncryptParams = %s, want %s (params must sort)", enc, want)
	}
	if enc2, err := EncryptParams(nil, "0123456789abcdef"); err != nil || enc2 != "" {
		t.Fatalf("nil params: got %q, err %v", enc2, err)
	}
	if _, err := EncryptParams(Params{"a": "1"}, "short"); err == nil {
		t.Fatal("short sessionSecret must fail")
	}
}

// HMAC-SHA1 RFC 2202 test case 2 (key "Jefe").
func TestSignatureOfHmacRFC2202(t *testing.T) {
	mac := hmac.New(sha1.New, []byte("Jefe"))
	mac.Write([]byte("what do ya want for nothing?"))
	got := strings.ToUpper(hex.EncodeToString(mac.Sum(nil)))
	if got != "EFFCDF6AE5EB2FA2D27416D5F184DF9C259A7C79" {
		t.Fatalf("RFC2202 case 2: got %s", got)
	}
}

// signatureOfHmac message construction (plan §2.4), verified
// against openssl-computed values.
func TestSignatureOfHmacVectors(t *testing.T) {
	secret, key := "testsecret123456", "SK123"
	url := "https://api.cloud.189.cn/portal/getUserSizeInfo.action"
	date := "Thu, 01 Jan 2026 00:00:00 GMT"
	got := signatureOfHmac(secret, key, "GET", url, date, "")
	if got != "3FD1367836AE9ACE7EA74AFA0B68A4BBCB662A88" {
		t.Fatalf("no-params signature: got %s", got)
	}
	got = signatureOfHmac(secret, key, "GET", url, date, "ABCDEF0123456789")
	if got != "AA7895D7FE074AA00295E810F038F6E379030641" {
		t.Fatalf("with-params signature: got %s", got)
	}
}

// requestURIPath keeps the path only (no host, no query).
func TestRequestURIPath(t *testing.T) {
	cases := map[string]string{
		"https://api.cloud.189.cn/portal/listFiles.action":       "/portal/listFiles.action",
		"https://api.cloud.189.cn/portal/listFiles.action?a=1":   "/portal/listFiles.action",
		"https://open.e.189.cn/api/logbox/oauth2/loginSubmit.do": "/api/logbox/oauth2/loginSubmit.do",
	}
	for in, want := range cases {
		if got := requestURIPath(in); got != want {
			t.Fatalf("requestURIPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// clientSuffix carries the four fixed fields plus a random pair.
func TestClientSuffix(t *testing.T) {
	s := clientSuffix()
	if s["clientType"] != "TELEPC" || s["version"] != "7.2.4.0" || s["channelId"] != "web_cloud.189.cn" {
		t.Fatalf("clientSuffix fixed fields wrong: %v", s)
	}
	if s["rand"] == "" || !strings.Contains(s["rand"], "_") {
		t.Fatalf("clientSuffix rand missing: %v", s)
	}
	if s2 := clientSuffix(); s["rand"] == s2["rand"] {
		t.Fatalf("clientSuffix rand must vary: %q", s["rand"])
	}
}

// formatQRDate: "YYYY-MM-DDHH:mm:ssSSS" with no separator
// between the date and the hour.
func TestFormatQRDate(t *testing.T) {
	ts := time.Date(2026, 12, 2, 14, 15, 16, 123000000, time.UTC)
	if got := formatQRDate(ts); got != "2026-12-0214:15:16.123" {
		t.Fatalf("formatQRDate = %q", got)
	}
}

// Params.Encode sorts keys and joins k=v with &.
func TestParamsEncode(t *testing.T) {
	p := Params{"z": "26", "a": "1", "m": "13"}
	if got := p.Encode(); got != "a=1&m=13&z=26" {
		t.Fatalf("Encode = %q", got)
	}
	if got := (Params)(nil).Encode(); got != "" {
		t.Fatalf("nil Encode = %q", got)
	}
}

// newRequestID is UUID-shaped and unique per call.
func TestNewRequestID(t *testing.T) {
	a, b := newRequestID(), newRequestID()
	if a == b {
		t.Fatal("request ids must differ")
	}
	for _, id := range []string{a, b} {
		parts := strings.Split(id, "-")
		if len(parts) != 5 {
			t.Fatalf("request id %q is not UUID-shaped", id)
		}
	}
}

// userFingerValue is a 10-digit decimal in [1e9, 1e10).
func TestUserFingerValue(t *testing.T) {
	for i := 0; i < 10; i++ {
		f := userFingerValue()
		if len(f) != 10 || f[0] < '1' || f[0] > '9' {
			t.Fatalf("user finger %q is not a 10-digit number", f)
		}
	}
}
