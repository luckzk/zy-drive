// SPDX-License-Identifier: MPL-2.0
package cache

import "testing"

func TestFPStoreRoundTrip(t *testing.T) {
	db := openTestDB(t)
	dom := &FPDomain{DomainID: "dom-1", MountID: "mnt-1",
		DisplayName: "工作", State: "on", Token: "tok"}
	if err := db.UpsertFPDomain(dom); err != nil {
		t.Fatal(err)
	}
	got, err := db.FPDomainByMount("mnt-1")
	if err != nil || got == nil || got.DomainID != "dom-1" {
		t.Fatalf("domain by mount: %+v %v", got, err)
	}
	it := &FPItem{DomainID: "dom-1", ItemID: "item-1", StableID: "s1",
		Ref: "a.txt", Name: "a.txt", Size: 3, KnownScope: "enumerated"}
	if err := db.UpsertFPItem(it); err != nil {
		t.Fatal(err)
	}
	byStable, _ := db.FPItemByStableID("dom-1", "s1")
	if byStable == nil || byStable.ItemID != "item-1" {
		t.Fatalf("by stable: %+v", byStable)
	}
	kids, _ := db.FPChildren("dom-1", "")
	if len(kids) != 1 {
		t.Fatalf("children = %d", len(kids))
	}
}

func TestChangeLogConsumersIndependent(t *testing.T) {
	db := openTestDB(t)
	tail, err := db.AppendChanges("mnt-1", []ChangeEntry{
		{Kind: "upsert", Ref: "a", StableID: "s1"},
		{Kind: "delete", Ref: "b", StableID: "s2"},
	})
	if err != nil || tail != 2 {
		t.Fatalf("append: tail=%d err=%v", tail, err)
	}
	// Two consumers advance independently; neither swallows
	// the other's changes (plan §3.1).
	if err := db.SetConsumerOffset("mnt-1", "fp:dom-1", 2); err != nil {
		t.Fatal(err)
	}
	off, _ := db.ConsumerOffset("mnt-1", "sync:job-1")
	if off != 0 {
		t.Fatalf("sync offset moved by fp ack: %d", off)
	}
	entries, tail, err := db.ChangesAfter("mnt-1", 0, 10)
	if err != nil || len(entries) != 2 || tail != 2 {
		t.Fatalf("changes: %d tail=%d err=%v", len(entries), tail, err)
	}
	// Offset never rewinds.
	_ = db.SetConsumerOffset("mnt-1", "fp:dom-1", 1)
	off, _ = db.ConsumerOffset("mnt-1", "fp:dom-1")
	if off != 2 {
		t.Fatalf("offset rewound to %d", off)
	}
}

func TestFPStagingIdempotencyAndSweep(t *testing.T) {
	db := openTestDB(t)
	task := &FPStagingTask{TaskID: "t1", DomainID: "dom-1",
		Direction: "upload", IdempotencyKey: "k1"}
	if err := db.InsertFPStagingTask(task); err != nil {
		t.Fatal(err)
	}
	prev, _ := db.FPStagingTaskByIdempotencyKey("dom-1", "k1")
	if prev == nil || prev.TaskID != "t1" {
		t.Fatalf("idempotency lookup: %+v", prev)
	}
	// Restart sweep: running becomes failed, not stuck.
	if _, err := db.SweepFPStaging(); err != nil {
		t.Fatal(err)
	}
	got, _ := db.FPStagingTaskByID("t1")
	if got.State != "failed" {
		t.Fatalf("swept state = %q", got.State)
	}
}

func TestDeleteFPDataForMount(t *testing.T) {
	db := openTestDB(t)
	_ = db.UpsertFPDomain(&FPDomain{DomainID: "dom-1", MountID: "mnt-1", State: "on"})
	_ = db.UpsertFPItem(&FPItem{DomainID: "dom-1", ItemID: "i1", Name: "a"})
	_, _ = db.AppendChanges("mnt-1", []ChangeEntry{{Kind: "upsert", Ref: "a"}})
	if err := db.DeleteFPDataForMount("mnt-1"); err != nil {
		t.Fatal(err)
	}
	dom, _ := db.FPDomainByMount("mnt-1")
	tail, _ := db.ChangeLogTail("mnt-1")
	if dom != nil || tail != 0 {
		t.Fatalf("leftover domain=%v tail=%d", dom, tail)
	}
}

func TestFPDirCacheRoundTripAndClear(t *testing.T) {
	db := openTestDB(t)
	dom := &FPDomain{DomainID: "dom-1", MountID: "mnt-1",
		DisplayName: "工作", State: "on", Token: "tok"}
	if err := db.UpsertFPDomain(dom); err != nil {
		t.Fatal(err)
	}
	// Root folder (enumerated) with a materialized child and
	// an enumerated-only sibling folder.
	for _, it := range []*FPItem{
		{DomainID: "dom-1", ItemID: "dir-1", Name: "照片", IsDir: true, KnownScope: "enumerated"},
		{DomainID: "dom-1", ItemID: "f-1", ParentID: "dir-1", Name: "a.jpg", KnownScope: "materialized"},
		{DomainID: "dom-1", ItemID: "dir-2", Name: "文档", IsDir: true, KnownScope: "enumerated"},
		{DomainID: "dom-1", ItemID: "f-2", ParentID: "root:dom-1", Name: "顶层.txt", KnownScope: "enumerated"},
	} {
		if err := db.UpsertFPItem(it); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.FPDirCachePut(&FPDirCache{DomainID: "dom-1", ParentID: "root:dom-1",
		ParentRef: "", ItemCount: 3}); err != nil {
		t.Fatal(err)
	}
	row, err := db.FPDirCacheGet("dom-1", "")
	if err != nil || row == nil || row.Stale || row.ItemCount != 3 {
		t.Fatalf("dir cache root: %+v %v", row, err)
	}
	if err := db.FPDirCacheMarkStaleByParentRef("dom-1", ""); err != nil {
		t.Fatal(err)
	}
	row, _ = db.FPDirCacheGet("dom-1", "")
	if !row.Stale {
		t.Fatal("mark stale by parent ref failed")
	}
	// Root children match both parent_id spellings.
	kids, err := db.FPChildren("dom-1", "")
	if err != nil || len(kids) != 3 {
		t.Fatalf("root children = %d %v, want 3", len(kids), err)
	}
	st, err := db.FPDirCacheStats("dom-1")
	if err != nil || st.Dirs != 1 || st.Items != 3 || st.Bytes <= 0 {
		t.Fatalf("stats: %+v %v", st, err)
	}
	// Clear keeps materialized item + its ancestor folder.
	if err := db.ClearFPDirCache("dom-1"); err != nil {
		t.Fatal(err)
	}
	if row, _ := db.FPDirCacheGet("dom-1", ""); row != nil {
		t.Fatal("dir cache row survived clear")
	}
	if it, _ := db.FPItemByID("dom-1", "f-1"); it == nil {
		t.Fatal("materialized item cleared")
	}
	if it, _ := db.FPItemByID("dom-1", "dir-1"); it == nil {
		t.Fatal("ancestor of materialized item cleared")
	}
	if it, _ := db.FPItemByID("dom-1", "dir-2"); it != nil {
		t.Fatal("enumerated-only folder survived clear")
	}
}
