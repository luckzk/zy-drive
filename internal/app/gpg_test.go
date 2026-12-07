// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"github.com/luckzk/zy-drive/internal/domain"
)

// genTestEntity makes one throwaway key; passphrase "" leaves
// the private key unprotected.
func genTestEntity(t *testing.T, name, passphrase string) *openpgp.Entity {
	t.Helper()
	e, err := openpgp.NewEntity(name, "", name+"@example.com", &packet.Config{RSABits: 2048})
	if err != nil {
		t.Fatalf("NewEntity(%s): %v", name, err)
	}
	if passphrase != "" {
		if err := e.EncryptPrivateKeys([]byte(passphrase), nil); err != nil {
			t.Fatalf("EncryptPrivateKeys(%s): %v", name, err)
		}
	}
	return e
}

func armorPrivate(t *testing.T, e *openpgp.Entity) string {
	t.Helper()
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PrivateKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.SerializePrivateWithoutSigning(w, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func armorPublic(t *testing.T, e *openpgp.Entity) string {
	t.Helper()
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Serialize(w); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func encryptTo(t *testing.T, e *openpgp.Entity, plaintext string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := openpgp.Encrypt(&buf, []*openpgp.Entity{e}, nil, &openpgp.FileHints{FileName: "secret.txt"}, nil)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if _, err := w.Write([]byte(plaintext)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// setupGPGApp imports Alice (passphrase) + Bob (no passphrase)
// from one multi-key payload that also carries Carol's
// public-only key.
func setupGPGApp(t *testing.T) (a *App, alice, bob *openpgp.Entity, aliceID, bobID string) {
	t.Helper()
	a = newTestApp(t)
	alice = genTestEntity(t, "Alice", "alice-pass")
	bob = genTestEntity(t, "Bob", "")
	carol := genTestEntity(t, "Carol", "")
	payload := armorPrivate(t, alice) + armorPrivate(t, bob) + armorPublic(t, carol)
	res, err := a.ImportGPGKeyText(payload)
	if err != nil {
		t.Fatalf("ImportGPGKeyText: %v", err)
	}
	if len(res.Imported) != 2 {
		t.Fatalf("imported = %d, want 2 (skipped %v)", len(res.Imported), res.Skipped)
	}
	if len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0], "只有公钥") {
		t.Fatalf("skipped = %v, want one public-only skip", res.Skipped)
	}
	aliceID, bobID = res.Imported[0].ID, res.Imported[1].ID
	if res.Imported[0].Label != "Alice" || !res.Imported[0].IsDefault || !res.Imported[0].HasPassphrase {
		t.Fatalf("alice info = %+v, want label Alice, default, hasPassphrase", res.Imported[0])
	}
	if res.Imported[1].Label != "Bob" || res.Imported[1].IsDefault || res.Imported[1].HasPassphrase {
		t.Fatalf("bob info = %+v, want label Bob, not default, no passphrase", res.Imported[1])
	}
	// Stored material must not be plaintext: the ciphertext in
	// the DB must not contain the armored private key.
	row, err := a.DB.GetGPGKey(aliceID)
	if err != nil || row == nil {
		t.Fatalf("GetGPGKey(alice): %v %+v", err, row)
	}
	if bytes.Contains(row.KeyCiphertext, []byte("PRIVATE KEY")) {
		t.Fatal("key_ciphertext contains plaintext private key material")
	}
	return a, alice, bob, aliceID, bobID
}

func TestGPGImportDuplicateSkipped(t *testing.T) {
	a, alice, _, _, _ := setupGPGApp(t)
	res, err := a.ImportGPGKeyText(armorPrivate(t, alice))
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if len(res.Imported) != 0 || len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0], "已经导入过") {
		t.Fatalf("re-import = %+v, want one duplicate skip", res)
	}
	keys, err := a.ListGPGKeys()
	if err != nil || len(keys) != 2 {
		t.Fatalf("ListGPGKeys = %d, %v; want 2", len(keys), err)
	}
}

func TestGPGUnlockWrongPassphraseAndCacheExpiry(t *testing.T) {
	a, _, _, aliceID, _ := setupGPGApp(t)
	if err := a.UnlockGPGKey(aliceID, "wrong", 15); err == nil || !strings.Contains(err.Error(), "密码不对") {
		t.Fatalf("wrong passphrase err = %v, want 密码不对", err)
	}
	// remember=0 verifies only: still locked afterwards.
	if err := a.UnlockGPGKey(aliceID, "alice-pass", 0); err != nil {
		t.Fatalf("unlock remember=0: %v", err)
	}
	keys, _ := a.ListGPGKeys()
	if keys[0].Unlocked {
		t.Fatal("remember=0 must not cache the unlocked key")
	}
	if err := a.UnlockGPGKey(aliceID, "alice-pass", 15); err != nil {
		t.Fatalf("unlock remember=15: %v", err)
	}
	keys, _ = a.ListGPGKeys()
	if !keys[0].Unlocked {
		t.Fatal("remember=15 must report unlocked")
	}
	// Force the window shut: ListGPGKeys must notice.
	a.gpgMu.Lock()
	a.gpgUnlocked[aliceID].expiresAt = time.Now().Add(-time.Minute)
	a.gpgMu.Unlock()
	keys, _ = a.ListGPGKeys()
	if keys[0].Unlocked {
		t.Fatal("expired unlock cache must report locked")
	}
	if err := a.UnlockGPGKey(aliceID, "alice-pass", -1); err != nil {
		t.Fatalf("unlock until exit: %v", err)
	}
	if err := a.LockGPGKey(aliceID); err != nil {
		t.Fatalf("LockGPGKey: %v", err)
	}
	keys, _ = a.ListGPGKeys()
	if keys[0].Unlocked {
		t.Fatal("LockGPGKey must clear the cache")
	}
}

func TestGPGDecryptLocalFileRoundTripAndCollision(t *testing.T) {
	a, alice, _, _, _ := setupGPGApp(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "secret.txt.gpg")
	if err := os.WriteFile(src, encryptTo(t, alice, "hello gpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A pre-existing plaintext must not be overwritten.
	writeTestFile(t, filepath.Join(dir, "secret.txt"), "old")
	out, err := a.DecryptLocalFile(src, dir, "", "alice-pass", 0)
	if err != nil {
		t.Fatalf("DecryptLocalFile: %v", err)
	}
	if filepath.Base(out) != "secret (1).txt" {
		t.Fatalf("output = %s, want collision-renamed secret (1).txt", out)
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != "hello gpg" {
		t.Fatalf("plaintext = %q, %v", got, err)
	}
	if old, _ := os.ReadFile(filepath.Join(dir, "secret.txt")); string(old) != "old" {
		t.Fatal("existing file was overwritten")
	}
	// Wrong passphrase is distinguishable.
	if _, err := a.DecryptLocalFile(src, dir, "", "nope", 0); err == nil || !strings.Contains(err.Error(), "密码不对") {
		t.Fatalf("wrong passphrase err = %v, want 密码不对", err)
	}
	// No passphrase and locked: human locked message.
	if _, err := a.DecryptLocalFile(src, dir, "", "", 0); err == nil || !strings.Contains(err.Error(), "未解锁") {
		t.Fatalf("locked err = %v, want 未解锁", err)
	}
}

func TestGPGInspectAutoMatchAndDecryptDownload(t *testing.T) {
	a, alice, bob, aliceID, bobID := setupGPGApp(t)
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "for-bob.txt.gpg"), encryptTo(t, bob, "bob secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "for-alice.txt.gpg"), encryptTo(t, alice, "alice secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	src, err := a.AddMountWithCredentials(context.Background(), AddMountInput{
		DisplayName: "源", Provider: domain.ProviderLocal, LocalPath: srcDir,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials: %v", err)
	}
	// Inspect matches Bob's key (via its encryption subkey), not Alice's.
	inspect, err := a.InspectGPG(src.ID, "for-bob.txt.gpg")
	if err != nil {
		t.Fatalf("InspectGPG: %v", err)
	}
	if len(inspect.MatchedKeyIDs) != 1 || inspect.MatchedKeyIDs[0] != bobID {
		t.Fatalf("matched = %v, want [%s]", inspect.MatchedKeyIDs, bobID)
	}
	if inspect.Symmetric || inspect.Anonymous {
		t.Fatalf("inspect = %+v, want plain recipient message", inspect)
	}
	startTestWorker(t, a)
	destDir := t.TempDir()
	// Alice locked + no passphrase: skipped with the reason.
	res, err := a.DecryptDownload(src.ID, []GPGDecryptItem{{Ref: "for-alice.txt.gpg"}}, destDir)
	if err != nil {
		t.Fatalf("DecryptDownload locked: %v", err)
	}
	if len(res.Transfers) != 0 || len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0].Reason, "未解锁") {
		t.Fatalf("locked result = %+v, want one 未解锁 skip", res)
	}
	// Bob auto-matched; Alice with passphrase + remember=0
	// (parked entity, no cache) both land as plaintext.
	res, err = a.DecryptDownload(src.ID, []GPGDecryptItem{
		{Ref: "for-bob.txt.gpg"},
		{Ref: "for-alice.txt.gpg", Passphrase: "alice-pass", RememberMinutes: 0},
	}, destDir)
	if err != nil {
		t.Fatalf("DecryptDownload: %v", err)
	}
	if len(res.Transfers) != 2 || len(res.Skipped) != 0 {
		t.Fatalf("transfers = %d skipped = %v, want 2/0", len(res.Transfers), res.Skipped)
	}
	if res.Transfers[0].GPGKeyID != bobID || res.Transfers[0].DisplayName != "for-bob.txt" {
		t.Fatalf("bob transfer = %+v", res.Transfers[0])
	}
	if res.Transfers[1].GPGKeyID != aliceID {
		t.Fatalf("alice transfer key = %s, want %s", res.Transfers[1].GPGKeyID, aliceID)
	}
	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 15*time.Second)
	for _, tr := range done {
		if tr.Status != domain.TransferCompleted {
			t.Fatalf("transfer %+v: status %q error %q", tr, tr.Status, tr.Error)
		}
	}
	for name, want := range map[string]string{"for-bob.txt": "bob secret", "for-alice.txt": "alice secret"} {
		got, err := os.ReadFile(filepath.Join(destDir, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	// GPGKeyID persisted.
	completed, err := a.DB.LoadTransfers(domain.TransferCompleted)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, tr := range completed {
		if tr.GPGKeyID != "" {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("persisted transfers with gpg_key_id = %d, want 2", found)
	}
	// remember=0 left no unlock cache behind.
	keys, _ := a.ListGPGKeys()
	if keys[0].Unlocked {
		t.Fatal("remember=0 batch must not leave the key unlocked")
	}
	if keys[0].LastUsedAt == 0 {
		t.Fatal("successful decrypt must record lastUsedAt")
	}
}

func TestGPGSymmetricRoundTrip(t *testing.T) {
	a := newTestApp(t)
	var buf bytes.Buffer
	w, err := openpgp.SymmetricallyEncrypt(&buf, []byte("sym-pass"), &openpgp.FileHints{FileName: "note.txt"}, nil)
	if err != nil {
		t.Fatalf("SymmetricallyEncrypt: %v", err)
	}
	if _, err := w.Write([]byte("sym secret")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "note.txt.gpg")
	if err := os.WriteFile(src, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DecryptLocalFile(src, dir, "", "wrong", 0); err == nil || !strings.Contains(err.Error(), "密码不对") {
		t.Fatalf("symmetric wrong passphrase err = %v, want 密码不对", err)
	}
	out, err := a.DecryptLocalFile(src, dir, "", "sym-pass", 0)
	if err != nil {
		t.Fatalf("DecryptLocalFile symmetric: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != "sym secret" {
		t.Fatalf("plaintext = %q, %v", got, err)
	}
	// And through the download queue: passphrase in memory only.
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "note.txt.gpg"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	srcMount, err := a.AddMountWithCredentials(context.Background(), AddMountInput{
		DisplayName: "源", Provider: domain.ProviderLocal, LocalPath: srcDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	inspect, err := a.InspectGPG(srcMount.ID, "note.txt.gpg")
	if err != nil || !inspect.Symmetric {
		t.Fatalf("inspect symmetric = %+v, %v", inspect, err)
	}
	startTestWorker(t, a)
	destDir := t.TempDir()
	res, err := a.DecryptDownload(srcMount.ID, []GPGDecryptItem{{Ref: "note.txt.gpg", Passphrase: "sym-pass"}}, destDir)
	if err != nil {
		t.Fatalf("DecryptDownload symmetric: %v", err)
	}
	if len(res.Transfers) != 1 || res.Transfers[0].GPGKeyID != gpgSymmetricMarker {
		t.Fatalf("symmetric transfer = %+v", res.Transfers)
	}
	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 15*time.Second)
	for _, tr := range done {
		if tr.Status != domain.TransferCompleted {
			t.Fatalf("symmetric transfer status %q error %q", tr.Status, tr.Error)
		}
	}
	got, err = os.ReadFile(filepath.Join(destDir, "note.txt"))
	if err != nil || string(got) != "sym secret" {
		t.Fatalf("downloaded plaintext = %q, %v", got, err)
	}
	if a.gpgHasSymPass(res.Transfers[0].ID) {
		t.Fatal("symmetric passphrase must be dropped after execution")
	}
	// A retry after the passphrase was dropped must fail with a
	// human sentence, never download ciphertext as plaintext.
	if _, _, _, humanErr := a.gpgTransferDecryptSetup(res.Transfers[0]); !strings.Contains(humanErr, "重新发起解密下载") {
		t.Fatalf("symmetric retry humanErr = %q", humanErr)
	}
	// Local files inspect the same way (empty mountID = path).
	localInspect, err := a.InspectGPG("", src)
	if err != nil || !localInspect.Symmetric {
		t.Fatalf("local inspect symmetric = %+v, %v", localInspect, err)
	}
}

func TestGPGArmoredInspectAndDecrypt(t *testing.T) {
	a, _, bob, _, bobID := setupGPGApp(t)
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.MessageType, nil)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := openpgp.Encrypt(w, []*openpgp.Entity{bob}, nil, &openpgp.FileHints{FileName: "a.txt"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write([]byte("armored secret")); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "a.txt.asc")
	if err := os.WriteFile(src, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	inspect, matched, err := gpgInspectFromHead(a, buf.Bytes())
	if err != nil {
		t.Fatalf("inspect armored: %v", err)
	}
	if len(matched) != 1 || matched[0].ID != bobID || len(inspect.MatchedKeyIDs) != 1 {
		t.Fatalf("armored matched = %+v / %v, want Bob", inspect, matched)
	}
	out, err := a.DecryptLocalFile(src, dir, "", "", 0)
	if err != nil {
		t.Fatalf("DecryptLocalFile armored: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != "armored secret" {
		t.Fatalf("plaintext = %q, %v", got, err)
	}
}

func TestGPGDeleteDefaultPromotesNext(t *testing.T) {
	a, _, _, aliceID, bobID := setupGPGApp(t)
	if err := a.DeleteGPGKey(aliceID); err != nil {
		t.Fatalf("DeleteGPGKey: %v", err)
	}
	keys, err := a.ListGPGKeys()
	if err != nil || len(keys) != 1 || keys[0].ID != bobID || !keys[0].IsDefault {
		t.Fatalf("after delete = %+v, %v; want Bob as default", keys, err)
	}
	if err := a.RenameGPGKey(bobID, "工作钥匙"); err != nil {
		t.Fatalf("RenameGPGKey: %v", err)
	}
	keys, _ = a.ListGPGKeys()
	if keys[0].Label != "工作钥匙" {
		t.Fatalf("label = %q, want 工作钥匙", keys[0].Label)
	}
}
