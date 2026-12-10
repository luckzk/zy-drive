// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// fakeImageHostProvider is an in-memory path provider with the
// ImageHoster half, for the 图床 upload flow.
type fakeImageHostProvider struct {
	files map[string][]byte
	dirs  map[string]bool
}

func newFakeImageHostProvider() *fakeImageHostProvider {
	return &fakeImageHostProvider{files: map[string][]byte{}, dirs: map[string]bool{}}
}

func (f *fakeImageHostProvider) List(_ context.Context, _ string) ([]domain.Node, error) {
	return nil, nil
}
func (f *fakeImageHostProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	if f.dirs[ref] {
		return domain.Node{Ref: ref, IsDir: true}, nil
	}
	if data, ok := f.files[ref]; ok {
		return domain.Node{Ref: ref, Size: int64(len(data))}, nil
	}
	return domain.Node{}, fmt.Errorf("not found: %w", storage.ErrNotFound)
}
func (f *fakeImageHostProvider) OpenRead(_ context.Context, _ string) (io.ReadCloser, error) {
	return nil, storage.ErrNotFound
}
func (f *fakeImageHostProvider) Upload(_ context.Context, ref string, r io.Reader, _ int64) (domain.Node, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return domain.Node{}, err
	}
	f.files[ref] = data
	return domain.Node{Ref: ref, Size: int64(len(data))}, nil
}
func (f *fakeImageHostProvider) Mkdir(_ context.Context, ref string) error {
	f.dirs[ref] = true
	return nil
}
func (f *fakeImageHostProvider) Rename(_ context.Context, _, _ string) error { return nil }
func (f *fakeImageHostProvider) Delete(_ context.Context, _ string) error    { return nil }
func (f *fakeImageHostProvider) Caps() domain.Caps {
	return domain.Caps{SupportsImageHost: true}
}
func (f *fakeImageHostProvider) ImageDirectLink(_ context.Context, ref string) (string, error) {
	return "https://img.example/" + ref, nil
}

func TestUploadImageHost(t *testing.T) {
	p := newFakeImageHostProvider()
	now := time.Date(2026, 12, 10, 16, 50, 0, 0, time.Local)
	res, err := uploadImageHost(context.Background(), p, "ZyDrive图床", "pasted-image.png", []byte("png-bytes"), now)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if res.Ref != "ZyDrive图床/pasted-image.png" || res.URL != "https://img.example/ZyDrive图床/pasted-image.png" {
		t.Fatalf("ref/url = %q %q", res.Ref, res.URL)
	}
	if !p.dirs["ZyDrive图床"] {
		t.Fatal("folder was not created")
	}
	// Same name again: timestamp suffix, never overwrite.
	res2, err := uploadImageHost(context.Background(), p, "ZyDrive图床", "pasted-image.png", []byte("other"), now)
	if err != nil {
		t.Fatalf("second upload: %v", err)
	}
	if res2.Name != "pasted-image-20261210-165000.png" {
		t.Fatalf("second name = %q", res2.Name)
	}
	if string(p.files["ZyDrive图床/pasted-image.png"]) != "png-bytes" {
		t.Fatal("first file was overwritten")
	}
	// Non-image and empty are refused in plain language.
	if _, err := uploadImageHost(context.Background(), p, "ZyDrive图床", "a.txt", []byte("x"), now); err == nil ||
		!strings.Contains(err.Error(), "只支持图片") {
		t.Fatalf("txt err = %v", err)
	}
	if _, err := uploadImageHost(context.Background(), p, "ZyDrive图床", "a.png", nil, now); err == nil {
		t.Fatal("empty image accepted")
	}
}

func TestUploadImageHostFolderChoice(t *testing.T) {
	p := newFakeImageHostProvider()
	now := time.Date(2026, 12, 10, 16, 50, 0, 0, time.Local)
	// A user-picked nested folder that does not exist yet is
	// created with its parents; surrounding slashes are dropped.
	res, err := uploadImageHost(context.Background(), p, "/照片/图床/", "a.png", []byte("x"), now)
	if err != nil {
		t.Fatalf("nested upload: %v", err)
	}
	if res.Ref != "照片/图床/a.png" || !p.dirs["照片"] || !p.dirs["照片/图床"] {
		t.Fatalf("ref = %q dirs = %v", res.Ref, p.dirs)
	}
	// Root is a valid choice.
	res, err = uploadImageHost(context.Background(), p, "", "b.png", []byte("x"), now)
	if err != nil || res.Ref != "b.png" {
		t.Fatalf("root upload: %v ref = %q", err, res.Ref)
	}
	// ".." and a file as the target are refused in plain language.
	if _, err := uploadImageHost(context.Background(), p, "../elsewhere", "c.png", []byte("x"), now); err == nil ||
		!strings.Contains(err.Error(), "重新选择文件夹") {
		t.Fatalf("dotdot err = %v", err)
	}
	if _, err := uploadImageHost(context.Background(), p, "b.png", "c.png", []byte("x"), now); err == nil ||
		!strings.Contains(err.Error(), "不是文件夹") {
		t.Fatalf("file-target err = %v", err)
	}
}
