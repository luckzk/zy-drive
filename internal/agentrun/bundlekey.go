// SPDX-License-Identifier: MPL-2.0
package agentrun

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// bundlekey.go — the local archive key for one-click pushes
// (v0.34.0). A bundle pushed over POST /api/bundles arrives as
// plaintext JSON (the SSH tunnel + Bearer token are its
// transport protection), but it must not rest on the Agent's
// disk that way: ImportBundlePlain seals it under a local
// archive key before archiveBundle writes it, so a copy of
// <config-dir>/bundles/ alone — a backup, a leaked /var/lib —
// yields no credentials.
//
// Key file (defined here, created by the install script):
//   - default path /etc/zy-drive-agent.key, overridable with
//     ZY_DRIVE_AGENT_BUNDLE_KEY_FILE (dev / custom installs /
//     tests);
//   - content: one line, base64 of 32 random bytes; leading and
//     trailing blank lines are tolerated on read;
//   - 0600, owned by the Agent user.
//
// The key is deliberately NOT the master.key in internal/auth:
// master.key lives inside the config dir (/var/lib), and the
// threat this defends against explicitly includes "/var/lib
// leaks on its own" — a key next to the ciphertext it protects
// would not help. It is also not the bundle passphrase: the
// desktop never sees it and the push needs no passphrase.
//
// Key loss = every archived push bundle becomes undecryptable
// (there is no recovery mechanism, by design — nothing else
// holds a copy). Key rotation is not implemented yet: rotating
// the file orphans the archives sealed under the old key.
// ReconcileBundles reports undecryptable archives at startup
// (warnings only) so a lost or wrong key is noticed, not silent.
//
// Boundary (do not overstate it): this protects backups and a
// /var/lib-only leak. A whole-machine root compromise defeats
// it — the key file is on the same machine as the archives.

// defaultBundleKeyFile is where the install script puts the
// local archive key.
const defaultBundleKeyFile = "/etc/zy-drive-agent.key"

// bundleKeyEnvVar overrides the key file path (dev / custom
// installs / tests).
const bundleKeyEnvVar = "ZY_DRIVE_AGENT_BUNDLE_KEY_FILE"

// archiveEnvelopeFormat marks a locally sealed archive, so it
// can be told apart from a CLI passphrase envelope
// (bundleEnvelope: version/salt/nonce/data, no format field)
// and from a pre-encryption plaintext bundle (a Bundle JSON:
// version/exportedAt/jobs, no format/salt).
const archiveEnvelopeFormat = "zydrive-bundle-archive/v1"

// archiveEnvelope is the on-disk format of a pushed bundle's
// archive: AES-256-GCM over the received bundle JSON, the 32-byte
// key file used directly as the AES key (no PBKDF2 — the key
// file already is a random key, not a passphrase), fresh random
// 12-byte nonce per archive.
type archiveEnvelope struct {
	Format string `json:"format"`
	Nonce  string `json:"nonce"` // base64, 12 bytes
	Data   string `json:"data"`  // base64, AES-256-GCM ciphertext
}

// bundleArchiveKeyPath is the key file in force: the env override
// wins, otherwise the default.
func bundleArchiveKeyPath() string {
	if p := strings.TrimSpace(os.Getenv(bundleKeyEnvVar)); p != "" {
		return p
	}
	return defaultBundleKeyFile
}

// loadBundleArchiveKey reads the local archive key: 32 bytes,
// base64, one line (blank lines around it tolerated). Any
// failure — missing file, unreadable, bad base64, wrong length —
// is an error in plain words: a push must fail outright rather
// than fall back to a plaintext archive.
func loadBundleArchiveKey() ([]byte, error) {
	path := bundleArchiveKeyPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("agentrun: Agent 本地归档密钥缺失或损坏，推送的配置包无法加密归档（密钥文件 %s 读不出：%v）", path, err)
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("agentrun: Agent 本地归档密钥缺失或损坏，推送的配置包无法加密归档（密钥文件 %s 格式不对：应为 32 字节随机密钥的 base64，单行）", path)
	}
	return key, nil
}

// encryptBundleArchive seals received bundle bytes under the
// local archive key.
func encryptBundleArchive(plain, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	env := archiveEnvelope{
		Format: archiveEnvelopeFormat,
		Nonce:  base64.StdEncoding.EncodeToString(nonce),
		Data:   base64.StdEncoding.EncodeToString(gcm.Seal(nil, nonce, plain, nil)),
	}
	return json.Marshal(env)
}

// decryptBundleArchive reverses encryptBundleArchive. A wrong
// key (or a tampered file) fails authentication — never partial
// plaintext.
func decryptBundleArchive(data, key []byte) ([]byte, error) {
	var env archiveEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("agentrun: 归档包解析失败：%v", err)
	}
	if env.Format != archiveEnvelopeFormat {
		return nil, errors.New("agentrun: 这不是一个本地加密归档包")
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil {
		return nil, fmt.Errorf("agentrun: 归档包已损坏（nonce）")
	}
	ct, err := base64.StdEncoding.DecodeString(env.Data)
	if err != nil {
		return nil, fmt.Errorf("agentrun: 归档包已损坏（data）")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, errors.New("agentrun: 归档密钥不对，或归档包被改过（解密失败）")
	}
	return plain, nil
}

// archiveKind is what one archived file looks like from its
// first bytes — ReconcileBundles decides by kind what (if
// anything) to verify beyond the SHA 对照.
type archiveKind int

const (
	archiveUnparseable archiveKind = iota // not JSON at all
	archivePlaintext                      // a Bundle JSON, no envelope (pre-encryption leftover)
	archiveCLI                            // CLI passphrase envelope (salt present)
	archiveLocal                          // locally sealed envelope (format marker)
)

// classifyArchive sniffs an archived file's envelope kind
// without decrypting anything.
func classifyArchive(data []byte) archiveKind {
	var probe struct {
		Format string `json:"format"`
		Salt   string `json:"salt"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return archiveUnparseable
	}
	switch {
	case probe.Format == archiveEnvelopeFormat:
		return archiveLocal
	case probe.Salt != "":
		return archiveCLI
	default:
		return archivePlaintext
	}
}
