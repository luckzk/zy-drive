// SPDX-License-Identifier: MPL-2.0
package fileops

// Small-file mount download latency (2026-12-29 user
// report): Stat and OpenRead used to run serially — two
// cloud round-trips before the first byte. They now run in
// parallel; bytes flow while Stat is in flight, a Stat
// failure still fails the download, and the segment timing
// feeds the [fp-fetch] log line.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

type slowStatProvider struct {
	statDelay time.Duration
	statErr   error
	body      string
}

func (p *slowStatProvider) Caps() domain.Caps { return domain.Caps{} }
func (p *slowStatProvider) List(context.Context, string) ([]domain.Node, error) {
	return nil, nil
}
func (p *slowStatProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	time.Sleep(p.statDelay)
	if p.statErr != nil {
		return domain.Node{}, p.statErr
	}
	return domain.Node{Ref: ref, Name: "a.txt", Size: int64(len(p.body)), Version: "v1"}, nil
}
func (p *slowStatProvider) OpenRead(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(p.body)), nil
}
func (p *slowStatProvider) Upload(context.Context, string, io.Reader, int64) (domain.Node, error) {
	return domain.Node{}, storage.ErrNotFound
}
func (p *slowStatProvider) Mkdir(context.Context, string) error { return nil }
func (p *slowStatProvider) Rename(context.Context, string, string) error {
	return nil
}
func (p *slowStatProvider) Delete(context.Context, string) error { return nil }

func TestDownloadStatDoesNotBlockFirstByte(t *testing.T) {
	prov := &slowStatProvider{statDelay: 300 * time.Millisecond, body: "hello"}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	var buf bytes.Buffer
	node, timing, err := svc.Download(context.Background(), "m", "a.txt", &buf, nil)
	if err != nil {
		t.Fatal(err)
	}
	if buf.String() != "hello" || node.Version != "v1" {
		t.Fatalf("body=%q node=%+v", buf.String(), node)
	}
	if timing.FirstByte >= 150*time.Millisecond {
		t.Fatalf("firstByte=%s, want well under the 300ms Stat", timing.FirstByte)
	}
	if timing.Stat < 300*time.Millisecond {
		t.Fatalf("stat=%s, want >=300ms recorded", timing.Stat)
	}
	if timing.Total < timing.Stat {
		t.Fatalf("total=%s < stat=%s", timing.Total, timing.Stat)
	}
}

func TestDownloadStatFailureStillFails(t *testing.T) {
	prov := &slowStatProvider{statErr: errors.New("stat boom"), body: "hello"}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	var buf bytes.Buffer
	_, timing, err := svc.Download(context.Background(), "m", "a.txt", &buf, nil)
	if err == nil {
		t.Fatal("Stat failure must fail the download (caller discards staging)")
	}
	if timing.FirstByte == 0 {
		t.Fatal("bytes should have flowed before the Stat verdict")
	}
}
