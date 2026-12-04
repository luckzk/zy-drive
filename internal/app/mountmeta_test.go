// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestUpdateMountMeta proves the rename-only path (v0.65.0): a
// name/group edit needs no credentials, touches no secret and runs
// no probe — the stored keys survive byte-for-byte, the cached
// listings survive, and the change survives a restart. An empty
// name and an unknown mount are rejected.
func TestUpdateMountMeta(t *testing.T) {
	srv := mockS3Server(false)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3, Group: "工作",
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(s3): %v", err)
	}
	// Some cached state from the old name, to prove a rename does
	// not wipe it (a re-auth would: different account possible).
	if err := a.DB.UpsertNodes(m.ID, "photos", []domain.Node{{Path: "photos/old.txt", Ref: "photos/old.txt", Name: "old.txt"}}); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}
	if err := a.DB.SaveCursor(m.ID, "cur-1"); err != nil {
		t.Fatalf("SaveCursor: %v", err)
	}

	// Rename + move group, no credentials anywhere near the call.
	updated, err := a.UpdateMountMeta(m.ID, "R2 冷备", "个人")
	if err != nil {
		t.Fatalf("UpdateMountMeta: %v", err)
	}
	if updated.ID != m.ID || updated.DisplayName != "R2 冷备" || updated.Group != "个人" {
		t.Fatalf("updated mount = %+v, want same id, name R2 冷备, group 个人", updated)
	}
	if updated.RootLabel != "test-bucket" || !updated.Verified {
		t.Fatalf("rename changed the root/verified state: %+v", updated)
	}
	creds, found, err := a.decryptMountCreds(secretIDFor(m.ID))
	if err != nil || !found || creds.AccessKey != "ak-1" || creds.SecretKey != "sk-1" {
		t.Fatalf("stored secret after rename = %+v found=%v err=%v, want ak-1/sk-1", creds, found, err)
	}
	if nodes, _ := a.DB.ListCached(m.ID, "photos"); len(nodes) != 1 {
		t.Fatalf("cached listings after rename = %d, want 1", len(nodes))
	}
	if cur, _ := a.DB.LoadCursor(m.ID); cur != "cur-1" {
		t.Fatalf("cursor after rename = %q, want cur-1", cur)
	}
	// Survives a restart with the same credentials.
	a2 := reopenApp(t, dbPath)
	got := findMount(t, a2.ListMounts(), m.ID)
	if got == nil || got.DisplayName != "R2 冷备" || got.Group != "个人" || got.RootLabel != "test-bucket" {
		t.Fatalf("mount after restart = %+v, want R2 冷备 / 个人 / test-bucket", got)
	}
	creds, _, err = a2.decryptMountCreds(secretIDFor(m.ID))
	if err != nil || creds.AccessKey != "ak-1" {
		t.Fatalf("secret after restart = %+v err=%v, want ak-1", creds, err)
	}
	// No change is a no-op returning the same mount.
	same, err := a2.UpdateMountMeta(m.ID, "R2 冷备", "个人")
	if err != nil {
		t.Fatalf("UpdateMountMeta (no-op): %v", err)
	}
	if same.DisplayName != "R2 冷备" || same.Group != "个人" {
		t.Fatalf("no-op rename changed the mount: %+v", same)
	}
	// Empty name is rejected, unknown mount is rejected.
	if _, err := a2.UpdateMountMeta(m.ID, "   ", "个人"); err == nil {
		t.Fatal("empty display name must be rejected")
	}
	if _, err := a2.UpdateMountMeta("no-such-mount", "名字", ""); err == nil {
		t.Fatal("unknown mount must be rejected")
	}
}

func findMount(t *testing.T, mounts []*domain.Mount, id string) *domain.Mount {
	t.Helper()
	for _, m := range mounts {
		if m.ID == id {
			return m
		}
	}
	return nil
}

// TestUpdateMountCredentialsEmptyKeepsStored proves the
// keep-credentials path of UpdateMountCredentials (v0.65.0): an
// edit that carries no new credentials re-probes with the STORED
// ones and only updates name/group/proxy — the stored secret blob
// is left untouched, the bucket in the input does not clobber the
// stored root, and the cached listings survive. A dead stored
// session fails the edit without changing anything (the user is
// told to re-enter credentials), and a real replacement with new
// keys still swaps the credentials.
func TestUpdateMountCredentialsEmptyKeepsStored(t *testing.T) {
	srv := mockS3Server(false)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3, Group: "工作",
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(s3): %v", err)
	}
	if err := a.DB.UpsertNodes(m.ID, "photos", []domain.Node{{Path: "photos/old.txt", Ref: "photos/old.txt", Name: "old.txt"}}); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}

	// Empty credentials + a new name + a DIFFERENT bucket in the
	// input: the name applies, the stored keys and the stored
	// bucket stay.
	updated, err := a.UpdateMountCredentials(ctx, m.ID, AddMountInput{
		DisplayName: "R2 冷备", Provider: domain.ProviderS3, Group: "工作",
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "other-bucket",
	})
	if err != nil {
		t.Fatalf("UpdateMountCredentials (empty creds): %v", err)
	}
	if updated.DisplayName != "R2 冷备" || updated.RootLabel != "test-bucket" || !updated.Verified {
		t.Fatalf("updated mount = %+v, want name R2 冷备, RootLabel test-bucket, Verified", updated)
	}
	creds, found, err := a.decryptMountCreds(secretIDFor(m.ID))
	if err != nil || !found || creds.AccessKey != "ak-1" || creds.SecretKey != "sk-1" {
		t.Fatalf("stored secret after empty-creds edit = %+v found=%v err=%v, want ak-1/sk-1", creds, found, err)
	}
	if nodes, _ := a.DB.ListCached(m.ID, "photos"); len(nodes) != 1 {
		t.Fatalf("cached listings after empty-creds edit = %d, want 1", len(nodes))
	}
	// Survives a restart with the old credentials.
	a2 := reopenApp(t, dbPath)
	got := findMount(t, a2.ListMounts(), m.ID)
	if got == nil || got.DisplayName != "R2 冷备" || got.RootLabel != "test-bucket" {
		t.Fatalf("mount after restart = %+v, want R2 冷备 / test-bucket", got)
	}

	// Dead stored session: the endpoint is closed, so the probe
	// with the stored credentials fails — the edit must fail and
	// change nothing.
	srv.Close()
	if _, err := a2.UpdateMountCredentials(ctx, m.ID, AddMountInput{
		DisplayName: "改名失败才对", Provider: domain.ProviderS3, Group: "工作",
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
	}); err == nil {
		t.Fatal("empty-creds edit against a dead endpoint must fail")
	}
	got = findMount(t, a2.ListMounts(), m.ID)
	if got == nil || got.DisplayName != "R2 冷备" {
		t.Fatalf("failed empty-creds edit changed the mount: %+v", got)
	}
	creds, _, err = a2.decryptMountCreds(secretIDFor(m.ID))
	if err != nil || creds.AccessKey != "ak-1" {
		t.Fatalf("secret after failed empty-creds edit = %+v err=%v, want ak-1", creds, err)
	}

	// A real replacement still swaps the credentials.
	srv2 := mockS3Server(false)
	defer srv2.Close()
	replaced, err := a2.UpdateMountCredentials(ctx, m.ID, AddMountInput{
		DisplayName: "R2 冷备", Provider: domain.ProviderS3, Group: "工作",
		Endpoint: srv2.URL, Region: "us-east-1", Bucket: "test-bucket2",
		AccessKey: "ak-2", SecretKey: "sk-2", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("UpdateMountCredentials (new creds): %v", err)
	}
	if replaced.RootLabel != "test-bucket2" || !replaced.Verified {
		t.Fatalf("replaced mount = %+v, want RootLabel test-bucket2, Verified", replaced)
	}
	creds, _, err = a2.decryptMountCreds(secretIDFor(m.ID))
	if err != nil || creds.AccessKey != "ak-2" || creds.SecretKey != "sk-2" {
		t.Fatalf("stored secret after replacement = %+v err=%v, want ak-2/sk-2", creds, err)
	}
}

// TestCredentialsEmpty pins the routing decision of
// UpdateMountCredentials for every provider shape (v0.65.0):
// fully empty credential fields keep the stored ones; any single
// filled credential field counts as a replacement attempt and
// takes the validating path.
func TestCredentialsEmpty(t *testing.T) {
	cases := []struct {
		name string
		in   AddMountInput
		want bool
	}{
		{"s3 empty", AddMountInput{Provider: domain.ProviderS3}, true},
		{"s3 access key only", AddMountInput{Provider: domain.ProviderS3, AccessKey: "ak"}, false},
		{"s3 secret only", AddMountInput{Provider: domain.ProviderS3, SecretKey: "sk"}, false},
		{"oauth empty", AddMountInput{Provider: domain.ProviderDropbox}, true},
		{"oauth access token", AddMountInput{Provider: domain.ProviderDrive, AccessToken: "at"}, false},
		{"oauth refresh token", AddMountInput{Provider: domain.ProviderOneDrive, RefreshToken: "rt"}, false},
		{"drime empty", AddMountInput{Provider: domain.ProviderDrime}, true},
		{"drime token", AddMountInput{Provider: domain.ProviderDrime, AccessToken: "pat"}, false},
		{"mega empty", AddMountInput{Provider: domain.ProviderMega}, true},
		{"mega email only", AddMountInput{Provider: domain.ProviderMega, MegaEmail: "a@b.c"}, false},
		{"mega password only", AddMountInput{Provider: domain.ProviderMega, MegaPassword: "pw"}, false},
		{"mega email+password", AddMountInput{Provider: domain.ProviderMega, MegaEmail: "a@b.c", MegaPassword: "pw"}, false},
		{"189 empty", AddMountInput{Provider: domain.ProviderCloud189}, true},
		{"189 login id", AddMountInput{Provider: domain.ProviderCloud189, Cloud189LoginID: "login-1"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := credentialsEmpty(tc.in); got != tc.want {
				t.Fatalf("credentialsEmpty(%+v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
