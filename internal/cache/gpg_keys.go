// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// GPGKeyRow is one imported OpenPGP private key (v0.69.0).
// KeyCiphertext is the serialized private-key entity encrypted
// with the master.key SecretsStore — this layer never sees
// plaintext key material, and the key passphrase is stored
// nowhere. ID is the primary-key fingerprint (hex, uppercase).
// CreatedAt/ExpiresAt/LastUsedAt are Unix seconds, 0 = none.
type GPGKeyRow struct {
	ID            string
	Label         string
	Fingerprint   string
	UserID        string
	SubkeyIDs     []string
	CreatedAt     int64
	ExpiresAt     int64
	HasPassphrase bool
	IsDefault     bool
	Revoked       bool
	LastUsedAt    int64
	KeyCiphertext []byte
	ImportedAt    time.Time
}

const gpgKeyColumns = `id, label, fingerprint, user_id, subkey_ids,
	created_at, expires_at, has_passphrase, is_default, revoked,
	last_used_at, key_ciphertext, imported_at`

func scanGPGKeyRow(rows *sql.Rows) (*GPGKeyRow, error) {
	var r GPGKeyRow
	var subkeysJSON, importedAt string
	var hasPass, isDefault, revoked int
	if err := rows.Scan(&r.ID, &r.Label, &r.Fingerprint, &r.UserID, &subkeysJSON,
		&r.CreatedAt, &r.ExpiresAt, &hasPass, &isDefault, &revoked,
		&r.LastUsedAt, &r.KeyCiphertext, &importedAt); err != nil {
		return nil, err
	}
	r.HasPassphrase = hasPass != 0
	r.IsDefault = isDefault != 0
	r.Revoked = revoked != 0
	if subkeysJSON != "" {
		_ = json.Unmarshal([]byte(subkeysJSON), &r.SubkeyIDs)
	}
	if r.SubkeyIDs == nil {
		r.SubkeyIDs = []string{}
	}
	r.ImportedAt, _ = time.Parse(time.RFC3339, importedAt)
	return &r, nil
}

// InsertGPGKey stores one imported key. A duplicate fingerprint
// is an error (the app layer checks first and reports it as a
// human skip reason; this is the backstop).
func (db *DB) InsertGPGKey(r *GPGKeyRow) error {
	subkeys, err := json.Marshal(r.SubkeyIDs)
	if err != nil {
		return err
	}
	if r.ImportedAt.IsZero() {
		r.ImportedAt = time.Now().UTC()
	}
	_, err = db.SQL.Exec(`INSERT INTO gpg_keys (`+gpgKeyColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Label, r.Fingerprint, r.UserID, string(subkeys),
		r.CreatedAt, r.ExpiresAt, boolToInt(r.HasPassphrase),
		boolToInt(r.IsDefault), boolToInt(r.Revoked), r.LastUsedAt,
		r.KeyCiphertext, r.ImportedAt.UTC().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("cache: insert gpg key: %w", err)
	}
	return nil
}

// ListGPGKeys returns every imported key, oldest import first
// (the order the settings list shows; the default flag, not the
// position, marks the default key).
func (db *DB) ListGPGKeys() ([]*GPGKeyRow, error) {
	// rowid = insertion order (imported_at only has second
	// resolution, so keys from one multi-key file would tie).
	rows, err := db.SQL.Query(`SELECT ` + gpgKeyColumns + ` FROM gpg_keys ORDER BY rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("cache: list gpg keys: %w", err)
	}
	defer rows.Close()
	var out []*GPGKeyRow
	for rows.Next() {
		r, err := scanGPGKeyRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetGPGKey returns one key by ID, or (nil, nil) when absent.
func (db *DB) GetGPGKey(id string) (*GPGKeyRow, error) {
	rows, err := db.SQL.Query(`SELECT `+gpgKeyColumns+` FROM gpg_keys WHERE id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("cache: get gpg key: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	return scanGPGKeyRow(rows)
}

// DeleteGPGKey removes one key. Deleting the default key leaves
// no default until the user picks another (the app layer
// promotes the oldest remaining key so decrypt auto-choice
// always has a tie-breaker).
func (db *DB) DeleteGPGKey(id string) error {
	_, err := db.SQL.Exec(`DELETE FROM gpg_keys WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("cache: delete gpg key: %w", err)
	}
	return nil
}

// RenameGPGKey sets the display label.
func (db *DB) RenameGPGKey(id, label string) error {
	res, err := db.SQL.Exec(`UPDATE gpg_keys SET label = ? WHERE id = ?`, label, id)
	if err != nil {
		return fmt.Errorf("cache: rename gpg key: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("cache: gpg key not found")
	}
	return nil
}

// SetDefaultGPGKey marks id as the only default key.
func (db *DB) SetDefaultGPGKey(id string) error {
	tx, err := db.SQL.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`UPDATE gpg_keys SET is_default = 0`); err != nil {
		return fmt.Errorf("cache: clear default gpg key: %w", err)
	}
	res, err := tx.Exec(`UPDATE gpg_keys SET is_default = 1 WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("cache: set default gpg key: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("cache: gpg key not found")
	}
	return tx.Commit()
}

// TouchGPGKeyLastUsed records a successful decrypt use, the
// auto-choice tie-breaker when several imported keys match a
// file and none of them is the default.
func (db *DB) TouchGPGKeyLastUsed(id string, at time.Time) error {
	_, err := db.SQL.Exec(`UPDATE gpg_keys SET last_used_at = ? WHERE id = ?`, at.Unix(), id)
	if err != nil {
		return fmt.Errorf("cache: touch gpg key: %w", err)
	}
	return nil
}
