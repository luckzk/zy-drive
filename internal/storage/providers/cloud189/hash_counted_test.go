// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
)

// countingSeekable mirrors the sync runner's countingSeekableSource:
// only ReadAt counts toward upload progress / split rates. Local
// hash reads must go through Seek+Read, or the panel shows the
// whole file "uploaded" at disk speed during the MD5 pass and
// 0 B/s during the actual part PUTs (v0.73.3 split-rate audit:
// OneDrive→cloud189 rerun).
type countingSeekable struct {
	*bytes.Reader
	readAtBytes atomic.Int64
}

func (c *countingSeekable) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.Reader.ReadAt(p, off)
	c.readAtBytes.Add(int64(n))
	return n, err
}

func TestUploadResumableHashNotCountedAsUpload(t *testing.T) {
	mock := newMock189(t)
	content := resumeContent(resumeTestSize, 7)
	p, _ := newResumeProvider(t, mock, resumeStore(t))
	src := &countingSeekable{Reader: bytes.NewReader(content)}
	if _, err := p.UploadResumable(context.Background(), "big.bin", src, resumeTestSize); err != nil {
		t.Fatalf("UploadResumable: %v", err)
	}
	// ReadAt is the upload path: exactly the file size (the
	// parts), not size + hash pass.
	if got := src.readAtBytes.Load(); got != resumeTestSize {
		t.Fatalf("ReadAt bytes = %d, want %d (parts only; hash pass must not count)", got, resumeTestSize)
	}
}
