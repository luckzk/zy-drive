// SPDX-License-Identifier: MPL-2.0
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"errors"
	"fmt"
)

// AES-SIV (RFC 5297), hand-written on top of AES-CMAC (RFC 4493):
// no SIV library is in go.mod. Deterministic authenticated
// encryption is what filename encryption needs — the same name in
// the same directory always maps to the same ciphertext name, so
// a plaintext path resolves to a ciphertext path without listing,
// while the parent directory ID as associated data stops a file
// being moved to another directory unnoticed.
//
// The key is double length: K1 (first half) keys CMAC/S2V, K2
// (second half) keys AES-CTR. A 64-byte key is AES-256-SIV (what
// vault filenames use); 32 bytes is AES-128-SIV (the RFC 5297
// appendix A.1 test vector).

var errSIVAuth = errors.New("vault: SIV authentication failed")

// dbl doubles a 128-bit value in GF(2^128) (RFC 4493 §2.3).
func dbl(b []byte) []byte {
	out := make([]byte, 16)
	carry := byte(0)
	for i := 15; i >= 0; i-- {
		out[i] = b[i]<<1 | carry
		carry = b[i] >> 7
	}
	if carry != 0 {
		out[15] ^= 0x87
	}
	return out
}

func xor16(a, b []byte) []byte {
	out := make([]byte, 16)
	for i := range out {
		out[i] = a[i] ^ b[i]
	}
	return out
}

// aesCMAC computes AES-CMAC (RFC 4493) of msg under key.
func aesCMAC(key, msg []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	l := make([]byte, 16)
	block.Encrypt(l, l)
	k1 := dbl(l)
	k2 := dbl(k1)

	n := (len(msg) + 15) / 16
	if n == 0 {
		n = 1
	}
	var last []byte
	if len(msg) > 0 && len(msg)%16 == 0 {
		last = xor16(msg[(n-1)*16:], k1)
	} else {
		padded := make([]byte, 16)
		rem := msg[(n-1)*16:]
		copy(padded, rem)
		padded[len(rem)] = 0x80
		last = xor16(padded, k2)
	}
	x := make([]byte, 16)
	y := make([]byte, 16)
	for i := 0; i < n-1; i++ {
		for j := range y {
			y[j] = x[j] ^ msg[i*16+j]
		}
		block.Encrypt(x, y)
	}
	for j := range y {
		y[j] = x[j] ^ last[j]
	}
	block.Encrypt(x, y)
	return x, nil
}

// s2v is the RFC 5297 §2.4 synthetic-IV derivation over the
// associated-data vector and the plaintext.
func s2v(k1 []byte, ad [][]byte, plaintext []byte) ([]byte, error) {
	d, err := aesCMAC(k1, make([]byte, 16))
	if err != nil {
		return nil, err
	}
	for _, s := range ad {
		mac, err := aesCMAC(k1, s)
		if err != nil {
			return nil, err
		}
		d = xor16(dbl(d), mac)
	}
	var t []byte
	if len(plaintext) >= 16 {
		t = append([]byte(nil), plaintext...)
		for i := 0; i < 16; i++ {
			t[len(t)-16+i] ^= d[i]
		}
	} else {
		padded := make([]byte, 16)
		copy(padded, plaintext)
		padded[len(plaintext)] = 0x80
		t = xor16(dbl(d), padded)
	}
	return aesCMAC(k1, t)
}

func sivSplitKey(key []byte) (k1, k2 []byte, err error) {
	switch len(key) {
	case 32, 48, 64:
		return key[:len(key)/2], key[len(key)/2:], nil
	default:
		return nil, nil, fmt.Errorf("vault: SIV key length %d", len(key))
	}
}

// sivEncrypt encrypts plaintext under the double-length key with
// associated data ad, returning V || CTR-ciphertext.
func sivEncrypt(key []byte, ad [][]byte, plaintext []byte) ([]byte, error) {
	k1, k2, err := sivSplitKey(key)
	if err != nil {
		return nil, err
	}
	v, err := s2v(k1, ad, plaintext)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(k2)
	if err != nil {
		return nil, err
	}
	iv := append([]byte(nil), v...)
	iv[8] &= 0x7f
	iv[12] &= 0x7f
	out := make([]byte, 0, 16+len(plaintext))
	out = append(out, v...)
	ct := make([]byte, len(plaintext))
	cipher.NewCTR(block, iv).XORKeyStream(ct, plaintext)
	out = append(out, ct...)
	return out, nil
}

// sivDecrypt reverses sivEncrypt; any tampering (or a different
// associated-data vector, e.g. the wrong parent directory) fails
// with errSIVAuth.
func sivDecrypt(key []byte, ad [][]byte, ciphertext []byte) ([]byte, error) {
	k1, k2, err := sivSplitKey(key)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) < 16 {
		return nil, errSIVAuth
	}
	v, ct := ciphertext[:16], ciphertext[16:]
	block, err := aes.NewCipher(k2)
	if err != nil {
		return nil, err
	}
	iv := append([]byte(nil), v...)
	iv[8] &= 0x7f
	iv[12] &= 0x7f
	pt := make([]byte, len(ct))
	cipher.NewCTR(block, iv).XORKeyStream(pt, ct)
	expect, err := s2v(k1, ad, pt)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(expect, v) != 1 {
		return nil, errSIVAuth
	}
	return pt, nil
}
