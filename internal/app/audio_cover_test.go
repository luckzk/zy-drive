// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"encoding/binary"
	"testing"
)

var fakeJPEG = []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3, 4, 0xFF, 0xD9}
var fakePNG = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 9, 9}

// id3WithAPIC builds a minimal ID3v2.3 tag carrying one APIC
// frame (front cover, UTF-8 description) plus trailing audio
// bytes the extractor must not need.
func id3WithAPIC(img []byte) []byte {
	var frame bytes.Buffer
	frame.WriteByte(3) // UTF-8
	frame.WriteString("image/jpeg")
	frame.WriteByte(0)
	frame.WriteByte(3) // front cover
	frame.WriteString("cover")
	frame.WriteByte(0)
	frame.Write(img)

	var tag bytes.Buffer
	tag.WriteString("APIC")
	_ = binary.Write(&tag, binary.BigEndian, uint32(frame.Len()))
	tag.Write([]byte{0, 0}) // frame flags
	tag.Write(frame.Bytes())

	var out bytes.Buffer
	out.WriteString("ID3")
	out.Write([]byte{3, 0, 0})
	n := tag.Len()
	out.Write([]byte{byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)})
	out.Write(tag.Bytes())
	out.Write(bytes.Repeat([]byte{0xFF, 0xFB}, 100)) // fake audio
	return out.Bytes()
}

func TestExtractCoverID3APIC(t *testing.T) {
	mime, img := extractCover(id3WithAPIC(fakeJPEG))
	if mime != "image/jpeg" || !bytes.Equal(img, fakeJPEG) {
		t.Fatalf("mime=%q img=%v", mime, img)
	}
}

func TestExtractCoverID3NoAPIC(t *testing.T) {
	head := []byte("ID3\x03\x00\x00\x00\x00\x00\x00")
	head = append(head, bytes.Repeat([]byte{0xFF, 0xFB}, 50)...)
	if mime, img := extractCover(head); mime != "" || img != nil {
		t.Fatalf("expected no cover, got %q %v", mime, img)
	}
}

func flacWithPicture(img []byte) []byte {
	var pic bytes.Buffer
	put := func(v uint32) { _ = binary.Write(&pic, binary.BigEndian, v) }
	put(3) // front cover
	put(uint32(len("image/png")))
	pic.WriteString("image/png")
	put(0) // description
	pic.Write(make([]byte, 16))
	put(uint32(len(img)))
	pic.Write(img)

	var out bytes.Buffer
	out.WriteString("fLaC")
	out.WriteByte(0x86) // last block, type 6 PICTURE
	n := pic.Len()
	out.Write([]byte{byte(n >> 16), byte(n >> 8), byte(n)})
	out.Write(pic.Bytes())
	return out.Bytes()
}

func TestExtractCoverFLAC(t *testing.T) {
	mime, img := extractCover(flacWithPicture(fakePNG))
	if mime != "image/png" || !bytes.Equal(img, fakePNG) {
		t.Fatalf("mime=%q img=%v", mime, img)
	}
}

func TestExtractCoverRejectsNonImage(t *testing.T) {
	if mime, img := extractCover(id3WithAPIC([]byte("not an image at all"))); mime != "" || img != nil {
		t.Fatalf("expected rejection, got %q %v", mime, img)
	}
	if mime, img := extractCover([]byte("plain text")); mime != "" || img != nil {
		t.Fatalf("expected no cover, got %q %v", mime, img)
	}
	if mime, img := extractCover(nil); mime != "" || img != nil {
		t.Fatalf("expected no cover for empty, got %q %v", mime, img)
	}
}
