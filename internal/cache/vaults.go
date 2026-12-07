// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"errors"
	"fmt"
)

// VaultRow is one registered end-to-end encrypted vault (v0.70.0):
// just where it lives — the mount and the folder path on it. No
// key material is ever stored here; the master key exists only
// wrapped in the vault's own zy-vault.json on the cloud and, while
// unlocked, in process memory. CreatedAt is Unix seconds.
type VaultRow struct {
	ID        string
	Name      string
	MountID   string
	Path      string // folder ref on the underlying mount
	CreatedAt int64
}

const vaultColumns = `id, name, mount_id, path, created_at`

func scanVaultRow(rows *sql.Rows) (*VaultRow, error) {
	var r VaultRow
	if err := rows.Scan(&r.ID, &r.Name, &r.MountID, &r.Path, &r.CreatedAt); err != nil {
		return nil, err
	}
	return &r, nil
}

// InsertVault registers a vault.
func (db *DB) InsertVault(r *VaultRow) error {
	_, err := db.SQL.Exec(`INSERT INTO vaults (`+vaultColumns+`)
		VALUES (?, ?, ?, ?, ?)`,
		r.ID, r.Name, r.MountID, r.Path, r.CreatedAt)
	if err != nil {
		return fmt.Errorf("cache: insert vault: %w", err)
	}
	return nil
}

// ListVaults returns every registered vault, oldest first.
func (db *DB) ListVaults() ([]*VaultRow, error) {
	rows, err := db.SQL.Query(`SELECT ` + vaultColumns + ` FROM vaults ORDER BY rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("cache: list vaults: %w", err)
	}
	defer rows.Close()
	var out []*VaultRow
	for rows.Next() {
		r, err := scanVaultRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetVault returns one vault by ID, or (nil, nil) when absent.
func (db *DB) GetVault(id string) (*VaultRow, error) {
	rows, err := db.SQL.Query(`SELECT `+vaultColumns+` FROM vaults WHERE id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("cache: get vault: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	return scanVaultRow(rows)
}

// DeleteVault removes the registration only; the vault folder on
// the cloud is untouched.
func (db *DB) DeleteVault(id string) error {
	res, err := db.SQL.Exec(`DELETE FROM vaults WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("cache: delete vault: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("cache: vault not found")
	}
	return nil
}
