// SPDX-License-Identifier: MPL-2.0
package cloud189

// Live-account probes for Phase 6 (v0.66.0). These run ONLY on
// the user's Mac against the real 189 account — NEVER in CI and
// never on this VM, which holds no 189 credentials.
//
// Gate: CLOUD189_PROBE=1, plus the desktop's own files:
//   <configDir>/master.key + <configDir>/app.db
// (default configDir ~/.config/zy-drive; override with
// CLOUD189_PROBE_CONFIG_DIR). The mount is CLOUD189_PROBE_MOUNT
// (default "159", the mount saved by the 2026-12-02 QR login).
// The loader reads the mount's encrypted secret from a COPY of
// app.db and decrypts it with the local master key — the user
// never pastes any token or key anywhere, and this test never
// prints one (direct links are logged by host only; the full
// link lives in the state file below, mode 0600, deleted by the
// cleanup run).
//
// Probes RECORD findings with t.Logf; they do not assert unknown
// server behavior. A probe that cannot reach the server fails;
// a probe whose answer is "the server does X" logs X and passes
// — the verdict goes in docs/189-phase6-probe-manual.md and the
// verification matrix, not in a red test.
//
// Run (on the Mac, from the repo root; see the manual for the
// full schedule, quota budget and per-probe pass criteria):
//   CLOUD189_PROBE=1 go test ./internal/storage/providers/cloud189/ -run 'TestProbe189Live' -v -count=1
//   CLOUD189_PROBE=1 go test ./internal/storage/providers/cloud189/ -run 'TestProbe189LinkCheck' -v -count=1  # hours later
//   CLOUD189_PROBE=1 go test ./internal/storage/providers/cloud189/ -run 'TestProbe189Cleanup' -v -count=1  # last
//
// Quota budget for the whole live run: ~11 MB of the 2 GB/day
// free allowance (one 11 MB part upload for the
// getUploadFileStatus probe; everything else is ≤ a few KB).
// Large-file probes (100 MB+ download / resume / sync) are NOT
// here — they wait for the recharge confirmation, see the manual.

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/auth"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// probeCreds mirrors internal/app.mountCredentials (same JSON
// tags) — the driver package cannot import internal/app (it
// would be an import cycle), so the shape is duplicated here
// and only used to decrypt the saved mount secret.
type probeCreds struct {
	AccessToken           string `json:"accessToken,omitempty"`
	RefreshToken          string `json:"refreshToken,omitempty"`
	Cloud189SessionKey    string `json:"cloud189SessionKey,omitempty"`
	Cloud189SessionSecret string `json:"cloud189SessionSecret,omitempty"`
	Cloud189DeviceID      string `json:"cloud189DeviceId,omitempty"`
	Cloud189UserFinger    string `json:"cloud189UserFinger,omitempty"`
}

// probeSessionWatcher records whether the session rotated
// during a probe (OnSessionUpdated fired) — never the values.
type probeSessionWatcher struct {
	mu      sync.Mutex
	rotated bool
	count   int
}

func (w *probeSessionWatcher) hook(u storage.SessionUpdate) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rotated = true
	w.count++
}

func (w *probeSessionWatcher) sawRotation() (bool, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rotated, w.count
}

// probeState is the link-lifetime state file: minted by the live
// run, read hours later by TestProbe189LinkCheck. It holds a
// signed URL — keep the file 0600 and delete it in cleanup.
type probeState struct {
	Mount    string `json:"mount"`
	FileRef  string `json:"fileRef"`
	FileID   string `json:"fileId"`
	Link     string `json:"link"`
	MintedAt string `json:"mintedAt"` // RFC3339
}

func probeEnabled(t *testing.T) bool {
	t.Helper()
	if os.Getenv("CLOUD189_PROBE") != "1" {
		t.Skip("live 189 probe: set CLOUD189_PROBE=1 on the Mac (see docs/189-phase6-probe-manual.md)")
	}
	return true
}

func probeConfigDir(t *testing.T) string {
	t.Helper()
	if d := os.Getenv("CLOUD189_PROBE_CONFIG_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("probe: home dir: %v", err)
	}
	return filepath.Join(home, ".config", "zy-drive")
}

func probeStatePath() string {
	if p := os.Getenv("CLOUD189_PROBE_STATE"); p != "" {
		return p
	}
	return filepath.Join(os.TempDir(), "zydrive-189-probe-state.json")
}

func copyFile(dst, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// loadProbeProvider builds a live 189 provider from the saved
// mount in the desktop's own store. Skips (never fails) when the
// desktop files are absent — that is the VM/CI case.
func loadProbeProvider(t *testing.T) (*Provider, *probeSessionWatcher) {
	t.Helper()
	probeEnabled(t)
	dir := probeConfigDir(t)
	if _, err := os.Stat(filepath.Join(dir, "master.key")); err != nil {
		t.Skipf("live 189 probe: no master.key in %s (not the desktop Mac?)", dir)
	}
	dbPath := filepath.Join(dir, "app.db")
	if _, err := os.Stat(dbPath); err != nil {
		t.Skipf("live 189 probe: no app.db in %s (not the desktop Mac?)", dir)
	}
	mountID := os.Getenv("CLOUD189_PROBE_MOUNT")
	if mountID == "" {
		mountID = "159"
	}
	// Work on a copy: the desktop may hold the live DB open, and
	// a probe must never write to it. Copy the WAL sidecars too
	// when present, or the copy can miss recently committed rows.
	tmp := t.TempDir()
	copyPath := filepath.Join(tmp, "app.db")
	if err := copyFile(copyPath, dbPath); err != nil {
		t.Fatalf("probe: copy app.db: %v", err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(dbPath + suffix); err == nil {
			_ = copyFile(copyPath+suffix, dbPath+suffix)
		}
	}
	db, err := cache.Open(copyPath)
	if err != nil {
		t.Fatalf("probe: open app.db copy: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mounts, err := db.ListMounts()
	if err != nil {
		t.Fatalf("probe: list mounts: %v", err)
	}
	if len(mounts) == 0 {
		// This machine's desktop has never saved a mount (the
		// VM case): skip instead of failing — the probe belongs
		// on the Mac where mount 159 lives.
		t.Skip("live 189 probe: this machine's desktop has no saved mounts; run on the Mac")
	}
	found := false
	for _, m := range mounts {
		if m.Mount.ID == mountID {
			found = true
			if m.Mount.Provider != domain.ProviderCloud189 {
				t.Fatalf("probe: mount %s is %q, not cloud189 — check CLOUD189_PROBE_MOUNT", mountID, m.Mount.Provider)
			}
		}
	}
	if !found {
		t.Fatalf("probe: mount %s not found in app.db (known mounts: %s)", mountID, probeMountList(mounts))
	}
	secrets, err := auth.LoadOrCreateMasterKey(dir)
	if err != nil {
		t.Fatalf("probe: master key: %v", err)
	}
	ct, err := db.LoadSecret("mount:" + mountID)
	if err != nil {
		t.Fatalf("probe: load secret for mount %s: %v", mountID, err)
	}
	plain, err := secrets.Decrypt(ct)
	if err != nil {
		t.Fatalf("probe: decrypt secret for mount %s: %v", mountID, err)
	}
	var creds probeCreds
	if err := json.Unmarshal(plain, &creds); err != nil {
		t.Fatalf("probe: parse secret for mount %s: %v", mountID, err)
	}
	if creds.AccessToken == "" && creds.RefreshToken == "" && creds.Cloud189SessionKey == "" {
		t.Fatalf("probe: mount %s has no usable 189 session saved — re-login in the desktop first", mountID)
	}
	watcher := &probeSessionWatcher{}
	cfg := storage.Config{
		MountID: mountID,
		Token:   creds.AccessToken,
		Extra: map[string]string{
			"refresh_token":           creds.RefreshToken,
			"cloud189_session_key":    creds.Cloud189SessionKey,
			"cloud189_session_secret": creds.Cloud189SessionSecret,
			"cloud189_device_id":      creds.Cloud189DeviceID,
			"cloud189_user_finger":    creds.Cloud189UserFinger,
		},
		OnSessionUpdated: watcher.hook,
	}
	p, err := New(cfg)
	if err != nil {
		if errors.Is(err, storage.ErrSessionExpired) {
			t.Fatalf("probe: mount %s session is dead — re-scan the QR code in the desktop, then re-run", mountID)
		}
		t.Fatalf("probe: New provider for mount %s: %v", mountID, err)
	}
	return p.(*Provider), watcher
}

func probeMountList(mounts []cache.PersistedMount) string {
	ids := make([]string, 0, len(mounts))
	for _, m := range mounts {
		ids = append(ids, m.Mount.ID+"("+string(m.Mount.Provider)+")")
	}
	return strings.Join(ids, ", ")
}

// probeFolder is the scratch folder for the live run, one per
// day; everything the probes create lives under it, and the
// cleanup run deletes the whole folder.
func probeFolder() string {
	return "/zydrive-probe-" + time.Now().Format("20060102")
}

func probeMustUpload(t *testing.T, p *Provider, ctx context.Context, ref, content string) {
	t.Helper()
	if _, err := p.Upload(ctx, ref, strings.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("probe: upload %s: %v", ref, err)
	}
}

// TestProbe189Live runs the driver-level live probes (P01–P11 in
// the manual). Each subtest logs its finding; a finding of
// "server does X" is data, not a failure.
func TestProbe189Live(t *testing.T) {
	p, watcher := loadProbeProvider(t)
	ctx := context.Background()
	folder := probeFolder()
	if err := p.Mkdir(ctx, folder); err != nil {
		t.Fatalf("probe: create scratch folder %s: %v", folder, err)
	}
	t.Logf("PROBE scratch folder: %s (deleted by TestProbe189Cleanup)", folder)

	// P01 — direct-link lifetime, mint step (G9).
	t.Run("P01-link-mint", func(t *testing.T) {
		ref := folder + "/link-probe.txt"
		probeMustUpload(t, p, ctx, ref, "probe link\n")
		st, err := p.Stat(ctx, ref)
		if err != nil {
			t.Fatalf("P01 Stat: %v", err)
		}
		link, err := p.DirectURL(ctx, ref)
		if err != nil {
			t.Fatalf("P01 DirectURL: %v", err)
		}
		u, _ := url.Parse(link)
		host := ""
		if u != nil {
			host = u.Host
		}
		state := probeState{
			Mount:    p.mountID,
			FileRef:  ref,
			FileID:   st.StableID,
			Link:     link,
			MintedAt: time.Now().UTC().Format(time.RFC3339),
		}
		raw, _ := json.MarshalIndent(state, "", "  ")
		path := probeStatePath()
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("P01 write state %s: %v", path, err)
		}
		t.Logf("P01 FINDING link minted at %s for file %s (id %s); host %s; state saved to %s — re-run TestProbe189LinkCheck hours later and record when it stops working", state.MintedAt, ref, st.StableID, host, path)
	})

	// P02 — empty-md5 ratio + thumbnail tiers (G11).
	t.Run("P02-md5-and-thumbs", func(t *testing.T) {
		q := url.Values{
			"folderId": {"-11"}, "fileType": {"0"}, "mediaAttr": {"0"},
			"iconOption": {"5"}, "pageNum": {"1"}, "pageSize": {"1000"},
			"recursive": {"0"}, "orderBy": {"filename"}, "descending": {"false"},
		}
		var resp Cloud189FilesResp
		if _, err := p.api.get(ctx, "/listFiles.action", q, &resp); err != nil {
			t.Fatalf("P02 raw list: %v", err)
		}
		files := resp.FileListAO.FileList
		emptyMD5 := 0
		tiers := map[string]int{"small": 0, "large": 0, "max600": 0, "medium": 0}
		for _, f := range files {
			if f.Md5 == "" {
				emptyMD5++
			}
			if f.Icon.SmallURL != "" {
				tiers["small"]++
			}
			if f.Icon.LargeURL != "" {
				tiers["large"]++
			}
			if f.Icon.Max600 != "" {
				tiers["max600"]++
			}
			if f.Icon.MediumURL != "" {
				tiers["medium"]++
			}
		}
		t.Logf("P02 FINDING root: %d files, %d with empty md5 (%.0f%%); icon tiers non-empty: small %d, large %d, max600 %d, medium %d — record these numbers in the manual",
			len(files), emptyMD5, pct(emptyMD5, len(files)), tiers["small"], tiers["large"], tiers["max600"], tiers["medium"])
	})

	// P03 — id stability across rename + move (G10).
	t.Run("P03-id-stability", func(t *testing.T) {
		ref := folder + "/id-probe.txt"
		probeMustUpload(t, p, ctx, ref, "id probe\n")
		before, err := p.Stat(ctx, ref)
		if err != nil {
			t.Fatalf("P03 Stat before: %v", err)
		}
		renamed := folder + "/id-probe-renamed.txt"
		if err := p.Rename(ctx, ref, renamed); err != nil {
			t.Fatalf("P03 rename: %v", err)
		}
		afterRename, err := p.Stat(ctx, renamed)
		if err != nil {
			t.Fatalf("P03 Stat after rename: %v", err)
		}
		sub := folder + "/moved"
		if err := p.Mkdir(ctx, sub); err != nil {
			t.Fatalf("P03 mkdir sub: %v", err)
		}
		moved := sub + "/id-probe-renamed.txt"
		if err := p.Rename(ctx, renamed, moved); err != nil {
			t.Fatalf("P03 move: %v", err)
		}
		afterMove, err := p.Stat(ctx, moved)
		if err != nil {
			t.Fatalf("P03 Stat after move: %v", err)
		}
		t.Logf("P03 FINDING id before=%s after-rename=%s after-move=%s (rename stable: %v, move stable: %v)",
			before.StableID, afterRename.StableID, afterMove.StableID,
			before.StableID == afterRename.StableID, afterRename.StableID == afterMove.StableID)
	})

	// P04 — folder delete: recursive on the server?
	t.Run("P04-recursive-delete", func(t *testing.T) {
		dir := folder + "/del-tree"
		if err := p.Mkdir(ctx, dir); err != nil {
			t.Fatalf("P04 mkdir: %v", err)
		}
		if err := p.Mkdir(ctx, dir+"/inner"); err != nil {
			t.Fatalf("P04 mkdir inner: %v", err)
		}
		probeMustUpload(t, p, ctx, dir+"/a.txt", "a\n")
		probeMustUpload(t, p, ctx, dir+"/inner/b.txt", "b\n")
		if err := p.Delete(ctx, dir); err != nil {
			t.Fatalf("P04 delete folder: %v", err)
		}
		_, errTop := p.Stat(ctx, dir+"/a.txt")
		_, errInner := p.Stat(ctx, dir+"/inner/b.txt")
		recursive := errors.Is(errTop, storage.ErrNotFound) && errors.Is(errInner, storage.ErrNotFound)
		t.Logf("P04 FINDING folder delete recursive: %v (child a.txt err: %v; nested b.txt err: %v) — if false, the driver must expand-and-delete first", recursive, errTop, errInner)
	})

	// P05 — 0-byte file: accepted or refused?
	t.Run("P05-zero-byte", func(t *testing.T) {
		ref := folder + "/empty.txt"
		_, err := p.Upload(ctx, ref, bytes.NewReader(nil), 0)
		if err == nil {
			st, serr := p.Stat(ctx, ref)
			t.Logf("P05 FINDING 0-byte upload ACCEPTED (Stat err: %v, size: %d) — behaviour is 'success'", serr, st.Size)
			return
		}
		t.Logf("P05 FINDING 0-byte upload REFUSED: %v — behaviour is 'friendly error, no empty file'", err)
	})

	// P06 — copy: does the returned id come from
	// successedFileIdList, and is it the copy's real id?
	t.Run("P06-copy-new-id", func(t *testing.T) {
		src := folder + "/copy-src.txt"
		dst := folder + "/copy-dst.txt"
		probeMustUpload(t, p, ctx, src, "copy probe\n")
		srcNode, err := p.Stat(ctx, src)
		if err != nil {
			t.Fatalf("P06 Stat src: %v", err)
		}
		if err := p.Copy(ctx, src, dst); err != nil {
			t.Fatalf("P06 copy: %v", err)
		}
		dstNode, err := p.Stat(ctx, dst)
		if err != nil {
			t.Fatalf("P06 Stat dst: %v", err)
		}
		t.Logf("P06 FINDING copy src id=%s dst id=%s (different: %v) — if equal, the driver returned the source id and the fallback must be checked", srcNode.StableID, dstNode.StableID, srcNode.StableID != dstNode.StableID)
	})

	// P07 — getUploadFileStatus on a multipart uploadFileId.
	t.Run("P07-upload-status", func(t *testing.T) {
		const size = 11 << 20 // 2 parts at the 10 MiB slice size
		content := bytes.Repeat([]byte("p"), size)
		parentID, err := p.resolve(ctx, "Upload", folder)
		if err != nil {
			t.Fatalf("P07 resolve: %v", err)
		}
		init, err := p.initMultiUpload(ctx, parentID, "status-probe.bin", size, casSliceSize(size), "", "")
		if err != nil {
			t.Fatalf("P07 init: %v", err)
		}
		if init.Data.FileDataExists == 1 {
			t.Logf("P07 FINDING skipped: server already holds these bytes (rapid hit) — re-run with different content if a status reading is needed")
			return
		}
		uploadFileID := init.Data.UploadFileID
		sum := md5.Sum(content[:10<<20])
		data, err := p.getPartUploadURL(ctx, uploadFileID, 1, sum[:])
		if err != nil {
			t.Fatalf("P07 part URL: %v", err)
		}
		if err := p.putPart(ctx, data, bytes.NewReader(content[:10<<20]), 10<<20); err != nil {
			t.Fatalf("P07 put part 1: %v", err)
		}
		uploaded, err := p.getUploadFileStatus(ctx, uploadFileID)
		if err != nil {
			t.Logf("P07 FINDING getUploadFileStatus does NOT recognise the multipart id: %v — ResumeState/UploadResumable must fall back to the local part record only", err)
			return
		}
		t.Logf("P07 FINDING getUploadFileStatus recognises the multipart id: reported uploaded=%d bytes after part 1 (10 MiB sent) — server cursor is usable", uploaded)
		// Deliberately NOT committed: the uncommitted session is
		// left to expire server-side. ~11 MB of the day's quota
		// was spent on part 1.
	})

	// P08 — path length / illegal characters.
	t.Run("P08-path-names", func(t *testing.T) {
		names := []string{"a<b", "a>b", `a"b`, "a|b", "a?b", "a*b", "a:b", strings.Repeat("n", 255), strings.Repeat("n", 300)}
		for _, name := range names {
			err := p.Mkdir(ctx, folder+"/"+name)
			label := name
			if len(label) > 12 {
				label = fmt.Sprintf("%d-char name", len(name))
			}
			if err == nil {
				t.Logf("P08 FINDING name %q: ACCEPTED", label)
			} else {
				t.Logf("P08 FINDING name %q: REJECTED: %v", label, err)
			}
		}
	})

	// P09 — idle-session refresh (run after ~24 h without use).
	t.Run("P09-idle-refresh", func(t *testing.T) {
		before := p.currentSession().SessionKey != ""
		rotatedBefore, _ := watcher.sawRotation()
		if _, err := p.List(ctx, ""); err != nil {
			t.Fatalf("P09 List after idle: %v", err)
		}
		rotated, count := watcher.sawRotation()
		t.Logf("P09 FINDING idle List succeeded (had session key before: %v; session rotated during this call: %v, rotations: %d, was already rotated earlier: %v) — record how long the mount had been idle", before, rotated, count, rotatedBefore)
	})

	// P10 — sort orders against the real server.
	t.Run("P10-sort-live", func(t *testing.T) {
		probeMustUpload(t, p, ctx, folder+"/sort-z.txt", strings.Repeat("z", 10))
		probeMustUpload(t, p, ctx, folder+"/sort-a.txt", strings.Repeat("a", 30))
		probeMustUpload(t, p, ctx, folder+"/sort-m.txt", strings.Repeat("m", 20))
		for _, order := range []ListOrder{{By: OrderByName}, {By: OrderBySize}, {By: OrderByModTime}} {
			nodes, err := p.ListSorted(ctx, folder, order)
			if err != nil {
				t.Fatalf("P10 ListSorted %+v: %v", order, err)
			}
			var names []string
			for _, n := range nodes {
				if strings.HasPrefix(n.Name, "sort-") {
					names = append(names, n.Name)
				}
			}
			t.Logf("P10 FINDING order %s: %v", order.By, names)
		}
	})

	// P11 — >2 GB refusal against the real session (no bytes sent:
	// the gate fires before any network call).
	t.Run("P11-too-large-live", func(t *testing.T) {
		_, err := p.Upload(ctx, folder+"/huge.bin", strings.NewReader("x"), maxFileSize+1)
		if err == nil {
			t.Fatalf("P11: upload over 2 GiB must fail even on the live account")
		}
		if !errors.Is(err, errFileTooLarge) {
			t.Fatalf("P11: oversized live upload must wrap errFileTooLarge, got %v", err)
		}
		t.Logf("P11 FINDING oversized upload refused pre-flight with human words: %v", err)
	})
}

func pct(part, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(part) * 100 / float64(total)
}

// TestProbe189LinkCheck is the second half of P01: hours after
// the live run minted a link, GET it (headers only matter — the
// file is 1 KB) and record whether it still works.
func TestProbe189LinkCheck(t *testing.T) {
	probeEnabled(t)
	raw, err := os.ReadFile(probeStatePath())
	if err != nil {
		t.Skipf("link check: no state file at %s — run TestProbe189Live (P01) first", probeStatePath())
	}
	var state probeState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("link check: bad state file: %v", err)
	}
	minted, _ := time.Parse(time.RFC3339, state.MintedAt)
	age := time.Since(minted).Round(time.Minute)
	client := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, state.Link, nil)
	if err != nil {
		t.Fatalf("link check: build request: %v", err)
	}
	req.Header.Set("User-Agent", downloadUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		t.Logf("P01-CHECK FINDING link age %s: request FAILED: %v — record as dead-or-unreachable with the error", age, err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	u, _ := url.Parse(state.Link)
	host := ""
	if u != nil {
		host = u.Host
	}
	t.Logf("P01-CHECK FINDING link age %s (minted %s, file %s): HTTP %d from host %s — alive if 2xx/3xx, dead if 403/404; keep checking hourly until it dies to bracket the lifetime", age, state.MintedAt, state.FileRef, resp.StatusCode, host)
}

// TestProbe189Cleanup deletes every zydrive-probe-* folder at
// the account root and removes the link state file. Run last,
// after all findings are recorded.
func TestProbe189Cleanup(t *testing.T) {
	p, _ := loadProbeProvider(t)
	ctx := context.Background()
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("cleanup: list root: %v", err)
	}
	removed := 0
	for _, n := range nodes {
		if n.IsDir && strings.HasPrefix(n.Name, "zydrive-probe-") {
			if err := p.Delete(ctx, "/"+n.Name); err != nil {
				t.Errorf("cleanup: delete %s: %v", n.Name, err)
				continue
			}
			removed++
			t.Logf("cleanup: deleted /%s", n.Name)
		}
	}
	if err := os.Remove(probeStatePath()); err != nil && !os.IsNotExist(err) {
		t.Logf("cleanup: state file not removed: %v", err)
	}
	t.Logf("cleanup: removed %d probe folder(s)", removed)
}
