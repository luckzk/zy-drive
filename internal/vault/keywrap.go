// SPDX-License-Identifier: MPL-2.0
package vault

import (
	"crypto/aes"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
)

// AES Key Wrap (RFC 3394), hand-written: neither the standard
// library nor golang.org/x/crypto ships it. It wraps the 32-byte
// master key under a passphrase/recovery KEK and each 32-byte file
// key under the content-wrap key, so the plaintext is always a
// multiple of 8 bytes and at least 16 bytes; the wrapped form is
// 8 bytes longer and carries its own integrity check (the AIV).

var errKeyWrapIntegrity = errors.New("vault: key wrap integrity check failed")

var keyWrapAIV = []byte{0xA6, 0xA6, 0xA6, 0xA6, 0xA6, 0xA6, 0xA6, 0xA6}

// aesKeyWrap wraps plaintext (len >= 16, multiple of 8) under kek
// (16/24/32 bytes).
func aesKeyWrap(kek, plaintext []byte) ([]byte, error) {
	if len(plaintext) < 16 || len(plaintext)%8 != 0 {
		return nil, fmt.Errorf("vault: key wrap plaintext length %d", len(plaintext))
	}
	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, err
	}
	n := len(plaintext) / 8
	a := make([]byte, 8)
	copy(a, keyWrapAIV)
	r := make([][]byte, n)
	for i := range r {
		r[i] = append([]byte(nil), plaintext[i*8:(i+1)*8]...)
	}
	var buf [16]byte
	for j := 0; j <= 5; j++ {
		for i := 1; i <= n; i++ {
			copy(buf[:8], a)
			copy(buf[8:], r[i-1])
			block.Encrypt(buf[:], buf[:])
			t := uint64(n*j + i)
			binary.BigEndian.PutUint64(a, binary.BigEndian.Uint64(buf[:8])^t)
			copy(r[i-1], buf[8:])
		}
	}
	out := make([]byte, 0, len(plaintext)+8)
	out = append(out, a...)
	for _, chunk := range r {
		out = append(out, chunk...)
	}
	return out, nil
}

// aesKeyUnwrap reverses aesKeyWrap. A wrong KEK (wrong passphrase,
// wrong recovery code) fails the AIV integrity check and returns
// errKeyWrapIntegrity — that check is how unlock tells a wrong
// secret from a corrupt config.
func aesKeyUnwrap(kek, wrapped []byte) ([]byte, error) {
	if len(wrapped) < 24 || len(wrapped)%8 != 0 {
		return nil, fmt.Errorf("vault: key unwrap length %d", len(wrapped))
	}
	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, err
	}
	n := len(wrapped)/8 - 1
	a := append([]byte(nil), wrapped[:8]...)
	r := make([][]byte, n)
	for i := range r {
		r[i] = append([]byte(nil), wrapped[(i+1)*8:(i+2)*8]...)
	}
	var buf [16]byte
	for j := 5; j >= 0; j-- {
		for i := n; i >= 1; i-- {
			t := uint64(n*j + i)
			binary.BigEndian.PutUint64(buf[:8], binary.BigEndian.Uint64(a)^t)
			copy(buf[8:], r[i-1])
			block.Decrypt(buf[:], buf[:])
			copy(a, buf[:8])
			copy(r[i-1], buf[8:])
		}
	}
	if subtle.ConstantTimeCompare(a, keyWrapAIV) != 1 {
		return nil, errKeyWrapIntegrity
	}
	out := make([]byte, 0, n*8)
	for _, chunk := range r {
		out = append(out, chunk...)
	}
	return out, nil
}
