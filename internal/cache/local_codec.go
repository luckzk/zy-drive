// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"encoding/json"
	"fmt"
	"strings"
)

// local_codec.go — transparent encryption of vault local records
// (v0.71.0). Rows belonging to a synthetic vault mount
// ("vault:<id>") must not store plaintext file names / paths in
// app.db: favorites, recents, browse_state, nodes and transfers
// seal those fields with the master.key SecretsStore (wired in
// by the app layer via SetLocalCodec) and key rows by a
// deterministic lookup token instead of the plaintext ref.
// Non-vault mounts are stored exactly as before. When no codec
// is attached (tests, Agent before SetSecrets) values pass
// through unchanged — production desktop attaches it at startup
// and immediately migrates legacy plaintext vault rows
// (MigrateVaultLocalPlaintext).

// LocalCodec seals/opens local-record fields for vault mounts.
type LocalCodec interface {
	// IsVaultMount reports whether mountID is a vault mount.
	IsVaultMount(mountID string) bool
	// Seal encrypts one field value ("zyv1:..." form).
	Seal(plaintext string) (string, error)
	// Open decrypts a sealed value; legacy plaintext passes through.
	Open(stored string) (string, error)
	// Token derives the deterministic lookup key for a ref/path.
	Token(mountID, value string) string
}

// SetLocalCodec attaches the vault local-record codec.
func (db *DB) SetLocalCodec(c LocalCodec) { db.localCodec = c }

func (db *DB) vaultMount(mountID string) bool {
	return db.localCodec != nil && db.localCodec.IsVaultMount(mountID)
}

const (
	sealedPrefix = "zyv1:"
	tokenPrefix  = "zyv1h:"
)

func isSealed(s string) bool { return strings.HasPrefix(s, sealedPrefix) }
func isToken(s string) bool  { return strings.HasPrefix(s, tokenPrefix) }

// sealField seals value when mountID is a vault mount.
func (db *DB) sealField(mountID, value string) (string, error) {
	if !db.vaultMount(mountID) || value == "" || isSealed(value) {
		return value, nil
	}
	return db.localCodec.Seal(value)
}

// openField reverses sealField.
func (db *DB) openField(mountID, stored string) (string, error) {
	if !db.vaultMount(mountID) || !isSealed(stored) {
		return stored, nil
	}
	return db.localCodec.Open(stored)
}

// refToken maps a plaintext ref/path to its stored row key for
// vault mounts; already-tokenized values pass through (the
// favorites/recents pages hand back the token they were given
// for locked placeholder rows).
func (db *DB) refToken(mountID, ref string) string {
	if !db.vaultMount(mountID) || ref == "" || isToken(ref) {
		return ref
	}
	return db.localCodec.Token(mountID, ref)
}

// sealPayload JSON-encodes v and seals it (vault mounts only).
func (db *DB) sealPayload(mountID string, v any) (string, error) {
	if !db.vaultMount(mountID) {
		return "", nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return db.localCodec.Seal(string(data))
}

// openPayload reverses sealPayload into v. ok=false when stored
// is not a sealed payload (legacy plaintext row).
func (db *DB) openPayload(mountID, stored string, v any) (bool, error) {
	if !db.vaultMount(mountID) || !isSealed(stored) {
		return false, nil
	}
	plain, err := db.localCodec.Open(stored)
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal([]byte(plain), v); err != nil {
		return false, fmt.Errorf("cache: sealed payload corrupt: %w", err)
	}
	return true, nil
}
