// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

func TestFPDomainNameIsMountName(t *testing.T) {
	m := &domain.Mount{DisplayName: "sp@sdyun", Provider: domain.ProviderOneDrive}
	if got := fpDomainName(m); got != "sp@sdyun" {
		t.Fatalf("fpDomainName = %q, want mount name verbatim", got)
	}
	m.DisplayName = "a/b:c"
	if got := fpDomainName(m); got != "a-b-c" {
		t.Fatalf("fpDomainName sanitize = %q, want a-b-c", got)
	}
	m.DisplayName = "  "
	if got := fpDomainName(m); got != m.Provider.Label() {
		t.Fatalf("fpDomainName empty = %q, want provider label", got)
	}
}

func TestFPDesiredDisplayNamesDedupes(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	mounts := map[string]*domain.Mount{
		"m1": {ID: "m1", DisplayName: "工作", Provider: domain.ProviderOneDrive},
		"m2": {ID: "m2", DisplayName: "工作", Provider: domain.ProviderDropbox},
		"m3": {ID: "m3", DisplayName: "工作", Provider: domain.ProviderOneDrive},
		"m4": {ID: "m4", DisplayName: "个人", Provider: domain.ProviderDrive},
		"m5": {ID: "m5", DisplayName: "个人", Provider: domain.ProviderDrive},
	}
	domains := []*cache.FPDomain{
		{MountID: "m3", State: "on", CreatedAt: t0.Add(2 * time.Hour)},
		{MountID: "m1", State: "on", CreatedAt: t0},
		{MountID: "m2", State: "on", CreatedAt: t0.Add(time.Hour)},
		{MountID: "m4", State: "on", CreatedAt: t0},
		{MountID: "m5", State: "off", CreatedAt: t0},
	}
	got := fpDesiredDisplayNames(domains, mounts)
	want := map[string]string{
		"m1": "工作（" + domain.ProviderOneDrive.Label() + "）",
		"m2": "工作（" + domain.ProviderDropbox.Label() + "）",
		"m3": "工作（" + domain.ProviderOneDrive.Label() + "） 2",
		"m4": "个人", // m5 is off, so no suffix needed
	}
	for id, name := range want {
		if got[id] != name {
			t.Errorf("desired[%s] = %q, want %q", id, got[id], name)
		}
	}
	if _, ok := got["m5"]; ok {
		t.Errorf("off domain should not get a sidebar name, got %q", got["m5"])
	}
}

func TestFPEnableGuideFinderFirst(t *testing.T) {
	guide := fpEnableGuide()
	if !strings.HasPrefix(guide, "在 Finder 边栏「位置」里点这个网盘") {
		t.Fatalf("guide should lead with the Finder path, got %q", guide)
	}
	text := fpStateText("system_disabled", "")
	if !strings.Contains(text, "Finder 边栏") {
		t.Fatalf("system_disabled text should mention Finder sidebar, got %q", text)
	}
}

func TestFPSwitchOffOnError(t *testing.T) {
	// 2026-12-23 user screenshot: enable failed but the
	// switch stayed green. Error/off must read as off so
	// flipping it on again retries.
	for _, state := range []string{"off", "error", "daemon_offline", ""} {
		if fpSwitchOn(state) {
			t.Errorf("fpSwitchOn(%q) = true, want false", state)
		}
	}
	for _, state := range []string{"enabling", "on", "on_readonly", "system_disabled", "auth_expired"} {
		if !fpSwitchOn(state) {
			t.Errorf("fpSwitchOn(%q) = false, want true", state)
		}
	}
}

func TestFPHumanErrorTranslocation(t *testing.T) {
	raw := "The application cannot be used from this location"
	got := fpHumanErrorText(raw)
	if !strings.Contains(got, "应用程序") || strings.Contains(got, "cannot be used") {
		t.Fatalf("translocation error not humanized: %q", got)
	}
	// Old rows store the raw English; rendering must
	// humanize them too.
	if text := fpStateText("error", raw); !strings.Contains(text, "应用程序") {
		t.Fatalf("state text should humanize stored error, got %q", text)
	}
	if got := fpHumanErrorText("别的错误"); got != "别的错误" {
		t.Fatalf("unknown error should pass through, got %q", got)
	}
}

func TestOrphanFPSystemDomains(t *testing.T) {
	known := []*cache.FPDomain{{DomainID: "a"}, {DomainID: "b"}}
	system := []FPSystemDomain{{ID: "a"}, {ID: "x", DisplayName: "hub@inc.mba"}, {ID: ""}, {ID: "b"}}
	got := orphanFPSystemDomains(system, known)
	if len(got) != 1 || got[0].ID != "x" {
		t.Fatalf("orphans = %+v, want only x", got)
	}
}

func TestFPCloudStorageFolderMatches(t *testing.T) {
	cases := map[string]bool{
		"ZyDrive-hub@inc.mba":                    true,
		"ZyDrive-hub@inc.mba (2026-12-24 13/08)": true,
		"ZyDrive-hub@inc.mba2":                   false,
		"hub@inc.mba":                            false,
		"ZyDrive-zk-dropbox":                     false,
	}
	for entry, want := range cases {
		if got := fpCloudStorageFolderMatches(entry, "hub@inc.mba"); got != want {
			t.Errorf("match(%q) = %v, want %v", entry, got, want)
		}
	}
}

func TestFPLocalCopiesExistIn(t *testing.T) {
	entries := []string{"ExpanDrive", "ZyDrive-zk-dropbox", "ZyDrive-hub@inc.mba (2026-12-24 13/08)"}
	if !fpLocalCopiesExistIn(entries, "hub@inc.mba") {
		t.Error("timestamped preserved variant should count as existing copy")
	}
	if !fpLocalCopiesExistIn(entries, "zk-dropbox") {
		t.Error("active root should count as existing copy")
	}
	if fpLocalCopiesExistIn(entries, "sp@sdyun") {
		t.Error("absent drive must read as no copy (button hidden)")
	}
	if fpLocalCopiesExistIn(nil, "hub@inc.mba") || fpLocalCopiesExistIn(entries, "") {
		t.Error("nil entries / empty name must read as no copy")
	}
}

// The extension's own sandbox container must be the staging
// root: without a provisioning profile the app-group
// entitlement is unauthorised and macOS 15+ protects group
// containers, so the extension may not read .done files the
// daemon wrote there (2026-12-24: download done in daemon
// log, Finder never materialised).
func TestFPStagingCandidatesDarwinExtensionContainerFirst(t *testing.T) {
	got := fpStagingCandidatesDarwin("/Users/x")
	if len(got) != 2 {
		t.Fatalf("candidates = %v, want 2", got)
	}
	wantFirst := "/Users/x/Library/Containers/" + fpExtensionID + "/Data"
	if got[0] != wantFirst {
		t.Errorf("first candidate = %q, want extension container %q", got[0], wantFirst)
	}
	if !strings.Contains(got[1], "Group Containers") {
		t.Errorf("second candidate = %q, want group container fallback", got[1])
	}
}

func TestFPPickStagingRootProbesWritability(t *testing.T) {
	// First candidate exists but is not writable (probe
	// path blocked by a directory, standing in for a TCC
	// denial where MkdirAll still returns nil): the pick
	// must fall through to the second candidate.
	base := t.TempDir()
	blocked := filepath.Join(base, "blocked")
	if err := os.MkdirAll(filepath.Join(blocked, "staging", ".fp-write-probe"), 0o700); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(base, "good")
	root, err := fpPickStagingRoot([]string{blocked, good})
	if err != nil || root != good {
		t.Fatalf("pick = %q, %v; want %q", root, err, good)
	}
	// Probe file must not be left behind.
	if _, err := os.Stat(filepath.Join(good, "staging", ".fp-write-probe")); !os.IsNotExist(err) {
		t.Fatalf("probe left behind: %v", err)
	}
	if _, err := fpPickStagingRoot([]string{blocked}); err == nil {
		t.Fatal("all candidates unwritable must error, not pick one")
	}
}

func TestFPWriteDescriptorCopiesReadableSuccess(t *testing.T) {
	home := t.TempDir()
	cands := fpStagingCandidatesDarwin(home)
	// Group container unwritable (a file where the dir
	// should be): the extension Documents copy still
	// lands, so the write reports success — the old code
	// returned the group error and logged failure forever.
	groupParent := filepath.Join(home, "Library", "Group Containers")
	if err := os.MkdirAll(groupParent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(groupParent, fpAppGroupID), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFPDescriptorCopies(cands, []byte(`{"protocol":1}`)); err != nil {
		t.Fatalf("readable copy landed but write reported %v", err)
	}
	docs := filepath.Join(cands[0], "Documents", "descriptor.json")
	if _, err := os.Stat(docs); err != nil {
		t.Fatalf("extension Documents descriptor missing: %v", err)
	}
	// Both containers blocked: must error.
	extParent := filepath.Join(home, "Library", "Containers")
	if err := os.RemoveAll(extParent); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extParent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFPDescriptorCopies(cands, []byte(`{"protocol":1}`)); err == nil {
		t.Fatal("no readable copy landed but write reported success")
	}
}

func TestFPSweepOldStagingRoots(t *testing.T) {
	base := t.TempDir()
	old := filepath.Join(base, "old")
	keep := filepath.Join(base, "keep")
	oldTime := time.Now().Add(-48 * time.Hour)
	mk := func(root, name string, mt time.Time) string {
		p := filepath.Join(root, "staging", "dom-1", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		return p
	}
	staleDone := mk(old, "a.done", oldTime)
	stalePart := mk(old, "b.part", oldTime)
	freshDone := mk(old, "c.done", time.Now())
	otherFile := mk(old, "notes.txt", oldTime)
	keepDone := mk(keep, "d.done", oldTime)
	n := fpSweepOldStagingRoots([]string{keep, old}, keep, time.Now().Add(-24*time.Hour))
	if n != 2 {
		t.Fatalf("swept %d, want 2", n)
	}
	for _, p := range []string{staleDone, stalePart} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s should be swept", p)
		}
	}
	for _, p := range []string{freshDone, otherFile, keepDone} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s must survive: %v", p, err)
		}
	}
}

func TestFPSyncDomainNamesKeepsOffName(t *testing.T) {
	// An off domain's stored name is what its preserved
	// CloudStorage folder is called; syncing it to the
	// mount's new name orphans the folder and hides
	// 删本地副本. On domains still follow renames.
	a := &App{mounts: map[string]MountHandle{}}
	off := &cache.FPDomain{MountID: "m1", State: "off", DisplayName: "旧名（OneDrive）"}
	on := &cache.FPDomain{MountID: "m2", State: "on", DisplayName: "旧名2"}
	a.mounts["m1"] = MountHandle{Mount: &domain.Mount{ID: "m1", DisplayName: "新名", Provider: domain.ProviderOneDrive}}
	a.mounts["m2"] = MountHandle{Mount: &domain.Mount{ID: "m2", DisplayName: "新名2", Provider: domain.ProviderOneDrive}}
	a.syncFPDomainNames([]*cache.FPDomain{off, on})
	if off.DisplayName != "旧名（OneDrive）" {
		t.Fatalf("off domain renamed to %q, want preserved folder name kept", off.DisplayName)
	}
	if on.DisplayName != "新名2" {
		t.Fatalf("on domain = %q, want 新名2", on.DisplayName)
	}
}

func TestFPLocalCopyFolderMatchesSuffixedPreserved(t *testing.T) {
	cases := map[string]bool{
		"ZyDrive-工作":                                true,
		"ZyDrive-工作 (2026-12-24 13:08)":             true,
		"ZyDrive-工作（OneDrive） (2026-12-24 13/08)":   true,
		"ZyDrive-工作（OneDrive） 2 (2026-12-24 13/08)": true,
		// Active suffixed root may be a sibling still on.
		"ZyDrive-工作（OneDrive）":           false,
		"ZyDrive-工作（OneDrive） 2":         false,
		"ZyDrive-工作2 (2026-12-24 13/08)": false,
	}
	for entry, want := range cases {
		if got := fpLocalCopyFolderMatches(entry, "工作"); got != want {
			t.Errorf("match(%q) = %v, want %v", entry, got, want)
		}
	}
}

func TestFPSignalTriesShellHookFirst(t *testing.T) {
	// The shell signal handler was dead code while signal
	// was excluded from the hook; it must be tried (the
	// shell is the only process NSFileProviderManager
	// fully accepts).
	var gotCmd string
	a := &App{}
	a.SetFPDomainHook(func(_ context.Context, cmd, domainID, _ string) ([]FPSystemDomain, error) {
		gotCmd = cmd + ":" + domainID
		return nil, nil
	})
	if err := a.runFPHelper(context.Background(), "signal", "--domain-id", "d1"); err != nil {
		t.Fatal(err)
	}
	if gotCmd != "signal:d1" {
		t.Fatalf("hook got %q, want signal:d1", gotCmd)
	}
	// Hook failure on signal is reported off-darwin; on
	// darwin it falls back to the bridge instead.
	if runtime.GOOS != "darwin" {
		a.SetFPDomainHook(func(context.Context, string, string, string) ([]FPSystemDomain, error) {
			return nil, errors.New("page closed")
		})
		if err := a.runFPHelper(context.Background(), "signal", "--domain-id", "d1"); err == nil {
			t.Fatal("hook signal failure must surface off-darwin")
		}
	}
}

// 删本地副本 backend guard (2026-12-29): the frontend's
// two-step confirm is generic; the backend refuses when it
// can actually see an unuploaded edit, and deletes clean
// copies exactly as before.
func TestDeleteFPLocalCopiesGuardsUnuploadedEdits(t *testing.T) {
	setup := func(t *testing.T) (*App, string, *cache.FPDomain, string) {
		t.Helper()
		a := fpHelperTestApp(t)
		dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1",
			DisplayName: "工作", State: "off", Token: "tok"}
		if err := a.DB.UpsertFPDomain(dom); err != nil {
			t.Fatal(err)
		}
		cloud := t.TempDir()
		root := filepath.Join(cloud, "ZyDrive-工作 (2026-12-24 13:08)")
		if err := os.MkdirAll(filepath.Join(root, "资料"), 0o700); err != nil {
			t.Fatal(err)
		}
		return a, cloud, dom, root
	}
	seedItem := func(t *testing.T, a *App, content string) {
		t.Helper()
		sum := sha1.Sum([]byte(content))
		for _, it := range []*cache.FPItem{
			{DomainID: "dom-1", ItemID: "dir-1", Name: "资料", IsDir: true, Ref: "dir-1"},
			{DomainID: "dom-1", ItemID: "f-1", ParentID: "dir-1", Name: "笔记.txt",
				Ref: "f-1", Size: int64(len(content)), KnownScope: "materialized",
				BaseHash: hex.EncodeToString(sum[:]), HashKind: "sha1",
				ModTime: "2026-12-20T00:00:00Z"},
		} {
			if err := a.DB.UpsertFPItem(it); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Clean copy (content matches the recorded base hash):
	// deletes as before.
	a, cloud, dom, root := setup(t)
	seedItem(t, a, "cloud version")
	if err := os.WriteFile(filepath.Join(root, "资料", "笔记.txt"),
		[]byte("cloud version"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.deleteFPLocalCopiesFrom(cloud, dom); err != nil {
		t.Fatalf("clean copy delete refused: %v", err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("clean copy not removed")
	}

	// Edited copy (hash differs from base): refused, file
	// kept, message names the file and the remedy — no IDs.
	a, cloud, dom, root = setup(t)
	seedItem(t, a, "cloud version")
	edited := filepath.Join(root, "资料", "笔记.txt")
	if err := os.WriteFile(edited, []byte("local edit never uploaded"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := a.deleteFPLocalCopiesFrom(cloud, dom)
	if err == nil || !strings.Contains(err.Error(), "笔记.txt") ||
		!strings.Contains(err.Error(), "重新开启") ||
		strings.Contains(err.Error(), "dom-1") {
		t.Fatalf("edited copy delete = %v, want human refusal naming the file", err)
	}
	if _, serr := os.Stat(edited); serr != nil {
		t.Fatal("edited copy was deleted despite refusal")
	}

	// Same-size edit with the mtime set back to the
	// recorded remote time (audit item 8): size+mtime look
	// untouched, but BaseHash proves the edit — refused.
	a, cloud, dom, root = setup(t)
	seedItem(t, a, "cloud version")
	sameSize := filepath.Join(root, "资料", "笔记.txt")
	if err := os.WriteFile(sameSize, []byte("local version"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(sameSize, old, old); err != nil {
		t.Fatal(err)
	}
	if err := a.deleteFPLocalCopiesFrom(cloud, dom); err == nil ||
		!strings.Contains(err.Error(), "笔记.txt") {
		t.Fatalf("same-size backdated edit delete = %v, want refusal", err)
	}
	if _, serr := os.Stat(sameSize); serr != nil {
		t.Fatal("same-size edited copy was deleted despite refusal")
	}

	// Materialised file the item table cannot account for
	// (new local file / preserved across a reset): refused.
	a, cloud, dom, root = setup(t)
	if err := os.WriteFile(filepath.Join(root, "新文件.txt"),
		[]byte("brand new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.deleteFPLocalCopiesFrom(cloud, dom); err == nil ||
		!strings.Contains(err.Error(), "新文件.txt") {
		t.Fatalf("unknown file delete = %v, want refusal", err)
	}

	// Failed upload task with no later success: refused
	// even though the file content matches the base.
	a, cloud, dom, root = setup(t)
	seedItem(t, a, "cloud version")
	if err := os.WriteFile(filepath.Join(root, "资料", "笔记.txt"),
		[]byte("cloud version"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.DB.InsertFPStagingTask(&cache.FPStagingTask{
		TaskID: "task-1", DomainID: "dom-1", ItemID: "f-1",
		Direction: "upload", State: "failed"}); err != nil {
		t.Fatal(err)
	}
	if err := a.deleteFPLocalCopiesFrom(cloud, dom); err == nil ||
		!strings.Contains(err.Error(), "没传完或上传失败") {
		t.Fatalf("failed-upload delete = %v, want refusal", err)
	}
	// A later successful upload of the same item clears it.
	if err := a.DB.InsertFPStagingTask(&cache.FPStagingTask{
		TaskID: "task-2", DomainID: "dom-1", ItemID: "f-1",
		Direction: "upload", State: "done"}); err != nil {
		t.Fatal(err)
	}
	if err := a.deleteFPLocalCopiesFrom(cloud, dom); err != nil {
		t.Fatalf("delete after successful re-upload refused: %v", err)
	}
}

// Audit item 7: closing the last mount writes
// "domains":[] — never null, which failed the extension's
// decode and resurrected the stale group-container copy.
func TestFPDescriptorEmptyDomainsSerializesArray(t *testing.T) {
	for _, domains := range [][]*cache.FPDomain{
		nil,
		{{DomainID: "d1", MountID: "m1", DisplayName: "工作", State: "off", Token: "tok"}},
	} {
		raw, err := json.Marshal(buildFPDescriptor(domains, 12345, "/tmp/staging"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"domains":[]`) {
			t.Fatalf("descriptor = %s, want domains:[]", raw)
		}
	}
	raw, err := json.Marshal(buildFPDescriptor(
		[]*cache.FPDomain{{DomainID: "d1", MountID: "m1", DisplayName: "工作", State: "on", Token: "tok"}},
		12345, "/tmp/staging"))
	if err != nil || !strings.Contains(string(raw), `"domainId":"d1"`) {
		t.Fatalf("enabled descriptor = %s err=%v", raw, err)
	}
}

// Descriptor writes are on-demand (2026-12-29): a
// successful extension-container write must not touch the
// group container at all (touching it raises the macOS
// permission prompt); the group copy is fallback only.
func TestFPWriteDescriptorCopiesGroupOnlyOnFallback(t *testing.T) {
	home := t.TempDir()
	cands := fpStagingCandidatesDarwin(home)
	if err := writeFPDescriptorCopies(cands, []byte(`{"protocol":1}`)); err != nil {
		t.Fatal(err)
	}
	docs := filepath.Join(cands[0], "Documents", "descriptor.json")
	if _, err := os.Stat(docs); err != nil {
		t.Fatalf("extension Documents descriptor missing: %v", err)
	}
	if _, err := os.Stat(cands[1]); !os.IsNotExist(err) {
		t.Fatalf("group container touched despite extension write success: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cands[0], "descriptor.json")); !os.IsNotExist(err) {
		t.Fatal("non-readable extension-root copy written")
	}

	// Extension container blocked: group container root
	// gets the fallback copy.
	home2 := t.TempDir()
	cands2 := fpStagingCandidatesDarwin(home2)
	extParent := filepath.Join(home2, "Library", "Containers")
	if err := os.MkdirAll(extParent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extParent, fpExtensionID),
		[]byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFPDescriptorCopies(cands2, []byte(`{"protocol":1}`)); err != nil {
		t.Fatalf("group fallback write: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cands2[1], "descriptor.json")); err != nil {
		t.Fatalf("group fallback descriptor missing: %v", err)
	}
}
