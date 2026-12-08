// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"io"
	"sync"

	"github.com/luckzk/zy-drive/internal/storage"
)

// audio_cover.go — embedded album art for the music preview and
// player (v0.72.9). The preview pane used to show only the
// designed placeholder cover; the user asked for the real
// embedded picture when the file carries one.
//
// Lightweight by construction: only the file HEAD is read
// (coverHeadLimit bytes, through OpenReadRange where the driver
// supports it), never the whole track, and nothing is written
// to disk — the picture returns as a data URL and lives in a
// small in-memory cache shared by the preview pane, the mini
// bar and the Now Playing page, so one track is extracted at
// most once per session. Any failure (no picture, unknown
// container, locked vault, read error) is silent: an empty
// data URL, and the frontend keeps its placeholder cover. A
// cover is decoration; it must never block or break playback.

// coverHeadLimit caps the head read. Embedded covers sit in the
// tag block at the very start (ID3 APIC, FLAC PICTURE, MP4
// covr); 3 MiB covers realistic artwork while staying a head
// read, not a download. A picture extending past the cap is
// treated as absent rather than read further.
const coverHeadLimit = 3 << 20

// coverCacheMax bounds the in-memory cache; past it the cache
// is dropped whole (covers re-extract on demand).
const coverCacheMax = 128

// AudioCoverResult is the single return value of AudioCover.
// DataURL is "" when the file carries no usable embedded
// picture — never an error for that case.
type AudioCoverResult struct {
	DataURL string `json:"dataUrl"`
}

var coverCache = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

// AudioCover extracts the embedded cover picture of one audio
// file, or returns an empty DataURL. It never Stats (on
// cloud189 a Stat re-lists the parent folder) and never reads
// past coverHeadLimit.
func (a *App) AudioCover(ctx context.Context, mountID, ref string) (*AudioCoverResult, error) {
	key := mountID + "\x00" + ref
	coverCache.Lock()
	if u, ok := coverCache.m[key]; ok {
		coverCache.Unlock()
		return &AudioCoverResult{DataURL: u}, nil
	}
	coverCache.Unlock()

	url := ""
	if prov, err := a.ProviderFor(mountID); err == nil {
		if head, err := readFileHead(ctx, prov, ref, coverHeadLimit); err == nil {
			if mime, img := extractCover(head); len(img) > 0 {
				url = "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img)
			}
		}
	}
	coverCache.Lock()
	if len(coverCache.m) >= coverCacheMax {
		coverCache.m = map[string]string{}
	}
	coverCache.m[key] = url
	coverCache.Unlock()
	return &AudioCoverResult{DataURL: url}, nil
}

// readFileHead reads at most limit bytes from the start of a
// file: a ranged read where the driver supports it, else a
// plain stream closed after the head.
func readFileHead(ctx context.Context, prov storage.Provider, ref string, limit int64) ([]byte, error) {
	var rc io.ReadCloser
	var err error
	if rr, ok := prov.(storage.RangedReader); ok {
		rc, err = rr.OpenReadRange(ctx, ref, 0, limit)
	} else {
		rc, err = prov.OpenRead(ctx, ref)
	}
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, limit))
}

// extractCover finds the embedded picture in a file head.
// Returns ("", nil) when there is none it understands.
func extractCover(head []byte) (string, []byte) {
	switch {
	case bytes.HasPrefix(head, []byte("ID3")):
		return coverFromID3(head)
	case bytes.HasPrefix(head, []byte("fLaC")):
		return coverFromFLAC(head)
	case len(head) > 8 && string(head[4:8]) == "ftyp":
		return coverFromMP4(head)
	case bytes.HasPrefix(head, []byte("OggS")):
		return coverFromOgg(head)
	}
	return "", nil
}

// validCover checks the picture bytes against their claimed
// mime (sniffing when the tag lies or says nothing) and returns
// the mime to serve, or "" to reject.
func validCover(mime string, img []byte) string {
	if len(img) == 0 || len(img) > coverHeadLimit {
		return ""
	}
	sniffed := ""
	switch {
	case bytes.HasPrefix(img, []byte{0xFF, 0xD8, 0xFF}):
		sniffed = "image/jpeg"
	case bytes.HasPrefix(img, []byte{0x89, 'P', 'N', 'G'}):
		sniffed = "image/png"
	case bytes.HasPrefix(img, []byte("GIF8")):
		sniffed = "image/gif"
	case len(img) > 12 && string(img[:4]) == "RIFF" && string(img[8:12]) == "WEBP":
		sniffed = "image/webp"
	}
	if sniffed == "" {
		return ""
	}
	// Trust the bytes over the tag: a mislabelled mime would
	// make the webview drop the image.
	_ = mime
	return sniffed
}

// ---- ID3v2 (mp3 / aac / wav with ID3) ----

func synchsafe(b []byte) int {
	return int(b[0]&0x7F)<<21 | int(b[1]&0x7F)<<14 | int(b[2]&0x7F)<<7 | int(b[3]&0x7F)
}

func coverFromID3(head []byte) (string, []byte) {
	if len(head) < 10 {
		return "", nil
	}
	major := head[3]
	tagSize := synchsafe(head[6:10])
	end := 10 + tagSize
	if end > len(head) {
		end = len(head)
	}
	pos := 10
	// Extended header (v2.3/v2.4 flag 0x40): skip it.
	if head[5]&0x40 != 0 && pos+4 <= end {
		if major == 4 {
			pos += synchsafe(head[pos : pos+4])
		} else {
			pos += 4 + int(binary.BigEndian.Uint32(head[pos:pos+4]))
		}
	}
	var firstMime string
	var firstImg []byte
	for pos+10 <= end {
		id := string(head[pos : pos+4])
		if id[0] == 0 {
			break // padding
		}
		var size int
		if major == 4 {
			size = synchsafe(head[pos+4 : pos+8])
		} else {
			size = int(binary.BigEndian.Uint32(head[pos+4 : pos+8]))
		}
		body := pos + 10
		if size < 0 || body+size > end {
			break
		}
		if id == "APIC" {
			if mime, img, picType := parseAPIC(head[body : body+size]); len(img) > 0 {
				if picType == 3 { // front cover wins outright
					if m := validCover(mime, img); m != "" {
						return m, img
					}
				}
				if firstImg == nil {
					firstMime, firstImg = mime, img
				}
			}
		}
		pos = body + size
	}
	if firstImg != nil {
		if m := validCover(firstMime, firstImg); m != "" {
			return m, firstImg
		}
	}
	return "", nil
}

// parseAPIC decodes one APIC frame body: text encoding, mime,
// picture type, description, then the image bytes.
func parseAPIC(b []byte) (mime string, img []byte, picType byte) {
	if len(b) < 4 {
		return "", nil, 0
	}
	enc := b[0]
	rest := b[1:]
	i := bytes.IndexByte(rest, 0)
	if i < 0 {
		return "", nil, 0
	}
	mime = string(rest[:i])
	rest = rest[i+1:]
	if len(rest) < 1 {
		return "", nil, 0
	}
	picType = rest[0]
	rest = rest[1:]
	// Description terminator: one NUL for latin1/UTF-8, two for
	// UTF-16 (aligned to the description start).
	if enc == 1 || enc == 2 {
		for j := 0; j+1 < len(rest); j += 2 {
			if rest[j] == 0 && rest[j+1] == 0 {
				return mime, rest[j+2:], picType
			}
		}
		return "", nil, 0
	}
	j := bytes.IndexByte(rest, 0)
	if j < 0 {
		return "", nil, 0
	}
	return mime, rest[j+1:], picType
}

// ---- FLAC ----

func coverFromFLAC(head []byte) (string, []byte) {
	pos := 4
	for pos+4 <= len(head) {
		last := head[pos]&0x80 != 0
		blockType := head[pos] & 0x7F
		size := int(head[pos+1])<<16 | int(head[pos+2])<<8 | int(head[pos+3])
		body := pos + 4
		if body+size > len(head) {
			break
		}
		if blockType == 6 { // PICTURE
			if mime, img := parseFLACPicture(head[body : body+size]); len(img) > 0 {
				if m := validCover(mime, img); m != "" {
					return m, img
				}
			}
		}
		pos = body + size
		if last {
			break
		}
	}
	return "", nil
}

// parseFLACPicture decodes a FLAC PICTURE block body (also the
// payload of a base64 METADATA_BLOCK_PICTURE comment in Ogg).
func parseFLACPicture(b []byte) (string, []byte) {
	rd := &byteReader{b: b}
	rd.u32() // picture type
	mime := rd.str()
	rd.str() // description
	rd.skip(16)
	img := rd.bytes()
	if img == nil {
		return "", nil
	}
	return mime, img
}

type byteReader struct {
	b   []byte
	pos int
}

func (r *byteReader) u32() uint32 {
	if r.pos+4 > len(r.b) {
		r.pos = len(r.b)
		return 0
	}
	v := binary.BigEndian.Uint32(r.b[r.pos:])
	r.pos += 4
	return v
}

func (r *byteReader) str() string {
	n := int(r.u32())
	if n < 0 || r.pos+n > len(r.b) {
		r.pos = len(r.b)
		return ""
	}
	s := string(r.b[r.pos : r.pos+n])
	r.pos += n
	return s
}

func (r *byteReader) bytes() []byte {
	n := int(r.u32())
	if n <= 0 || r.pos+n > len(r.b) {
		return nil
	}
	out := r.b[r.pos : r.pos+n]
	r.pos += n
	return out
}

func (r *byteReader) skip(n int) {
	r.pos += n
	if r.pos > len(r.b) {
		r.pos = len(r.b)
	}
}

// ---- MP4 / M4A (covr atom) ----

func coverFromMP4(head []byte) (string, []byte) {
	if img := findMP4Cover(head, 0); len(img) > 0 {
		if m := validCover("", img); m != "" {
			return m, img
		}
	}
	return "", nil
}

// findMP4Cover walks the atom tree (bounded depth) looking for
// ilst/covr/data. Only container atoms are descended into.
func findMP4Cover(b []byte, depth int) []byte {
	if depth > 6 {
		return nil
	}
	pos := 0
	for pos+8 <= len(b) {
		size := int64(binary.BigEndian.Uint32(b[pos:]))
		typ := string(b[pos+4 : pos+8])
		hdr := 8
		switch size {
		case 1:
			if pos+16 > len(b) {
				return nil
			}
			size = int64(binary.BigEndian.Uint64(b[pos+8:]))
			hdr = 16
		case 0:
			size = int64(len(b) - pos)
		}
		if size < int64(hdr) || pos+int(size) > len(b) {
			return nil
		}
		body := b[pos+hdr : pos+int(size)]
		switch typ {
		case "moov", "udta", "ilst", "covr":
			if img := findMP4Cover(body, depth+1); img != nil {
				return img
			}
		case "meta":
			if len(body) > 4 {
				if img := findMP4Cover(body[4:], depth+1); img != nil {
					return img
				}
			}
		case "data":
			// data atom: type flags (4) + locale (4) + payload.
			// Only reached under covr via the walk above when
			// the parent chain matched; payload sniffing in
			// validCover rejects non-images.
			if len(body) > 8 && validCover("", body[8:]) != "" {
				return body[8:]
			}
		}
		pos += int(size)
	}
	return nil
}

// ---- Ogg Vorbis / Opus ----

func coverFromOgg(head []byte) (string, []byte) {
	const key = "METADATA_BLOCK_PICTURE="
	i := bytes.Index(head, []byte(key))
	if i < 0 {
		// Vorbis comments are case-insensitive on the key.
		i = bytes.Index(bytes.ToUpper(head), []byte(key))
		if i < 0 {
			return "", nil
		}
	}
	rest := head[i+len(key):]
	end := 0
	for end < len(rest) && isBase64Byte(rest[end]) {
		end++
	}
	raw, err := base64.StdEncoding.DecodeString(string(rest[:end]))
	if err != nil {
		return "", nil
	}
	mime, img := parseFLACPicture(raw)
	if m := validCover(mime, img); m != "" {
		return m, img
	}
	return "", nil
}

func isBase64Byte(c byte) bool {
	return c == '+' || c == '/' || c == '=' ||
		(c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}
