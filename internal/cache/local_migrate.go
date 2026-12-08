// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"fmt"
	"strings"
)

// local_migrate.go — one-time conversion of legacy plaintext
// vault local rows to sealed form (v0.71.0). Runs when the app
// layer attaches the codec at startup; idempotent because every
// branch only touches rows that are not sealed/tokenized yet.
// A plaintext row whose tokenized key already exists (the file
// was re-recorded after the upgrade) is deleted instead of
// converted — the sealed row is the newer record.

func (db *DB) tableExists(name string) bool {
	var n int
	err := db.SQL.QueryRow(`SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return err == nil && n > 0
}

// MigrateVaultLocalPlaintext seals every legacy plaintext vault
// row across the local-record tables. No-op without a codec.
func (db *DB) MigrateVaultLocalPlaintext() error {
	if db.localCodec == nil {
		return nil
	}
	steps := []func() error{
		db.migrateVaultFavorites,
		db.migrateVaultRecents,
		db.migrateVaultBrowseState,
		db.migrateVaultNodes,
		db.migrateVaultTransfers,
		db.migrateVaultPlayback,
		db.migrateVaultIDMap,
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) migrateVaultFavorites() error {
	if !db.tableExists("favorites") {
		return nil
	}
	rows, err := db.SQL.Query(`SELECT mount_id, ref, path, name, is_dir, added_at FROM favorites
		WHERE mount_id LIKE 'vault:%'`)
	if err != nil {
		return err
	}
	type row struct {
		mount, ref, path, name, added string
		isDir                         int
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.mount, &r.ref, &r.path, &r.name, &r.isDir, &r.added); err != nil {
			rows.Close()
			return err
		}
		if !isSealed(r.path) {
			pending = append(pending, r)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range pending {
		sealed, err := db.sealPayload(r.mount, favoritePayload{Ref: r.ref, Path: r.path, Name: r.name})
		if err != nil {
			return err
		}
		if _, err := db.SQL.Exec(`DELETE FROM favorites WHERE mount_id = ? AND ref = ?`,
			r.mount, r.ref); err != nil {
			return err
		}
		if _, err := db.SQL.Exec(`UPDATE favorites SET path = ?, name = '保险库文件'
			WHERE mount_id = ? AND ref = ?`, sealed, r.mount, db.refToken(r.mount, r.ref)); err != nil {
			return err
		}
		// Re-insert when no sealed row existed yet: the UPDATE
		// above only hits a pre-existing token row.
		var n int
		if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM favorites
			WHERE mount_id = ? AND ref = ?`, r.mount, db.refToken(r.mount, r.ref)).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.SQL.Exec(`INSERT INTO favorites
				(mount_id, ref, path, name, is_dir, added_at)
				VALUES (?, ?, ?, '保险库文件', ?, ?)`,
				r.mount, db.refToken(r.mount, r.ref), sealed, r.isDir, r.added); err != nil {
				return fmt.Errorf("cache: migrate favorite: %w", err)
			}
		}
	}
	return nil
}

func (db *DB) migrateVaultRecents() error {
	if !db.tableExists("recents") {
		return nil
	}
	rows, err := db.SQL.Query(`SELECT mount_id, ref, name, kind, size, is_dir, last_opened_at
		FROM recents WHERE mount_id LIKE 'vault:%'`)
	if err != nil {
		return err
	}
	type row struct {
		mount, ref, name, kind, opened string
		size                           int64
		isDir                          int
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.mount, &r.ref, &r.name, &r.kind, &r.size, &r.isDir, &r.opened); err != nil {
			rows.Close()
			return err
		}
		if !isSealed(r.name) {
			pending = append(pending, r)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range pending {
		sealed, err := db.sealPayload(r.mount, recentPayload{Ref: r.ref, Name: r.name})
		if err != nil {
			return err
		}
		if _, err := db.SQL.Exec(`DELETE FROM recents WHERE mount_id = ? AND ref = ?`,
			r.mount, r.ref); err != nil {
			return err
		}
		if _, err := db.SQL.Exec(`INSERT OR IGNORE INTO recents
			(mount_id, ref, name, kind, size, is_dir, last_opened_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			r.mount, db.refToken(r.mount, r.ref), sealed, r.kind, r.size, r.isDir, r.opened); err != nil {
			return fmt.Errorf("cache: migrate recent: %w", err)
		}
	}
	return nil
}

func (db *DB) migrateVaultBrowseState() error {
	if !db.tableExists("browse_state") {
		return nil
	}
	rows, err := db.SQL.Query(`SELECT mount_id, ref, path FROM browse_state
		WHERE mount_id LIKE 'vault:%'`)
	if err != nil {
		return err
	}
	type row struct{ mount, ref, path string }
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.mount, &r.ref, &r.path); err != nil {
			rows.Close()
			return err
		}
		if !isSealed(r.ref) || !isSealed(r.path) {
			pending = append(pending, r)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range pending {
		ref, err := db.sealField(r.mount, r.ref)
		if err != nil {
			return err
		}
		path, err := db.sealField(r.mount, r.path)
		if err != nil {
			return err
		}
		if _, err := db.SQL.Exec(`UPDATE browse_state SET ref = ?, path = ?
			WHERE mount_id = ?`, ref, path, r.mount); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) migrateVaultNodes() error {
	if !db.tableExists("nodes") {
		return nil
	}
	rows, err := db.SQL.Query(`SELECT mount_id, path, ref, is_dir, size, mod_time,
		hash, hash_kind, mime, storage_class, created_at, shared, thumb_url, stable_id, indexed_at
		FROM nodes WHERE mount_id LIKE 'vault:%'`)
	if err != nil {
		return err
	}
	type row struct {
		mount, path, ref, modTime, hash, hashKind, mime string
		storageClass, createdAt, thumb, stable, indexed string
		isDir, shared                                   int
		size                                            int64
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.mount, &r.path, &r.ref, &r.isDir, &r.size, &r.modTime,
			&r.hash, &r.hashKind, &r.mime, &r.storageClass, &r.createdAt,
			&r.shared, &r.thumb, &r.stable, &r.indexed); err != nil {
			rows.Close()
			return err
		}
		if !isSealed(r.ref) {
			pending = append(pending, r)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range pending {
		sealed, err := db.sealPayload(r.mount, nodePayload{
			Path: r.path, Ref: r.ref, Hash: r.hash, HashKind: r.hashKind,
			Mime: r.mime, StorageClass: r.storageClass, CreatedAt: r.createdAt,
			ThumbURL: r.thumb, StableID: r.stable,
		})
		if err != nil {
			return err
		}
		if _, err := db.SQL.Exec(`DELETE FROM nodes WHERE mount_id = ? AND path = ?`,
			r.mount, r.path); err != nil {
			return err
		}
		if _, err := db.SQL.Exec(`INSERT OR IGNORE INTO nodes
			(mount_id, path, ref, is_dir, size, mod_time, hash, hash_kind, mime,
				storage_class, created_at, shared, thumb_url, stable_id, indexed_at)
			VALUES (?, ?, ?, ?, ?, ?, '', '', '', '', '', ?, '', '', ?)`,
			r.mount, db.refToken(r.mount, r.path), sealed, r.isDir, r.size,
			r.modTime, r.shared, r.indexed); err != nil {
			return fmt.Errorf("cache: migrate node: %w", err)
		}
	}
	return nil
}

func (db *DB) migrateVaultTransfers() error {
	if !db.tableExists("transfers") {
		return nil
	}
	rows, err := db.SQL.Query(`SELECT id, src_mount, src_ref, dst_mount, dst_ref,
		display_name, error FROM transfers
		WHERE src_mount LIKE 'vault:%' OR dst_mount LIKE 'vault:%'`)
	if err != nil {
		return err
	}
	type row struct{ id, srcMount, srcRef, dstMount, dstRef, name, errText string }
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.srcMount, &r.srcRef, &r.dstMount, &r.dstRef, &r.name, &r.errText); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range pending {
		mount := r.srcMount
		if !db.vaultMount(mount) {
			mount = r.dstMount
		}
		srcRef, err := db.sealField(mount, r.srcRef)
		if err != nil {
			return err
		}
		dstRef, err := db.sealField(mount, r.dstRef)
		if err != nil {
			return err
		}
		name, errText := r.name, r.errText
		if name, err = db.sealField(mount, name); err != nil {
			return err
		}
		if errText, err = db.sealField(mount, errText); err != nil {
			return err
		}
		if srcRef == r.srcRef && dstRef == r.dstRef && name == r.name && errText == r.errText {
			continue // already sealed
		}
		if _, err := db.SQL.Exec(`UPDATE transfers SET src_ref = ?, dst_ref = ?,
			display_name = ?, error = ? WHERE id = ?`,
			srcRef, dstRef, name, errText, r.id); err != nil {
			return err
		}
	}
	return nil
}

// playbackPayload is the sealed form of a vault playback row:
// stored in dir_ref; ref holds the lookup token.
type playbackPayload struct {
	Ref    string `json:"ref"`
	DirRef string `json:"dirRef"`
}

func (db *DB) migrateVaultPlayback() error {
	if !db.tableExists("playback_progress") {
		return nil
	}
	rows, err := db.SQL.Query(`SELECT mount_id, ref, position_ms, duration_ms,
		size, mtime, dir_ref, updated_at FROM playback_progress
		WHERE mount_id LIKE 'vault:%'`)
	if err != nil {
		return err
	}
	type row struct {
		mount, ref, mtime, dirRef, updated string
		pos, dur, size                     int64
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.mount, &r.ref, &r.pos, &r.dur, &r.size,
			&r.mtime, &r.dirRef, &r.updated); err != nil {
			rows.Close()
			return err
		}
		if !isToken(r.ref) {
			pending = append(pending, r)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range pending {
		sealed, err := db.sealPayload(r.mount, playbackPayload{Ref: r.ref, DirRef: r.dirRef})
		if err != nil {
			return err
		}
		if _, err := db.SQL.Exec(`DELETE FROM playback_progress
			WHERE mount_id = ? AND ref = ?`, r.mount, r.ref); err != nil {
			return err
		}
		if _, err := db.SQL.Exec(`INSERT OR IGNORE INTO playback_progress
			(mount_id, ref, position_ms, duration_ms, size, mtime, dir_ref, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			r.mount, db.refToken(r.mount, r.ref), r.pos, r.dur, r.size,
			r.mtime, sealed, r.updated); err != nil {
			return fmt.Errorf("cache: migrate playback: %w", err)
		}
	}
	return nil
}

func (db *DB) migrateVaultIDMap() error {
	if !db.tableExists("idmap") {
		return nil
	}
	rows, err := db.SQL.Query(`SELECT mount_id, path, ref FROM idmap
		WHERE mount_id LIKE 'vault:%'`)
	if err != nil {
		return err
	}
	type row struct{ mount, path, ref string }
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.mount, &r.path, &r.ref); err != nil {
			rows.Close()
			return err
		}
		if !isToken(r.path) || !isSealed(r.ref) {
			pending = append(pending, r)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range pending {
		sealed, err := db.sealField(r.mount, r.ref)
		if err != nil {
			return err
		}
		if _, err := db.SQL.Exec(`DELETE FROM idmap WHERE mount_id = ? AND path = ?`,
			r.mount, r.path); err != nil {
			return err
		}
		if _, err := db.SQL.Exec(`INSERT OR IGNORE INTO idmap (mount_id, path, ref)
			VALUES (?, ?, ?)`, r.mount, db.refToken(r.mount, r.path), sealed); err != nil {
			return err
		}
	}
	return nil
}

// VaultLocalPlaintextCount counts remaining plaintext vault rows
// (test/diagnostic helper): sealed/tokenized values don't count.
func (db *DB) VaultLocalPlaintextCount(needle string) (int, error) {
	if needle == "" {
		return 0, nil
	}
	tables := []struct{ table, cols string }{
		{"favorites", "ref || ' ' || path || ' ' || name"},
		{"recents", "ref || ' ' || name"},
		{"browse_state", "ref || ' ' || path"},
		{"nodes", "path || ' ' || ref || ' ' || hash || ' ' || mime || ' ' || thumb_url"},
		{"transfers", "src_ref || ' ' || dst_ref || ' ' || display_name || ' ' || error"},
		{"playback_progress", "ref || ' ' || dir_ref"},
		{"idmap", "path || ' ' || ref"},
	}
	total := 0
	for _, t := range tables {
		if !db.tableExists(t.table) {
			continue
		}
		var n int
		q := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE instr(%s, ?) > 0`, t.table, t.cols)
		if err := db.SQL.QueryRow(q, needle).Scan(&n); err != nil {
			return 0, err
		}
		total += n
	}
	if strings.Contains(needle, "zyv1") {
		return total, nil
	}
	return total, nil
}
