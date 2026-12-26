// SPDX-License-Identifier: MPL-2.0
package app

import (
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// 2026-12-26 user report: first open of Settings → 挂载
// sometimes showed only 2 drives. GetFPStatus listed only
// in-memory loaded mounts while startup loads them one by
// one. The row set must come from persisted mounts: a DB
// mount not loaded yet still lists, as a loading row with
// Supported derived from its provider kind.
func TestGetFPStatusListsPersistedUnloadedMounts(t *testing.T) {
	a := newTestAppWithRegistry(t, storage.NewRegistry())
	now := time.Now().UTC()
	save := func(id, name string, kind domain.ProviderKind, sort int) {
		t.Helper()
		if err := a.DB.SaveMount(&domain.Mount{
			ID: id, DisplayName: name, Provider: kind,
			AccountID: secretIDFor(id), Status: domain.MountOK,
			SortOrder: sort, CreatedAt: now, UpdatedAt: now,
		}, map[string]string{}); err != nil {
			t.Fatalf("SaveMount: %v", err)
		}
	}
	save("mnt-od", "od盘", domain.ProviderOneDrive, 1)
	save("mnt-db", "db盘", domain.ProviderDropbox, 2)
	save("mnt-s3", "s3盘", domain.ProviderS3, 3)

	got := a.GetFPStatus()
	if len(got) != 3 {
		t.Fatalf("GetFPStatus: %d rows, want 3 (all persisted mounts)", len(got))
	}
	want := []struct {
		id        string
		supported bool
	}{
		{"mnt-od", true},
		{"mnt-db", true},
		{"mnt-s3", false},
	}
	for i, w := range want {
		if got[i].MountID != w.id {
			t.Fatalf("row %d mount = %s, want %s", i, got[i].MountID, w.id)
		}
		if got[i].Supported != w.supported {
			t.Fatalf("row %d (%s) supported = %v, want %v", i, w.id, got[i].Supported, w.supported)
		}
		if got[i].State != "loading" || got[i].StateText != "网盘加载中…" {
			t.Fatalf("row %d (%s) state = %q/%q, want loading/网盘加载中…", i, w.id, got[i].State, got[i].StateText)
		}
	}
}
