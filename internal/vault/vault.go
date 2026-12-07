// SPDX-License-Identifier: MPL-2.0
// Package vault implements the end-to-end encrypted vault format
// (docs/e2e-vault-design.md): a random master key wrapped twice
// (passphrase via scrypt, recovery code via HKDF, both AES Key
// Wrap) in zy-vault.json, per-file keys wrapped under an
// HKDF-derived content key, AES-256-GCM chunked content, and
// AES-SIV deterministic filename encryption keyed by parent
// directory ID. The cloud only ever sees ciphertext; the master
// key lives in memory while the vault is unlocked and nowhere
// else.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/scrypt"
)

// On-cloud marker names inside a vault folder. Ciphertext names
// are Base32 (files carry a .zyv suffix), so neither marker can
// collide with an encrypted entry.
const (
	// ConfigName is the vault header file at the vault root.
	ConfigName = "zy-vault.json"
	// DirIDName is the per-directory ID file inside every
	// encrypted sub-directory (the root's ID lives in the config).
	DirIDName = "zy-dirid"
	// FileSuffix marks an encrypted file name; directories have
	// no suffix, which is also how List tells the two apart when
	// a driver does not report IsDir reliably.
	FileSuffix = ".zyv"
)

// MaxCipherNameLen bounds a ciphertext name (including the .zyv
// suffix). Longer plaintext names are rejected in v1 instead of
// being silently mangled; the long-name manifest is a later phase
// (design §3).
const MaxCipherNameLen = 180

const (
	masterKeyLen = 32
	dirIDLen     = 16
	saltLen      = 16
	// scrypt cost for the passphrase KEK (design §2).
	scryptN, scryptR, scryptP = 32768, 8, 1
)

// Errors the app layer shows verbatim; keep them plain Chinese.
var (
	// ErrWrongPassphrase: the passphrase did not unwrap the
	// master key.
	ErrWrongPassphrase = errors.New("口令不正确")
	// ErrWrongRecoveryCode: the recovery code is malformed or
	// did not unwrap the master key.
	ErrWrongRecoveryCode = errors.New("恢复码不正确")
	// ErrLocked: an operation was attempted without a master key.
	ErrLocked = errors.New("保险库已锁定，请先解锁")
	// ErrNameTooLong: the ciphertext form of a name exceeds
	// MaxCipherNameLen.
	ErrNameTooLong = errors.New("文件名太长，保险库暂不支持这么长的名字，请改短一点再试")
)

// WrapEntry is one wrapped copy of the master key.
type WrapEntry struct {
	Salt    string `json:"salt"`    // base64
	Wrapped string `json:"wrapped"` // base64, AES Key Wrap output
}

// Config is zy-vault.json: format version, the root directory ID,
// and the master key wrapped under the passphrase and under the
// recovery code. It contains no plaintext key material and is
// safe to store on the cloud next to the ciphertext.
type Config struct {
	Version    int       `json:"version"`
	RootDirID  string    `json:"rootDirId"` // base64
	Passphrase WrapEntry `json:"passphrase"`
	Recovery   WrapEntry `json:"recovery"`
}

// NewVault creates a fresh vault: random master key and root
// directory ID, the master key wrapped under passphrase and under
// a freshly generated recovery code. The caller stores the
// returned config as zy-vault.json, shows the recovery code once,
// and keeps the master key in memory only.
func NewVault(passphrase string) (cfg *Config, masterKey []byte, recoveryCode string, err error) {
	masterKey = make([]byte, masterKeyLen)
	if _, err := rand.Read(masterKey); err != nil {
		return nil, nil, "", err
	}
	rootDirID := make([]byte, dirIDLen)
	if _, err := rand.Read(rootDirID); err != nil {
		return nil, nil, "", err
	}
	cfg = &Config{
		Version:   1,
		RootDirID: base64.StdEncoding.EncodeToString(rootDirID),
	}
	if err := cfg.setPassphrase(masterKey, passphrase); err != nil {
		return nil, nil, "", err
	}
	recoveryCode, err = cfg.setRecovery(masterKey)
	if err != nil {
		return nil, nil, "", err
	}
	return cfg, masterKey, recoveryCode, nil
}

// Marshal renders the config as the zy-vault.json bytes.
func (c *Config) Marshal() ([]byte, error) {
	return json.MarshalIndent(c, "", "  ")
}

// ParseConfig reads zy-vault.json bytes and validates the shape.
func ParseConfig(data []byte) (*Config, error) {
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("这个文件夹里的 %s 不是有效的保险库文件", ConfigName)
	}
	if cfg.Version != 1 {
		return nil, fmt.Errorf("保险库格式版本 %d 暂不支持", cfg.Version)
	}
	if _, err := cfg.RootDirIDBytes(); err != nil {
		return nil, err
	}
	for _, e := range []WrapEntry{cfg.Passphrase, cfg.Recovery} {
		salt, err := base64.StdEncoding.DecodeString(e.Salt)
		if err != nil || len(salt) != saltLen {
			return nil, fmt.Errorf("这个文件夹里的 %s 不是有效的保险库文件", ConfigName)
		}
		wrapped, err := base64.StdEncoding.DecodeString(e.Wrapped)
		if err != nil || len(wrapped) != masterKeyLen+8 {
			return nil, fmt.Errorf("这个文件夹里的 %s 不是有效的保险库文件", ConfigName)
		}
	}
	return &cfg, nil
}

// RootDirIDBytes decodes the root directory ID.
func (c *Config) RootDirIDBytes() ([]byte, error) {
	id, err := base64.StdEncoding.DecodeString(c.RootDirID)
	if err != nil || len(id) != dirIDLen {
		return nil, fmt.Errorf("这个文件夹里的 %s 不是有效的保险库文件", ConfigName)
	}
	return id, nil
}

func passphraseKEK(passphrase string, salt []byte) ([]byte, error) {
	return scrypt.Key([]byte(passphrase), salt, scryptN, scryptR, scryptP, 32)
}

func (c *Config) setPassphrase(masterKey []byte, passphrase string) error {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	kek, err := passphraseKEK(passphrase, salt)
	if err != nil {
		return err
	}
	wrapped, err := aesKeyWrap(kek, masterKey)
	if err != nil {
		return err
	}
	c.Passphrase = WrapEntry{
		Salt:    base64.StdEncoding.EncodeToString(salt),
		Wrapped: base64.StdEncoding.EncodeToString(wrapped),
	}
	return nil
}

// UnlockWithPassphrase unwraps the master key with the passphrase.
// A wrong passphrase returns ErrWrongPassphrase.
func (c *Config) UnlockWithPassphrase(passphrase string) ([]byte, error) {
	salt, _ := base64.StdEncoding.DecodeString(c.Passphrase.Salt)
	wrapped, _ := base64.StdEncoding.DecodeString(c.Passphrase.Wrapped)
	kek, err := passphraseKEK(passphrase, salt)
	if err != nil {
		return nil, err
	}
	master, err := aesKeyUnwrap(kek, wrapped)
	if err != nil {
		return nil, ErrWrongPassphrase
	}
	return master, nil
}

// ChangePassphrase re-wraps the master key under a new passphrase.
// The caller persists the updated config; file ciphertext is
// untouched.
func (c *Config) ChangePassphrase(masterKey []byte, newPassphrase string) error {
	if len(masterKey) != masterKeyLen {
		return ErrLocked
	}
	return c.setPassphrase(masterKey, newPassphrase)
}

// --- recovery code ---
//
// 128 bits of randomness plus a 4-byte SHA-256 checksum, Base32
// encoded: 20 bytes -> exactly 32 characters in 8 groups of 4,
// shown as ZYV1-XXXX-XXXX-... The checksum catches typos before
// the (deliberately indistinguishable) unwrap failure.

func formatRecoveryCode(secret []byte) string {
	sum := sha256.Sum256(secret)
	raw := append(append([]byte(nil), secret...), sum[:4]...)
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)
	var b strings.Builder
	b.WriteString("ZYV1")
	for i := 0; i < len(enc); i += 4 {
		b.WriteByte('-')
		b.WriteString(enc[i : i+4])
	}
	return b.String()
}

func parseRecoveryCode(code string) ([]byte, error) {
	s := strings.ToUpper(strings.TrimSpace(code))
	s = strings.TrimPrefix(s, "ZYV1")
	s = strings.NewReplacer("-", "", " ", "").Replace(s)
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
	if err != nil || len(raw) != 20 {
		return nil, ErrWrongRecoveryCode
	}
	secret, check := raw[:16], raw[16:]
	sum := sha256.Sum256(secret)
	for i := 0; i < 4; i++ {
		if check[i] != sum[i] {
			return nil, ErrWrongRecoveryCode
		}
	}
	return secret, nil
}

func recoveryKEK(secret, salt []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, secret, salt, "zy-vault recovery kek v1", 32)
}

func (c *Config) setRecovery(masterKey []byte) (string, error) {
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	kek, err := recoveryKEK(secret, salt)
	if err != nil {
		return "", err
	}
	wrapped, err := aesKeyWrap(kek, masterKey)
	if err != nil {
		return "", err
	}
	c.Recovery = WrapEntry{
		Salt:    base64.StdEncoding.EncodeToString(salt),
		Wrapped: base64.StdEncoding.EncodeToString(wrapped),
	}
	return formatRecoveryCode(secret), nil
}

// UnlockWithRecoveryCode unwraps the master key with the recovery
// code (dashes and case are forgiving). A wrong or malformed code
// returns ErrWrongRecoveryCode.
func (c *Config) UnlockWithRecoveryCode(code string) ([]byte, error) {
	secret, err := parseRecoveryCode(code)
	if err != nil {
		return nil, err
	}
	salt, _ := base64.StdEncoding.DecodeString(c.Recovery.Salt)
	wrapped, _ := base64.StdEncoding.DecodeString(c.Recovery.Wrapped)
	kek, err := recoveryKEK(secret, salt)
	if err != nil {
		return nil, err
	}
	master, err := aesKeyUnwrap(kek, wrapped)
	if err != nil {
		return nil, ErrWrongRecoveryCode
	}
	return master, nil
}

// RegenerateRecoveryCode replaces the recovery wrap with a fresh
// code and returns it. The old code stops working once the caller
// persists the updated config.
func (c *Config) RegenerateRecoveryCode(masterKey []byte) (string, error) {
	if len(masterKey) != masterKeyLen {
		return "", ErrLocked
	}
	return c.setRecovery(masterKey)
}

// --- subkeys ---

// ContentWrapKey derives the key that wraps per-file keys (and
// encrypts zy-dirid contents) from the master key.
func ContentWrapKey(masterKey []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, masterKey, nil, "zy-vault content wrap key v1", 32)
}

// FilenameKey derives the 64-byte AES-256-SIV filename key from
// the master key.
func FilenameKey(masterKey []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, masterKey, nil, "zy-vault filename key v1", 64)
}

// --- filename encryption ---

var nameEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// EncryptName maps one plaintext path segment to its ciphertext
// name under the parent directory ID. Files get the .zyv suffix,
// directories do not. A ciphertext name over MaxCipherNameLen is
// ErrNameTooLong, never a truncated name.
func EncryptName(filenameKey, parentDirID []byte, name string, isDir bool) (string, error) {
	if err := ValidateSegment(name); err != nil {
		return "", err
	}
	ct, err := sivEncrypt(filenameKey, [][]byte{parentDirID}, []byte(name))
	if err != nil {
		return "", err
	}
	enc := strings.ToLower(nameEncoding.EncodeToString(ct))
	if !isDir {
		enc += FileSuffix
	}
	if len(enc) > MaxCipherNameLen {
		return "", ErrNameTooLong
	}
	return enc, nil
}

// DecryptName reverses EncryptName. A name that does not decrypt
// under this parent directory (foreign file, tampered name, file
// moved in from another directory) returns an error.
func DecryptName(filenameKey, parentDirID []byte, cipherName string, isDir bool) (string, error) {
	enc := cipherName
	if !isDir {
		if !strings.HasSuffix(enc, FileSuffix) {
			return "", fmt.Errorf("vault: %q is not an encrypted file name", cipherName)
		}
		enc = strings.TrimSuffix(enc, FileSuffix)
	}
	ct, err := nameEncoding.DecodeString(strings.ToUpper(enc))
	if err != nil {
		return "", fmt.Errorf("vault: %q is not an encrypted name", cipherName)
	}
	pt, err := sivDecrypt(filenameKey, [][]byte{parentDirID}, ct)
	if err != nil {
		return "", err
	}
	name := string(pt)
	if err := ValidateSegment(name); err != nil {
		return "", err
	}
	return name, nil
}

// ValidateSegment checks one plaintext path segment.
func ValidateSegment(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || !utf8.ValidString(name) {
		return fmt.Errorf("名字 %q 不合法", name)
	}
	return nil
}

// --- directory IDs ---

// NewDirID mints a random directory ID.
func NewDirID() ([]byte, error) {
	id := make([]byte, dirIDLen)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	return id, nil
}

// EncryptDirID renders a zy-dirid file body: base64 of
// nonce || AES-256-GCM(contentWrapKey, dirID).
func EncryptDirID(contentWrapKey, dirID []byte) (string, error) {
	block, err := aes.NewCipher(contentWrapKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, dirID, []byte(DirIDName))
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// DecryptDirID parses a zy-dirid file body.
func DecryptDirID(contentWrapKey []byte, body string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body))
	if err != nil {
		return nil, fmt.Errorf("vault: corrupt %s", DirIDName)
	}
	block, err := aes.NewCipher(contentWrapKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(raw) < gcm.NonceSize() {
		return nil, fmt.Errorf("vault: corrupt %s", DirIDName)
	}
	id, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], []byte(DirIDName))
	if err != nil || len(id) != dirIDLen {
		return nil, fmt.Errorf("vault: corrupt %s", DirIDName)
	}
	return id, nil
}
