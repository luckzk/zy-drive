// SPDX-License-Identifier: MPL-2.0
package fileops

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// Plan §11.5 case 14: illegal filenames rejected per
// character with the character named in the message.
func TestValidateName(t *testing.T) {
	caps := domain.Caps{IllegalChars: `"/\\:*?<>|`, MaxPathLen: 400,
		ReservedNames: []string{"CON", "PRN"}}
	for _, bad := range []string{
		`a"b`, `a\b`, "a:b", "a*b", "a?b", "a<b", "a>b", "a|b",
		"a/b", "trailing ", "trailing.", "CON", "con.txt", "", ".", "..",
	} {
		if err := ValidateName(caps, bad); err == nil {
			t.Errorf("ValidateName(%q) = nil, want rejection", bad)
		}
	}
	for _, good := range []string{"报告.docx", "a b.txt", ".hidden", "CONSOLE.txt"} {
		if err := ValidateName(caps, good); err != nil {
			t.Errorf("ValidateName(%q) = %v, want ok", good, err)
		}
	}
	err := ValidateName(caps, "a<b")
	if err == nil || !strings.Contains(err.Error(), "<") {
		t.Fatalf("reason should name the character: %v", err)
	}
}

func TestValidatePathLen(t *testing.T) {
	caps := domain.Caps{MaxPathLen: 400}
	if err := ValidatePathLen(caps, strings.Repeat("a", 401)); err == nil {
		t.Fatal("401-char path accepted")
	}
	if err := ValidatePathLen(caps, strings.Repeat("a", 400)); err != nil {
		t.Fatalf("400-char path rejected: %v", err)
	}
}

func TestConflictCopyRef(t *testing.T) {
	got := ConflictCopyRef("照片/a.jpg", time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC))
	if !strings.HasPrefix(got, "照片/a (conflict copy from this Mac ") ||
		!strings.HasSuffix(got, ").jpg") {
		t.Fatalf("conflict copy ref = %q", got)
	}
}

// TestHashFileContentHash pins Dropbox's content_hash
// algorithm against the documented example shape: sha256
// of concatenated per-4MiB-block sha256 digests; the empty
// file hashes to sha256("").
func TestHashFileContentHash(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := HashFile(empty, "content_hash")
	if err != nil {
		t.Fatal(err)
	}
	wantEmpty := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if got != wantEmpty {
		t.Fatalf("empty content_hash = %s, want %s", got, wantEmpty)
	}
	// >4MiB: two blocks.
	data := make([]byte, 4<<20+123)
	for i := range data {
		data[i] = byte(i % 251)
	}
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = HashFile(big, "content_hash")
	if err != nil {
		t.Fatal(err)
	}
	outer := sha256.New()
	for len(data) > 0 {
		n := 4 << 20
		if n > len(data) {
			n = len(data)
		}
		block := sha256.Sum256(data[:n])
		_, _ = outer.Write(block[:])
		data = data[n:]
	}
	if want := hex.EncodeToString(outer.Sum(nil)); got != want {
		t.Fatalf("big content_hash = %s, want %s", got, want)
	}
	if _, err := HashFile(big, "etag"); err == nil {
		t.Fatal("unknown hash kind must error")
	}
}

// Dropbox answers a missing path with 409 path/not_found
// (move: from_lookup/not_found); that shape must classify
// as not-found, or fpapi maps the 409 to already_exists.
func TestIsNotFoundDropboxShape(t *testing.T) {
	for _, msg := range []string{
		"dropbox api 409: path/not_found/",
		"dropbox api 409: from_lookup/not_found/",
	} {
		if !IsNotFound(errString(msg)) {
			t.Errorf("IsNotFound(%q) = false, want true", msg)
		}
	}
	if IsNotFound(errString("dropbox api 409: path/conflict/file/")) {
		t.Error("path/conflict must not classify as not-found")
	}
}

type errString string

func (e errString) Error() string { return string(e) }
