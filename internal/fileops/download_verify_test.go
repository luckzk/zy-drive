// SPDX-License-Identifier: MPL-2.0
package fileops

// Audit subset A item 1/2: parallel Stat/OpenRead must
// not pair bytes of one version with the fingerprint of
// another, and a hash-skip against a moved remote must
// say so.

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// racingProvider serves scripted Stat nodes and bodies in
// call order, simulating a cloud edit straddling the
// parallel Stat/OpenRead.
type racingProvider struct {
	mu     sync.Mutex
	stats  []domain.Node
	bodies []string
	statN  int
	openN  int
}

func (p *racingProvider) Caps() domain.Caps { return domain.Caps{} }
func (p *racingProvider) List(context.Context, string) ([]domain.Node, error) {
	return nil, nil
}
func (p *racingProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := p.statN
	if i >= len(p.stats) {
		i = len(p.stats) - 1
	}
	p.statN++
	n := p.stats[i]
	n.Ref = ref
	return n, nil
}
func (p *racingProvider) OpenRead(context.Context, string) (io.ReadCloser, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := p.openN
	if i >= len(p.bodies) {
		i = len(p.bodies) - 1
	}
	p.openN++
	return io.NopCloser(strings.NewReader(p.bodies[i])), nil
}
func (p *racingProvider) Upload(context.Context, string, io.Reader, int64) (domain.Node, error) {
	return domain.Node{}, storage.ErrNotFound
}
func (p *racingProvider) Mkdir(context.Context, string) error { return nil }
func (p *racingProvider) Rename(context.Context, string, string) error {
	return nil
}
func (p *racingProvider) Delete(context.Context, string) error { return nil }

func downloadToTemp(t *testing.T, svc *Service) (domain.Node, string, error) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "dl-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	node, _, err := svc.Download(context.Background(), "m", "a.txt", f, nil)
	if err != nil {
		return node, "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return node, string(raw), nil
}

// Stat names v2 (hash of "world") while the first
// OpenRead still serves v1 bytes: the mismatch must be
// detected by hash and re-downloaded, never returned as
// v1 bytes under v2's fingerprint.
func TestDownloadHashMismatchRedownloads(t *testing.T) {
	prov := &racingProvider{
		stats: []domain.Node{{Name: "a.txt", Size: 5, Version: "v2",
			Hash: sha1Hex("world"), HashKind: "sha1"}},
		bodies: []string{"hello", "world"},
	}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	node, body, err := downloadToTemp(t, svc)
	if err != nil {
		t.Fatal(err)
	}
	if body != "world" || node.Version != "v2" {
		t.Fatalf("body=%q node=%+v, want world/v2", body, node)
	}
	if prov.openN != 2 {
		t.Fatalf("opens=%d, want 2 (one re-download)", prov.openN)
	}
}

// Version-only provider (no verifiable hash): the
// bracketing Stat sees the version move during the read
// and the download retries into a consistent pair.
func TestDownloadBracketStatMismatchRedownloads(t *testing.T) {
	prov := &racingProvider{
		stats: []domain.Node{
			{Name: "a.txt", Size: 5, Version: "v1"},
			{Name: "a.txt", Size: 5, Version: "v2"},
		},
		bodies: []string{"hello", "world"},
	}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	node, body, err := downloadToTemp(t, svc)
	if err != nil {
		t.Fatal(err)
	}
	if body != "world" || node.Version != "v2" {
		t.Fatalf("body=%q node=%+v, want world/v2", body, node)
	}
}

// A file that keeps changing (hash never matches) fails
// with ErrVersionMismatch after one re-download instead
// of returning unverified bytes.
func TestDownloadPersistentMismatchFails(t *testing.T) {
	prov := &racingProvider{
		stats: []domain.Node{{Name: "a.txt", Size: 5, Version: "v9",
			Hash: sha1Hex("other"), HashKind: "sha1"}},
		bodies: []string{"hello"},
	}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	_, _, err := downloadToTemp(t, svc)
	if !errors.Is(err, ErrVersionMismatch) {
		t.Fatalf("err=%v, want ErrVersionMismatch", err)
	}
	if prov.openN != 2 {
		t.Fatalf("opens=%d, want exactly one re-download", prov.openN)
	}
}

// Hash-skip: local bytes unchanged vs base, remote moved
// on. Skipped, but RemoteChanged must be set so the
// caller does not advance the base or cache the old
// bytes under the new fingerprint.
func TestHashSkipRemoteChanged(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(local, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	prov := &racingProvider{
		stats: []domain.Node{{Name: "a.txt", Size: 5, Version: "v2",
			Hash: sha1Hex("world"), HashKind: "sha1"}},
	}
	svc := New(func(string) (storage.Provider, error) { return prov, nil })
	res, err := svc.UploadFile(context.Background(), "m", "a.txt", local, 5,
		UploadOpts{BaseVersion: "v1", BaseHash: sha1Hex("hello"), HashKind: "sha1"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Skipped || !res.RemoteChanged || res.Node.Version != "v2" {
		t.Fatalf("res=%+v, want skipped+remoteChanged v2", res)
	}

	prov2 := &racingProvider{
		stats: []domain.Node{{Name: "a.txt", Size: 5, Version: "v1",
			Hash: sha1Hex("hello"), HashKind: "sha1"}},
	}
	svc2 := New(func(string) (storage.Provider, error) { return prov2, nil })
	res, err = svc2.UploadFile(context.Background(), "m", "a.txt", local, 5,
		UploadOpts{BaseVersion: "v1", BaseHash: sha1Hex("hello"), HashKind: "sha1"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Skipped || res.RemoteChanged {
		t.Fatalf("res=%+v, want skipped, remote unchanged", res)
	}
}
