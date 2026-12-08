// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// nodes_vault.go — encrypted browse-cache rows for vault mounts
// (v0.71.0). The nodes table keys rows by (mount_id, path) and
// queries children with LIKE on the path, neither of which works
// on sealed values, so vault rows store path = lookup token and
// ref = sealed JSON payload with every name-bearing field; the
// remaining columns keep only size / mtime / is_dir / shared.
// Reads scan the mount's rows, open payloads in Go and filter
// there. Vault listings are small next to a full cloud index,
// and correctness (no plaintext at rest) beats the LIKE.

type nodePayload struct {
	Path         string `json:"path"`
	Ref          string `json:"ref"`
	Hash         string `json:"hash,omitempty"`
	HashKind     string `json:"hashKind,omitempty"`
	Mime         string `json:"mime,omitempty"`
	StorageClass string `json:"storageClass,omitempty"`
	CreatedAt    string `json:"createdAt,omitempty"`
	ThumbURL     string `json:"thumbUrl,omitempty"`
	StableID     string `json:"stableId,omitempty"`
}

// vaultNodeRow is one stored vault nodes row, opened.
type vaultNodeRow struct {
	storedPath string
	node       domain.Node
}

func (db *DB) listVaultNodeRows(mountID string) ([]vaultNodeRow, error) {
	rows, err := db.SQL.Query(`SELECT path, ref, is_dir, size, mod_time, shared
		FROM nodes WHERE mount_id = ?`, mountID)
	if err != nil {
		return nil, fmt.Errorf("cache: list vault nodes: %w", err)
	}
	defer rows.Close()
	var out []vaultNodeRow
	for rows.Next() {
		var storedPath, storedRef, modTime string
		var isDir, shared int
		var size int64
		if err := rows.Scan(&storedPath, &storedRef, &isDir, &size, &modTime, &shared); err != nil {
			return nil, err
		}
		var payload nodePayload
		ok, err := db.openPayload(mountID, storedRef, &payload)
		if err != nil {
			return nil, err
		}
		if !ok {
			// Legacy plaintext row not yet migrated: surface it
			// as-is so migration (or the next upsert) can fix it.
			payload = nodePayload{Path: storedPath, Ref: storedRef}
		}
		n := domain.Node{
			Path: payload.Path, Ref: payload.Ref, Name: baseName(payload.Path),
			IsDir: isDir != 0, Size: size, ModTime: parseModTime(modTime),
			Hash: payload.Hash, HashKind: payload.HashKind, Mime: payload.Mime,
			StorageClass: payload.StorageClass, CreatedAt: payload.CreatedAt,
			Shared: shared != 0, ThumbURL: payload.ThumbURL, StableID: payload.StableID,
		}
		out = append(out, vaultNodeRow{storedPath: storedPath, node: n})
	}
	return out, rows.Err()
}

// normalizeParentPath maps a browse ref to the display-path
// parent form: "" for root, "/dir/sub" otherwise.
func normalizeParentPath(parentPath string) string {
	p := strings.Trim(parentPath, "/")
	if p == "" {
		return ""
	}
	return "/" + p
}

func parentOfPath(path string) string {
	p := strings.TrimSuffix(path, "/")
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return ""
	}
	return p[:i]
}

func (db *DB) upsertVaultNodes(mountID, parentPath string, nodes []domain.Node) error {
	parent := normalizeParentPath(parentPath)
	existing, err := db.listVaultNodeRows(mountID)
	if err != nil {
		return err
	}
	tx, err := db.SQL.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, row := range existing {
		if parentOfPath(row.node.Path) == parent {
			if _, err := tx.Exec(`DELETE FROM nodes WHERE mount_id = ? AND path = ?`,
				mountID, row.storedPath); err != nil {
				return fmt.Errorf("cache: clear vault nodes: %w", err)
			}
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, n := range nodes {
		sealed, err := db.sealPayload(mountID, nodePayload{
			Path: n.Path, Ref: n.Ref, Hash: n.Hash, HashKind: n.HashKind,
			Mime: n.Mime, StorageClass: n.StorageClass, CreatedAt: n.CreatedAt,
			ThumbURL: n.ThumbURL, StableID: n.StableID,
		})
		if err != nil {
			return fmt.Errorf("cache: seal node: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO nodes
			(mount_id, path, ref, is_dir, size, mod_time, hash, hash_kind, mime,
				storage_class, created_at, shared, thumb_url, stable_id, indexed_at)
			VALUES (?, ?, ?, ?, ?, ?, '', '', '', '', '', ?, '', '', ?)
			ON CONFLICT(mount_id, path) DO UPDATE SET
			ref=excluded.ref, is_dir=excluded.is_dir, size=excluded.size,
			mod_time=excluded.mod_time, shared=excluded.shared,
			indexed_at=excluded.indexed_at`,
			mountID, db.refToken(mountID, n.Path), sealed, boolToInt(n.IsDir), n.Size,
			n.ModTime.UTC().Format(time.RFC3339Nano), boolToInt(n.Shared), now); err != nil {
			return fmt.Errorf("cache: upsert vault node: %w", err)
		}
	}
	return tx.Commit()
}

func (db *DB) listCachedVault(mountID, parentPath string) ([]domain.Node, error) {
	parent := normalizeParentPath(parentPath)
	rows, err := db.listVaultNodeRows(mountID)
	if err != nil {
		return nil, err
	}
	var out []domain.Node
	for _, row := range rows {
		if parentOfPath(row.node.Path) == parent {
			out = append(out, row.node)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return out[i].Path < out[j].Path
	})
	return out, nil
}

func (db *DB) deleteIndexedVaultNode(mountID, refOrPath string) error {
	trimmed := strings.Trim(refOrPath, "/")
	if trimmed == "" {
		return nil
	}
	pathed := "/" + trimmed
	rows, err := db.listVaultNodeRows(mountID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		n := row.node
		if n.Path == pathed || strings.HasPrefix(n.Path, pathed+"/") ||
			n.Ref == trimmed || strings.HasPrefix(n.Ref, trimmed+"/") {
			if _, err := db.SQL.Exec(`DELETE FROM nodes WHERE mount_id = ? AND path = ?`,
				mountID, row.storedPath); err != nil {
				return fmt.Errorf("cache: delete vault node: %w", err)
			}
		}
	}
	return nil
}

func (db *DB) searchLocalVault(mountID, query string, limit int) ([]domain.Node, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := db.listVaultNodeRows(mountID)
	if err != nil {
		return nil, err
	}
	q := strings.ToLower(query)
	var out []domain.Node
	for _, row := range rows {
		if strings.Contains(strings.ToLower(row.node.Name), q) {
			out = append(out, row.node)
		}
	}
	SortSearchNodes(out, query)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
