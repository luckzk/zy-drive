// SPDX-License-Identifier: MPL-2.0
package fpapi

// Directory-cache preservation batch (2026-12-29):
// local operations must not stale/re-List their parent,
// a dead delta cursor marks the whole drive stale, and
// prefetch pause/resume transitions are logged with
// their reason.

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
)

func holdPrefetch(env *cacheEnv) {
	p := env.srv.prefetch
	p.mu.Lock()
	p.paused["dom-1"] = time.Now().Add(time.Hour)
	p.queue = nil
	p.index = map[string]int{}
	p.mu.Unlock()
}

func TestInvalidateLocalOpDoesNotStaleParent(t *testing.T) {
	env := newCacheEnv(t)
	_, _ = env.children(t, "")
	waitFor(t, "root cached", func() bool {
		row, _ := env.db.FPDirCacheGet("dom-1", "")
		return row != nil && !row.Stale
	})
	holdPrefetch(env)
	// Local save of a new file: item row already current,
	// result already handed to Finder.
	if err := env.db.UpsertFPItem(&cache.FPItem{
		DomainID: "dom-1", ItemID: "local-1", ParentID: "",
		Name: "本地新文件.txt", Ref: "local-1", StableID: "local-1",
		Size: 3, KnownScope: "materialized"}); err != nil {
		t.Fatal(err)
	}
	before := env.count.count("")
	env.srv.InvalidateForChanges("mnt-1", []cache.ChangeEntry{
		{Kind: "upsert", Origin: "fp", Ref: "local-1", StableID: "local-1",
			ParentRef: "", Name: "本地新文件.txt"},
	})
	row, _ := env.db.FPDirCacheGet("dom-1", "")
	if row == nil || row.Stale {
		t.Fatalf("local op marked parent stale: %+v", row)
	}
	kids, _ := env.db.FPChildren("dom-1", "")
	if row.ItemCount != len(kids) {
		t.Fatalf("parent item count = %d, want %d", row.ItemCount, len(kids))
	}
	env.srv.prefetch.mu.Lock()
	queued := len(env.srv.prefetch.queue)
	env.srv.prefetch.mu.Unlock()
	if queued != 0 {
		t.Fatalf("local op queued %d refresh jobs, want 0", queued)
	}
	if got := env.count.count(""); got != before {
		t.Fatalf("local op re-listed parent: %d -> %d", before, got)
	}

	// The same change arriving remotely still stales the
	// parent and queues its refresh.
	env.srv.InvalidateForChanges("mnt-1", []cache.ChangeEntry{
		{Kind: "upsert", Origin: "remote", Ref: "local-1", StableID: "local-1",
			ParentRef: "", Name: "本地新文件.txt"},
	})
	row, _ = env.db.FPDirCacheGet("dom-1", "")
	if row == nil || !row.Stale {
		t.Fatalf("remote change did not stale parent: %+v", row)
	}
}

func TestCalibrateMarksWholeDriveStale(t *testing.T) {
	env := newCacheEnv(t)
	waitFor(t, "BFS caches nested dirs", func() bool {
		rows, err := env.db.FPDirCacheList("dom-1")
		return err == nil && len(rows) >= 3
	})
	holdPrefetch(env)
	rows, _ := env.db.FPDirCacheList("dom-1")
	for _, r := range rows {
		if r.Stale {
			// Normalise: pretend the whole tree was fresh.
			_ = env.db.FPDirCachePut(&cache.FPDirCache{
				DomainID: r.DomainID, ParentID: r.ParentID,
				ParentRef: r.ParentRef, ItemCount: r.ItemCount})
		}
	}
	env.srv.prefetch.calibrate("mnt-1")
	rows, _ = env.db.FPDirCacheList("dom-1")
	if len(rows) == 0 {
		t.Fatal("no cached rows")
	}
	for _, r := range rows {
		if !r.Stale {
			t.Fatalf("folder %q not marked stale on cursor loss", r.ParentID)
		}
	}
}

func TestPrefetchPauseResumeLoggedWithReason(t *testing.T) {
	env := newCacheEnv(t)
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1", DisplayName: "工作"}
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	p := env.srv.prefetch
	p.notePause(dom, "battery", time.Time{}, nil)
	p.notePause(dom, "battery", time.Time{}, nil) // continuing: no repeat
	p.clearPause(dom, "ac-power")
	out := buf.String()
	if strings.Count(out, "paused reason=battery") != 1 {
		t.Fatalf("battery pause logged %d times:\n%s",
			strings.Count(out, "paused reason=battery"), out)
	}
	if !strings.Contains(out, "resumed was=battery why=ac-power") {
		t.Fatalf("resume not logged with reason:\n%s", out)
	}
	if !strings.Contains(out, `mount="工作"`) {
		t.Fatalf("pause log lacks drive name:\n%s", out)
	}
}
