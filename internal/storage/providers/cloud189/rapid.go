// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// rapid.go — CAS rapid upload (plan §2.7/§5 Phase 4):
// initMultiUpload → checkTransSecond → commitMultiUploadFile.
// The check compares the whole-file MD5 + the sliceMd5 against
// bytes the server already holds; a hit commits without sending
// a single part. A miss falls back to the normal part upload
// against the SAME uploadFileId — the session is not rebuilt
// (plan §5 Phase 4). A daily-quota error from the check is
// returned, never swallowed into a fallback: re-uploading would
// only burn more of the free account's 2 GB/day quota (G12).
//
// The torrent in this file is the portable CAS carrier: a
// .cas.torrent holds the same hashes (file MD5, per-slice MD5s,
// slice size, per-slice SHA-1 pieces) in a standard bencode
// torrent with an `x-cas` extension dict outside `info`, so the
// info_hash stays a standard one. ZyDrive v1 does NOT upload a
// .cas.torrent companion file next to the uploaded file (§2.7 —
// that is OpenList's seed-sharing accessory, not a 189 protocol
// requirement); GenerateTorrent/ExtractCASFromTorrent exist so a
// later "rapid upload from a .cas.torrent file" entry point can
// reuse the exact same carrier, and the live upload path uses
// the hashes directly from memory instead of a pointless
// encode→decode round trip. The bencode codec below is
// hand-written for this one shape (dict/list/int/string only);
// it is not a general torrent library.

// casCloud is the `cloud` value in x-cas for 189 (plan §2.7).
const casCloud = "189"

// CASInfo is the CAS rapid-upload payload: everything
// checkTransSecond needs, plus the per-slice list the sliceMd5
// is derived from. All MD5s are uppercase hex.
type CASInfo struct {
	FileMD5   string
	SliceMD5  string
	SliceMD5s []string
	SliceSize int64
	Cloud     string
}

// sliceMD5FromHexList derives the final sliceMd5 from the
// per-slice MD5 hex strings (plan §2.7, same rule as
// sliceMD5Hex over raw digests): 0 or 1 slices → the file MD5
// (or the single slice MD5); 2+ → MD5 of the "\n"-joined
// uppercase slice MD5s, uppercase.
func sliceMD5FromHexList(sliceMD5s []string, fileMD5 string) string {
	switch len(sliceMD5s) {
	case 0:
		return strings.ToUpper(fileMD5)
	case 1:
		if sliceMD5s[0] != "" {
			return strings.ToUpper(sliceMD5s[0])
		}
		return strings.ToUpper(fileMD5)
	default:
		upper := make([]string, len(sliceMD5s))
		for i, s := range sliceMD5s {
			upper[i] = strings.ToUpper(s)
		}
		sum := md5.Sum([]byte(strings.Join(upper, "\n")))
		return strings.ToUpper(hex.EncodeToString(sum[:]))
	}
}

// --- minimal bencode (torrent wire format) ---
//
// Only the shapes GenerateTorrent emits and ExtractCASFromTorrent
// reads: int64, string, []byte (a byte string), []any, and
// map[string]any with keys sorted lexicographically (the spec
// requires sorted dict keys — the info_hash depends on it).
// Decoding is bounded: oversized input, deep nesting, and
// malformed integers are rejected instead of trusted.

const (
	maxTorrentBytes = 4 << 20 // a CAS torrent is tens of KB at most
	maxBencodeDepth = 32
)

func bencodeEncode(w *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case int64:
		_, err := fmt.Fprintf(w, "i%de", val)
		return err
	case int:
		_, err := fmt.Fprintf(w, "i%de", val)
		return err
	case string:
		_, err := fmt.Fprintf(w, "%d:%s", len(val), val)
		return err
	case []byte:
		_, err := fmt.Fprintf(w, "%d:", len(val))
		if err != nil {
			return err
		}
		_, err = w.Write(val)
		return err
	case []any:
		if err := w.WriteByte('l'); err != nil {
			return err
		}
		for _, item := range val {
			if err := bencodeEncode(w, item); err != nil {
				return err
			}
		}
		return w.WriteByte('e')
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if err := w.WriteByte('d'); err != nil {
			return err
		}
		for _, k := range keys {
			if err := bencodeEncode(w, k); err != nil {
				return err
			}
			if err := bencodeEncode(w, val[k]); err != nil {
				return err
			}
		}
		return w.WriteByte('e')
	default:
		return fmt.Errorf("bencode: unsupported type %T", v)
	}
}

type bencodeDecoder struct {
	data []byte
	pos  int
}

func bencodeDecode(data []byte) (any, error) {
	if len(data) == 0 || len(data) > maxTorrentBytes {
		return nil, fmt.Errorf("bencode: input size %d out of range", len(data))
	}
	d := &bencodeDecoder{data: data}
	v, err := d.decodeValue(0)
	if err != nil {
		return nil, err
	}
	if d.pos != len(data) {
		return nil, fmt.Errorf("bencode: trailing bytes at offset %d", d.pos)
	}
	return v, nil
}

func (d *bencodeDecoder) decodeValue(depth int) (any, error) {
	if depth > maxBencodeDepth {
		return nil, fmt.Errorf("bencode: nesting too deep")
	}
	if d.pos >= len(d.data) {
		return nil, fmt.Errorf("bencode: unexpected end of input")
	}
	switch c := d.data[d.pos]; {
	case c == 'i':
		return d.decodeInt()
	case c == 'l':
		d.pos++
		var out []any
		for {
			if d.pos >= len(d.data) {
				return nil, fmt.Errorf("bencode: unterminated list")
			}
			if d.data[d.pos] == 'e' {
				d.pos++
				return out, nil
			}
			v, err := d.decodeValue(depth + 1)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
	case c == 'd':
		d.pos++
		out := map[string]any{}
		for {
			if d.pos >= len(d.data) {
				return nil, fmt.Errorf("bencode: unterminated dict")
			}
			if d.data[d.pos] == 'e' {
				d.pos++
				return out, nil
			}
			k, err := d.decodeString()
			if err != nil {
				return nil, err
			}
			v, err := d.decodeValue(depth + 1)
			if err != nil {
				return nil, err
			}
			out[k] = v
		}
	case c >= '0' && c <= '9':
		return d.decodeString()
	default:
		return nil, fmt.Errorf("bencode: unexpected byte %q at offset %d", c, d.pos)
	}
}

func (d *bencodeDecoder) decodeInt() (int64, error) {
	d.pos++ // 'i'
	end := bytes.IndexByte(d.data[d.pos:], 'e')
	if end < 0 {
		return 0, fmt.Errorf("bencode: unterminated integer")
	}
	raw := string(d.data[d.pos : d.pos+end])
	if raw == "" || (len(raw) > 1 && raw[0] == '0') || raw == "-0" {
		return 0, fmt.Errorf("bencode: malformed integer %q", raw)
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bencode: malformed integer %q: %w", raw, err)
	}
	d.pos += end + 1
	return n, nil
}

func (d *bencodeDecoder) decodeString() (string, error) {
	colon := bytes.IndexByte(d.data[d.pos:], ':')
	if colon < 0 {
		return "", fmt.Errorf("bencode: unterminated string length")
	}
	raw := string(d.data[d.pos : d.pos+colon])
	if raw == "" || (len(raw) > 1 && raw[0] == '0') {
		return "", fmt.Errorf("bencode: malformed string length %q", raw)
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > maxTorrentBytes {
		return "", fmt.Errorf("bencode: malformed string length %q", raw)
	}
	d.pos += colon + 1
	if d.pos+n > len(d.data) {
		return "", fmt.Errorf("bencode: string overruns input")
	}
	s := string(d.data[d.pos : d.pos+n])
	d.pos += n
	return s, nil
}

// bencodeDict is the decoded-dict accessor for the torrent
// reader: missing keys and wrong types are "absent", never a
// panic.
func bencodeString(m map[string]any, k string) (string, bool) {
	v, ok := m[k]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func bencodeInt(m map[string]any, k string) (int64, bool) {
	v, ok := m[k]
	if !ok {
		return 0, false
	}
	n, ok := v.(int64)
	return n, ok
}

func bencodeDict(m map[string]any, k string) (map[string]any, bool) {
	v, ok := m[k]
	if !ok {
		return nil, false
	}
	d, ok := v.(map[string]any)
	return d, ok
}

// GenerateTorrent builds a .cas.torrent for a file from the
// hashes collected during upload: the whole-file MD5, the
// per-slice MD5s, the slice size, and the per-slice SHA-1 piece
// hashes (20 bytes each, concatenated). The CAS payload rides
// in a root-level `x-cas` dict — outside `info`, so the
// info_hash stays a standard BitTorrent one. pieceHashes must
// be a whole number of 20-byte SHA-1s (empty for a 0-byte file).
func GenerateTorrent(fileName string, fileSize int64, fileMD5 string, sliceMD5s []string, sliceSize int64, pieceHashes []byte) ([]byte, error) {
	if fileName == "" {
		return nil, fmt.Errorf("cloud189: torrent 文件名为空")
	}
	if fileSize < 0 || sliceSize <= 0 {
		return nil, fmt.Errorf("cloud189: torrent 文件大小 %d / 分片 %d 无效", fileSize, sliceSize)
	}
	if len(pieceHashes)%sha1.Size != 0 {
		return nil, fmt.Errorf("cloud189: torrent piece 哈希长度 %d 不是 20 的倍数", len(pieceHashes))
	}
	fileMD5 = strings.ToUpper(fileMD5)
	upperSlices := make([]string, len(sliceMD5s))
	for i, s := range sliceMD5s {
		upperSlices[i] = strings.ToUpper(s)
	}
	info := map[string]any{
		"length":       fileSize,
		"md5sum":       fileMD5,
		"name":         fileName,
		"piece length": sliceSize,
		"pieces":       pieceHashes,
	}
	cas := map[string]any{
		"cloud":      casCloud,
		"file_md5":   fileMD5,
		"slice_md5":  sliceMD5FromHexList(upperSlices, fileMD5),
		"slice_size": sliceSize,
	}
	if len(upperSlices) > 0 {
		list := make([]any, len(upperSlices))
		for i, s := range upperSlices {
			list[i] = s
		}
		cas["slice_md5s"] = list
	}
	root := map[string]any{
		"comment":       "Generated by ZyDrive with CAS extension",
		"created by":    "ZyDrive",
		"creation date": time.Now().Unix(),
		"info":          info,
		"x-cas":         cas,
	}
	var buf bytes.Buffer
	if err := bencodeEncode(&buf, root); err != nil {
		return nil, fmt.Errorf("cloud189: 生成 torrent 失败：%w", err)
	}
	return buf.Bytes(), nil
}

// ExtractCASFromTorrent parses a .cas.torrent and returns its
// CAS payload, the file name, and the file size. A torrent
// without the `x-cas` extension cannot rapid-upload and is an
// error, not a silent fallback.
func ExtractCASFromTorrent(data []byte) (*CASInfo, string, int64, error) {
	v, err := bencodeDecode(data)
	if err != nil {
		return nil, "", 0, fmt.Errorf("cloud189: 解析 torrent 失败：%w", err)
	}
	root, ok := v.(map[string]any)
	if !ok {
		return nil, "", 0, fmt.Errorf("cloud189: torrent 根不是字典")
	}
	info, ok := bencodeDict(root, "info")
	if !ok {
		return nil, "", 0, fmt.Errorf("cloud189: torrent 缺少 info 字典")
	}
	name, ok := bencodeString(info, "name")
	if !ok || name == "" {
		return nil, "", 0, fmt.Errorf("cloud189: torrent 缺少文件名")
	}
	size, ok := bencodeInt(info, "length")
	if !ok || size < 0 {
		return nil, "", 0, fmt.Errorf("cloud189: torrent 文件大小无效")
	}
	casDict, ok := bencodeDict(root, "x-cas")
	if !ok {
		return nil, "", 0, fmt.Errorf("cloud189: torrent 没有 CAS 扩展信息，无法秒传")
	}
	fileMD5, ok := bencodeString(casDict, "file_md5")
	if !ok || fileMD5 == "" {
		return nil, "", 0, fmt.Errorf("cloud189: torrent CAS 缺少 file_md5")
	}
	sliceMD5, ok := bencodeString(casDict, "slice_md5")
	if !ok || sliceMD5 == "" {
		return nil, "", 0, fmt.Errorf("cloud189: torrent CAS 缺少 slice_md5")
	}
	sliceSize, ok := bencodeInt(casDict, "slice_size")
	if !ok || sliceSize <= 0 {
		return nil, "", 0, fmt.Errorf("cloud189: torrent CAS 分片大小无效")
	}
	cas := &CASInfo{
		FileMD5:   strings.ToUpper(fileMD5),
		SliceMD5:  strings.ToUpper(sliceMD5),
		SliceSize: sliceSize,
		Cloud:     casCloud,
	}
	if v, ok := casDict["cloud"]; ok {
		if s, ok := v.(string); ok && s != "" {
			cas.Cloud = s
		}
	}
	if v, ok := casDict["slice_md5s"]; ok {
		if list, ok := v.([]any); ok {
			for _, item := range list {
				if s, ok := item.(string); ok {
					cas.SliceMD5s = append(cas.SliceMD5s, strings.ToUpper(s))
				}
			}
		}
	}
	return cas, name, size, nil
}

// checkTransSecond is GET {UPLOAD}/person|family/checkTransSecond
// (plan §2.7): fileMd5 + sliceMd5 (both uppercase) +
// uploadFileId. It answers data.fileDataExists: 1 means the
// bytes are already on the server.
func (p *Provider) checkTransSecond(ctx context.Context, uploadFileID, fileMD5, sliceMD5 string) (int, error) {
	params := Params{
		"fileMd5":      fileMD5,
		"sliceMd5":     sliceMD5,
		"uploadFileId": uploadFileID,
	}
	var resp CheckTransSecondResp
	if _, err := p.api.uploadGet(ctx, p.uploadPrefix()+"/checkTransSecond", params, &resp); err != nil {
		return 0, p.wrap("Upload", err)
	}
	return resp.Data.FileDataExists, nil
}

// tryRapidCommit runs the CAS check for an already-initialised
// upload session and commits on a hit: (node, true, nil). On a
// miss it returns (empty, false, nil) — the caller uploads the
// parts against the same uploadFileId. A failed check is also a
// miss, except two errors that the part upload cannot fix: the
// daily quota (falling back would only burn more quota, G12)
// and a dead session (only a fresh login revives the mount).
// The check is only an optimisation — a transient failure must
// not fail an upload the parts would have completed.
func (p *Provider) tryRapidCommit(ctx context.Context, uploadFileID, fileMD5, sliceMD5 string) (domain.Node, bool, error) {
	hit, err := p.checkTransSecond(ctx, uploadFileID, fileMD5, sliceMD5)
	if err != nil {
		if errors.Is(err, errDailyQuota) || errors.Is(err, storage.ErrSessionExpired) {
			return domain.Node{}, false, err
		}
		return domain.Node{}, false, nil
	}
	if hit != 1 {
		return domain.Node{}, false, nil
	}
	node, err := p.commitMultiUpload(ctx, uploadFileID, fileMD5, sliceMD5)
	if err != nil {
		return domain.Node{}, false, err
	}
	return node, true, nil
}
