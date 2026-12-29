// SPDX-License-Identifier: MPL-2.0
package coreserver

// Audit item 9: the identity challenge proves token
// possession via HMAC(nonce) without the token being sent,
// so the shell never loads/injects against a squatter on
// the fixed port.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func identityProof(t *testing.T, s *Server, nonce string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/identity?nonce="+nonce, nil)
	req.Host = "127.0.0.1:18765"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	var out struct {
		Proof string `json:"proof"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if strings.Contains(rec.Body.String(), "test-token") {
		t.Fatal("identity response leaked the token")
	}
	return rec.Code, out.Proof
}

func TestCoreIdentityChallenge(t *testing.T) {
	s := newTestServer(t)
	nonce := "0123456789abcdef0123456789abcdef"
	code, proof := identityProof(t, s, nonce)
	if code != http.StatusOK {
		t.Fatalf("identity code = %d", code)
	}
	mac := hmac.New(sha256.New, []byte("test-token"))
	mac.Write([]byte("zydrive-core-identity:" + nonce))
	if want := hex.EncodeToString(mac.Sum(nil)); proof != want {
		t.Fatalf("proof = %q, want %q", proof, want)
	}
	// A different nonce yields a different proof (no replay
	// of a captured response against a fresh challenge).
	_, proof2 := identityProof(t, s, "fedcba9876543210fedcba9876543210")
	if proof2 == proof {
		t.Fatal("proof does not bind the nonce")
	}
	// Short/absent nonce is refused.
	if code, _ := identityProof(t, s, "short"); code != http.StatusNotFound {
		t.Fatalf("short nonce code = %d, want 404", code)
	}
}
