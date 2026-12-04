// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

// search_trash_probe_test.go — pins the 2026-12-04 probe conclusion
// (docs/189-search-trash-probe.md): there is NO usable server-side
// search endpoint and NO recycle-bin list endpoint behind the PC
// protocol this driver speaks, so the provider implements neither
// storage.Searcher nor storage.TrashLister, and both Caps flags
// stay false. The 189 mount is searched through the generic local
// index instead (Browse UpsertNodes + SearchAll local fallback —
// no per-provider wiring, see TestSearchAllLocalOnlyProviders in
// internal/app/search_test.go).
//
// If a Mac probe ever confirms a callable endpoint, the
// implementation (new search.go / trash.go + Caps flip) must update
// these tests in the same change — a test that still passes while
// the driver silently gained an interface would be worse than no
// test at all.

func TestProbe189ImplementsNeitherSearcherNorTrashLister(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	var prov storage.Provider = p
	if _, ok := prov.(storage.Searcher); ok {
		t.Fatal("cloud189 Provider must not implement storage.Searcher: " +
			"no server-side search endpoint exists on the PC protocol " +
			"(see docs/189-search-trash-probe.md §1)")
	}
	if _, ok := prov.(storage.TrashLister); ok {
		t.Fatal("cloud189 Provider must not implement storage.TrashLister: " +
			"no recycle-bin list endpoint exists on the PC protocol " +
			"(see docs/189-search-trash-probe.md §2)")
	}
}

func TestProbe189CapsSearchAndTrashListAreFalse(t *testing.T) {
	mock := newMock189(t)
	seed189FS(mock)
	p, _ := newReadProvider(t, mock)
	caps := p.Caps()
	if caps.SupportsSearch {
		t.Fatal("Caps.SupportsSearch must be false: the web-protocol " +
			"FileSearch is folder-scoped, not global, and not callable " +
			"with the PC session (see docs/189-search-trash-probe.md §1.2)")
	}
	if caps.SupportsTrashList {
		t.Fatal("Caps.SupportsTrashList must be false: the recycle-bin " +
			"list endpoint is web-protocol only with an unverified path " +
			"(see docs/189-search-trash-probe.md §2.2)")
	}
}

// TestProbeClearRecycleConstantExists pins the one trash piece the
// PC protocol DOES have: permanent delete is a CLEAR_RECYCLE batch
// task (OpenList 189pc Delete issues DELETE then CLEAR_RECYCLE with
// the same taskInfos). The constant is the wiring point for a
// future DeleteTrashForever — it must stay spelled exactly this
// way, or the future trash.go will silently send a wrong type.
// A RESTORE batch type deliberately does NOT exist yet: restore is
// only a web-protocol claim until the Mac probe (T2/T5) confirms
// the PC batch API accepts type=RESTORE.
func TestProbeClearRecycleConstantExists(t *testing.T) {
	if string(batchTaskClearRecycle) != "CLEAR_RECYCLE" {
		t.Fatalf("batchTaskClearRecycle = %q, want %q", string(batchTaskClearRecycle), "CLEAR_RECYCLE")
	}
	// createBatchTask + waitBatchTask already accept any
	// batchTaskType, so no new plumbing is needed when the
	// trash methods land — only the call sites in trash.go.
}
