// SPDX-License-Identifier: MPL-2.0
package agentapi

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"golang.org/x/crypto/pbkdf2"
)

// Bundle is the encrypted config package the user carries from the
// desktop to their own server by hand (scp, USB stick, ...). It
// holds the mounts (metadata + non-secret config + credentials) and
// the sync jobs for one Agent.
//
// The commercial model (docs/monetization.md): Agent scheduled runs
// are a Pro feature sold as functionality, NOT a hosted service.
// There is no central server: the customer deploys zy-drive-agent
// to their own server, and the credentials move only by this bundle
// in the user's own hands — encrypted with a passphrase typed on
// both ends, never through any of our servers (there are none).
type Bundle struct {
	Version    int       `json:"version"` // 2 (v0.24.0; v1 bundles still read)
	ExportedAt time.Time `json:"exportedAt"`
	AgentName  string    `json:"agentName,omitempty"`
	// Scope is "agent" (whole-Agent export) or "task" (one-task
	// export, v0.24.0). Absent in v1 bundles: read as "agent".
	Scope string `json:"scope,omitempty"`
	// TaskID is the single job in a task-scoped bundle; it must
	// equal Jobs[0].ID. Empty for whole-Agent bundles.
	TaskID string           `json:"taskId,omitempty"`
	Mounts []BundleMount    `json:"mounts"`
	Jobs   []domain.SyncJob `json:"jobs"`
}

// BundleMount is one mount in the bundle: metadata + non-secret
// config (plaintext inside the encrypted bundle) + credentials
// (plaintext inside the encrypted bundle only — the bundle file
// itself is AES-256-GCM encrypted, and the Agent re-encrypts each
// credential with its own master key on import).
type BundleMount struct {
	Mount       domain.Mount      `json:"mount"`
	Config      map[string]string `json:"config"`
	Credentials BundleCredentials `json:"credentials"`
}

// BundleCredentials mirrors the app's encrypted credential blob
// (same JSON field names, so both sides agree without sharing an
// unexported type).
type BundleCredentials struct {
	AccessKey    string `json:"accessKey,omitempty"`
	SecretKey    string `json:"secretKey,omitempty"`
	AccessToken  string `json:"accessToken,omitempty"`
	RefreshToken string `json:"refreshToken,omitempty"`
	ClientSecret string `json:"clientSecret,omitempty"`
	// MEGA exported session (v0.9.1): the session ID + base64
	// master key, so an Agent import can log in with
	// LoginWithKeys. The password is never in a bundle.
	MegaSession   string `json:"megaSession,omitempty"`
	MegaMasterKey string `json:"megaMasterKey,omitempty"`
	// 189 session (Phase 1): the signing keys, device id and
	// user finger, so an Agent import can rebuild the signed
	// client. The password is never in a bundle.
	Cloud189SessionKey    string `json:"cloud189SessionKey,omitempty"`
	Cloud189SessionSecret string `json:"cloud189SessionSecret,omitempty"`
	// 189 family session (Phase 7): the family signing pair, so
	// an Agent import can serve a family mount too.
	Cloud189FamilySessionKey    string `json:"cloud189FamilySessionKey,omitempty"`
	Cloud189FamilySessionSecret string `json:"cloud189FamilySessionSecret,omitempty"`
	Cloud189DeviceID            string `json:"cloud189DeviceId,omitempty"`
	Cloud189UserFinger          string `json:"cloud189UserFinger,omitempty"`
}

// bundleEnvelope is the on-disk format: versioned, salted,
// passphrase-encrypted (PBKDF2-SHA256, 100k iterations, same
// parameters as the master-key store in internal/auth).
type bundleEnvelope struct {
	Version int    `json:"version"`
	Salt    string `json:"salt"`  // base64, 16 bytes
	Nonce   string `json:"nonce"` // base64, 12 bytes
	Data    string `json:"data"`  // base64, AES-256-GCM ciphertext
}

// bundleVersion is the format version new exports write (v0.24.0).
// bundleVersionMin is the oldest version DecryptBundle still reads:
// v1 bundles have no scope/taskId and are always whole-Agent.
const bundleVersion = 2
const bundleVersionMin = 1

// jobIDPattern is the allowlist for job IDs used as bundle file
// names (design §3.1): no ".", "..", "/", "\" or empty string, so
// a crafted bundle can never escape bundles/ via path traversal.
var jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// ValidJobID reports whether id is safe to use as a bundle file name.
func ValidJobID(id string) bool { return jobIDPattern.MatchString(id) }

// ValidateTaskBundle checks the v0.24.0 task-scope rules: exactly
// one job, taskId present and equal to that job's ID, at most two
// mounts, and every mount the job references present in the bundle.
// Whole-Agent bundles (scope "" or "agent") are not checked here —
// except the scope itself: an unknown scope value is rejected
// outright (v0.25.0, B6a — it used to silently fall through as a
// whole-Agent bundle and skip every task check).
func ValidateTaskBundle(b *Bundle) error {
	if b == nil {
		return errors.New("agentapi: 配置包为空")
	}
	scope := b.Scope
	if scope == "" {
		scope = "agent"
	}
	switch scope {
	case "agent", "task":
	default:
		return fmt.Errorf("agentapi: 配置包的范围 %q 不合法（只能是整包 agent 或单任务 task），导不了", b.Scope)
	}
	if scope != "task" {
		return nil
	}
	if len(b.Jobs) != 1 {
		return fmt.Errorf("agentapi: 任务包里必须恰好有 1 个任务，实际 %d 个", len(b.Jobs))
	}
	if b.TaskID == "" {
		return errors.New("agentapi: 任务包缺少任务标识（taskId）")
	}
	if b.TaskID != b.Jobs[0].ID {
		return errors.New("agentapi: 包内任务 ID 与包标识不一致")
	}
	job := b.Jobs[0]
	// (B6d) A job that runs on the desktop can never run on an
	// Agent: importing it would write a failure run record +
	// retry every 02:00, forever. Refuse it here, not at run time.
	if job.RunOn == domain.RunOnLocal {
		return fmt.Errorf("agentapi: 任务 %q 在本机上跑（runOn=local），导不到 Agent 上", job.Name)
	}
	if len(b.Mounts) > 2 {
		return fmt.Errorf("agentapi: 任务包最多含 2 个网盘，实际 %d 个", len(b.Mounts))
	}
	have := map[string]bool{}
	for _, m := range b.Mounts {
		have[m.Mount.ID] = true
	}
	for _, id := range []string{job.SrcMount, job.DstMount} {
		if id != "" && id != domain.LocalMountID && !have[id] {
			return fmt.Errorf("agentapi: 任务包缺少任务用到的网盘 %q", id)
		}
	}
	// (B6b) No spare mounts: every mount in the bundle must be
	// one the job actually uses. An unrelated mount (credentials
	// included) used to be installed wholesale into the Agent's
	// library, against the "不多不少" design.
	used := map[string]bool{}
	for _, id := range []string{job.SrcMount, job.DstMount} {
		if id != "" {
			used[id] = true
		}
	}
	for _, m := range b.Mounts {
		if !used[m.Mount.ID] {
			return fmt.Errorf("agentapi: 任务包里有多余的网盘 %q（%s），任务没用到它，导不了", m.Mount.DisplayName, m.Mount.ID)
		}
	}
	return nil
}

// ValidateTaskBundleFilename checks a task bundle's file name
// against the taskId inside the envelope (design §1.4, B6c): the
// desktop names the file
// zy-drive-agent-bundle-task-<taskID>-<timestamp>.json, so a file
// whose name carries a different task ID is almost certainly the
// wrong file. A renamed file is a normal user action, so this is
// a warning, not a rejection — the envelope's taskId is the
// authority, the file name is only the human-readable half of the
// double binding. It returns the warning text ("" when the name
// matches or carries no task ID at all).
func ValidateTaskBundleFilename(b *Bundle, filename string) string {
	if b == nil || b.Scope != "task" || b.TaskID == "" {
		return ""
	}
	base := filename
	if i := strings.LastIndex(filename, "/"); i >= 0 {
		base = filename[i+1:]
	}
	const prefix = "zy-drive-agent-bundle-task-"
	if !strings.HasPrefix(base, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(base, prefix)
	// The desktop names the file <taskID>-<YYYYMMDD-HHMMSS>.json;
	// the task ID itself contains dashes, so strip the timestamp
	// suffix from the end, not the first dash.
	rest = strings.TrimSuffix(rest, ".json")
	id := rest
	if i := strings.LastIndex(rest, "-"); i >= 0 {
		tail := rest[i+1:]
		if len(tail) == 6 {
			// HHMMSS — check the part before it is YYYYMMDD.
			head := rest[:i]
			if j := strings.LastIndex(head, "-"); j >= 0 && len(head[j+1:]) == 8 {
				id = head[:j]
			}
		}
	}
	if id == "" || id == b.TaskID {
		return ""
	}
	return fmt.Sprintf("agentapi: 文件名里的任务 ID 是 %q，但包里是 %q：可能拿错了包文件，以包内任务为准继续导入", id, b.TaskID)
}

// EncryptBundle serializes and encrypts a bundle under passphrase.
// A passphrase shorter than 8 characters is refused: the bundle
// carries live cloud credentials, and a weak passphrase defeats
// the encryption.
func EncryptBundle(b *Bundle, passphrase string) ([]byte, error) {
	if len([]rune(passphrase)) < 8 {
		return nil, errors.New("agentapi: 配置包口令至少 8 个字符")
	}
	b.Version = bundleVersion
	b.ExportedAt = time.Now().UTC()
	plain, err := json.Marshal(b)
	if err != nil {
		return nil, fmt.Errorf("agentapi: bundle: %w", err)
	}
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, err
	}
	key := pbkdf2.Key([]byte(passphrase), salt, 100_000, 32, sha256.New)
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
	ct := gcm.Seal(nil, nonce, plain, nil)
	env := bundleEnvelope{
		Version: bundleVersion,
		Salt:    base64.StdEncoding.EncodeToString(salt),
		Nonce:   base64.StdEncoding.EncodeToString(nonce),
		Data:    base64.StdEncoding.EncodeToString(ct),
	}
	return json.MarshalIndent(env, "", "  ")
}

// DecryptBundle reverses EncryptBundle. A wrong passphrase (or a
// tampered file) fails authentication and returns an error — never
// partial plaintext.
func DecryptBundle(data []byte, passphrase string) (*Bundle, error) {
	var env bundleEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("agentapi: 这不是一个 ZyDrive 配置包（解析失败：%v）", err)
	}
	if env.Version < bundleVersionMin || env.Version > bundleVersion {
		return nil, fmt.Errorf("agentapi: 配置包版本 %d 不支持（当前 %d–%d），请用新版桌面导出", env.Version, bundleVersionMin, bundleVersion)
	}
	salt, err := base64.StdEncoding.DecodeString(env.Salt)
	if err != nil || len(salt) < 16 {
		return nil, fmt.Errorf("agentapi: 配置包已损坏（salt）")
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil {
		return nil, fmt.Errorf("agentapi: 配置包已损坏（nonce）")
	}
	ct, err := base64.StdEncoding.DecodeString(env.Data)
	if err != nil {
		return nil, fmt.Errorf("agentapi: 配置包已损坏（data）")
	}
	key := pbkdf2.Key([]byte(passphrase), salt, 100_000, 32, sha256.New)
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
		return nil, fmt.Errorf("agentapi: 口令不对，或配置包被改过（解密失败）")
	}
	var b Bundle
	if err := json.Unmarshal(plain, &b); err != nil {
		return nil, fmt.Errorf("agentapi: 配置包内容解析失败：%w", err)
	}
	// v1 bundles carry no scope/taskId: they are whole-Agent
	// bundles by definition, and validate as such.
	if err := ValidateTaskBundle(&b); err != nil {
		return nil, err
	}
	return &b, nil
}
