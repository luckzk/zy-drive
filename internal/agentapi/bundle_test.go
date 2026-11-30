// SPDX-License-Identifier: MPL-2.0
package agentapi

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"golang.org/x/crypto/pbkdf2"
)

func TestBundleRoundTrip(t *testing.T) {
	b := &Bundle{
		AgentName: "测试服务器",
		Mounts: []BundleMount{{
			Mount:  domain.Mount{ID: "mnt-1", DisplayName: "R2 备份", Provider: domain.ProviderS3},
			Config: map[string]string{"bucket": "bkt"},
			Credentials: BundleCredentials{
				AccessKey: "ak-1", SecretKey: "sk-1",
			},
		}},
		Jobs: []domain.SyncJob{{
			ID: "job-1", Name: "照片同步", SrcMount: "mnt-1", DstMount: "mnt-2",
			Direction: domain.DirectionCopy, RunOn: domain.RunOnAgent, AgentID: "ag-1",
			Schedule: "daily 02:00", Enabled: true,
		}},
	}
	data, err := EncryptBundle(b, "correct-horse-battery")
	if err != nil {
		t.Fatalf("EncryptBundle: %v", err)
	}
	got, err := DecryptBundle(data, "correct-horse-battery")
	if err != nil {
		t.Fatalf("DecryptBundle: %v", err)
	}
	if got.AgentName != "测试服务器" || len(got.Mounts) != 1 || len(got.Jobs) != 1 {
		t.Fatalf("bundle = %+v, want 1 mount + 1 job", got)
	}
	if got.Mounts[0].Credentials.AccessKey != "ak-1" || got.Mounts[0].Credentials.SecretKey != "sk-1" {
		t.Fatalf("credentials = %+v, want ak-1/sk-1", got.Mounts[0].Credentials)
	}
	if got.Jobs[0].Schedule != "daily 02:00" || got.Jobs[0].ID != "job-1" {
		t.Fatalf("job = %+v, want job-1 daily 02:00", got.Jobs[0])
	}
	if got.ExportedAt.IsZero() || time.Since(got.ExportedAt) > time.Minute {
		t.Fatalf("ExportedAt = %v, want ~now", got.ExportedAt)
	}
	// Wrong passphrase: authentication fails, never partial plaintext.
	if _, err := DecryptBundle(data, "wrong-passphrase"); err == nil {
		t.Fatal("wrong passphrase must fail")
	} else if !strings.Contains(err.Error(), "口令") {
		t.Fatalf("wrong-passphrase error = %v, want it to say the passphrase is wrong", err)
	}
	// Tampered ciphertext fails too.
	tampered := append([]byte(nil), data...)
	tampered[len(tampered)-5] ^= 0xFF
	if _, err := DecryptBundle(tampered, "correct-horse-battery"); err == nil {
		t.Fatal("tampered bundle must fail")
	}
	// Not a bundle at all.
	if _, err := DecryptBundle([]byte("hello"), "correct-horse-battery"); err == nil {
		t.Fatal("garbage input must fail")
	}
}

func TestBundleShortPassphraseRefused(t *testing.T) {
	if _, err := EncryptBundle(&Bundle{}, "short"); err == nil {
		t.Fatal("a passphrase under 8 characters must be refused")
	}
	// Two encryptions of the same bundle differ (random salt/nonce).
	b := &Bundle{AgentName: "x"}
	a, err := EncryptBundle(b, "long-enough-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	c, err := EncryptBundle(b, "long-enough-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if string(a) == string(c) {
		t.Fatal("two encryptions must differ (random salt/nonce)")
	}
}

func TestBundleTaskScopeRoundTrip(t *testing.T) {
	b := &Bundle{
		AgentName: "测试服务器",
		Scope:     "task",
		TaskID:    "job-abc123",
		Mounts: []BundleMount{{
			Mount:       domain.Mount{ID: "mnt-1", DisplayName: "R2 备份", Provider: domain.ProviderS3},
			Config:      map[string]string{"bucket": "bkt"},
			Credentials: BundleCredentials{AccessKey: "ak-1", SecretKey: "sk-1"},
		}},
		Jobs: []domain.SyncJob{{
			ID: "job-abc123", Name: "照片同步", SrcMount: "mnt-1", DstMount: "mnt-1",
			Direction: domain.DirectionCopy, RunOn: domain.RunOnAgent, AgentID: "ag-1",
			Schedule: "daily 02:00", Enabled: true,
		}},
	}
	data, err := EncryptBundle(b, "correct-horse-battery")
	if err != nil {
		t.Fatalf("EncryptBundle: %v", err)
	}
	got, err := DecryptBundle(data, "correct-horse-battery")
	if err != nil {
		t.Fatalf("DecryptBundle: %v", err)
	}
	if got.Version != 2 || got.Scope != "task" || got.TaskID != "job-abc123" {
		t.Fatalf("bundle = version %d scope %q taskId %q, want 2/task/job-abc123", got.Version, got.Scope, got.TaskID)
	}
	if len(got.Jobs) != 1 || len(got.Mounts) != 1 {
		t.Fatalf("bundle = %d jobs %d mounts, want 1/1", len(got.Jobs), len(got.Mounts))
	}
}

func TestBundleTaskValidationRejects(t *testing.T) {
	base := func() *Bundle {
		return &Bundle{
			Scope:  "task",
			TaskID: "job-1",
			Mounts: []BundleMount{{Mount: domain.Mount{ID: "mnt-1", Provider: domain.ProviderS3}}},
			Jobs: []domain.SyncJob{{
				ID: "job-1", Name: "j", SrcMount: "mnt-1", DstMount: "mnt-1",
				Direction: domain.DirectionCopy,
			}},
		}
	}
	cases := map[string]func(b *Bundle){
		"two jobs": func(b *Bundle) {
			b.Jobs = append(b.Jobs, domain.SyncJob{ID: "job-2"})
		},
		"zero jobs":       func(b *Bundle) { b.Jobs = nil },
		"taskId mismatch": func(b *Bundle) { b.TaskID = "job-other" },
		"empty taskId":    func(b *Bundle) { b.TaskID = "" },
		"three mounts": func(b *Bundle) {
			b.Mounts = append(b.Mounts,
				BundleMount{Mount: domain.Mount{ID: "mnt-2"}},
				BundleMount{Mount: domain.Mount{ID: "mnt-3"}})
		},
		"missing referenced mount": func(b *Bundle) {
			b.Jobs[0].DstMount = "mnt-gone"
		},
		// B6a: an unknown scope must be rejected, not silently
		// treated as a whole-Agent bundle (which would skip
		// every task check below).
		"scope Task (capitalized)": func(b *Bundle) {
			b.Scope = "Task"
		},
		"scope foo": func(b *Bundle) {
			b.Scope = "foo"
		},
		// B6b: a mount the job does not use must be refused —
		// it would otherwise be installed wholesale, credentials
		// included.
		"spare mount": func(b *Bundle) {
			b.Mounts = append(b.Mounts, BundleMount{Mount: domain.Mount{ID: "mnt-spare", DisplayName: "别人的盘"}})
		},
		// B6d: a job that runs on the desktop can never run on
		// an Agent; importing it would fail every 02:00 forever.
		"RunOn local": func(b *Bundle) {
			b.Jobs[0].RunOn = domain.RunOnLocal
		},
	}
	for name, mutate := range cases {
		b := base()
		mutate(b)
		if err := ValidateTaskBundle(b); err == nil {
			t.Errorf("%s: ValidateTaskBundle must reject", name)
		}
	}
	// Whole-Agent bundles are not subject to the task rules.
	whole := base()
	whole.Scope = "agent"
	whole.TaskID = ""
	whole.Jobs = append(whole.Jobs, domain.SyncJob{ID: "job-2"})
	if err := ValidateTaskBundle(whole); err != nil {
		t.Errorf("whole-Agent bundle must validate: %v", err)
	}
}

// encryptBundleV1 builds a version-1 envelope by hand (the old
// format): no scope/taskId, envelope version 1. New code must
// still read it.
func encryptBundleV1(t *testing.T, b *Bundle, passphrase string) []byte {
	t.Helper()
	b.Version = 1
	plain, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		t.Fatal(err)
	}
	key := pbkdf2.Key([]byte(passphrase), salt, 100_000, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		t.Fatal(err)
	}
	ct := gcm.Seal(nil, nonce, plain, nil)
	env := bundleEnvelope{
		Version: 1,
		Salt:    base64.StdEncoding.EncodeToString(salt),
		Nonce:   base64.StdEncoding.EncodeToString(nonce),
		Data:    base64.StdEncoding.EncodeToString(ct),
	}
	data, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestBundleV1StillDecrypts(t *testing.T) {
	b := &Bundle{
		AgentName: "老桌面",
		Mounts:    []BundleMount{{Mount: domain.Mount{ID: "mnt-1", Provider: domain.ProviderS3}}},
		Jobs: []domain.SyncJob{{
			ID: "job-1", Name: "老任务", SrcMount: "mnt-1", DstMount: "mnt-1",
			Direction: domain.DirectionCopy,
		}},
	}
	data := encryptBundleV1(t, b, "correct-horse-battery")
	got, err := DecryptBundle(data, "correct-horse-battery")
	if err != nil {
		t.Fatalf("v1 bundle must still decrypt: %v", err)
	}
	if got.Scope != "" || got.TaskID != "" || len(got.Jobs) != 1 {
		t.Fatalf("v1 bundle = scope %q taskId %q jobs %d, want agent-shape", got.Scope, got.TaskID, len(got.Jobs))
	}
}

func TestValidJobID(t *testing.T) {
	for _, good := range []string{"job-0123456789abcdef", "job_1", "A-1_2"} {
		if !ValidJobID(good) {
			t.Errorf("ValidJobID(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"", ".", "..", "../x", "job/x", `job\x`, "job 1", "job.1"} {
		if ValidJobID(bad) {
			t.Errorf("ValidJobID(%q) = true, want false", bad)
		}
	}
}

func TestValidateTaskBundleFilename(t *testing.T) {
	b := &Bundle{Scope: "task", TaskID: "job-abc123"}
	// Matching name: no warning.
	if w := ValidateTaskBundleFilename(b, "/tmp/zy-drive-agent-bundle-task-job-abc123-20261130-120000.json"); w != "" {
		t.Fatalf("matching filename warned: %q", w)
	}
	// A different task ID in the name warns (design §1.4: warn,
	// do not refuse — renaming is a normal user action).
	if w := ValidateTaskBundleFilename(b, "zy-drive-agent-bundle-task-job-other-20261130-120000.json"); w == "" {
		t.Fatal("mismatched filename must warn")
	} else if !strings.Contains(w, "job-other") || !strings.Contains(w, "job-abc123") {
		t.Fatalf("warning = %q, want both IDs named", w)
	}
	// A name with no task ID at all (e.g. user renamed it
	// freely) does not warn.
	if w := ValidateTaskBundleFilename(b, "my-bundle.json"); w != "" {
		t.Fatalf("plain filename warned: %q", w)
	}
	// Whole-Agent bundles have no taskId to compare.
	whole := &Bundle{Scope: "agent", TaskID: ""}
	if w := ValidateTaskBundleFilename(whole, "zy-drive-agent-bundle-task-job-x-20261130-120000.json"); w != "" {
		t.Fatalf("whole-Agent bundle warned: %q", w)
	}
}
