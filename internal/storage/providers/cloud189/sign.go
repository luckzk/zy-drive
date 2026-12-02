// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"bytes"
	"crypto/aes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Signing constants (plan §2.1/§2.4, verified against the frozen
// snapshot 2026-12-02): the official PC client identity. appId
// 9317140619 replaced 8025431004 in v7.2.4.0 (OpenList #3105,
// 2026-10-03) — the old value is dead, never use it.
const (
	appID         = "9317140619"
	passwordLogin = "10020" // clientType for password login
	qrLogin       = "1"     // clientType for QR-code poll
	clientVersion = "7.2.4.0"
	accountType   = "02"
	channelID     = "web_cloud.189.cn"
	clientTypePC  = "TELEPC"
)

// clientSuffix is the query suffix every API call carries:
// clientType=TELEPC, version=7.2.4.0, channelId=web_cloud.189.cn,
// rand=<0–99999>_<0–9999999999>.
func clientSuffix() map[string]string {
	hi, _ := rand.Int(rand.Reader, big.NewInt(100000))
	lo, _ := rand.Int(rand.Reader, big.NewInt(10000000000))
	return map[string]string{
		"clientType": clientTypePC,
		"version":    clientVersion,
		"channelId":  channelID,
		"rand":       fmt.Sprintf("%d_%d", hi.Int64(), lo.Int64()),
	}
}

// signatureOfHmac builds the Signature header value: HMAC-SHA1
// with the sessionSecret as key over
// "SessionKey=<sk>&Operate=<METHOD>&RequestURI=<path only>&Date=<date>"
// plus "&params=<encrypted params>" when params are present.
// The path is the URL path only (no query, no host). Uppercase hex.
func signatureOfHmac(sessionSecret, sessionKey, method, fullURL, date, params string) string {
	path := requestURIPath(fullURL)
	mac := hmac.New(sha1.New, []byte(sessionSecret))
	data := fmt.Sprintf("SessionKey=%s&Operate=%s&RequestURI=%s&Date=%s", sessionKey, method, path, date)
	if params != "" {
		data += "&params=" + params
	}
	mac.Write([]byte(data))
	return strings.ToUpper(hex.EncodeToString(mac.Sum(nil)))
}

// requestURIPath extracts the path component from a full URL the
// way the reference does: everything after the host up to ? or #.
// ("https://api.cloud.189.cn/portal/listFiles.action" ->
// "/portal/listFiles.action".)
var urlPathRe = regexp.MustCompile(`://[^/]+((/[^/\s?#]+)*)`)

func requestURIPath(fullURL string) string {
	if m := urlPathRe.FindStringSubmatch(fullURL); len(m) > 1 {
		return m[1]
	}
	return ""
}

// AesECBEncrypt encrypts data with AES-ECB + PKCS7 padding and
// returns uppercase hex. The key is the sessionSecret's first 16
// characters (EncryptParams enforces that; this function takes
// the key as given).
func AesECBEncrypt(data, key string) (string, error) {
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return "", fmt.Errorf("cloud189: AES 密钥无效：%w", err)
	}
	padded := pkcs7Pad([]byte(data), block.BlockSize())
	out := make([]byte, len(padded))
	size := block.BlockSize()
	for i := 0; i < len(padded); i += size {
		block.Encrypt(out[i:i+size], padded[i:i+size])
	}
	return strings.ToUpper(hex.EncodeToString(out)), nil
}

// EncryptParams encrypts the sorted business params for a signed
// call: AES-ECB with key = sessionSecret[:16], uppercase hex.
// A nil params map encrypts to "" (no `params` query value).
func EncryptParams(params Params, sessionSecret string) (string, error) {
	if params == nil {
		return "", nil
	}
	if len(sessionSecret) < 16 {
		return "", fmt.Errorf("cloud189: sessionSecret 太短，无法签名")
	}
	return AesECBEncrypt(params.Encode(), sessionSecret[:16])
}

// pkcs7Pad appends PKCS7 padding to blockSize.
func pkcs7Pad(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	return append(data, bytes.Repeat([]byte{byte(pad)}, pad)...)
}

// RsaEncrypt encrypts origData with an RSA public key (PEM) using
// PKCS#1 v1.5 padding, returning uppercase hex. The caller adds
// the `pre` prefix (LoginParam.encryptSecret does that).
func RsaEncrypt(publicKeyPEM, origData string) (string, error) {
	block, _ := pem.Decode([]byte(publicKeyPEM))
	if block == nil {
		return "", fmt.Errorf("cloud189: RSA 公钥解析失败")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("cloud189: RSA 公钥解析失败：%w", err)
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return "", fmt.Errorf("cloud189: RSA 公钥不是 RSA 密钥")
	}
	// PKCS#1 v1.5 is what the 189 server expects (the snapshot
	// encrypts the same way); OAEP would be rejected server-side,
	// so the deprecation does not apply here.
	//nolint:staticcheck // 189 协议强制 PKCS#1 v1.5，不可换 OAEP
	enc, err := rsa.EncryptPKCS1v15(rand.Reader, rsaPub, []byte(origData))
	if err != nil {
		return "", fmt.Errorf("cloud189: RSA 加密失败：%w", err)
	}
	return strings.ToUpper(hex.EncodeToString(enc)), nil
}

// httpDateStr returns the current time in HTTP-date (GMT) form
// for the Date header.
func httpDateStr() string {
	return time.Now().UTC().Format(http.TimeFormat)
}

// formatQRDate formats a time for qrcodeLoginState.do's `date`
// field: "YYYY-MM-DDHH:mm:ssSSS" — note the missing separator
// between the date and the hour.
func formatQRDate(t time.Time) string {
	return t.Format("2006-01-0215:04:05.000")
}

// newRequestID mints a fresh X-Request-ID.
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	// UUID v4 shape (version + variant bits), hyphens included.
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// userFingerValue mints a device fingerprint: a 10-digit decimal
// (1e9 + [0, 9e9)), generated once per mount and stored in the
// credential blob. The server uses it to recognise the device;
// missing it marks the device unknown and invites -133.
func userFingerValue() string {
	n, err := rand.Int(rand.Reader, big.NewInt(9000000000))
	if err != nil {
		return fmt.Sprintf("%d", 1000000000+time.Now().UnixNano()%9000000000)
	}
	return fmt.Sprintf("%d", 1000000000+n.Int64())
}
