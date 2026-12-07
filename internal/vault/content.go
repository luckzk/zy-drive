// SPDX-License-Identifier: MPL-2.0
package vault

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Content format (design §3), one ciphertext object per file:
//
//	header (65 bytes): magic "ZYV1" | version 1 | wrapped file key
//	                   (40) | base nonce (12) | plaintext size
//	                   int64 BE (-1 = unknown at upload time)
//	body: 64 KiB plaintext chunks, each AES-256-GCM sealed under
//	      the per-file key. Chunk i uses nonce = base nonce with
//	      its last 4 bytes += i, AAD = SHA256(header) || uint64
//	      BE i — so chunks cannot be reordered, spliced across
//	      files, or replayed at another offset.
//	tail: one final empty chunk (index = number of data chunks,
//	      AAD additionally carries a 0x01 final marker). A stream
//	      that ends without it is truncated and decryption fails
//	      instead of silently returning a prefix.

const (
	contentMagic   = "ZYV1"
	contentVersion = 1
	// HeaderSize is the fixed content header length.
	HeaderSize = 4 + 1 + 40 + 12 + 8
	// ChunkSize is the plaintext chunk size.
	ChunkSize    = 64 * 1024
	chunkTagSize = 16 // AES-GCM tag
)

// ErrCorrupt marks ciphertext that fails authentication or is
// truncated/reordered. The message is user-facing.
var ErrCorrupt = errors.New("文件内容已损坏或被篡改，无法解密")

func corruptf(format string, args ...any) error {
	return fmt.Errorf("%w（%s）", ErrCorrupt, fmt.Sprintf(format, args...))
}

// CiphertextSize returns the stored size for a plaintext size.
func CiphertextSize(plainSize int64) int64 {
	chunks := int64(0)
	if plainSize > 0 {
		chunks = (plainSize + ChunkSize - 1) / ChunkSize
	}
	return HeaderSize + plainSize + chunkTagSize*(chunks+1)
}

// PlaintextSize derives the plaintext size from the ciphertext
// size alone (List has no header to read). Sizes that no valid
// encryption could produce return an error.
func PlaintextSize(cipherSize int64) (int64, error) {
	body := cipherSize - HeaderSize - chunkTagSize // data chunks, final chunk removed
	if body < 0 {
		return 0, corruptf("密文太短")
	}
	if body == 0 {
		return 0, nil
	}
	chunks := (body-1)/(ChunkSize+chunkTagSize) + 1
	plain := body - chunkTagSize*chunks
	if plain <= (chunks-1)*ChunkSize || plain > chunks*ChunkSize {
		return 0, corruptf("密文大小不合法")
	}
	return plain, nil
}

type contentHeader struct {
	raw       []byte // the 65 header bytes, hashed into every AAD
	hash      [32]byte
	fileKey   []byte
	baseNonce []byte
	plainSize int64 // -1 = unknown
}

func (h *contentHeader) gcm() (cipher.AEAD, error) {
	block, err := aes.NewCipher(h.fileKey)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (h *contentHeader) chunkNonce(idx uint64) []byte {
	nonce := append([]byte(nil), h.baseNonce...)
	v := binary.BigEndian.Uint32(nonce[8:]) + uint32(idx)
	binary.BigEndian.PutUint32(nonce[8:], v)
	return nonce
}

func (h *contentHeader) chunkAAD(idx uint64, final bool) []byte {
	aad := make([]byte, 0, 41)
	aad = append(aad, h.hash[:]...)
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], idx)
	aad = append(aad, b[:]...)
	if final {
		aad = append(aad, 0x01)
	}
	return aad
}

func parseHeader(contentWrapKey, raw []byte) (*contentHeader, error) {
	if len(raw) != HeaderSize || string(raw[:4]) != contentMagic {
		return nil, corruptf("不是保险库加密文件")
	}
	if raw[4] != contentVersion {
		return nil, corruptf("文件格式版本 %d 暂不支持", raw[4])
	}
	fileKey, err := aesKeyUnwrap(contentWrapKey, raw[5:45])
	if err != nil {
		return nil, corruptf("文件密钥解不开")
	}
	h := &contentHeader{
		raw:       append([]byte(nil), raw...),
		fileKey:   fileKey,
		baseNonce: append([]byte(nil), raw[45:57]...),
		plainSize: int64(binary.BigEndian.Uint64(raw[57:65])),
	}
	h.hash = sha256.Sum256(h.raw)
	return h, nil
}

// --- streaming encryption ---

type encryptReader struct {
	src    io.Reader
	gcm    cipher.AEAD
	header *contentHeader
	out    []byte // pending ciphertext (header, then one chunk)
	plain  []byte // scratch plaintext chunk
	idx    uint64
	stage  int // 0 = header pending, 1 = data, 2 = final pending, 3 = done
	err    error
}

// NewEncryptReader wraps src as vault ciphertext. plainSize is
// recorded in the header when known (>= 0); pass -1 when unknown.
func NewEncryptReader(contentWrapKey []byte, src io.Reader, plainSize int64) (io.Reader, error) {
	fileKey := make([]byte, 32)
	if _, err := rand.Read(fileKey); err != nil {
		return nil, err
	}
	baseNonce := make([]byte, 12)
	if _, err := rand.Read(baseNonce); err != nil {
		return nil, err
	}
	wrapped, err := aesKeyWrap(contentWrapKey, fileKey)
	if err != nil {
		return nil, err
	}
	raw := make([]byte, 0, HeaderSize)
	raw = append(raw, contentMagic...)
	raw = append(raw, contentVersion)
	raw = append(raw, wrapped...)
	raw = append(raw, baseNonce...)
	var sizeBuf [8]byte
	binary.BigEndian.PutUint64(sizeBuf[:], uint64(plainSize))
	raw = append(raw, sizeBuf[:]...)
	h := &contentHeader{raw: raw, fileKey: fileKey, baseNonce: baseNonce, plainSize: plainSize}
	h.hash = sha256.Sum256(raw)
	gcm, err := h.gcm()
	if err != nil {
		return nil, err
	}
	return &encryptReader{
		src: src, gcm: gcm, header: h,
		out: raw, plain: make([]byte, ChunkSize), stage: 0,
	}, nil
}

func (r *encryptReader) fill() {
	switch r.stage {
	case 0: // header already in out
		r.stage = 1
	case 1:
		n, err := io.ReadFull(r.src, r.plain)
		if n > 0 && (err == nil || err == io.ErrUnexpectedEOF) {
			r.out = r.gcm.Seal(nil, r.header.chunkNonce(r.idx), r.plain[:n], r.header.chunkAAD(r.idx, false))
			r.idx++
			if err == io.ErrUnexpectedEOF {
				r.stage = 2
			}
			return
		}
		if n == 0 && err == io.EOF {
			r.stage = 2
			r.fill()
			return
		}
		if err != nil {
			r.err = err
			r.stage = 3
			return
		}
	case 2:
		r.out = r.gcm.Seal(nil, r.header.chunkNonce(r.idx), nil, r.header.chunkAAD(r.idx, true))
		r.stage = 3
	default:
		r.err = io.EOF
	}
}

func (r *encryptReader) Read(p []byte) (int, error) {
	for len(r.out) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.stage == 3 {
			return 0, io.EOF
		}
		r.fill()
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

// --- streaming decryption ---

type decryptReader struct {
	src     io.Reader
	closer  io.Closer
	key     []byte
	header  *contentHeader
	gcm     cipher.AEAD
	out     []byte
	pending []byte // ciphertext read but not yet chunked
	eof     bool   // src exhausted; pending is the tail
	idx     uint64
	total   int64 // plaintext bytes produced
	done    bool  // final chunk verified
	err     error
}

// NewDecryptReader wraps ciphertext src as a plaintext stream.
// Tampering, reordering, splicing and truncation surface as
// ErrCorrupt from Read; the final chunk must verify before EOF
// is reported. Closing the result closes src when it is a
// ReadCloser.
func NewDecryptReader(contentWrapKey []byte, src io.Reader) io.ReadCloser {
	r := &decryptReader{src: src, key: contentWrapKey}
	if c, ok := src.(io.Closer); ok {
		r.closer = c
	}
	return r
}

func (r *decryptReader) Close() error {
	if r.closer != nil {
		return r.closer.Close()
	}
	return nil
}

func (r *decryptReader) readHeader() error {
	raw := make([]byte, HeaderSize)
	if _, err := io.ReadFull(r.src, raw); err != nil {
		return corruptf("文件头不完整")
	}
	h, err := parseHeader(r.key, raw)
	if err != nil {
		return err
	}
	gcm, err := h.gcm()
	if err != nil {
		return err
	}
	r.header, r.gcm = h, gcm
	return nil
}

func (r *decryptReader) openChunk(idx uint64, ct []byte, final bool) ([]byte, error) {
	pt, err := r.gcm.Open(nil, r.header.chunkNonce(idx), ct, r.header.chunkAAD(idx, final))
	if err != nil {
		return nil, corruptf("第 %d 块校验失败", idx)
	}
	return pt, nil
}

// fill produces the next plaintext chunk into r.out, verifying
// the final chunk (and the recorded plaintext size) at the end.
//
// Chunk boundaries are only known from the tail: every data
// chunk but the last is exactly ChunkSize+16 ciphertext bytes,
// the last may be shorter, and the final chunk adds 16. So fill
// buffers until more than one full chunk plus the final chunk is
// pending — then the first chunk must be a full data chunk — or
// until EOF, when everything pending is the last data chunk
// (maybe none) plus the final chunk. Truncation or appended
// bytes break a GCM check in either branch.
func (r *decryptReader) fill() {
	if r.header == nil {
		if err := r.readHeader(); err != nil {
			r.err = err
			return
		}
	}
	for len(r.pending) <= ChunkSize+2*chunkTagSize && !r.eof {
		var tmp [32 * 1024]byte
		n, err := r.src.Read(tmp[:])
		if n > 0 {
			r.pending = append(r.pending, tmp[:n]...)
		}
		if err == io.EOF {
			r.eof = true
		} else if err != nil {
			r.err = err
			return
		}
	}
	if len(r.pending) > ChunkSize+2*chunkTagSize {
		ct := r.pending[:ChunkSize+chunkTagSize]
		pt, err := r.openChunk(r.idx, ct, false)
		if err != nil {
			r.err = err
			return
		}
		r.pending = append([]byte(nil), r.pending[ChunkSize+chunkTagSize:]...)
		r.idx++
		r.total += int64(len(pt))
		r.out = pt
		return
	}
	// EOF: pending is the tail.
	n := len(r.pending)
	if n < chunkTagSize {
		r.err = corruptf("文件被截断")
		return
	}
	dataCT, finalCT := r.pending[:n-chunkTagSize], r.pending[n-chunkTagSize:]
	var pt []byte
	if len(dataCT) > 0 {
		if len(dataCT) <= chunkTagSize {
			r.err = corruptf("文件被截断")
			return
		}
		var err error
		pt, err = r.openChunk(r.idx, dataCT, false)
		if err != nil {
			r.err = err
			return
		}
		r.idx++
		r.total += int64(len(pt))
	}
	if _, err := r.openChunk(r.idx, finalCT, true); err != nil {
		r.err = err
		return
	}
	if r.header.plainSize >= 0 && r.total != r.header.plainSize {
		r.err = corruptf("文件大小对不上")
		return
	}
	r.done = true
	r.out = pt
}

func (r *decryptReader) Read(p []byte) (int, error) {
	for len(r.out) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.done {
			return 0, io.EOF
		}
		r.fill()
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

// --- random-access decryption ---

// RangeFetcher returns exactly the ciphertext bytes
// [offset, offset+length), truncated at EOF. The provider backs
// it with the underlying driver's RangedReader.
type RangeFetcher func(offset, length int64) ([]byte, error)

type rangeDecryptReader struct {
	fetch  RangeFetcher
	header *contentHeader
	gcm    cipher.AEAD
	plain  int64 // total plaintext size
	pos    int64 // next plaintext offset to serve
	end    int64 // exclusive plaintext end
	out    []byte
	err    error
}

// NewRangeDecryptReader serves plaintext [offset, offset+length)
// of a ciphertext object of cipherSize bytes, fetching only the
// header, the chunks the range touches, and the final chunk
// (verified up front, so truncation is caught even for a range
// in the middle). length < 0 means to end of file; a range past
// EOF is truncated. offset outside [0, plainSize) is an error,
// matching storage.RangedReader semantics.
func NewRangeDecryptReader(contentWrapKey []byte, fetch RangeFetcher, cipherSize, offset, length int64) (io.ReadCloser, error) {
	raw, err := fetch(0, HeaderSize)
	if err != nil {
		return nil, err
	}
	if len(raw) != HeaderSize {
		return nil, corruptf("文件头不完整")
	}
	header, err := parseHeader(contentWrapKey, raw)
	if err != nil {
		return nil, err
	}
	plain := header.plainSize
	if plain >= 0 {
		if CiphertextSize(plain) != cipherSize {
			return nil, corruptf("文件大小对不上")
		}
	} else {
		plain, err = PlaintextSize(cipherSize)
		if err != nil {
			return nil, err
		}
	}
	if offset < 0 || offset >= plain {
		return nil, fmt.Errorf("vault: range offset %d out of range for size %d", offset, plain)
	}
	end := plain
	if length >= 0 && offset+length < end {
		end = offset + length
	}
	gcm, err := header.gcm()
	if err != nil {
		return nil, err
	}
	r := &rangeDecryptReader{fetch: fetch, header: header, gcm: gcm, plain: plain, pos: offset, end: end}
	// Verify the final chunk now: one 16-byte fetch proves the
	// object is not truncated, whatever range was asked for.
	chunks := uint64(0)
	if plain > 0 {
		chunks = uint64((plain + ChunkSize - 1) / ChunkSize)
	}
	finalCT, err := fetch(cipherSize-chunkTagSize, chunkTagSize)
	if err != nil {
		return nil, err
	}
	if len(finalCT) != chunkTagSize {
		return nil, corruptf("文件被截断")
	}
	if _, err := gcm.Open(nil, header.chunkNonce(chunks), finalCT, header.chunkAAD(chunks, true)); err != nil {
		return nil, corruptf("文件结尾校验失败")
	}
	return r, nil
}

func (r *rangeDecryptReader) Close() error { return nil }

func (r *rangeDecryptReader) fill() {
	chunk := r.pos / ChunkSize
	chunkStart := chunk * ChunkSize
	chunkPlain := int64(ChunkSize)
	if rem := r.plain - chunkStart; rem < chunkPlain {
		chunkPlain = rem
	}
	cipherOff := HeaderSize + chunk*(ChunkSize+chunkTagSize)
	ct, err := r.fetch(cipherOff, chunkPlain+chunkTagSize)
	if err != nil {
		r.err = err
		return
	}
	if int64(len(ct)) != chunkPlain+chunkTagSize {
		r.err = corruptf("文件被截断")
		return
	}
	pt, err := r.gcm.Open(nil, r.header.chunkNonce(uint64(chunk)), ct, r.header.chunkAAD(uint64(chunk), false))
	if err != nil {
		r.err = corruptf("第 %d 块校验失败", chunk)
		return
	}
	skip := r.pos - chunkStart
	take := chunkPlain - skip
	if remain := r.end - r.pos; take > remain {
		take = remain
	}
	r.out = pt[skip : skip+take]
	r.pos += take
}

func (r *rangeDecryptReader) Read(p []byte) (int, error) {
	for len(r.out) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.pos >= r.end {
			return 0, io.EOF
		}
		r.fill()
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

// DecryptBytes is a convenience for small in-memory objects
// (tests, zy-dirid-sized payloads): encrypt/decrypt whole slices
// through the streaming format.
func EncryptBytes(contentWrapKey, plaintext []byte) ([]byte, error) {
	r, err := NewEncryptReader(contentWrapKey, bytes.NewReader(plaintext), int64(len(plaintext)))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// DecryptBytes reverses EncryptBytes.
func DecryptBytes(contentWrapKey, ciphertext []byte) ([]byte, error) {
	return io.ReadAll(NewDecryptReader(contentWrapKey, bytes.NewReader(ciphertext)))
}
