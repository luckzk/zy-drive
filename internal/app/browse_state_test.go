// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// statFuncProvider is a fakeBaseProvider whose Stat is scripted
// per test (gone dir / blip / file-not-dir).
type statFuncProvider struct {
	fakeBaseProvider
	stat func(ref string) (domain.Node, error)
}

func (f *statFuncProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	return f.stat(ref)
}

// idStatProvider is a fakeBaseProvider that also implements
// storage.IDStatter (Drive / OneDrive): its StatByID is scripted.
type idStatProvider struct {
	fakeBaseProvider
	byID func(id string) (domain.Node, error)
}

func (f *idStatProvider) StatByID(_ context.Context, id string) (domain.Node, error) {
	return f.byID(id)
}

// TestBrowseStateRoundTrip (v0.43.0): remember a directory, read
// it back, navigate to the root (row deleted), unknown mount
// rejected.
func TestBrowseStateRoundTrip(t *testing.T) {
	a := newTestApp(t)
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, &fakeBaseProvider{})
	ctx := context.Background()

	if got, err := a.GetBrowseState(ctx, "m-s3"); err != nil || got != nil {
		t.Fatalf("GetBrowseState empty: got=%v err=%v, want nil", got, err)
	}
	if err := a.SetBrowseState(ctx, "m-s3", "/Photos/2026", "/Photos/2026"); err != nil {
		t.Fatalf("SetBrowseState: %v", err)
	}
	got, err := a.GetBrowseState(ctx, "m-s3")
	if err != nil || got == nil {
		t.Fatalf("GetBrowseState: got=%v err=%v, want a row", got, err)
	}
	if got.Ref != "/Photos/2026" || got.Path != "/Photos/2026" {
		t.Fatalf("GetBrowseState: got %+v, want /Photos/2026", got)
	}
	// Navigating to the root deletes the row (no row = root).
	if err := a.SetBrowseState(ctx, "m-s3", "", "/"); err != nil {
		t.Fatalf("SetBrowseState root: %v", err)
	}
	if got, _ := a.GetBrowseState(ctx, "m-s3"); got != nil {
		t.Fatalf("GetBrowseState after root: got %+v, want nil", got)
	}
	if err := a.SetBrowseState(ctx, "nope", "/x", "/x"); err == nil {
		t.Fatalf("SetBrowseState unknown mount: want an error")
	}
}

// TestBrowseStateGoneDirFallsBackToRoot: a remembered directory
// the provider provably no longer has returns nil (open at the
// root) and the row is deleted, so the next switch does not
// re-validate a dead row.
func TestBrowseStateGoneDirFallsBackToRoot(t *testing.T) {
	a := newTestApp(t)
	p := &statFuncProvider{stat: func(ref string) (domain.Node, error) {
		return domain.Node{}, storage.ErrNotFound
	}}
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, p)
	ctx := context.Background()
	if err := a.DB.SetBrowseState("m-s3", "/Gone", "/Gone"); err != nil {
		t.Fatalf("seed browse state: %v", err)
	}
	got, err := a.GetBrowseState(ctx, "m-s3")
	if err != nil || got != nil {
		t.Fatalf("GetBrowseState gone dir: got=%v err=%v, want nil", got, err)
	}
	if _, found, _ := a.DB.GetBrowseState("m-s3"); found {
		t.Fatalf("gone row was not deleted")
	}
}

// TestBrowseStateStatErrorKeepsRow: an inconclusive Stat failure
// (network blip, not a provable absence) keeps the remembered
// directory — a blip must never drop the user to the root.
func TestBrowseStateStatErrorKeepsRow(t *testing.T) {
	a := newTestApp(t)
	p := &statFuncProvider{stat: func(ref string) (domain.Node, error) {
		return domain.Node{}, errors.New("dial tcp: connection refused")
	}}
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, p)
	ctx := context.Background()
	if err := a.SetBrowseState(ctx, "m-s3", "/Photos", "/Photos"); err != nil {
		t.Fatalf("SetBrowseState: %v", err)
	}
	got, err := a.GetBrowseState(ctx, "m-s3")
	if err != nil || got == nil || got.Ref != "/Photos" {
		t.Fatalf("GetBrowseState blip: got=%v err=%v, want the stored row", got, err)
	}
}

// TestBrowseStateIDMountRename: on an ID-based mount (Drive) a
// renamed folder re-resolves through StatByID to its current
// path; the stored ID stays the key.
func TestBrowseStateIDMountRename(t *testing.T) {
	a := newTestApp(t)
	p := &idStatProvider{byID: func(id string) (domain.Node, error) {
		if id != "folder-1" {
			return domain.Node{}, storage.ErrNotFound
		}
		return domain.Node{Ref: "folder-1", Path: "/Renamed", Name: "Renamed", IsDir: true}, nil
	}}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, p)
	ctx := context.Background()
	if err := a.DB.SetBrowseState("m-drive", "folder-1", "/Photos"); err != nil {
		t.Fatalf("seed browse state: %v", err)
	}
	got, err := a.GetBrowseState(ctx, "m-drive")
	if err != nil || got == nil {
		t.Fatalf("GetBrowseState renamed: got=%v err=%v, want a row", got, err)
	}
	if got.Ref != "folder-1" || got.Path != "/Renamed" {
		t.Fatalf("GetBrowseState renamed: got %+v, want ref folder-1 path /Renamed", got)
	}
}

// TestBrowseStateNonDirInvalid: a stored ref that now Stats as a
// file (not a directory) is not a browse position — root.
func TestBrowseStateNonDirInvalid(t *testing.T) {
	a := newTestApp(t)
	p := &statFuncProvider{stat: func(ref string) (domain.Node, error) {
		return domain.Node{Ref: ref, Path: ref, Name: "a.txt", IsDir: false}, nil
	}}
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, p)
	ctx := context.Background()
	if err := a.DB.SetBrowseState("m-s3", "/a.txt", "/a.txt"); err != nil {
		t.Fatalf("seed browse state: %v", err)
	}
	if got, _ := a.GetBrowseState(ctx, "m-s3"); got != nil {
		t.Fatalf("GetBrowseState file ref: got %+v, want nil", got)
	}
}

// TestRemoveMountDeletesBrowseState (v0.43.0): removing a mount
// forgets its remembered directory with the rest of its local
// rows — a re-added mount with the same id starts at the root.
func TestRemoveMountDeletesBrowseState(t *testing.T) {
	a := newTestApp(t)
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, &fakeBaseProvider{})
	ctx := context.Background()
	if err := a.SetBrowseState(ctx, "m-s3", "/Photos", "/Photos"); err != nil {
		t.Fatalf("SetBrowseState: %v", err)
	}
	if err := a.RemoveMount("m-s3"); err != nil {
		t.Fatalf("RemoveMount: %v", err)
	}
	if _, found, _ := a.DB.GetBrowseState("m-s3"); found {
		t.Fatalf("browse state survived RemoveMount")
	}
}

// TestLastActiveMountRoundTrip (v0.72.0): the last browsed mount
// persists across restarts (same DB), vault mounts are never
// recorded, and a deleted mount reads back as "".
func TestLastActiveMountRoundTrip(t *testing.T) {
	a := newTestApp(t)
	addTestMount(t, a, "m-a", "盘A", domain.ProviderS3, &fakeBaseProvider{})
	addTestMount(t, a, "m-b", "盘B", domain.ProviderS3, &fakeBaseProvider{})

	if got, err := a.GetLastActiveMount(); err != nil || got != "" {
		t.Fatalf("empty: got=%q err=%v, want \"\"", got, err)
	}
	if err := a.SetLastActiveMount("m-b"); err != nil {
		t.Fatalf("SetLastActiveMount: %v", err)
	}
	if got, _ := a.GetLastActiveMount(); got != "m-b" {
		t.Fatalf("got %q, want m-b", got)
	}
	// Vault mounts never overwrite the regular-mount record.
	if err := a.SetLastActiveMount("vault:v1"); err != nil {
		t.Fatalf("SetLastActiveMount vault: %v", err)
	}
	if got, _ := a.GetLastActiveMount(); got != "m-b" {
		t.Fatalf("after vault: got %q, want m-b", got)
	}
	if err := a.SetLastActiveMount("nope"); err == nil {
		t.Fatalf("unknown mount: want error")
	}
	// Record pointing at a since-deleted mount reads as "".
	if err := a.DB.SetSetting(lastActiveMountKey, "gone"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if got, _ := a.GetLastActiveMount(); got != "" {
		t.Fatalf("deleted mount: got %q, want \"\"", got)
	}
}

// TestLastActiveMountSurvivesRestartBeforeMountLoad (v0.72.6
// regression): simulate quit + reopen on the same app.db. The
// reopened App has NO mounts in its in-memory registry yet
// (LoadMountsAsync has not landed — exactly when the frontend
// asks), so GetLastActiveMount must validate against the
// persisted mount rows. The v0.72.0 in-memory check answered
// "" here and the app reopened on the first mount every time.
// The remembered folder must read back too.
func TestLastActiveMountSurvivesRestartBeforeMountLoad(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "app.db")
	ctx := context.Background()

	before := newTestAppWithDB(t, dbPath)
	addTestMount(t, before, "m-a", "盘A", domain.ProviderS3, &fakeBaseProvider{})
	addTestMount(t, before, "m-b", "盘B", domain.ProviderS3, &fakeBaseProvider{})
	if err := before.SetLastActiveMount("m-b"); err != nil {
		t.Fatalf("SetLastActiveMount: %v", err)
	}
	if err := before.SetBrowseState(ctx, "m-b", "/Photos/2026", "/Photos/2026"); err != nil {
		t.Fatalf("SetBrowseState: %v", err)
	}

	// Restart: fresh App on the same DB, mounts not loaded yet.
	after := newTestAppWithDB(t, dbPath)
	if _, ok := after.Mount("m-b"); ok {
		t.Fatalf("precondition: restarted app must have no in-memory mounts")
	}
	got, err := after.GetLastActiveMount()
	if err != nil || got != "m-b" {
		t.Fatalf("after restart before mount load: got=%q err=%v, want m-b", got, err)
	}
	st, err := after.GetBrowseState(ctx, "m-b")
	if err != nil || st == nil || st.Ref != "/Photos/2026" {
		t.Fatalf("folder after restart: got=%+v err=%v, want /Photos/2026", st, err)
	}
	// Vault still never recorded; deleted mount still falls back.
	if err := after.SetLastActiveMount("vault:v1"); err != nil {
		t.Fatalf("SetLastActiveMount vault: %v", err)
	}
	if got, _ := after.GetLastActiveMount(); got != "m-b" {
		t.Fatalf("after vault: got %q, want m-b", got)
	}
	if err := after.DB.SetSetting(lastActiveMountKey, "gone"); err != nil {
		t.Fatalf("seed gone: %v", err)
	}
	if got, err := after.GetLastActiveMount(); err != nil || got != "" {
		t.Fatalf("deleted mount: got=%q err=%v, want empty no error", got, err)
	}
}
