// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// trashStubProvider is a minimal driver with a TrashLister, so the
// app-layer trash binds can be tested without a cloud account.
type trashStubProvider struct {
	items      []storage.TrashItem
	restored   []string
	rootRest   map[string]bool
	deletedFor []string
}

func (trashStubProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	return nil, nil
}
func (trashStubProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	return domain.Node{}, nil
}
func (trashStubProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	return nil, nil
}
func (trashStubProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	return domain.Node{}, nil
}
func (trashStubProvider) Mkdir(ctx context.Context, ref string) error { return nil }
func (trashStubProvider) Rename(ctx context.Context, src, dst string) error {
	return nil
}
func (trashStubProvider) Delete(ctx context.Context, ref string) error { return nil }
func (trashStubProvider) Caps() domain.Caps {
	return domain.Caps{SupportsTrashList: true}
}
func (s *trashStubProvider) ListTrash(ctx context.Context) ([]storage.TrashItem, error) {
	return s.items, nil
}
func (s *trashStubProvider) RestoreTrash(ctx context.Context, ref string) (bool, error) {
	s.restored = append(s.restored, ref)
	return s.rootRest[ref], nil
}
func (s *trashStubProvider) DeleteTrashForever(ctx context.Context, ref string) error {
	s.deletedFor = append(s.deletedFor, ref)
	return nil
}

// TestTrashBinds (v0.32.0): the app trash binds list, restore
// (with the restored-to-root flag) and permanently delete through
// the TrashLister, and a mount without the interface gets the
// plain-language "not supported" error instead of a half-built
// call.
func TestTrashBinds(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	stub := &trashStubProvider{
		items: []storage.TrashItem{
			{Ref: "id-1", Name: "a.txt", OriginalPath: "/photos/a.txt", DeletedAt: time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC), Size: 5},
			{Ref: "id-2", Name: "gone", OriginalPath: "", Size: -1, IsDir: true},
		},
		rootRest: map[string]bool{"id-2": true},
	}
	a.mounts["m-trash"] = MountHandle{
		Mount: &domain.Mount{
			ID: "m-trash", DisplayName: "云盘", Provider: domain.ProviderDrive,
			Caps: domain.Caps{SupportsTrashList: true}, Status: domain.MountOK,
		},
		Provider: stub,
	}
	items, err := a.ListTrash(ctx, "m-trash")
	if err != nil {
		t.Fatalf("ListTrash: %v", err)
	}
	if len(items) != 2 || items[0].Name != "a.txt" || items[0].OriginalPath != "/photos/a.txt" || items[0].DeletedAt != "2026-11-30T08:00:00Z" {
		t.Fatalf("ListTrash: got %+v", items)
	}
	if items[1].IsDir != true || items[1].DeletedAt != "" {
		t.Fatalf("ListTrash folder: got %+v, want IsDir with no DeletedAt", items[1])
	}
	res, err := a.RestoreTrash(ctx, "m-trash", "id-1")
	if err != nil || res.RestoredToRoot {
		t.Fatalf("RestoreTrash id-1: res=%+v err=%v, want RestoredToRoot=false", res, err)
	}
	res, err = a.RestoreTrash(ctx, "m-trash", "id-2")
	if err != nil || !res.RestoredToRoot {
		t.Fatalf("RestoreTrash id-2: res=%+v err=%v, want RestoredToRoot=true", res, err)
	}
	if err := a.DeleteTrashForever(ctx, "m-trash", "id-1"); err != nil {
		t.Fatalf("DeleteTrashForever: %v", err)
	}
	if len(stub.deletedFor) != 1 || stub.deletedFor[0] != "id-1" {
		t.Fatalf("deletedFor: got %v, want [id-1]", stub.deletedFor)
	}

	// A mount whose driver has no TrashLister: plain-language
	// "not supported", not a crash or a half-built list.
	a.mounts["m-plain"] = MountHandle{
		Mount: &domain.Mount{
			ID: "m-plain", DisplayName: "本地", Provider: domain.ProviderLocal,
			Status: domain.MountOK,
		},
		Provider: failUploadProvider{},
	}
	if _, err := a.ListTrash(ctx, "m-plain"); err == nil {
		t.Fatalf("ListTrash on a mount without TrashLister: want an error")
	}
	if _, err := a.RestoreTrash(ctx, "m-plain", "x"); err == nil {
		t.Fatalf("RestoreTrash on a mount without TrashLister: want an error")
	}
	if err := a.DeleteTrashForever(ctx, "m-plain", "x"); err == nil {
		t.Fatalf("DeleteTrashForever on a mount without TrashLister: want an error")
	}
}

// TestEmptyTrash (v0.53.0): every trashed item is deleted one
// at a time and the count is returned; a mount without a
// TrashLister gets the plain-language "not supported" error.
func TestEmptyTrash(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	stub := &trashStubProvider{
		items: []storage.TrashItem{
			{Ref: "id-1", Name: "a.txt", Size: 5},
			{Ref: "id-2", Name: "gone", IsDir: true},
			{Ref: "id-3", Name: "b.txt", Size: 7},
		},
	}
	a.mounts["m-trash"] = MountHandle{
		Mount: &domain.Mount{
			ID: "m-trash", DisplayName: "云盘", Provider: domain.ProviderDrive,
			Caps: domain.Caps{SupportsTrashList: true}, Status: domain.MountOK,
		},
		Provider: stub,
	}
	n, err := a.EmptyTrash(ctx, "m-trash")
	if err != nil {
		t.Fatalf("EmptyTrash: %v", err)
	}
	if n != 3 {
		t.Fatalf("EmptyTrash count = %d, want 3", n)
	}
	if len(stub.deletedFor) != 3 || stub.deletedFor[0] != "id-1" || stub.deletedFor[1] != "id-2" || stub.deletedFor[2] != "id-3" {
		t.Fatalf("deletedFor: got %v, want [id-1 id-2 id-3]", stub.deletedFor)
	}

	a.mounts["m-plain"] = MountHandle{
		Mount: &domain.Mount{
			ID: "m-plain", DisplayName: "本地", Provider: domain.ProviderLocal,
			Status: domain.MountOK,
		},
		Provider: failUploadProvider{},
	}
	if _, err := a.EmptyTrash(ctx, "m-plain"); err == nil {
		t.Fatal("EmptyTrash on a mount without TrashLister: want an error")
	}
}
