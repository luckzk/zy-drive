// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	pgperrors "github.com/ProtonMail/go-crypto/openpgp/errors"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// GPG 内置私钥解密 (v0.69.0): the user imports OpenPGP private
// keys into ZyDrive; they are stored encrypted with the
// master.key SecretsStore (gpg_keys.key_ciphertext), never in
// plaintext, and their passphrases are never stored at all —
// an unlocked key lives only in process memory for the
// remember-me window the user picked. DecryptDownload streams
// ciphertext through OpenPGP decryption into the .part file,
// so the plaintext is what lands on disk; the key choice is
// automatic from the message's recipient key IDs whenever
// exactly the imported keys allow it, because a human should
// not have to remember which key encrypted which file.

// GPGKeyInfo is one imported key as the settings UI shows it.
// ID is the primary-key fingerprint (hex, uppercase) — stable
// across renames and the value every other GPG call takes.
type GPGKeyInfo struct {
	ID            string   `json:"id"`
	Label         string   `json:"label"`
	Fingerprint   string   `json:"fingerprint"`
	UserID        string   `json:"userId"`
	SubkeyIDs     []string `json:"subkeyIds"`
	CreatedAt     int64    `json:"createdAt"`
	ExpiresAt     int64    `json:"expiresAt"`
	HasPassphrase bool     `json:"hasPassphrase"`
	Unlocked      bool     `json:"unlocked"`
	IsDefault     bool     `json:"isDefault"`
	Expired       bool     `json:"expired"`
	Revoked       bool     `json:"revoked"`
	LastUsedAt    int64    `json:"lastUsedAt"`
}

// GPGImportResult reports an import: the keys that landed plus
// a human reason for every key that was skipped (public-only,
// already imported, ...). One file may carry several keys.
type GPGImportResult struct {
	Imported []GPGKeyInfo `json:"imported"`
	Skipped  []string     `json:"skipped"`
}

// GPGInspectResult is what a file's OpenPGP header says before
// any decryption: who it was encrypted to, which imported keys
// match, and whether it is passphrase-encrypted instead.
type GPGInspectResult struct {
	RecipientKeyIDs []string `json:"recipientKeyIds"`
	MatchedKeyIDs   []string `json:"matchedKeyIds"`
	Symmetric       bool     `json:"symmetric"`
	Anonymous       bool     `json:"anonymous"`
}

// GPGDecryptItem is one file in a DecryptDownload batch. KeyID
// empty means "choose for me" (recipient match, then default,
// then most recently used). Passphrase unlocks the chosen key
// (or decrypts a symmetric file); RememberMinutes follows
// UnlockGPGKey: 0 = this batch only, 15/60 = minutes,
// -1 = until exit.
type GPGDecryptItem struct {
	Ref             string `json:"ref"`
	KeyID           string `json:"keyId"`
	Passphrase      string `json:"passphrase"`
	RememberMinutes int    `json:"rememberMinutes"`
}

// gpgSymmetricMarker is persisted in Transfer.GPGKeyID for a
// passphrase-encrypted file: it marks the transfer as a decrypt
// job even after the in-memory passphrase is dropped, so a
// retry fails with a human sentence instead of downloading
// ciphertext under a plaintext name.
const gpgSymmetricMarker = "symmetric"

// gpgUnlockedEntry is one passphrase-unlocked entity in memory.
type gpgUnlockedEntry struct {
	entity    *openpgp.Entity
	expiresAt time.Time // zero = until exit
}

// errGPGWrongPassphrase distinguishes a wrong passphrase from
// every other failure; the message is the human sentence.
var errGPGWrongPassphrase = errors.New("app: 密码不对，请重试")

// gpgStateLocked lazily creates the in-memory GPG maps. The
// caller must hold gpgMu.
func (a *App) gpgStateLocked() {
	if a.gpgUnlocked == nil {
		a.gpgUnlocked = map[string]*gpgUnlockedEntry{}
	}
	if a.gpgSymPass == nil {
		a.gpgSymPass = map[string]string{}
	}
}

// gpgCachedEntity returns the unlocked entity for id when the
// remember-me window is still open; an expired entry is
// dropped on sight so ListGPGKeys never reports a stale
// "unlocked".
func (a *App) gpgCachedEntity(id string) *openpgp.Entity {
	a.gpgMu.Lock()
	defer a.gpgMu.Unlock()
	a.gpgStateLocked()
	e, ok := a.gpgUnlocked[id]
	if !ok {
		return nil
	}
	if !e.expiresAt.IsZero() && time.Now().After(e.expiresAt) {
		delete(a.gpgUnlocked, id)
		return nil
	}
	return e.entity
}

// gpgCacheEntity remembers an unlocked entity per the
// remember-me choice: 0 = do not cache, positive = minutes,
// negative = until exit.
func (a *App) gpgCacheEntity(id string, entity *openpgp.Entity, rememberMinutes int) {
	if rememberMinutes == 0 {
		return
	}
	entry := &gpgUnlockedEntry{entity: entity}
	if rememberMinutes > 0 {
		entry.expiresAt = time.Now().Add(time.Duration(rememberMinutes) * time.Minute)
	}
	a.gpgMu.Lock()
	defer a.gpgMu.Unlock()
	a.gpgStateLocked()
	a.gpgUnlocked[id] = entry
}

// gpgReady guards the storage prerequisites shared by every
// key operation.
func (a *App) gpgReady() error {
	if a.DB == nil {
		return fmt.Errorf("app: 本地数据库未就绪，暂时不能用 GPG 私钥")
	}
	if a.secrets == nil {
		return fmt.Errorf("app: 加密存储未就绪，暂时不能导入私钥")
	}
	return nil
}

func gpgKeyIDHex(id uint64) string { return fmt.Sprintf("%016X", id) }

// gpgEntityInfo extracts the display/storage facts from a
// parsed entity.
func gpgEntityInfo(e *openpgp.Entity) (fingerprint, userID, label string, subkeyIDs []string, createdAt, expiresAt int64, hasPassphrase, revoked bool) {
	fingerprint = strings.ToUpper(hex.EncodeToString(e.PrimaryKey.Fingerprint))
	createdAt = e.PrimaryKey.CreationTime.Unix()
	if sig, _ := e.PrimarySelfSignature(); sig != nil && sig.KeyLifetimeSecs != nil && *sig.KeyLifetimeSecs > 0 {
		expiresAt = createdAt + int64(*sig.KeyLifetimeSecs)
	}
	if ident := e.PrimaryIdentity(); ident != nil {
		userID = ident.Name
		revoked = ident.Revoked(time.Now())
	}
	revoked = revoked || e.Revoked(time.Now())
	label = gpgLabelFromUserID(userID)
	if label == "" {
		tail := fingerprint
		if len(tail) > 8 {
			tail = tail[len(tail)-8:]
		}
		label = "钥匙 …" + tail
	}
	subkeyIDs = []string{}
	for _, sub := range e.Subkeys {
		subkeyIDs = append(subkeyIDs, gpgKeyIDHex(sub.PublicKey.KeyId))
	}
	if e.PrivateKey != nil && e.PrivateKey.Encrypted {
		hasPassphrase = true
	}
	for _, sub := range e.Subkeys {
		if sub.PrivateKey != nil && sub.PrivateKey.Encrypted {
			hasPassphrase = true
		}
	}
	return
}

// gpgLabelFromUserID takes the human name out of a UserID
// ("张三 (work) <a@b.c>" -> "张三"); "" when there is none.
func gpgLabelFromUserID(userID string) string {
	name := userID
	if i := strings.Index(name, " <"); i >= 0 {
		name = name[:i]
	}
	if i := strings.Index(name, " ("); i >= 0 {
		name = name[:i]
	}
	return strings.TrimSpace(name)
}

// gpgEntityHasPrivate reports whether the entity carries any
// usable private material (an offline primary with a live
// encryption subkey still counts).
func gpgEntityHasPrivate(e *openpgp.Entity) bool {
	if e.PrivateKey != nil && !e.PrivateKey.Dummy() {
		return true
	}
	for _, sub := range e.Subkeys {
		if sub.PrivateKey != nil && !sub.PrivateKey.Dummy() {
			return true
		}
	}
	return false
}

// parseGPGKeyMaterial parses every key in an import payload:
// armored (one or several concatenated blocks) or binary.
// Public-only entities are returned too — the caller reports
// them as skips instead of failing the whole import.
func parseGPGKeyMaterial(data []byte) ([]*openpgp.Entity, error) {
	if bytes.Contains(data, []byte("-----BEGIN PGP")) {
		// armor.Decode consumes an arbitrary amount past its
		// block, so concatenated blocks must be sliced apart
		// first and decoded one by one.
		var entities []*openpgp.Entity
		for _, chunk := range splitArmorBlocks(data) {
			block, err := armor.Decode(bytes.NewReader(chunk))
			if err != nil {
				return nil, err
			}
			if block.Type != openpgp.PublicKeyType && block.Type != openpgp.PrivateKeyType {
				continue
			}
			list, err := openpgp.ReadKeyRing(block.Body)
			if err != nil {
				return nil, err
			}
			entities = append(entities, list...)
		}
		if len(entities) == 0 {
			return nil, errors.New("no key block found")
		}
		return entities, nil
	}
	list, err := openpgp.ReadKeyRing(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return list, nil
}

// splitArmorBlocks slices a payload at each armor BEGIN line.
func splitArmorBlocks(data []byte) [][]byte {
	marker := []byte("-----BEGIN PGP ")
	var starts []int
	for i := 0; ; {
		j := bytes.Index(data[i:], marker)
		if j < 0 {
			break
		}
		starts = append(starts, i+j)
		i += j + len(marker)
	}
	var chunks [][]byte
	for i, start := range starts {
		end := len(data)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		chunks = append(chunks, data[start:end])
	}
	return chunks
}

// ImportGPGKeyFile imports every private key in a file.
func (a *App) ImportGPGKeyFile(path string) (*GPGImportResult, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Printf("gpg: import read %s: %v", path, err)
		return nil, fmt.Errorf("app: 读不到这个文件，请确认路径没错")
	}
	return a.importGPGKeyMaterial(data)
}

// ImportGPGKeyText imports every private key in pasted text.
func (a *App) ImportGPGKeyText(text string) (*GPGImportResult, error) {
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("app: 请先粘贴私钥内容")
	}
	return a.importGPGKeyMaterial([]byte(text))
}

func (a *App) importGPGKeyMaterial(data []byte) (*GPGImportResult, error) {
	if err := a.gpgReady(); err != nil {
		return nil, err
	}
	entities, err := parseGPGKeyMaterial(data)
	if err != nil {
		// Raw parse error to the log only — it can quote bytes
		// of the pasted material.
		log.Printf("gpg: import parse: %v", err)
		return nil, fmt.Errorf("app: 没认出 GPG 私钥，请确认导入的是私钥文件（不是公钥或加密文件）")
	}
	existing, err := a.DB.ListGPGKeys()
	if err != nil {
		log.Printf("gpg: import list: %v", err)
		return nil, fmt.Errorf("app: 读取已导入私钥失败，请重试")
	}
	known := map[string]bool{}
	hasDefault := false
	for _, row := range existing {
		known[row.Fingerprint] = true
		hasDefault = hasDefault || row.IsDefault
	}
	res := &GPGImportResult{Imported: []GPGKeyInfo{}, Skipped: []string{}}
	for _, e := range entities {
		fingerprint, userID, label, subkeyIDs, createdAt, expiresAt, hasPass, revoked := gpgEntityInfo(e)
		if !gpgEntityHasPrivate(e) {
			res.Skipped = append(res.Skipped, fmt.Sprintf("「%s」只有公钥，没有私钥，已跳过", label))
			continue
		}
		if known[fingerprint] {
			res.Skipped = append(res.Skipped, fmt.Sprintf("「%s」已经导入过了，已跳过", label))
			continue
		}
		var buf bytes.Buffer
		if err := e.SerializePrivateWithoutSigning(&buf, nil); err != nil {
			log.Printf("gpg: import serialize %s: %v", fingerprint, err)
			res.Skipped = append(res.Skipped, fmt.Sprintf("「%s」这把钥匙暂不支持导入，已跳过", label))
			continue
		}
		ciphertext, err := a.secrets.Encrypt(buf.Bytes())
		if err != nil {
			log.Printf("gpg: import encrypt %s: %v", fingerprint, err)
			res.Skipped = append(res.Skipped, fmt.Sprintf("「%s」保存失败，已跳过", label))
			continue
		}
		row := &cache.GPGKeyRow{
			ID: fingerprint, Label: label, Fingerprint: fingerprint,
			UserID: userID, SubkeyIDs: subkeyIDs, CreatedAt: createdAt,
			ExpiresAt: expiresAt, HasPassphrase: hasPass,
			IsDefault: !hasDefault, Revoked: revoked, KeyCiphertext: ciphertext,
		}
		if err := a.DB.InsertGPGKey(row); err != nil {
			log.Printf("gpg: import insert %s: %v", fingerprint, err)
			res.Skipped = append(res.Skipped, fmt.Sprintf("「%s」保存失败，已跳过", label))
			continue
		}
		known[fingerprint] = true
		hasDefault = true
		res.Imported = append(res.Imported, a.gpgRowInfo(row))
	}
	return res, nil
}

// gpgRowInfo renders one stored row for the UI. A key without
// a passphrase needs no unlocking, so it always reads unlocked.
func (a *App) gpgRowInfo(row *cache.GPGKeyRow) GPGKeyInfo {
	return GPGKeyInfo{
		ID: row.ID, Label: row.Label, Fingerprint: row.Fingerprint,
		UserID: row.UserID, SubkeyIDs: row.SubkeyIDs,
		CreatedAt: row.CreatedAt, ExpiresAt: row.ExpiresAt,
		HasPassphrase: row.HasPassphrase,
		Unlocked:      !row.HasPassphrase || a.gpgCachedEntity(row.ID) != nil,
		IsDefault:     row.IsDefault,
		Expired:       row.ExpiresAt > 0 && time.Now().Unix() > row.ExpiresAt,
		Revoked:       row.Revoked,
		LastUsedAt:    row.LastUsedAt,
	}
}

// ListGPGKeys returns every imported key for Settings.
func (a *App) ListGPGKeys() ([]GPGKeyInfo, error) {
	if a.DB == nil {
		return []GPGKeyInfo{}, nil
	}
	rows, err := a.DB.ListGPGKeys()
	if err != nil {
		log.Printf("gpg: list: %v", err)
		return nil, fmt.Errorf("app: 读取私钥列表失败，请重试")
	}
	out := make([]GPGKeyInfo, 0, len(rows))
	for _, row := range rows {
		out = append(out, a.gpgRowInfo(row))
	}
	return out, nil
}

// DeleteGPGKey removes a key and any unlocked copy. Deleting
// the default promotes the oldest remaining key so automatic
// key choice always has a tie-breaker.
func (a *App) DeleteGPGKey(id string) error {
	if err := a.gpgReady(); err != nil {
		return err
	}
	row, err := a.DB.GetGPGKey(id)
	if err != nil {
		log.Printf("gpg: delete get %s: %v", id, err)
		return fmt.Errorf("app: 删除私钥失败，请重试")
	}
	if row == nil {
		return fmt.Errorf("app: 找不到这把私钥（可能已删除）")
	}
	if err := a.DB.DeleteGPGKey(id); err != nil {
		log.Printf("gpg: delete %s: %v", id, err)
		return fmt.Errorf("app: 删除私钥失败，请重试")
	}
	a.LockGPGKey(id)
	if row.IsDefault {
		if rest, err := a.DB.ListGPGKeys(); err == nil && len(rest) > 0 {
			_ = a.DB.SetDefaultGPGKey(rest[0].ID)
		}
	}
	return nil
}

// RenameGPGKey sets a key's display label.
func (a *App) RenameGPGKey(id, label string) error {
	if err := a.gpgReady(); err != nil {
		return err
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return fmt.Errorf("app: 名字不能为空")
	}
	if err := a.DB.RenameGPGKey(id, label); err != nil {
		log.Printf("gpg: rename %s: %v", id, err)
		return fmt.Errorf("app: 找不到这把私钥（可能已删除）")
	}
	return nil
}

// SetDefaultGPGKey marks the key automatic choice prefers.
func (a *App) SetDefaultGPGKey(id string) error {
	if err := a.gpgReady(); err != nil {
		return err
	}
	if err := a.DB.SetDefaultGPGKey(id); err != nil {
		log.Printf("gpg: set default %s: %v", id, err)
		return fmt.Errorf("app: 找不到这把私钥（可能已删除）")
	}
	return nil
}

// gpgLoadEntity decrypts the stored key material back into an
// entity (still passphrase-locked if the key has one).
func (a *App) gpgLoadEntity(row *cache.GPGKeyRow) (*openpgp.Entity, error) {
	plain, err := a.secrets.Decrypt(row.KeyCiphertext)
	if err != nil {
		return nil, err
	}
	list, err := openpgp.ReadKeyRing(bytes.NewReader(plain))
	if err != nil || len(list) == 0 {
		if err == nil {
			err = errors.New("empty key material")
		}
		return nil, err
	}
	return list[0], nil
}

// gpgUnlockEntity verifies the passphrase against a fresh copy
// of the entity and returns the unlocked entity. A wrong
// passphrase is errGPGWrongPassphrase, distinguishable from
// storage/parse failures.
func (a *App) gpgUnlockEntity(row *cache.GPGKeyRow, passphrase string) (*openpgp.Entity, error) {
	entity, err := a.gpgLoadEntity(row)
	if err != nil {
		log.Printf("gpg: load key %s: %v", row.ID, err)
		return nil, fmt.Errorf("app: 私钥数据读不出来，可能已损坏")
	}
	if err := entity.DecryptPrivateKeys([]byte(passphrase)); err != nil {
		// go-crypto reports a wrong passphrase as a checksum /
		// AEAD authentication failure, not ErrKeyIncorrect.
		if errors.Is(err, pgperrors.ErrKeyIncorrect) ||
			strings.Contains(err.Error(), "checksum failure") ||
			strings.Contains(err.Error(), "message authentication failed") {
			return nil, errGPGWrongPassphrase
		}
		log.Printf("gpg: unlock key %s: %v", row.ID, err)
		return nil, fmt.Errorf("app: 这把私钥暂时解不开（算法可能不受支持）")
	}
	return entity, nil
}

// UnlockGPGKey checks the passphrase and, per rememberMinutes
// (0 = verify only, positive = minutes, -1 = until exit),
// caches the unlocked key in memory.
func (a *App) UnlockGPGKey(id, passphrase string, rememberMinutes int) error {
	if err := a.gpgReady(); err != nil {
		return err
	}
	row, err := a.DB.GetGPGKey(id)
	if err != nil {
		log.Printf("gpg: unlock get %s: %v", id, err)
		return fmt.Errorf("app: 读取私钥失败，请重试")
	}
	if row == nil {
		return fmt.Errorf("app: 找不到这把私钥（可能已删除）")
	}
	entity, err := a.gpgUnlockEntity(row, passphrase)
	if err != nil {
		return err
	}
	a.gpgCacheEntity(id, entity, rememberMinutes)
	return nil
}

// LockGPGKey drops the in-memory unlocked copy.
func (a *App) LockGPGKey(id string) error {
	a.gpgMu.Lock()
	defer a.gpgMu.Unlock()
	a.gpgStateLocked()
	delete(a.gpgUnlocked, id)
	return nil
}

// gpgUsableEntity returns a decrypt-ready entity for a key:
// the cached unlocked copy, a fresh passphrase unlock (cached
// per rememberMinutes), or a passphrase-free key loaded as-is.
// ok=false means the key is locked and no passphrase was given.
func (a *App) gpgUsableEntity(row *cache.GPGKeyRow, passphrase string, rememberMinutes int) (entity *openpgp.Entity, ok bool, err error) {
	if cached := a.gpgCachedEntity(row.ID); cached != nil {
		return cached, true, nil
	}
	if !row.HasPassphrase {
		entity, err := a.gpgLoadEntity(row)
		if err != nil {
			log.Printf("gpg: load key %s: %v", row.ID, err)
			return nil, false, fmt.Errorf("app: 私钥数据读不出来，可能已损坏")
		}
		return entity, true, nil
	}
	if passphrase == "" {
		return nil, false, nil
	}
	entity, err = a.gpgUnlockEntity(row, passphrase)
	if err != nil {
		return nil, false, err
	}
	a.gpgCacheEntity(row.ID, entity, rememberMinutes)
	return entity, true, nil
}

// inspectGPGHead parses the recipient/symmetric packets at the
// start of a message. head may be a truncated prefix (64 KiB)
// of a larger file, binary or armored.
func inspectGPGHead(head []byte) (recipients []uint64, symmetric bool, err error) {
	data := head
	if bytes.Contains(head, []byte("-----BEGIN PGP")) {
		data, err = dearmorHead(head)
		if err != nil {
			return nil, false, err
		}
	}
	packets := packet.NewReader(bytes.NewReader(data))
	for {
		p, perr := packets.Next()
		if perr != nil {
			// A truncated head still answers the question once
			// at least one key packet was seen.
			if len(recipients) > 0 || symmetric {
				return recipients, symmetric, nil
			}
			return nil, false, perr
		}
		switch p := p.(type) {
		case *packet.EncryptedKey:
			recipients = append(recipients, p.KeyId)
		case *packet.SymmetricKeyEncrypted:
			symmetric = true
		case *packet.SymmetricallyEncrypted, *packet.AEADEncrypted:
			return recipients, symmetric, nil
		case *packet.Compressed, *packet.LiteralData, *packet.OnePassSignature:
			return nil, false, errors.New("message is not encrypted")
		default:
			// Marker/trust packets before the key packets: skip.
			continue
		}
	}
}

// dearmorHead base64-decodes as much of an armored head as is
// present. armor.Decode cannot be used on a truncated prefix
// (it wants the END line and checksum), and the recipient
// packets sit in the first bytes, so a tolerant decode is
// enough for inspection. Full decryption uses armor.Decode on
// the complete stream.
func dearmorHead(head []byte) ([]byte, error) {
	lines := strings.Split(string(head), "\n")
	var b64 strings.Builder
	inBody := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !inBody {
			if strings.HasPrefix(line, "-----BEGIN PGP MESSAGE-----") {
				inBody = true
			}
			continue
		}
		if line == "" {
			continue // armor headers end at the blank line; header lines contain ":"
		}
		if strings.Contains(line, ":") && b64.Len() == 0 {
			continue
		}
		if strings.HasPrefix(line, "=") || strings.HasPrefix(line, "-----END") {
			break
		}
		b64.WriteString(line)
	}
	if b64.Len() == 0 {
		return nil, errors.New("no armored message body in head")
	}
	s := b64.String()
	if rem := len(s) % 4; rem != 0 {
		s = s[:len(s)-rem]
	}
	return base64.StdEncoding.DecodeString(s)
}

// gpgMatchRows returns the imported keys matching any
// recipient key ID (primary or subkey), in import order.
func gpgMatchRows(rows []*cache.GPGKeyRow, recipients []uint64) []*cache.GPGKeyRow {
	want := map[string]bool{}
	for _, id := range recipients {
		if id != 0 {
			want[gpgKeyIDHex(id)] = true
		}
	}
	var matched []*cache.GPGKeyRow
	for _, row := range rows {
		// The primary key ID is the fingerprint tail.
		primary := row.Fingerprint
		if len(primary) > 16 {
			primary = primary[len(primary)-16:]
		}
		if want[primary] {
			matched = append(matched, row)
			continue
		}
		for _, sub := range row.SubkeyIDs {
			if want[sub] {
				matched = append(matched, row)
				break
			}
		}
	}
	return matched
}

func gpgInspectFromHead(a *App, head []byte) (*GPGInspectResult, []*cache.GPGKeyRow, error) {
	recipients, symmetric, err := inspectGPGHead(head)
	if err != nil {
		return nil, nil, err
	}
	res := &GPGInspectResult{
		RecipientKeyIDs: []string{}, MatchedKeyIDs: []string{},
		Symmetric: symmetric,
	}
	for _, id := range recipients {
		res.RecipientKeyIDs = append(res.RecipientKeyIDs, gpgKeyIDHex(id))
		if id == 0 {
			res.Anonymous = true
		}
	}
	var matched []*cache.GPGKeyRow
	if a.DB != nil {
		rows, err := a.DB.ListGPGKeys()
		if err != nil {
			log.Printf("gpg: inspect list keys: %v", err)
			return nil, nil, err
		}
		matched = gpgMatchRows(rows, recipients)
		for _, row := range matched {
			res.MatchedKeyIDs = append(res.MatchedKeyIDs, row.ID)
		}
	}
	return res, matched, nil
}

// InspectGPG reads only the head of a remote file (ranged read
// when the driver offers it) and reports who it was encrypted
// to and which imported keys match.
// InspectGPG reads only the OpenPGP header. An empty mountID
// means ref is a local file path (the local decrypt flow gets
// the same auto-match as a cloud file).
func (a *App) InspectGPG(mountID, ref string) (*GPGInspectResult, error) {
	var head []byte
	var err error
	if mountID == "" {
		head, err = readLocalHead(ref)
		if err != nil {
			log.Printf("gpg: inspect local ref=%s: %v", ref, err)
			return nil, fmt.Errorf("app: 读不到这个本地文件，请确认它还在")
		}
	} else {
		head, err = a.gpgReadHead(context.Background(), mountID, ref)
		if err != nil {
			log.Printf("gpg: inspect mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
			return nil, fmt.Errorf("app: %s", humanCloudError("读取文件头", providerKindOf(a, mountID), err))
		}
	}
	res, _, err := gpgInspectFromHead(a, head)
	if err != nil {
		log.Printf("gpg: inspect parse mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return nil, fmt.Errorf("app: 这个文件不是 GPG 加密文件，或文件头已损坏")
	}
	return res, nil
}

func (a *App) gpgReadHead(ctx context.Context, mountID, ref string) ([]byte, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return nil, err
	}
	const headSize = 64 * 1024
	if rr, ok := p.(storage.RangedReader); ok {
		if rc, err := rr.OpenReadRange(ctx, ref, 0, headSize); err == nil {
			defer rc.Close()
			return io.ReadAll(io.LimitReader(rc, headSize))
		}
		// Fall through to a plain read: some drivers reject a
		// range past EOF instead of returning the short tail.
	}
	rc, err := p.OpenRead(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, headSize))
}

// gpgChooseRow picks among matched keys the way a human
// would: the only match, else the default when it matches,
// else the most recently used.
func gpgChooseRow(matched []*cache.GPGKeyRow) *cache.GPGKeyRow {
	if len(matched) == 0 {
		return nil
	}
	for _, row := range matched {
		if row.IsDefault {
			return row
		}
	}
	best := matched[0]
	for _, row := range matched[1:] {
		if row.LastUsedAt > best.LastUsedAt {
			best = row
		}
	}
	return best
}

// stripGPGExt removes one layer of .gpg/.pgp/.asc.
func stripGPGExt(name string) string {
	lower := strings.ToLower(name)
	for _, ext := range []string{".gpg", ".pgp", ".asc"} {
		if strings.HasSuffix(lower, ext) {
			plain := name[:len(name)-len(ext)]
			if plain == "" || plain == "." {
				return "decrypted"
			}
			return plain
		}
	}
	return name
}

// uniqueDestPath finds a non-colliding destination in dir,
// renaming "a.txt" -> "a (1).txt" -> "a (2).txt" instead of
// overwriting. used tracks names already claimed by this
// batch (queued transfers have not landed on disk yet).
func uniqueDestPath(dir, name string, used map[string]bool) string {
	candidate := filepath.Join(dir, name)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if strings.HasPrefix(name, ".") && stem == "" {
		stem, ext = name, ""
	}
	for i := 1; ; i++ {
		_, statErr := os.Stat(candidate)
		_, partErr := os.Stat(candidate + ".part")
		if os.IsNotExist(statErr) && os.IsNotExist(partErr) && !used[candidate] {
			used[candidate] = true
			return candidate
		}
		candidate = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
	}
}

// gpgHumanError carries a human sentence plus the raw cause
// for the log. The raw cause never reaches the UI.
type gpgHumanError struct {
	msg string
	raw error
}

func (e *gpgHumanError) Error() string { return e.msg }

// decryptGPGStream decrypts src into dst. Exactly one of
// entity (key decrypt) or symPass (symmetric) drives it; the
// returned error is a *gpgHumanError with a human message.
func decryptGPGStream(dst io.Writer, src io.Reader, entity *openpgp.Entity, symPass string) error {
	br, ok := src.(*bufio.Reader)
	if !ok {
		br = bufio.NewReaderSize(src, 32*1024)
	}
	var stream io.Reader = br
	if peek, _ := br.Peek(64); bytes.Contains(peek, []byte("-----BEGIN PGP")) {
		block, err := armor.Decode(br)
		if err != nil {
			return &gpgHumanError{msg: "文件损坏或不是 GPG 文件", raw: err}
		}
		if block.Type != openpgp.MessageType {
			return &gpgHumanError{msg: "文件损坏或不是 GPG 文件", raw: fmt.Errorf("armor block %q", block.Type)}
		}
		stream = block.Body
	}
	var keyring openpgp.EntityList
	if entity != nil {
		keyring = openpgp.EntityList{entity}
	}
	prompted := false
	prompt := func(keys []openpgp.Key, symmetric bool) ([]byte, error) {
		// One shot only: returning the same passphrase twice
		// would spin ReadMessage's retry loop forever.
		if prompted || symPass == "" {
			return nil, pgperrors.ErrKeyIncorrect
		}
		prompted = true
		return []byte(symPass), nil
	}
	md, err := openpgp.ReadMessage(stream, keyring, prompt, nil)
	if err != nil {
		return &gpgHumanError{msg: gpgDecryptErrorMessage(err, entity != nil, symPass != ""), raw: err}
	}
	if len(md.EncryptedToKeyIds) == 0 && !md.IsSymmetricallyEncrypted {
		return &gpgHumanError{msg: "这个文件没有加密，不需要解密", raw: errors.New("message not encrypted")}
	}
	if _, err := io.Copy(dst, md.UnverifiedBody); err != nil {
		return &gpgHumanError{msg: gpgDecryptErrorMessage(err, entity != nil, symPass != ""), raw: err}
	}
	return nil
}

func gpgDecryptErrorMessage(err error, withKey, withSymPass bool) string {
	if errors.Is(err, pgperrors.ErrKeyIncorrect) {
		switch {
		case withSymPass && !withKey:
			return "密码不对，请重试"
		case withKey:
			return "没有对应的私钥，或这把私钥解不开这个文件"
		default:
			return "没有对应的私钥，请先导入"
		}
	}
	return "文件损坏或不是 GPG 文件"
}

// DecryptDownload queues one decrypting download per item.
// Key choice, unlocking and naming follow the human flow in
// the file header; anything that cannot be queued lands in
// Skipped with the reason, never silently dropped.
func (a *App) DecryptDownload(mountID string, items []GPGDecryptItem, destDir string) (*BatchResult, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("app: 请先选要解密下载的文件")
	}
	if err := checkDownloadDir(destDir); err != nil {
		return nil, err
	}
	if err := a.gpgReady(); err != nil {
		return nil, err
	}
	ctx := context.Background()
	src, err := a.ProviderFor(mountID)
	if err != nil {
		return nil, err
	}
	res := &BatchResult{Transfers: []*domain.Transfer{}, Skipped: []UploadSkipped{}}
	used := map[string]bool{}
	for _, item := range items {
		skip := func(reason string) {
			res.Skipped = append(res.Skipped, UploadSkipped{Path: item.Ref, Reason: reason})
		}
		node, err := src.Stat(ctx, item.Ref)
		if err != nil {
			skip(skippedReason("gpg", "解密下载", providerKindOf(a, mountID), item.Ref, err))
			continue
		}
		if node.IsDir {
			skip("文件夹不能直接解密下载，请选里面的文件")
			continue
		}
		head, err := a.gpgReadHead(ctx, mountID, item.Ref)
		if err != nil {
			skip(skippedReason("gpg", "解密下载", providerKindOf(a, mountID), item.Ref, err))
			continue
		}
		inspect, matched, err := gpgInspectFromHead(a, head)
		if err != nil {
			log.Printf("gpg: decrypt-download inspect mount=%s ref=%s: %v", mountID, logRef(mountID, item.Ref), err)
			skip("文件损坏或不是 GPG 文件")
			continue
		}
		plainName := stripGPGExt(node.Name)
		dstPath := uniqueDestPath(destDir, plainName, used)
		t := &domain.Transfer{
			Kind:     domain.TransferDownload,
			SrcMount: mountID, SrcRef: item.Ref,
			DstMount: domain.LocalMountID, DstRef: dstPath,
			DisplayName: plainName,
			Size:        max(int64(0), node.Size),
		}
		// Symmetric file with a passphrase and no key match:
		// the passphrase rides in memory keyed by transfer ID.
		if item.KeyID == "" && inspect.Symmetric && len(matched) == 0 {
			if item.Passphrase == "" {
				skip("这个文件是密码加密的，请输入解密密码")
				continue
			}
			t.GPGKeyID = gpgSymmetricMarker
			if err := a.Queue.Enqueue(t); err != nil {
				skip(queueSkippedReason("gpg", item.Ref, err))
				continue
			}
			a.gpgMu.Lock()
			a.gpgStateLocked()
			a.gpgSymPass[t.ID] = item.Passphrase
			a.gpgMu.Unlock()
			res.Transfers = append(res.Transfers, t)
			continue
		}
		row, reason := a.gpgResolveKey(item, inspect, matched)
		if row == nil {
			skip(reason)
			continue
		}
		entity, usable, err := a.gpgUsableEntity(row, item.Passphrase, item.RememberMinutes)
		if err != nil {
			if errors.Is(err, errGPGWrongPassphrase) {
				skip(fmt.Sprintf("「%s」密码不对，请重试", row.Label))
			} else {
				skip(strings.TrimPrefix(err.Error(), "app: "))
			}
			continue
		}
		if !usable {
			skip(fmt.Sprintf("「%s」未解锁，请先解锁后重试", row.Label))
			continue
		}
		t.GPGKeyID = row.ID
		if err := a.Queue.Enqueue(t); err != nil {
			skip(queueSkippedReason("gpg", item.Ref, err))
			continue
		}
		if item.RememberMinutes == 0 && item.Passphrase != "" {
			// "Don't remember" still has to decrypt this batch:
			// park the unlocked entity against this transfer
			// only; the executor deletes it after running.
			a.gpgMu.Lock()
			a.gpgStateLocked()
			if a.gpgTransferEntities == nil {
				a.gpgTransferEntities = map[string]*openpgp.Entity{}
			}
			a.gpgTransferEntities[t.ID] = entity
			a.gpgMu.Unlock()
		}
		res.Transfers = append(res.Transfers, t)
	}
	return res, nil
}

// gpgResolveKey picks the key row for one item, or explains
// in human words why none can be picked.
func (a *App) gpgResolveKey(item GPGDecryptItem, inspect *GPGInspectResult, matched []*cache.GPGKeyRow) (*cache.GPGKeyRow, string) {
	if item.KeyID != "" {
		row, err := a.DB.GetGPGKey(item.KeyID)
		if err != nil {
			log.Printf("gpg: resolve get %s: %v", item.KeyID, err)
			return nil, "读取私钥失败，请重试"
		}
		if row == nil {
			return nil, "选的私钥不存在（可能已删除），请重新选择"
		}
		return row, ""
	}
	if row := gpgChooseRow(matched); row != nil {
		return row, ""
	}
	if inspect.Anonymous {
		rows, err := a.DB.ListGPGKeys()
		if err == nil {
			for _, row := range rows {
				if row.IsDefault {
					return row, ""
				}
			}
			if len(rows) == 1 {
				return rows[0], ""
			}
		}
		return nil, "这个文件隐藏了收件人，请手动选择私钥"
	}
	if inspect.Symmetric {
		return nil, "这个文件是密码加密的，请输入解密密码"
	}
	tail := ""
	if len(inspect.RecipientKeyIDs) > 0 {
		id := inspect.RecipientKeyIDs[0]
		if len(id) > 8 {
			id = id[len(id)-8:]
		}
		tail = "（收件人 …" + id + "）"
	}
	return nil, "没有对应的私钥" + tail + "，请先导入"
}

// DecryptLocalFile decrypts a local .gpg file into destDir
// (empty = the file's own folder) and returns the output
// path. Naming and collision handling match DecryptDownload.
func (a *App) DecryptLocalFile(path, destDir, keyID, passphrase string, rememberMinutes int) (string, error) {
	if err := a.gpgReady(); err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return "", fmt.Errorf("app: 找不到这个文件，请确认路径没错")
	}
	if destDir == "" {
		destDir = filepath.Dir(path)
	}
	if st, err := os.Stat(destDir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("app: 目标文件夹不存在")
	}
	head, err := readLocalHead(path)
	if err != nil {
		log.Printf("gpg: local decrypt read head %s: %v", path, err)
		return "", fmt.Errorf("app: 读不到这个文件")
	}
	inspect, matched, err := gpgInspectFromHead(a, head)
	if err != nil {
		log.Printf("gpg: local decrypt inspect %s: %v", path, err)
		return "", fmt.Errorf("app: 文件损坏或不是 GPG 文件")
	}
	var entity *openpgp.Entity
	var row *cache.GPGKeyRow
	symPass := ""
	if keyID == "" && inspect.Symmetric && len(matched) == 0 {
		if passphrase == "" {
			return "", fmt.Errorf("app: 这个文件是密码加密的，请输入解密密码")
		}
		symPass = passphrase
	} else {
		var reason string
		row, reason = a.gpgResolveKey(GPGDecryptItem{KeyID: keyID}, inspect, matched)
		if row == nil {
			return "", fmt.Errorf("app: %s", reason)
		}
		var usable bool
		entity, usable, err = a.gpgUsableEntity(row, passphrase, rememberMinutes)
		if err != nil {
			return "", err
		}
		if !usable {
			return "", fmt.Errorf("app: 「%s」未解锁，请先解锁后重试", row.Label)
		}
	}
	dstPath := uniqueDestPath(destDir, stripGPGExt(filepath.Base(path)), map[string]bool{})
	partPath := dstPath + ".part"
	in, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("app: 读不到这个文件")
	}
	defer in.Close()
	out, err := os.Create(partPath)
	if err != nil {
		log.Printf("gpg: local decrypt create %s: %v", partPath, err)
		return "", fmt.Errorf("app: 目标文件夹写不进去")
	}
	decErr := decryptGPGStream(out, in, entity, symPass)
	closeErr := out.Close()
	if decErr != nil {
		_ = os.Remove(partPath)
		if he, ok := decErr.(*gpgHumanError); ok {
			log.Printf("gpg: local decrypt %s: %v", path, he.raw)
			return "", fmt.Errorf("app: %s", he.msg)
		}
		return "", fmt.Errorf("app: 解密失败，请重试")
	}
	if closeErr != nil {
		_ = os.Remove(partPath)
		log.Printf("gpg: local decrypt close %s: %v", partPath, closeErr)
		return "", fmt.Errorf("app: 写入解密文件失败")
	}
	if err := os.Rename(partPath, dstPath); err != nil {
		_ = os.Remove(partPath)
		log.Printf("gpg: local decrypt rename %s: %v", dstPath, err)
		return "", fmt.Errorf("app: 写入解密文件失败")
	}
	if row != nil {
		_ = a.DB.TouchGPGKeyLastUsed(row.ID, time.Now())
	}
	return dstPath, nil
}

func readLocalHead(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 64*1024))
}

// gpgHasSymPass reports whether a symmetric passphrase is
// parked for this transfer (the executor's decrypt signal
// when GPGKeyID is empty).
func (a *App) gpgHasSymPass(transferID string) bool {
	a.gpgMu.Lock()
	defer a.gpgMu.Unlock()
	a.gpgStateLocked()
	_, ok := a.gpgSymPass[transferID]
	return ok
}

// gpgTransferDecryptSetup resolves what executeDownload needs
// for a decrypting transfer: the entity (per-transfer parked,
// cached unlocked, or passphrase-free) or the symmetric
// passphrase. It also returns the cleanup that drops the
// one-shot in-memory secrets after the run. A human error
// string is returned when the transfer cannot decrypt now
// (locked key after a restart, deleted key, lost passphrase).
func (a *App) gpgTransferDecryptSetup(t *domain.Transfer) (entity *openpgp.Entity, symPass string, cleanup func(), humanErr string) {
	cleanup = func() {}
	a.gpgMu.Lock()
	a.gpgStateLocked()
	if pass, ok := a.gpgSymPass[t.ID]; ok {
		symPass = pass
	}
	var parked *openpgp.Entity
	if a.gpgTransferEntities != nil {
		parked = a.gpgTransferEntities[t.ID]
	}
	a.gpgMu.Unlock()
	if symPass != "" || parked != nil {
		cleanup = func() {
			a.gpgMu.Lock()
			defer a.gpgMu.Unlock()
			a.gpgStateLocked()
			delete(a.gpgSymPass, t.ID)
			if a.gpgTransferEntities != nil {
				delete(a.gpgTransferEntities, t.ID)
			}
		}
	}
	if parked != nil {
		return parked, "", cleanup, ""
	}
	if t.GPGKeyID == gpgSymmetricMarker || t.GPGKeyID == "" {
		if symPass != "" {
			return nil, symPass, cleanup, ""
		}
		// A symmetric retry after the passphrase was dropped:
		// say so instead of downloading ciphertext as-is.
		return nil, "", cleanup, "这是密码加密的文件，请重新发起解密下载并输入密码"
	}
	if cached := a.gpgCachedEntity(t.GPGKeyID); cached != nil {
		return cached, "", cleanup, ""
	}
	if a.DB == nil || a.secrets == nil {
		return nil, "", cleanup, "私钥已锁定，请在设置里解锁后重试"
	}
	row, err := a.DB.GetGPGKey(t.GPGKeyID)
	if err != nil {
		log.Printf("gpg: executor get key %s: %v", t.GPGKeyID, err)
		return nil, "", cleanup, "读取私钥失败，请重试"
	}
	if row == nil {
		return nil, "", cleanup, "私钥已删除，请重新导入后重试"
	}
	if row.HasPassphrase {
		return nil, "", cleanup, "私钥已锁定，请在设置里解锁后重试"
	}
	entity, err = a.gpgLoadEntity(row)
	if err != nil {
		log.Printf("gpg: executor load key %s: %v", t.GPGKeyID, err)
		return nil, "", cleanup, "私钥数据读不出来，可能已损坏"
	}
	return entity, "", cleanup, ""
}
