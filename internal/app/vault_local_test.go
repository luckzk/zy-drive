// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// v0.71.0: vault local records are sealed in app.db, locked
// lists show placeholders, legacy plaintext rows migrate, and
// logs never carry vault refs.
func TestVaultLocalRecordsSealedAndPlaceholder(t *testing.T) {
	ctx := context.Background()
	a, _ := setupVaultApp(t)
	res, err := a.CreateVault(ctx, CreateVaultInput{
		MountID: "m1", FolderName: "myvault", Passphrase: "passphrase-123",
	})
	if err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	id := res.Vault.ID
	vmount := "vault:" + id
	p, err := a.ProviderFor(vmount)
	if err != nil {
		t.Fatal(err)
	}
	const needle = "topsecret-name"
	if _, err := p.Upload(ctx, needle+".txt", bytes.NewReader([]byte("x")), 1); err != nil {
		t.Fatal(err)
	}
	if err := p.Mkdir(ctx, "dir-"+needle); err != nil {
		t.Fatal(err)
	}
	// Browse populates the nodes cache; favorite + recent +
	// browse state + transfer + playback rows all record it.
	if _, err := a.Browse(ctx, vmount, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.Favorite(ctx, vmount, needle+".txt"); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordRecent(ctx, vmount, needle+".txt", needle+".txt", "open", 1, false); err != nil {
		t.Fatal(err)
	}
	if err := a.SetBrowseState(ctx, vmount, "dir-"+needle, "/dir-"+needle); err != nil {
		t.Fatal(err)
	}
	if err := a.DB.SaveTransfer(&domain.Transfer{
		ID: "tr-vault", Kind: domain.TransferDownload,
		SrcMount: vmount, SrcRef: needle + ".txt",
		DstMount: "local", DstRef: "/tmp/" + needle + ".txt",
		DisplayName: needle + ".txt", Status: domain.TransferCompleted,
		Error: "failed " + needle, CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	codec := a.playerLocalRefCodec()
	storedRef, storedDir, err := codec.Seal(vmount, needle+".mp4", "dir-"+needle)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.SQL.Exec(`INSERT INTO playback_progress
		(mount_id, ref, position_ms, duration_ms, size, mtime, dir_ref, updated_at)
		VALUES (?, ?, 60000, 120000, 1, '', ?, ?)`,
		vmount, storedRef, storedDir, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if n, err := a.DB.VaultLocalPlaintextCount(needle); err != nil || n != 0 {
		t.Fatalf("plaintext rows containing needle = %d, err %v, want 0", n, err)
	}
	// Unlocked lists show real names.
	favs, err := a.ListFavorites(ctx)
	if err != nil || len(favs) != 1 || favs[0].Name != needle+".txt" || favs[0].Locked {
		t.Fatalf("unlocked favorites %+v, %v", favs, err)
	}
	recs, err := a.ListRecents(ctx)
	if err != nil || len(recs) != 1 || recs[0].Name != needle+".txt" || recs[0].Locked {
		t.Fatalf("unlocked recents %+v, %v", recs, err)
	}
	// Cached browse still works from sealed rows.
	cached, err := a.BrowseCached(vmount, "")
	if err != nil || len(cached) != 2 {
		t.Fatalf("BrowseCached %+v, %v", cached, err)
	}
	// System-app open is a human refusal, never plaintext cache.
	if _, err := a.OpenWithSystemApp(ctx, vmount, needle+".txt", needle+".txt"); err == nil ||
		!strings.Contains(err.Error(), "保险库文件不能用系统应用打开") {
		t.Fatalf("OpenWithSystemApp vault err = %v", err)
	}

	// Lock: placeholders only, no name/path anywhere.
	if err := a.LockVault(id); err != nil {
		t.Fatal(err)
	}
	favs, err = a.ListFavorites(ctx)
	if err != nil || len(favs) != 1 || !favs[0].Locked || favs[0].Name != "保险库文件" ||
		favs[0].Path != "" || strings.Contains(favs[0].Ref, needle) || favs[0].VaultName != "myvault" {
		t.Fatalf("locked favorites %+v, %v", favs, err)
	}
	recs, err = a.ListRecents(ctx)
	if err != nil || len(recs) != 1 || !recs[0].Locked || recs[0].Name != "保险库文件" ||
		strings.Contains(recs[0].Ref, needle) {
		t.Fatalf("locked recents %+v, %v", recs, err)
	}
	if st, err := a.GetBrowseState(ctx, vmount); err != nil || st != nil {
		t.Fatalf("locked browse state %+v, %v", st, err)
	}
	// Placeholder removal works via the opaque token.
	if err := a.RemoveRecent(ctx, vmount, recs[0].Ref); err != nil {
		t.Fatal(err)
	}
	if recs, _ = a.ListRecents(ctx); len(recs) != 0 {
		t.Fatalf("recents after placeholder remove %+v", recs)
	}
	// Unlock again: real name back.
	if err := a.UnlockVault(ctx, id, "passphrase-123", false); err != nil {
		t.Fatal(err)
	}
	favs, err = a.ListFavorites(ctx)
	if err != nil || len(favs) != 1 || favs[0].Name != needle+".txt" {
		t.Fatalf("re-unlocked favorites %+v, %v", favs, err)
	}
	if st, err := a.GetBrowseState(ctx, vmount); err != nil || st == nil || st.Ref != "dir-"+needle {
		t.Fatalf("browse state %+v, %v", st, err)
	}
}

func TestVaultLocalLegacyPlaintextMigration(t *testing.T) {
	ctx := context.Background()
	a, _ := setupVaultApp(t)
	res, err := a.CreateVault(ctx, CreateVaultInput{
		MountID: "m1", FolderName: "myvault", Passphrase: "passphrase-123",
	})
	if err != nil {
		t.Fatal(err)
	}
	vmount := "vault:" + res.Vault.ID
	const needle = "legacysecret"
	now := time.Now().UTC().Format(time.RFC3339)
	stmts := []struct {
		q    string
		args []any
	}{
		{`INSERT INTO favorites (mount_id, ref, path, name, is_dir, added_at) VALUES (?, ?, ?, ?, 0, ?)`,
			[]any{vmount, needle + ".txt", "/" + needle + ".txt", needle + ".txt", now}},
		{`INSERT INTO recents (mount_id, ref, name, kind, size, is_dir, last_opened_at) VALUES (?, ?, ?, 'open', 1, 0, ?)`,
			[]any{vmount, needle + ".txt", needle + ".txt", now}},
		{`INSERT INTO browse_state (mount_id, ref, path, updated_at) VALUES (?, ?, ?, ?)`,
			[]any{vmount, "dir-" + needle, "/dir-" + needle, now}},
		{`INSERT INTO nodes (mount_id, path, ref, is_dir, size, mod_time, indexed_at)
			VALUES (?, ?, ?, 0, 1, ?, ?)`,
			[]any{vmount, "/" + needle + ".txt", needle + ".txt", now, now}},
		{`INSERT INTO transfers (id, kind, src_mount, src_ref, dst_mount, dst_ref,
			display_name, status, error, created_at, updated_at)
			VALUES ('tr-legacy', 'download', ?, ?, 'local', ?, ?, 'completed', ?, ?, ?)`,
			[]any{vmount, needle + ".txt", "/tmp/" + needle + ".txt", needle + ".txt", needle, now, now}},
		{`INSERT INTO playback_progress (mount_id, ref, position_ms, duration_ms, size, mtime, dir_ref, updated_at)
			VALUES (?, ?, 60000, 120000, 1, '', ?, ?)`,
			[]any{vmount, needle + ".mp4", "dir-" + needle, now}},
		{`INSERT INTO idmap (mount_id, path, ref) VALUES (?, ?, ?)`,
			[]any{vmount, "/" + needle + ".txt", needle + ".txt"}},
	}
	for _, st := range stmts {
		if _, err := a.DB.SQL.Exec(st.q, st.args...); err != nil {
			t.Fatalf("seed legacy row: %v", err)
		}
	}
	if n, _ := a.DB.VaultLocalPlaintextCount(needle); n == 0 {
		t.Fatalf("seeded plaintext not counted")
	}
	if err := a.DB.MigrateVaultLocalPlaintext(); err != nil {
		t.Fatal(err)
	}
	// Idempotent second run.
	if err := a.DB.MigrateVaultLocalPlaintext(); err != nil {
		t.Fatal(err)
	}
	if n, err := a.DB.VaultLocalPlaintextCount(needle); err != nil || n != 0 {
		t.Fatalf("plaintext after migration = %d, err %v, want 0", n, err)
	}
	// Migrated favorite still lists with its real name (unlocked).
	favs, err := a.ListFavorites(ctx)
	if err != nil || len(favs) != 1 || favs[0].Name != needle+".txt" {
		t.Fatalf("migrated favorites %+v, %v", favs, err)
	}
}

func TestVaultLogRefRedactionAndNonVaultUnchanged(t *testing.T) {
	if got := logRef("vault:vlt-x", "secret/path.txt"); got != "<vault>" {
		t.Fatalf("logRef vault = %q", got)
	}
	if got := logRef("m1", "plain/path.txt"); got != "plain/path.txt" {
		t.Fatalf("logRef plain = %q", got)
	}
	ctx := context.Background()
	a, fs := setupVaultApp(t)
	fs.files["plain.txt"] = []byte("hi")
	if err := a.Favorite(ctx, "m1", "plain.txt"); err != nil {
		t.Fatal(err)
	}
	favs, err := a.ListFavorites(ctx)
	if err != nil || len(favs) != 1 || favs[0].Name != "plain.txt" || favs[0].Locked {
		t.Fatalf("non-vault favorites %+v, %v", favs, err)
	}
	var stored string
	if err := a.DB.SQL.QueryRow(`SELECT name FROM favorites WHERE mount_id = 'm1'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "plain.txt" {
		t.Fatalf("non-vault favorite stored name = %q, want plaintext unchanged", stored)
	}
	// A vault browse error logs <vault>, never the ref.
	res, err := a.CreateVault(ctx, CreateVaultInput{
		MountID: "m1", FolderName: "myvault", Passphrase: "passphrase-123",
	})
	if err != nil {
		t.Fatal(err)
	}
	buf := captureLog(t)
	if _, err := a.Browse(ctx, "vault:"+res.Vault.ID, "no-such-secret-dir"); err == nil {
		t.Fatalf("browse missing dir succeeded")
	}
	if strings.Contains(buf.String(), "no-such-secret-dir") {
		t.Fatalf("log leaked vault ref: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "<vault>") {
		t.Fatalf("log missing redaction marker: %s", buf.String())
	}
}
