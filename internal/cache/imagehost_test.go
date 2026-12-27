// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"path/filepath"
	"testing"
	"time"
)

// TestListRecentLiveImageHostLinks: the SQL-side filter +
// LIMIT returns only live rows (revoked / expired /
// URL-less excluded in SQL), newest first, capped.
func TestListRecentLiveImageHostLinks(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	links := []ImageHostLink{
		{ID: "img-revoked", MountID: "m1", Ref: "revoked.png", Name: "revoked.png",
			DirectURL: "https://x/revoked.png", CreatedAt: now},
		{ID: "img-expired", MountID: "m1", Ref: "expired.png", Name: "expired.png",
			DirectURL: "https://x/expired.png", CreatedAt: now.Add(-time.Minute),
			ExpiresAt: now.Add(-time.Hour)},
		{ID: "img-future-expiry", MountID: "m1", Ref: "future.png", Name: "future.png",
			DirectURL: "https://x/future.png", CreatedAt: now.Add(-2 * time.Minute),
			ExpiresAt: now.Add(time.Hour)},
	}
	for i := 1; i <= 6; i++ {
		links = append(links, ImageHostLink{
			ID: "img-live-" + string(rune('0'+i)), MountID: "m1",
			Ref: "live" + string(rune('0'+i)) + ".png", Name: "live" + string(rune('0'+i)) + ".png",
			DirectURL: "https://x/live" + string(rune('0'+i)) + ".png",
			CreatedAt: now.Add(-time.Duration(i+2) * time.Minute),
		})
	}
	for _, l := range links {
		if err := db.RecordImageHostLink(l); err != nil {
			t.Fatalf("RecordImageHostLink %s: %v", l.ID, err)
		}
	}
	if err := db.MarkImageHostLinkRevoked("m1", "revoked.png"); err != nil {
		t.Fatalf("MarkImageHostLinkRevoked: %v", err)
	}
	// A URL-less row cannot be recorded through the API;
	// insert one directly to prove the SQL filter.
	if _, err := db.SQL.Exec(`INSERT INTO image_host_links
		(id, mount_id, mount_name, ref, name, size, direct_url, share_url, revoked, created_at, expire_days, expires_at)
		VALUES ('img-nourl', 'm1', '', 'nourl.png', 'nourl.png', 0, '', '', 0, ?, 0, '')`,
		now.UTC().Format(time.RFC3339)); err != nil {
		t.Fatalf("insert URL-less row: %v", err)
	}

	got, err := db.ListRecentLiveImageHostLinks(5, now)
	if err != nil {
		t.Fatalf("ListRecentLiveImageHostLinks: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("recent live = %d rows, want LIMIT 5: %+v", len(got), got)
	}
	if got[0].ID != "img-future-expiry" {
		t.Fatalf("newest live = %s, want img-future-expiry (revoked/expired/URL-less skipped in SQL)", got[0].ID)
	}
	for _, l := range got {
		if l.Revoked || l.DirectURL == "" || (!l.ExpiresAt.IsZero() && !l.ExpiresAt.After(now)) {
			t.Fatalf("dead link leaked into recent live: %+v", l)
		}
	}
	for i := 1; i < len(got); i++ {
		if got[i].CreatedAt.After(got[i-1].CreatedAt) {
			t.Fatalf("recent live not newest-first: %+v", got)
		}
	}
	if got, err := db.ListRecentLiveImageHostLinks(0, now); err != nil || len(got) != 0 {
		t.Fatalf("limit 0 = %v, %v; want empty, nil", got, err)
	}
	// The full history still lists everything.
	all, err := db.ListImageHostLinks()
	if err != nil || len(all) != len(links)+1 {
		t.Fatalf("full history = %d rows, %v; want %d", len(all), err, len(links)+1)
	}
}
