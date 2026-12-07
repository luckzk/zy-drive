// SPDX-License-Identifier: MPL-2.0
package vault

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex %q: %v", s, err)
	}
	return b
}

// RFC 5297 appendix A.1 (AES-128-SIV, one 24-byte AD).
func TestSIVRFC5297Vector(t *testing.T) {
	key := mustHex(t, "fffefdfcfbfaf9f8f7f6f5f4f3f2f1f0f0f1f2f3f4f5f6f7f8f9fafbfcfdfeff")
	ad := mustHex(t, "101112131415161718191a1b1c1d1e1f2021222324252627")
	pt := mustHex(t, "112233445566778899aabbccddee")
	want := mustHex(t, "85632d07c6e8f37f950acd320a2ecc9340c02b9690c4dc04daef7f6afe5c")
	got, err := sivEncrypt(key, [][]byte{ad}, pt)
	if err != nil {
		t.Fatalf("sivEncrypt: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("SIV vector mismatch:\n got %x\nwant %x", got, want)
	}
	back, err := sivDecrypt(key, [][]byte{ad}, got)
	if err != nil || !bytes.Equal(back, pt) {
		t.Fatalf("sivDecrypt = %x, %v", back, err)
	}
	// Wrong AD and tampered ciphertext must both fail.
	if _, err := sivDecrypt(key, [][]byte{[]byte("other-dir")}, got); !errors.Is(err, errSIVAuth) {
		t.Fatalf("wrong AD err = %v", err)
	}
	got[20] ^= 1
	if _, err := sivDecrypt(key, [][]byte{ad}, got); !errors.Is(err, errSIVAuth) {
		t.Fatalf("tampered err = %v", err)
	}
}

func TestKeyWrapRoundTripAndWrongKEK(t *testing.T) {
	kek := make([]byte, 32)
	plain := make([]byte, 32)
	_, _ = rand.Read(kek)
	_, _ = rand.Read(plain)
	wrapped, err := aesKeyWrap(kek, plain)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	if len(wrapped) != 40 {
		t.Fatalf("wrapped len = %d, want 40", len(wrapped))
	}
	back, err := aesKeyUnwrap(kek, wrapped)
	if err != nil || !bytes.Equal(back, plain) {
		t.Fatalf("unwrap = %x, %v", back, err)
	}
	kek[0] ^= 1
	if _, err := aesKeyUnwrap(kek, wrapped); !errors.Is(err, errKeyWrapIntegrity) {
		t.Fatalf("wrong KEK err = %v", err)
	}
}

var recoveryCodeRe = regexp.MustCompile(`^ZYV1(-[A-Z2-7]{4}){8}$`)

func TestVaultConfigUnlockChangeRegenerate(t *testing.T) {
	cfg, master, code, err := NewVault("correct horse battery")
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	if !recoveryCodeRe.MatchString(code) {
		t.Fatalf("recovery code format %q", code)
	}
	data, err := cfg.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	parsed, err := ParseConfig(data)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if got, err := parsed.UnlockWithPassphrase("correct horse battery"); err != nil || !bytes.Equal(got, master) {
		t.Fatalf("passphrase unlock = %x, %v", got, err)
	}
	if _, err := parsed.UnlockWithPassphrase("wrong passphrase"); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("wrong passphrase err = %v", err)
	}
	// Recovery code is forgiving about case and dashes.
	if got, err := parsed.UnlockWithRecoveryCode(strings.ToLower(code)); err != nil || !bytes.Equal(got, master) {
		t.Fatalf("recovery unlock = %x, %v", got, err)
	}
	if _, err := parsed.UnlockWithRecoveryCode("ZYV1-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA"); !errors.Is(err, ErrWrongRecoveryCode) {
		t.Fatalf("wrong recovery err = %v", err)
	}
	if _, err := parsed.UnlockWithRecoveryCode("not a code"); !errors.Is(err, ErrWrongRecoveryCode) {
		t.Fatalf("malformed recovery err = %v", err)
	}

	// Change passphrase: old dies, new works, recovery untouched.
	if err := parsed.ChangePassphrase(master, "new passphrase 123"); err != nil {
		t.Fatalf("ChangePassphrase: %v", err)
	}
	if _, err := parsed.UnlockWithPassphrase("correct horse battery"); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("old passphrase still works: %v", err)
	}
	if got, err := parsed.UnlockWithPassphrase("new passphrase 123"); err != nil || !bytes.Equal(got, master) {
		t.Fatalf("new passphrase unlock = %x, %v", got, err)
	}
	// Regenerate recovery: old code dies, new code works.
	newCode, err := parsed.RegenerateRecoveryCode(master)
	if err != nil {
		t.Fatalf("RegenerateRecoveryCode: %v", err)
	}
	if !recoveryCodeRe.MatchString(newCode) || newCode == code {
		t.Fatalf("new recovery code %q", newCode)
	}
	if _, err := parsed.UnlockWithRecoveryCode(code); !errors.Is(err, ErrWrongRecoveryCode) {
		t.Fatalf("old recovery code still works: %v", err)
	}
	if got, err := parsed.UnlockWithRecoveryCode(newCode); err != nil || !bytes.Equal(got, master) {
		t.Fatalf("new recovery unlock = %x, %v", got, err)
	}
}

func testKeys(t *testing.T) (contentKey, nameKey []byte) {
	t.Helper()
	master := make([]byte, 32)
	_, _ = rand.Read(master)
	var err error
	if contentKey, err = ContentWrapKey(master); err != nil {
		t.Fatal(err)
	}
	if nameKey, err = FilenameKey(master); err != nil {
		t.Fatal(err)
	}
	if len(contentKey) != 32 || len(nameKey) != 64 {
		t.Fatalf("subkey lengths %d/%d", len(contentKey), len(nameKey))
	}
	return contentKey, nameKey
}

func TestNameRoundTrip(t *testing.T) {
	_, nameKey := testKeys(t)
	dirA, _ := NewDirID()
	dirB, _ := NewDirID()
	for _, name := range []string{"a.txt", "照片 2026.jpg", "x", ".hidden", "a.b.c.tar.gz"} {
		enc, err := EncryptName(nameKey, dirA, name, false)
		if err != nil {
			t.Fatalf("EncryptName %q: %v", name, err)
		}
		if !strings.HasSuffix(enc, FileSuffix) || strings.Contains(enc, "/") {
			t.Fatalf("cipher name %q", enc)
		}
		// Deterministic in the same directory, different elsewhere.
		again, _ := EncryptName(nameKey, dirA, name, false)
		other, _ := EncryptName(nameKey, dirB, name, false)
		if again != enc {
			t.Fatalf("not deterministic: %q vs %q", enc, again)
		}
		if other == enc {
			t.Fatalf("same cipher name in another directory")
		}
		back, err := DecryptName(nameKey, dirA, enc, false)
		if err != nil || back != name {
			t.Fatalf("DecryptName = %q, %v; want %q", back, err, name)
		}
		if _, err := DecryptName(nameKey, dirB, enc, false); err == nil {
			t.Fatalf("decrypt under wrong parent succeeded for %q", name)
		}
	}
	encDir, err := EncryptName(nameKey, dirA, "子文件夹", true)
	if err != nil || strings.HasSuffix(encDir, FileSuffix) {
		t.Fatalf("dir cipher name %q, %v", encDir, err)
	}
	if back, err := DecryptName(nameKey, dirA, encDir, true); err != nil || back != "子文件夹" {
		t.Fatalf("dir name round trip = %q, %v", back, err)
	}
	// Over-long names are rejected, never mangled.
	if _, err := EncryptName(nameKey, dirA, strings.Repeat("长", 100)+".txt", false); !errors.Is(err, ErrNameTooLong) {
		t.Fatalf("long name err = %v", err)
	}
	if _, err := EncryptName(nameKey, dirA, "a/b", false); err == nil {
		t.Fatalf("slash name accepted")
	}
}

func TestDirIDRoundTrip(t *testing.T) {
	contentKey, _ := testKeys(t)
	id, _ := NewDirID()
	body, err := EncryptDirID(contentKey, id)
	if err != nil {
		t.Fatal(err)
	}
	back, err := DecryptDirID(contentKey, body)
	if err != nil || !bytes.Equal(back, id) {
		t.Fatalf("dir id round trip = %x, %v", back, err)
	}
	other, _ := testKeys(t)
	if _, err := DecryptDirID(other, body); err == nil {
		t.Fatalf("dir id decrypted under wrong key")
	}
}

func TestContentRoundTripSizes(t *testing.T) {
	contentKey, _ := testKeys(t)
	for _, size := range []int{0, 1, 100, ChunkSize - 1, ChunkSize, ChunkSize + 1, 200000} {
		plain := make([]byte, size)
		_, _ = rand.Read(plain)
		for _, known := range []bool{true, false} {
			declared := int64(size)
			if !known {
				declared = -1
			}
			r, err := NewEncryptReader(contentKey, bytes.NewReader(plain), declared)
			if err != nil {
				t.Fatal(err)
			}
			ciphertext, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			if int64(len(ciphertext)) != CiphertextSize(int64(size)) {
				t.Fatalf("size %d: ciphertext %d, want %d", size, len(ciphertext), CiphertextSize(int64(size)))
			}
			if derived, err := PlaintextSize(int64(len(ciphertext))); err != nil || derived != int64(size) {
				t.Fatalf("size %d: PlaintextSize = %d, %v", size, derived, err)
			}
			back, err := DecryptBytes(contentKey, ciphertext)
			if err != nil || !bytes.Equal(back, plain) {
				t.Fatalf("size %d known=%v round trip err %v equal %v", size, known, err, bytes.Equal(back, plain))
			}
		}
	}
	// Impossible ciphertext sizes are rejected.
	for _, bad := range []int64{0, HeaderSize, HeaderSize + 15, CiphertextSize(ChunkSize) + 1} {
		if _, err := PlaintextSize(bad); err == nil {
			t.Fatalf("PlaintextSize(%d) accepted", bad)
		}
	}
}

func TestContentTamperTruncateReorder(t *testing.T) {
	contentKey, _ := testKeys(t)
	plain := make([]byte, 2*ChunkSize+100)
	_, _ = rand.Read(plain)
	ciphertext, err := EncryptBytes(contentKey, plain)
	if err != nil {
		t.Fatal(err)
	}
	clone := func() []byte { return append([]byte(nil), ciphertext...) }
	cases := map[string][]byte{}
	flip := clone()
	flip[HeaderSize+10] ^= 1
	cases["body byte flip"] = flip
	flipHeader := clone()
	flipHeader[10] ^= 1 // wrapped file key
	cases["header byte flip"] = flipHeader
	flipNonce := clone()
	flipNonce[50] ^= 1
	cases["nonce byte flip"] = flipNonce
	cases["truncated final chunk"] = clone()[:len(ciphertext)-16]
	cases["truncated mid chunk"] = clone()[:len(ciphertext)-1000]
	cases["truncated to header"] = clone()[:HeaderSize]
	cases["appended byte"] = append(clone(), 0x42)
	// Swap chunk 0 and chunk 1.
	reordered := clone()
	c0 := append([]byte(nil), reordered[HeaderSize:HeaderSize+ChunkSize+16]...)
	copy(reordered[HeaderSize:], reordered[HeaderSize+ChunkSize+16:HeaderSize+2*(ChunkSize+16)])
	copy(reordered[HeaderSize+ChunkSize+16:], c0)
	cases["chunks reordered"] = reordered
	// Splice a chunk from another file under the same key.
	other, _ := EncryptBytes(contentKey, plain)
	spliced := clone()
	copy(spliced[HeaderSize:], other[HeaderSize:HeaderSize+ChunkSize+16])
	cases["chunk spliced from another file"] = spliced

	for name, data := range cases {
		if _, err := DecryptBytes(contentKey, data); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("%s: err = %v, want ErrCorrupt", name, err)
		}
	}
	otherKey, _ := testKeys(t)
	if _, err := DecryptBytes(otherKey, ciphertext); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("wrong key err = %v", err)
	}
}

func TestRangeDecrypt(t *testing.T) {
	contentKey, _ := testKeys(t)
	plain := make([]byte, 3*ChunkSize+12345)
	_, _ = rand.Read(plain)
	ciphertext, err := EncryptBytes(contentKey, plain)
	if err != nil {
		t.Fatal(err)
	}
	fetch := func(off, length int64) ([]byte, error) {
		if off >= int64(len(ciphertext)) {
			return nil, io.EOF
		}
		end := off + length
		if end > int64(len(ciphertext)) {
			end = int64(len(ciphertext))
		}
		return ciphertext[off:end], nil
	}
	ranges := [][2]int64{
		{0, 10}, {0, int64(len(plain))}, {ChunkSize - 5, 10},
		{ChunkSize, ChunkSize}, {int64(len(plain)) - 1, 100},
		{12345, 200000}, {0, -1}, {50000, 0},
	}
	for _, rg := range ranges {
		rc, err := NewRangeDecryptReader(contentKey, fetch, int64(len(ciphertext)), rg[0], rg[1])
		if err != nil {
			t.Fatalf("range %v: %v", rg, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("range %v read: %v", rg, err)
		}
		end := int64(len(plain))
		if rg[1] >= 0 && rg[0]+rg[1] < end {
			end = rg[0] + rg[1]
		}
		if !bytes.Equal(got, plain[rg[0]:end]) {
			t.Fatalf("range %v mismatch (%d bytes)", rg, len(got))
		}
	}
	// Offset at/past EOF is an error.
	if _, err := NewRangeDecryptReader(contentKey, fetch, int64(len(ciphertext)), int64(len(plain)), 1); err == nil {
		t.Fatalf("offset == size accepted")
	}
	// Truncation is caught up front even for a middle range.
	truncated := ciphertext[:len(ciphertext)-16]
	fetchTrunc := func(off, length int64) ([]byte, error) {
		if off >= int64(len(truncated)) {
			return nil, io.EOF
		}
		end := off + length
		if end > int64(len(truncated)) {
			end = int64(len(truncated))
		}
		return truncated[off:end], nil
	}
	if _, err := NewRangeDecryptReader(contentKey, fetchTrunc, int64(len(truncated)), 0, 10); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("truncated range err = %v", err)
	}
	// Tampered chunk inside the range fails on read.
	tampered := append([]byte(nil), ciphertext...)
	tampered[HeaderSize+ChunkSize+16+5] ^= 1
	fetchT := func(off, length int64) ([]byte, error) {
		end := off + length
		if end > int64(len(tampered)) {
			end = int64(len(tampered))
		}
		return tampered[off:end], nil
	}
	rc, err := NewRangeDecryptReader(contentKey, fetchT, int64(len(tampered)), ChunkSize, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(rc); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("tampered range read err = %v", err)
	}
}

type slowReader struct{ r io.Reader }

func (s slowReader) Read(p []byte) (int, error) {
	if len(p) > 7 {
		p = p[:7]
	}
	return s.r.Read(p)
}

func TestContentSlowStreams(t *testing.T) {
	contentKey, _ := testKeys(t)
	plain := make([]byte, ChunkSize+999)
	_, _ = rand.Read(plain)
	r, err := NewEncryptReader(contentKey, slowReader{bytes.NewReader(plain)}, -1)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := io.ReadAll(slowReader{r})
	if err != nil {
		t.Fatal(err)
	}
	back, err := io.ReadAll(NewDecryptReader(contentKey, slowReader{bytes.NewReader(ciphertext)}))
	if err != nil || !bytes.Equal(back, plain) {
		t.Fatalf("slow stream round trip err %v", err)
	}
}
