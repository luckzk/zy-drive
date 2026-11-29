// SPDX-License-Identifier: MPL-2.0
package upload

import (
	"strings"
	"testing"
	"time"
)

// TestComputeFingerprint pins the v0.23.0 fingerprint format:
// "<size>:<mtimeUnixNano>:<sha256hex(first up to 1 MiB)>".
// Same inputs fingerprint the same; any of size, mtime or head
// bytes changing changes the fingerprint.
func TestComputeFingerprint(t *testing.T) {
	mod := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	head := []byte("first-megabyte-bytes")
	fp := ComputeFingerprint(12_000_000, mod, head)
	parts := strings.Split(fp, ":")
	if len(parts) != 3 {
		t.Fatalf("fingerprint %q: want 3 colon-separated parts", fp)
	}
	if parts[0] != "12000000" || parts[1] != "1795953600000000000" {
		t.Fatalf("fingerprint %q: size/mtime parts wrong", fp)
	}
	if len(parts[2]) != 64 {
		t.Fatalf("fingerprint %q: sha256 hex must be 64 chars", fp)
	}
	if got := ComputeFingerprint(12_000_000, mod, head); got != fp {
		t.Fatalf("fingerprint not deterministic: %q vs %q", got, fp)
	}
	for name, tc := range map[string]struct {
		size int64
		when time.Time
		head []byte
	}{
		"size":  {12_000_001, mod, head},
		"mtime": {12_000_000, mod.Add(time.Second), head},
		"head":  {12_000_000, mod, []byte("different-bytes")},
	} {
		if got := ComputeFingerprint(tc.size, tc.when, tc.head); got == fp {
			t.Fatalf("fingerprint unchanged when %s changed: %q", name, got)
		}
	}
}

// TestPartHashAlgo pins the v0.23.0 per-part hash rule: SetPartHash
// records algorithm + hash, SetPartMD5 is MD5, and MarkUploaded
// fills an empty HashAlgo with MD5 but never clobbers an explicit
// non-MD5 algorithm.
func TestPartHashAlgo(t *testing.T) {
	s, err := NewSession("s1", "a/b.bin", 12_000_000, 5_000_000)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	s.SetPartHash(1, HashSHA1, "deadbeef")
	if s.Parts[0].HashAlgo != HashSHA1 || s.Parts[0].MD5 != "deadbeef" {
		t.Fatalf("SetPartHash: got (%q, %q), want (sha1, deadbeef)", s.Parts[0].HashAlgo, s.Parts[0].MD5)
	}
	s.SetPartMD5(2, "0123456789abcdef0123456789abcdef")
	if s.Parts[1].HashAlgo != HashMD5 || s.Parts[1].MD5 != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("SetPartMD5: got (%q, %q), want (md5, ...)", s.Parts[1].HashAlgo, s.Parts[1].MD5)
	}
	s.MarkUploaded(1, `"etag-1"`, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if s.Parts[0].HashAlgo != HashSHA1 {
		t.Fatalf("MarkUploaded clobbered explicit algo: got %q, want sha1", s.Parts[0].HashAlgo)
	}
	s.MarkUploaded(3, `"etag-3"`, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if s.Parts[2].HashAlgo != HashMD5 {
		t.Fatalf("MarkUploaded empty algo: got %q, want md5", s.Parts[2].HashAlgo)
	}
}

// TestIsResumable pins the v0.23.0 lifecycle rule: only an empty
// status (pre-v0.23.0 rows) or "active" resumes.
func TestIsResumable(t *testing.T) {
	s, err := NewSession("s1", "a/b.bin", 5_000_000, 5_000_000)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	for _, status := range []string{"", SessionActive} {
		s.Status = status
		if !s.IsResumable() {
			t.Fatalf("Status %q must be resumable", status)
		}
	}
	for _, status := range []string{SessionDone, SessionExpired, SessionAbandoned} {
		s.Status = status
		if s.IsResumable() {
			t.Fatalf("Status %q must NOT be resumable", status)
		}
	}
}
