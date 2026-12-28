// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

func writeTestJPEG(t *testing.T, path string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x % 256), uint8(y % 256), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func galleryTestMount(t *testing.T, a *App, dir string) *domain.Mount {
	t.Helper()
	m, err := a.AddMountWithCredentials(context.Background(), AddMountInput{
		DisplayName: "本地照片", Provider: domain.ProviderLocal, LocalPath: dir,
	})
	if err != nil {
		t.Fatalf("AddMount: %v", err)
	}
	return m
}

func waitGalleryCount(t *testing.T, a *App, sourceID string, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if n, err := a.DB.GalleryItemCount(sourceID); err == nil && n == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	n, _ := a.DB.GalleryItemCount(sourceID)
	t.Fatalf("gallery count = %d, want %d", n, want)
}

// TestGallerySourceLifecycle: add whole drive -> background
// scan indexes photos+videos only -> dedupe on re-add ->
// disable hides from stream -> incremental rescan picks up a
// new file and prunes a deleted folder -> remove clears the
// index and leaves the files alone.
func TestGallerySourceLifecycle(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	writeTestJPEG(t, filepath.Join(dir, "a.jpg"), 64, 48)
	writeTestJPEG(t, filepath.Join(dir, "sub", "b.jpg"), 32, 32)
	if err := os.WriteFile(filepath.Join(dir, "clip.mp4"), []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := newTestApp(t)
	m := galleryTestMount(t, a, dir)

	sources, err := a.AddGallerySources([]GallerySourceInput{
		{MountID: m.ID, Ref: "", Path: "/"},
	})
	if err != nil {
		t.Fatalf("AddGallerySources: %v", err)
	}
	if len(sources) != 1 || sources[0].ThumbMode != GalleryThumbGenerated {
		t.Fatalf("sources = %+v", sources)
	}
	srcID := sources[0].ID
	waitGalleryCount(t, a, srcID, 3)

	page, err := a.ListGalleryItems("", 100, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 3 {
		t.Fatalf("stream total = %d", page.Total)
	}
	kinds := map[string]string{}
	for _, it := range page.Items {
		kinds[it.Name] = it.Kind
	}
	if kinds["a.jpg"] != "image" || kinds["b.jpg"] != "image" || kinds["clip.mp4"] != "video" {
		t.Fatalf("kinds = %v", kinds)
	}

	// Re-adding the same drive dedupes.
	again, err := a.AddGallerySources([]GallerySourceInput{{MountID: m.ID, Path: "/"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 1 || again[0].ID != srcID {
		t.Fatalf("dedupe failed: %+v", again)
	}
	if list, _ := a.ListGallerySources(); len(list) != 1 {
		t.Fatalf("source list = %d", len(list))
	}

	// Disable hides from the stream, keeps the index.
	if err := a.SetGallerySourceEnabled(srcID, false); err != nil {
		t.Fatal(err)
	}
	if page, _ := a.ListGalleryItems("", 100, 0, true); page.Total != 0 {
		t.Fatalf("disabled stream total = %d", page.Total)
	}
	if err := a.SetGallerySourceEnabled(srcID, true); err != nil {
		t.Fatal(err)
	}

	// Incremental: new file in root, sub folder deleted.
	writeTestJPEG(t, filepath.Join(dir, "c.jpg"), 16, 16)
	if err := os.RemoveAll(filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	row, err := a.DB.GallerySourceByID(srcID)
	if err != nil {
		t.Fatal(err)
	}
	a.runGalleryScan(row)
	waitGalleryCount(t, a, srcID, 3) // a.jpg, c.jpg, clip.mp4
	page, _ = a.ListGalleryItems("", 100, 0, true)
	for _, it := range page.Items {
		if it.Name == "b.jpg" {
			t.Fatal("deleted folder item still indexed")
		}
	}

	// Remove: index gone, files untouched.
	if err := a.RemoveGallerySource(srcID); err != nil {
		t.Fatal(err)
	}
	if list, _ := a.ListGallerySources(); len(list) != 0 {
		t.Fatalf("sources after remove = %d", len(list))
	}
	if _, err := os.Stat(filepath.Join(dir, "a.jpg")); err != nil {
		t.Fatalf("cloud/local file touched by remove: %v", err)
	}
}

// TestGalleryVaultRefused: vaults never become sources.
func TestGalleryVaultRefused(t *testing.T) {
	a := newTestApp(t)
	_, err := a.AddGallerySources([]GallerySourceInput{
		{MountID: vaultMountPrefix + "abc", Path: "/"},
	})
	if err == nil || !strings.Contains(err.Error(), "保险库") {
		t.Fatalf("vault source err = %v", err)
	}
}

// TestGalleryThumbnailGenerated: local drive = generated tier:
// data URL out, Generated marked, second ask served from the
// disk cache, video + HEIC get placeholders.
func TestGalleryThumbnailGenerated(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	writeTestJPEG(t, filepath.Join(dir, "big.jpg"), 800, 600)
	if err := os.WriteFile(filepath.Join(dir, "clip.mp4"), []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "phone.heic"), []byte("not heic"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := newTestApp(t)
	m := galleryTestMount(t, a, dir)
	ctx := context.Background()

	res, err := a.GalleryThumbnail(ctx, "", m.ID, "big.jpg", "big.jpg", "image", 1000, "2026-12-26T00:00:00Z", 320)
	if err != nil {
		t.Fatalf("GalleryThumbnail: %v", err)
	}
	if !res.Generated || res.Placeholder || !strings.HasPrefix(res.URL, "data:image/jpeg;base64,") {
		t.Fatalf("result = %+v", res)
	}
	if res.Width != 800 || res.Height != 600 {
		t.Fatalf("dims = %dx%d", res.Width, res.Height)
	}
	info, err := a.GalleryThumbCacheInfo()
	if err != nil || info.FileCount != 1 || info.SizeBytes == 0 {
		t.Fatalf("cache info = %+v err=%v", info, err)
	}
	// Concurrent identical asks dedupe and agree.
	var wg sync.WaitGroup
	urls := make([]string, 8)
	for i := range urls {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := a.GalleryThumbnail(ctx, "", m.ID, "big.jpg", "big.jpg", "image", 1000, "2026-12-26T00:00:00Z", 320)
			if err == nil {
				urls[i] = r.URL
			}
		}(i)
	}
	wg.Wait()
	for _, u := range urls {
		if u != res.URL {
			t.Fatal("concurrent thumbnail asks disagree")
		}
	}

	for _, tc := range []struct{ ref, name, kind string }{
		{"clip.mp4", "clip.mp4", "video"},
		{"phone.heic", "phone.heic", "image"},
	} {
		res, err := a.GalleryThumbnail(ctx, "", m.ID, tc.ref, tc.name, tc.kind, 4, "2026-12-26T00:00:00Z", 320)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !res.Placeholder || res.URL != "" {
			t.Fatalf("%s result = %+v, want placeholder", tc.name, res)
		}
	}

	if _, err := a.ClearGalleryThumbCache(); err != nil {
		t.Fatal(err)
	}
	if info, _ := a.GalleryThumbCacheInfo(); info.FileCount != 0 {
		t.Fatalf("cache after clear = %+v", info)
	}
}

// TestGalleryThumbTrimLRU: accounting is in memory (built
// once at startup, maintained on write); over-cap batch
// eviction goes to 90% of cap, oldest first. Legacy flat
// files and .part leftovers are cleared at init.
func TestGalleryThumbTrimLRU(t *testing.T) {
	dir := t.TempDir()
	bucket := filepath.Join(dir, "gal-x")
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	// Current-version cache (marker present; pre-version
	// purge is TestGalleryThumbCacheVersioned).
	_ = os.WriteFile(filepath.Join(dir, galleryThumbVersionMarker), []byte("v2\n"), 0o644)
	// Legacy flat file + crash leftover.
	_ = os.WriteFile(filepath.Join(dir, "legacy.img"), make([]byte, 50), 0o644)
	_ = os.WriteFile(filepath.Join(bucket, "half.img.part"), make([]byte, 50), 0o644)
	old := time.Now().Add(-time.Hour)
	for i, name := range []string{"a.img", "b.img", "c.img"} {
		p := filepath.Join(bucket, name)
		if err := os.WriteFile(p, make([]byte, 100), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := old.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	svc := &galleryThumbService{dir: dir}
	svc.initCacheDir()
	if _, err := os.Stat(filepath.Join(dir, "legacy.img")); !os.IsNotExist(err) {
		t.Fatal("legacy flat cache not invalidated")
	}
	if _, err := os.Stat(filepath.Join(bucket, "half.img.part")); !os.IsNotExist(err) {
		t.Fatal(".part leftover not cleared")
	}
	if svc.totalBytes != 300 || svc.fileCount != 3 {
		t.Fatalf("account = %d bytes %d files, want 300/3", svc.totalBytes, svc.fileCount)
	}
	// Under cap: no walk, no eviction.
	svc.trim(1000)
	if svc.fileCount != 3 {
		t.Fatal("trim under cap evicted")
	}
	// Over cap 150: batch down to 90% (135) -> only newest stays.
	svc.trim(150)
	if _, err := os.Stat(filepath.Join(bucket, "a.img")); !os.IsNotExist(err) {
		t.Fatal("oldest thumb not evicted")
	}
	if _, err := os.Stat(filepath.Join(bucket, "c.img")); err != nil {
		t.Fatal("newest thumb evicted")
	}
	if svc.totalBytes != 100 || svc.fileCount != 1 {
		t.Fatalf("account after trim = %d/%d, want 100/1", svc.totalBytes, svc.fileCount)
	}
}

// TestEXIFOrientationAndThumb: a synthetic EXIF block with
// orientation 6 and an embedded thumbnail parses; garbage
// yields orientation 1 and no thumbnail.
func TestEXIFOrientationAndThumb(t *testing.T) {
	thumb := []byte{0xff, 0xd8, 0xff, 0xd9}
	// TIFF little-endian: header 8, IFD0 at 8 (1 entry:
	// orientation=6), next IFD at 26 (2 entries: 0x0201/0x0202),
	// thumbnail bytes after IFD1 at 26+2+24+4=56.
	tiff := make([]byte, 56)
	copy(tiff, "II")
	tiff[2] = 42
	tiff[4] = 8 // IFD0 offset
	tiff[8] = 1 // 1 entry
	// entry: tag 0x0112, type 3, count 1, value 6
	tiff[10] = 0x12
	tiff[11] = 0x01
	tiff[12] = 3
	tiff[14] = 1
	tiff[18] = 6
	tiff[22] = 26 // next IFD offset
	tiff[26] = 2  // 2 entries
	// 0x0201 = 56
	tiff[28] = 0x01
	tiff[29] = 0x02
	tiff[30] = 4
	tiff[32] = 1
	tiff[36] = 56
	// 0x0202 = len(thumb)
	tiff[40] = 0x02
	tiff[41] = 0x02
	tiff[42] = 4
	tiff[44] = 1
	tiff[48] = byte(len(thumb))
	tiff = append(tiff, thumb...)

	app1 := append([]byte("Exif\x00\x00"), tiff...)
	jpegData := []byte{0xff, 0xd8, 0xff, 0xe1, byte((len(app1) + 2) >> 8), byte(len(app1) + 2)}
	jpegData = append(jpegData, app1...)
	got, orient := parseEXIFThumbnail(jpegData)
	if orient != 6 {
		t.Fatalf("orientation = %d", orient)
	}
	if !bytes.Equal(got, thumb) {
		t.Fatalf("thumb = %v", got)
	}
	if got, orient := parseEXIFThumbnail([]byte("garbage")); got != nil || orient != 1 {
		t.Fatalf("garbage = %v %d", got, orient)
	}
	// Orientation 6 swaps dimensions.
	img := image.NewRGBA(image.Rect(0, 0, 4, 2))
	if out := applyOrientation(img, 6); out.Bounds().Dx() != 2 || out.Bounds().Dy() != 4 {
		t.Fatalf("oriented bounds = %v", out.Bounds())
	}
}

// galleryStubProvider serves canned listings per dir ref and
// can fail chosen dirs (permission simulation).
type galleryStubProvider struct {
	listings map[string][]domain.Node
	failDirs map[string]bool
	opens    int
	lists    int
}

func (p *galleryStubProvider) List(_ context.Context, ref string) ([]domain.Node, error) {
	p.lists++
	if p.failDirs[ref] {
		return nil, errGalleryStubDenied
	}
	return p.listings[ref], nil
}
func (p *galleryStubProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	return domain.Node{Ref: ref}, nil
}
func (p *galleryStubProvider) OpenRead(_ context.Context, _ string) (io.ReadCloser, error) {
	p.opens++
	return io.NopCloser(strings.NewReader("not an image")), nil
}
func (p *galleryStubProvider) Upload(_ context.Context, ref string, _ io.Reader, _ int64) (domain.Node, error) {
	return domain.Node{Ref: ref}, nil
}
func (p *galleryStubProvider) Mkdir(_ context.Context, _ string) error { return nil }
func (p *galleryStubProvider) Rename(_ context.Context, _, _ string) error {
	return nil
}
func (p *galleryStubProvider) Delete(_ context.Context, _ string) error { return nil }
func (p *galleryStubProvider) Caps() domain.Caps                        { return domain.Caps{} }

var errGalleryStubDenied = errorString("403 permission denied")

type errorString string

func (e errorString) Error() string { return string(e) }

func galleryStubMount(t *testing.T, a *App, id string, kind domain.ProviderKind, p *galleryStubProvider) {
	t.Helper()
	now := time.Now().UTC()
	m := &domain.Mount{
		ID: id, DisplayName: "stub盘", Provider: kind,
		AccountID: secretIDFor(id), Status: domain.MountOK,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := a.DB.SaveMount(m, map[string]string{}); err != nil {
		t.Fatalf("SaveMount: %v", err)
	}
	a.setHandle(id, MountHandle{Mount: m, Provider: p})
}

func galleryAddAndScan(t *testing.T, a *App, mountID string) string {
	t.Helper()
	sources, err := a.AddGallerySources([]GallerySourceInput{{MountID: mountID, Path: "/"}})
	if err != nil {
		t.Fatalf("AddGallerySources: %v", err)
	}
	waitGalleryScanIdle(t, a, sources[0].ID)
	return sources[0].ID
}

func waitGalleryScanIdle(t *testing.T, a *App, sourceID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !a.galleryScans().isRunning(sourceID) {
			// One extra beat: the scan stamps the DB before
			// the running flag clears, so idle == applied.
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("gallery scan never finished")
}

func galleryRescan(t *testing.T, a *App, sourceID string) {
	t.Helper()
	row, err := a.DB.GallerySourceByID(sourceID)
	if err != nil {
		t.Fatal(err)
	}
	a.runGalleryScan(row)
}

// TestGalleryRescan189RootFiles: 天翼-style paths have no
// leading slash; a root photo's parent computed as "" once
// made the second scan delete the whole index.
func TestGalleryRescan189RootFiles(t *testing.T) {
	mt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := &galleryStubProvider{listings: map[string][]domain.Node{
		"": {
			{Ref: "a.jpg", Path: "a.jpg", Name: "a.jpg", Size: 10, ModTime: mt},
			{Ref: "dir", Path: "dir", Name: "dir", IsDir: true, Size: -1, ModTime: mt},
		},
		"dir": {
			{Ref: "dir/b.jpg", Path: "dir/b.jpg", Name: "b.jpg", Size: 10, ModTime: mt},
		},
	}}
	a := newTestApp(t)
	galleryStubMount(t, a, "mnt-189", domain.ProviderCloud189, p)
	srcID := galleryAddAndScan(t, a, "mnt-189")
	waitGalleryCount(t, a, srcID, 2)

	galleryRescan(t, a, srcID)
	if n, _ := a.DB.GalleryItemCount(srcID); n != 2 {
		t.Fatalf("after rescan count = %d, want 2 (index wiped?)", n)
	}
	page, err := a.ListGalleryItems("", 100, 0, true)
	if err != nil || page.Total != 2 {
		t.Fatalf("stream = %+v err=%v", page, err)
	}
	for _, it := range page.Items {
		if !strings.HasPrefix(it.Path, "/") {
			t.Fatalf("item path %q not canonicalised", it.Path)
		}
	}
}

// TestGalleryDriveRename: ID-based refs survive renames; the
// fingerprint must notice name/path changes or cards keep the
// old name and a renamed folder's photos get pruned.
func TestGalleryDriveRename(t *testing.T) {
	mt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := &galleryStubProvider{listings: map[string][]domain.Node{
		"root": {
			{Ref: "f1", Path: "/old.jpg", Name: "old.jpg", Size: 10, ModTime: mt},
			{Ref: "d1", Path: "/照片", Name: "照片", IsDir: true, Size: -1, ModTime: mt},
		},
		"d1": {
			{Ref: "f2", Path: "/照片/b.jpg", Name: "b.jpg", Size: 10, ModTime: mt,
				Width: 100, Height: 50, DurationSec: 0},
		},
	}}
	a := newTestApp(t)
	galleryStubMount(t, a, "mnt-drive", domain.ProviderDrive, p)
	// Root ref for the stub: AddGallerySources normalises a
	// whole-drive pick to Mount.RootRef ("" here), so key the
	// root listing under "".
	p.listings[""] = p.listings["root"]
	srcID := galleryAddAndScan(t, a, "mnt-drive")
	waitGalleryCount(t, a, srcID, 2)

	// Rename the file and the folder (same IDs/sizes/mtimes).
	p.listings[""] = []domain.Node{
		{Ref: "f1", Path: "/new.jpg", Name: "new.jpg", Size: 10, ModTime: mt},
		{Ref: "d1", Path: "/旅行", Name: "旅行", IsDir: true, Size: -1, ModTime: mt},
	}
	p.listings["d1"] = []domain.Node{
		{Ref: "f2", Path: "/旅行/b.jpg", Name: "b.jpg", Size: 10, ModTime: mt},
	}
	galleryRescan(t, a, srcID)
	page, err := a.ListGalleryItems("", 100, 0, true)
	if err != nil || page.Total != 2 {
		t.Fatalf("after rename stream = %+v err=%v", page, err)
	}
	byRef := map[string]GalleryItem{}
	for _, it := range page.Items {
		byRef[it.Ref] = it
	}
	if byRef["f1"].Name != "new.jpg" {
		t.Fatalf("renamed file card name = %q", byRef["f1"].Name)
	}
	if byRef["f2"].Path != "/旅行/b.jpg" {
		t.Fatalf("folder-rename child path = %q (pruned or stale)", byRef["f2"].Path)
	}
}

// TestGalleryScanSubfolderDenied: one unreadable subfolder
// skips with the rest indexed, and its previously indexed
// items survive a later permission loss.
func TestGalleryScanSubfolderDenied(t *testing.T) {
	mt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := &galleryStubProvider{
		listings: map[string][]domain.Node{
			"": {
				{Ref: "ok", Path: "/ok", Name: "ok", IsDir: true, Size: -1, ModTime: mt},
				{Ref: "locked", Path: "/locked", Name: "locked", IsDir: true, Size: -1, ModTime: mt},
			},
			"ok":     {{Ref: "ok/a.jpg", Path: "/ok/a.jpg", Name: "a.jpg", Size: 1, ModTime: mt}},
			"locked": {{Ref: "locked/b.jpg", Path: "/locked/b.jpg", Name: "b.jpg", Size: 1, ModTime: mt}},
		},
		failDirs: map[string]bool{"locked": true},
	}
	a := newTestApp(t)
	galleryStubMount(t, a, "mnt-x", domain.ProviderDrive, p)
	srcID := galleryAddAndScan(t, a, "mnt-x")
	waitGalleryCount(t, a, srcID, 1) // partial success, not whole-source failure

	// Permission granted, then lost again: b.jpg indexed in
	// between must not be pruned by the denied rescan.
	p.failDirs = nil
	galleryRescan(t, a, srcID)
	waitGalleryCount(t, a, srcID, 2)
	p.failDirs = map[string]bool{"locked": true}
	galleryRescan(t, a, srcID)
	if n, _ := a.DB.GalleryItemCount(srcID); n != 2 {
		t.Fatalf("denied rescan count = %d, want 2 (kept)", n)
	}
}

// TestGalleryMountDeleted: deleting a drive takes its
// gallery sources/index with it; the stream never shows a
// dead drive's photos.
func TestGalleryMountDeleted(t *testing.T) {
	mt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := &galleryStubProvider{listings: map[string][]domain.Node{
		"": {{Ref: "a.jpg", Path: "/a.jpg", Name: "a.jpg", Size: 1, ModTime: mt}},
	}}
	a := newTestApp(t)
	galleryStubMount(t, a, "mnt-del", domain.ProviderDrive, p)
	srcID := galleryAddAndScan(t, a, "mnt-del")
	waitGalleryCount(t, a, srcID, 1)

	if err := a.RemoveMount("mnt-del"); err != nil {
		t.Fatalf("RemoveMount: %v", err)
	}
	if list, _ := a.ListGallerySources(); len(list) != 0 {
		t.Fatalf("sources after mount delete = %d", len(list))
	}
	if page, _ := a.ListGalleryItems("", 100, 0, true); page.Total != 0 {
		t.Fatalf("stream after mount delete = %d", page.Total)
	}
}

// TestGalleryThumbNegativeCache: HEIC on a generated-tier
// drive placeholders without downloading the original, and
// the answer is remembered; a changed file (new size) is a
// new key and retries.
func TestGalleryThumbNegativeCache(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	p := &galleryStubProvider{listings: map[string][]domain.Node{}}
	a := newTestApp(t)
	galleryStubMount(t, a, "mnt-s3", domain.ProviderS3, p)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		res, err := a.GalleryThumbnail(ctx, "", "mnt-s3", "x.heic", "x.heic", "image", 50<<20, "2026-12-26T00:00:00Z", 320)
		if err != nil || !res.Placeholder {
			t.Fatalf("heic thumb = %+v err=%v", res, err)
		}
	}
	if p.opens != 0 {
		t.Fatalf("HEIC original downloaded %d times, want 0", p.opens)
	}
	// Undecodable JPEG: first ask downloads once, repeats are
	// served from the negative cache.
	for i := 0; i < 3; i++ {
		res, err := a.GalleryThumbnail(ctx, "", "mnt-s3", "y.jpg", "y.jpg", "image", 100, "2026-12-26T00:00:00Z", 320)
		if err != nil || !res.Placeholder {
			t.Fatalf("bad jpg thumb = %+v err=%v", res, err)
		}
	}
	// First ask: EXIF head read + full download = 2 opens;
	// repeats must add none (negative cache).
	if p.opens != 2 {
		t.Fatalf("undecodable original opens = %d, want 2 (first ask only)", p.opens)
	}
	// Changed file = new key = retry.
	if _, err := a.GalleryThumbnail(ctx, "", "mnt-s3", "y.jpg", "y.jpg", "image", 200, "2026-12-27T00:00:00Z", 320); err != nil {
		t.Fatal(err)
	}
	if p.opens != 4 {
		t.Fatalf("changed file not retried, opens = %d, want 4", p.opens)
	}
}

// galleryStubThumber adds a native thumbnail link to the stub.
type galleryStubThumber struct {
	*galleryStubProvider
	url   string
	calls int
}

func (p *galleryStubThumber) Thumbnail(_ context.Context, _ string) (string, error) {
	p.calls++
	return p.url, nil
}

// TestGalleryNativeThumbDownloadedToCache: a native link is
// downloaded into the source bucket once; the next ask is a
// disk hit (provider not re-asked, link not re-fetched), so
// an expired link / offline still shows the cover. Removing
// the source deletes its bucket and the usage drops.
func TestGalleryNativeThumbDownloadedToCache(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var imgBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 40, 30))
	if err := jpeg.Encode(&imgBuf, img, nil); err != nil {
		t.Fatal(err)
	}
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(imgBuf.Bytes())
	}))
	defer srv.Close()

	mt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	stub := &galleryStubProvider{listings: map[string][]domain.Node{
		"": {{Ref: "a.jpg", Path: "/a.jpg", Name: "a.jpg", Size: 10, ModTime: mt}},
	}}
	th := &galleryStubThumber{galleryStubProvider: stub, url: srv.URL + "/thumb.jpg"}
	a := newTestApp(t)
	now := time.Now().UTC()
	m := &domain.Mount{ID: "mnt-od", DisplayName: "od", Provider: domain.ProviderOneDrive,
		AccountID: secretIDFor("mnt-od"), Status: domain.MountOK, CreatedAt: now, UpdatedAt: now}
	if err := a.DB.SaveMount(m, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	a.setHandle(m.ID, MountHandle{Mount: m, Provider: th})
	srcID := galleryAddAndScan(t, a, m.ID)
	waitGalleryCount(t, a, srcID, 1)

	ctx := context.Background()
	for i := 0; i < 2; i++ {
		res, err := a.GalleryThumbnail(ctx, srcID, m.ID, "a.jpg", "a.jpg", "image", 10, mt.Format(time.RFC3339), 320)
		if err != nil || res.Placeholder || !strings.HasPrefix(res.URL, "data:image/jpeg;base64,") {
			t.Fatalf("native thumb %d = %+v err=%v", i, res, err)
		}
	}
	if th.calls != 1 || hits != 1 {
		t.Fatalf("provider calls=%d link hits=%d, want 1/1 (disk hit second time)", th.calls, hits)
	}
	info, err := a.GalleryThumbCacheInfo()
	if err != nil || info.FileCount != 1 || len(info.Sources) != 1 || info.Sources[0].FileCount != 1 {
		t.Fatalf("cache info = %+v err=%v", info, err)
	}
	if err := a.RemoveGallerySource(srcID); err != nil {
		t.Fatal(err)
	}
	info, _ = a.GalleryThumbCacheInfo()
	if info.FileCount != 0 || info.SizeBytes != 0 || len(info.Sources) != 0 {
		t.Fatalf("cache after source remove = %+v", info)
	}
}

// TestGalleryFreshnessAndInvalidation: a stale source
// rescans on gallery entry (fresh one does not, running one
// is not duplicated), and a file whose size changed loses
// its cached thumbnail in the scan.
func TestGalleryFreshnessAndInvalidation(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	mt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := &galleryStubProvider{listings: map[string][]domain.Node{
		"": {{Ref: "a.jpg", Path: "/a.jpg", Name: "a.jpg", Size: 10, ModTime: mt}},
	}}
	a := newTestApp(t)
	galleryStubMount(t, a, "mnt-fresh", domain.ProviderDrive, p)
	srcID := galleryAddAndScan(t, a, "mnt-fresh")
	waitGalleryCount(t, a, srcID, 1)

	// Fresh: no rescan.
	lists := p.lists
	if err := a.MaybeRefreshGallerySources(); err != nil {
		t.Fatal(err)
	}
	if p.lists != lists {
		t.Fatal("fresh source rescanned")
	}
	// Stale: rescans once; while marked running, a second
	// freshness call does not start another.
	if _, err := a.DB.SQL.Exec(`UPDATE gallery_sources SET last_scan_at = ? WHERE id = ?`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), srcID); err != nil {
		t.Fatal(err)
	}
	// Seed a cached thumb for the old version.
	svc, err := a.galleryThumbs()
	if err != nil {
		t.Fatal(err)
	}
	bucket := galleryThumbBucket(srcID)
	oldKey := galleryThumbKey("mnt-fresh", "a.jpg", 10, mt.Format(time.RFC3339), 320)
	svc.writeCache(a, bucket, oldKey, []byte("old-thumb"))
	// File changes size on the drive.
	p.listings[""] = []domain.Node{
		{Ref: "a.jpg", Path: "/a.jpg", Name: "a.jpg", Size: 99, ModTime: mt},
	}
	if err := a.MaybeRefreshGallerySources(); err != nil {
		t.Fatal(err)
	}
	waitGalleryScanIdle(t, a, srcID)
	if p.lists <= lists {
		t.Fatal("stale source did not rescan")
	}
	if _, err := os.Stat(svc.cachePath(bucket, oldKey)); !os.IsNotExist(err) {
		t.Fatal("changed file's old thumbnail not invalidated")
	}
	// Mutual exclusion: hold the running flag, freshness
	// must not start a duplicate scan.
	if _, err := a.DB.SQL.Exec(`UPDATE gallery_sources SET last_scan_at = ? WHERE id = ?`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), srcID); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.galleryScans().tryStart(srcID); !ok {
		t.Fatal("tryStart failed")
	}
	lists = p.lists
	if err := a.MaybeRefreshGallerySources(); err != nil {
		t.Fatal(err)
	}
	a.galleryScans().done(srcID)
	if p.lists != lists {
		t.Fatal("duplicate scan started while one running")
	}
}

// TestGalleryShowVideosFilter: the 展示视频 switch off drops
// videos from stream + total together, and source counts split
// image/video so header/chips/cards agree.
func TestGalleryShowVideosFilter(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	writeTestJPEG(t, filepath.Join(dir, "a.jpg"), 64, 48)
	if err := os.WriteFile(filepath.Join(dir, "clip.mp4"), []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := newTestApp(t)
	m := galleryTestMount(t, a, dir)
	sources, err := a.AddGallerySources([]GallerySourceInput{{MountID: m.ID, Path: "/"}})
	if err != nil {
		t.Fatal(err)
	}
	waitGalleryCount(t, a, sources[0].ID, 2)

	list, err := a.ListGallerySources()
	if err != nil || len(list) != 1 {
		t.Fatalf("sources = %+v err=%v", list, err)
	}
	if list[0].ItemCount != 2 || list[0].ImageCount != 1 || list[0].VideoCount != 1 {
		t.Fatalf("counts = total %d image %d video %d", list[0].ItemCount, list[0].ImageCount, list[0].VideoCount)
	}
	if page, _ := a.ListGalleryItems("", 100, 0, false); page.Total != 1 || len(page.Items) != 1 || page.Items[0].Kind != "image" {
		t.Fatalf("videos-off page = %+v", page)
	}
	// Setting round-trips, default on.
	st, err := a.GetSettings()
	if err != nil || !st.GalleryShowVideos {
		t.Fatalf("default showVideos = %v err=%v", st.GalleryShowVideos, err)
	}
	st.GalleryShowVideos = false
	if err := a.SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	if st2, _ := a.GetSettings(); st2.GalleryShowVideos {
		t.Fatal("showVideos did not persist off")
	}
}

// TestGalleryThumbWidthTiers pins the 320/640/960 snap: a
// Retina card asking 600 gets 640, a large card asking >800
// gets 960, small asks stay 320.
func TestGalleryThumbWidthTiers(t *testing.T) {
	for _, tc := range []struct{ in, want int }{
		{0, 320}, {200, 320}, {320, 320}, {400, 320},
		{401, 640}, {600, 640}, {640, 640}, {800, 640},
		{801, 960}, {960, 960}, {1600, 960},
	} {
		if got := galleryThumbWidth(tc.in); got != tc.want {
			t.Fatalf("galleryThumbWidth(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// TestEXIFThumbUsableByTier: a 320px embedded thumb serves
// the 320 tier but must not be stretched over 640/960.
func TestEXIFThumbUsableByTier(t *testing.T) {
	for _, tc := range []struct {
		w, h, orient, width int
		want                bool
	}{
		{320, 240, 1, 320, true},
		{320, 240, 1, 640, false},
		{160, 120, 1, 320, false},
		{960, 720, 1, 960, true},
		// Orientation 6 swaps axes: stored 240x320 displays
		// 320 wide.
		{240, 320, 6, 320, true},
		{240, 320, 6, 640, false},
		{240, 320, 1, 320, false},
	} {
		if got := exifThumbUsable(tc.w, tc.h, tc.orient, tc.width); got != tc.want {
			t.Fatalf("exifThumbUsable(%d,%d,%d,%d) = %v, want %v",
				tc.w, tc.h, tc.orient, tc.width, got, tc.want)
		}
	}
}

// galleryStubSizedThumber records the widths the gallery
// asks for; sized links point at /t<width>, the plain link
// at /plain.jpg.
type galleryStubSizedThumber struct {
	*galleryStubProvider
	base       string
	widths     []int
	plainCalls int
	badSized   bool
}

func (p *galleryStubSizedThumber) Thumbnail(_ context.Context, _ string) (string, error) {
	p.plainCalls++
	return p.base + "/plain.jpg", nil
}

func (p *galleryStubSizedThumber) ThumbnailSized(_ context.Context, _ string, width int) (string, error) {
	p.widths = append(p.widths, width)
	if p.badSized {
		return p.base + "/bad", nil
	}
	return fmt.Sprintf("%s/t%d.jpg", p.base, width), nil
}

func gallerySizedMount(t *testing.T, a *App, p *galleryStubSizedThumber) string {
	t.Helper()
	now := time.Now().UTC()
	m := &domain.Mount{ID: "mnt-sized", DisplayName: "od", Provider: domain.ProviderOneDrive,
		AccountID: secretIDFor("mnt-sized"), Status: domain.MountOK, CreatedAt: now, UpdatedAt: now}
	if err := a.DB.SaveMount(m, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	a.setHandle(m.ID, MountHandle{Mount: m, Provider: p})
	return m.ID
}

// TestGalleryNativeThumbSizedByTier: the gallery passes the
// snapped tier to ThumbnailSized, and tiers never share a
// memory/disk cache entry (a 320 link must not answer 960).
func TestGalleryNativeThumbSizedByTier(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var imgBuf bytes.Buffer
	if err := jpeg.Encode(&imgBuf, image.NewRGBA(image.Rect(0, 0, 40, 30)), nil); err != nil {
		t.Fatal(err)
	}
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits[r.URL.Path]++
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(imgBuf.Bytes())
	}))
	defer srv.Close()

	stub := &galleryStubSizedThumber{
		galleryStubProvider: &galleryStubProvider{listings: map[string][]domain.Node{}},
		base:                srv.URL,
	}
	a := newTestApp(t)
	mountID := gallerySizedMount(t, a, stub)
	ctx := context.Background()
	mt := "2026-12-26T00:00:00Z"
	// 600 (Retina 300px card) snaps to 640; 1000 to 960;
	// repeating 600 is a disk hit with no new provider ask.
	for _, width := range []int{600, 1000, 600} {
		res, err := a.GalleryThumbnail(ctx, "", mountID, "a.jpg", "a.jpg", "image", 10, mt, width)
		if err != nil || res.Placeholder || !strings.HasPrefix(res.URL, "data:image/jpeg;base64,") {
			t.Fatalf("width %d: %+v err=%v", width, res, err)
		}
	}
	if fmt.Sprint(stub.widths) != "[640 960]" || stub.plainCalls != 0 {
		t.Fatalf("sized widths=%v plain=%d, want [640 960]/0", stub.widths, stub.plainCalls)
	}
	if hits["/t640.jpg"] != 1 || hits["/t960.jpg"] != 1 || hits["/plain.jpg"] != 0 {
		t.Fatalf("link hits = %v", hits)
	}
	if info, err := a.GalleryThumbCacheInfo(); err != nil || info.FileCount != 2 {
		t.Fatalf("cache info = %+v err=%v, want 2 tier files", info, err)
	}
}

// TestGalleryNativeThumbSizedFallbackNotCached: a sized link
// that will not download falls back to the plain link for
// display, but the small image is NOT cached under the
// tier's key — the next ask retries the sized link.
func TestGalleryNativeThumbSizedFallbackNotCached(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	stub := &galleryStubSizedThumber{
		galleryStubProvider: &galleryStubProvider{listings: map[string][]domain.Node{}},
		base:                srv.URL,
		badSized:            true,
	}
	a := newTestApp(t)
	mountID := gallerySizedMount(t, a, stub)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		res, err := a.GalleryThumbnail(ctx, "", mountID, "a.jpg", "a.jpg", "image", 10,
			"2026-12-26T00:00:00Z", 960)
		if err != nil || res.URL != srv.URL+"/plain.jpg" {
			t.Fatalf("ask %d: %+v err=%v, want plain link", i, res, err)
		}
	}
	if len(stub.widths) != 2 {
		t.Fatalf("sized asks = %v, want retry on second entry", stub.widths)
	}
	if info, err := a.GalleryThumbCacheInfo(); err != nil || info.FileCount != 0 {
		t.Fatalf("cache info = %+v err=%v, want nothing cached", info, err)
	}
}

// TestGalleryThumbCacheVersioned: cache keys carry a
// version, so an old build's small (220/320px) image can
// never hash to a new tier's filename; initCacheDir
// purges the orphaned pre-version files once and keeps
// current-version ones.
func TestGalleryThumbCacheVersioned(t *testing.T) {
	// The v1 key formula (no version) must differ from v2
	// for every tier, including 320 where the old small
	// image used to collide.
	for _, w := range []int{320, 640, 960} {
		if galleryThumbKey("m", "a.jpg", 10, "2026-12-01T00:00:00Z", w) ==
			galleryThumbKey("m", "a.jpg", 10, "2026-12-01T00:00:00Z", 220) {
			t.Fatalf("tier %d key collides with old 220 key", w)
		}
	}
	dir := t.TempDir()
	bucket := filepath.Join(dir, "src1")
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	oldImg := filepath.Join(bucket, "oldkey.img")
	oldNeg := filepath.Join(bucket, "oldkey.neg")
	if err := os.WriteFile(oldImg, []byte("blurry"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldNeg, []byte("no"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := &galleryThumbService{dir: dir}
	svc.initCacheDir()
	for _, p := range []string{oldImg, oldNeg} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("pre-version cache file %s not purged", p)
		}
	}
	if svc.fileCount != 0 || svc.totalBytes != 0 {
		t.Fatalf("account after purge = %d files %d bytes, want 0/0", svc.fileCount, svc.totalBytes)
	}
	// A current-version file survives the next init (marker
	// present), and is accounted.
	newImg := filepath.Join(bucket, galleryThumbKey("m", "a.jpg", 10, "t", 640)+".img")
	if err := os.WriteFile(newImg, []byte("sharp"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc2 := &galleryThumbService{dir: dir}
	svc2.initCacheDir()
	if _, err := os.Stat(newImg); err != nil {
		t.Fatalf("current-version cache purged: %v", err)
	}
	if svc2.fileCount != 1 || svc2.totalBytes != 5 {
		t.Fatalf("account = %d files %d bytes, want 1/5", svc2.fileCount, svc2.totalBytes)
	}
}

// TestGalleryNativeMemoryKeyIncludesFileVersion: the
// in-memory native-link cache is keyed by size+modTime
// (and tier), so a photo replaced at the same path does
// not keep showing the old image for the TTL.
func TestGalleryNativeMemoryKeyIncludesFileVersion(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var imgBuf bytes.Buffer
	if err := jpeg.Encode(&imgBuf, image.NewRGBA(image.Rect(0, 0, 40, 30)), nil); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(imgBuf.Bytes())
	}))
	defer srv.Close()
	th := &galleryStubThumber{
		galleryStubProvider: &galleryStubProvider{listings: map[string][]domain.Node{}},
		url:                 srv.URL + "/thumb.jpg",
	}
	a := newTestApp(t)
	svc, err := a.galleryThumbs()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	call := func(size int64, modTime string, width int) {
		t.Helper()
		key := galleryThumbKey("mnt-od", "a.jpg", size, modTime, width)
		if _, err := svc.nativeURLCached(ctx, a, th, "_shared", "mnt-od", "a.jpg",
			size, modTime, width, key); err != nil {
			t.Fatal(err)
		}
	}
	call(10, "2026-12-01T00:00:00Z", 320)
	call(10, "2026-12-01T00:00:00Z", 320) // memory hit
	if th.calls != 1 {
		t.Fatalf("provider calls = %d, want 1 (memory hit)", th.calls)
	}
	call(99, "2026-12-01T00:00:00Z", 320) // replaced photo, new size
	call(99, "2026-12-02T00:00:00Z", 320) // new modTime
	call(99, "2026-12-02T00:00:00Z", 640) // higher tier
	if th.calls != 4 {
		t.Fatalf("provider calls = %d, want 4 (size/modTime/tier each re-mint)", th.calls)
	}
}

// TestGallerySourceOverlapRefused: whole drive over an
// existing folder, child under an existing parent, and
// parent+child in one batch are all refused with both names
// in the error; siblings and exact re-adds still work, and a
// refused batch stores nothing.
func TestGallerySourceOverlapRefused(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	for _, sub := range []string{"照片/2026", "照片备份", "其他/子"} {
		writeTestJPEG(t, filepath.Join(dir, sub, "a.jpg"), 16, 16)
	}
	a := newTestApp(t)
	m := galleryTestMount(t, a, dir)
	if _, err := a.AddGallerySources([]GallerySourceInput{
		{MountID: m.ID, Ref: "照片", Path: "/照片"},
	}); err != nil {
		t.Fatalf("add folder source: %v", err)
	}
	// Whole drive over the existing folder.
	_, err := a.AddGallerySources([]GallerySourceInput{{MountID: m.ID, Path: "/"}})
	if err == nil || !strings.Contains(err.Error(), "整个网盘") ||
		!strings.Contains(err.Error(), "照片") || !strings.Contains(err.Error(), "重叠") {
		t.Fatalf("whole-over-folder err = %v", err)
	}
	// Child under the existing parent.
	_, err = a.AddGallerySources([]GallerySourceInput{
		{MountID: m.ID, Ref: "照片/2026", Path: "/照片/2026"},
	})
	if err == nil || !strings.Contains(err.Error(), "照片/2026") {
		t.Fatalf("child-under-parent err = %v", err)
	}
	// Sibling with a shared name prefix is not overlap.
	if _, err := a.AddGallerySources([]GallerySourceInput{
		{MountID: m.ID, Ref: "照片备份", Path: "/照片备份"},
	}); err != nil {
		t.Fatalf("sibling source refused: %v", err)
	}
	// Exact re-add dedupes instead of erroring.
	again, err := a.AddGallerySources([]GallerySourceInput{
		{MountID: m.ID, Ref: "照片", Path: "/照片"},
	})
	if err != nil || len(again) != 1 {
		t.Fatalf("exact re-add = %+v err=%v", again, err)
	}
	if list, _ := a.ListGallerySources(); len(list) != 2 {
		t.Fatalf("sources = %d, want 2", len(list))
	}
	// Parent+child in one batch: refused whole, nothing stored.
	_, err = a.AddGallerySources([]GallerySourceInput{
		{MountID: m.ID, Ref: "其他", Path: "/其他"},
		{MountID: m.ID, Ref: "其他/子", Path: "/其他/子"},
	})
	if err == nil || !strings.Contains(err.Error(), "其他/子") {
		t.Fatalf("batch parent+child err = %v", err)
	}
	if list, _ := a.ListGallerySources(); len(list) != 2 {
		t.Fatalf("refused batch stored sources: %d", len(list))
	}
}

// galleryBlockingProvider blocks List until the scan context
// is cancelled (remove-during-scan simulation).
type galleryBlockingProvider struct {
	galleryStubProvider
	entered chan struct{}
	once    sync.Once
}

func (p *galleryBlockingProvider) List(ctx context.Context, _ string) ([]domain.Node, error) {
	p.once.Do(func() { close(p.entered) })
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestGalleryRemoveDuringScan: removing a source mid-scan
// stops the scan, publishes no scan-done/failed Toast, leaves
// no orphan index, and the thumbnail bucket cannot be
// recreated afterwards (Settings shows no dead source).
func TestGalleryRemoveDuringScan(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	a := newTestApp(t)
	p := &galleryBlockingProvider{
		galleryStubProvider: galleryStubProvider{listings: map[string][]domain.Node{}},
		entered:             make(chan struct{}),
	}
	now := time.Now().UTC()
	m := &domain.Mount{ID: "mnt-block", DisplayName: "慢盘", Provider: domain.ProviderDrive,
		AccountID: secretIDFor("mnt-block"), Status: domain.MountOK, CreatedAt: now, UpdatedAt: now}
	if err := a.DB.SaveMount(m, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	a.setHandle(m.ID, MountHandle{Mount: m, Provider: p})
	events := a.Events().Subscribe()
	defer a.Events().Unsubscribe(events)
	sources, err := a.AddGallerySources([]GallerySourceInput{{MountID: m.ID, Path: "/"}})
	if err != nil {
		t.Fatal(err)
	}
	srcID := sources[0].ID
	select {
	case <-p.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("scan never entered List")
	}
	if err := a.RemoveGallerySource(srcID); err != nil {
		t.Fatalf("RemoveGallerySource: %v", err)
	}
	waitGalleryScanIdle(t, a, srcID)
	// No scan outcome Toast for the removed source.
	deadline := time.After(300 * time.Millisecond)
drain:
	for {
		select {
		case ev := <-events:
			if ev.JobID == "gallery:"+srcID &&
				(ev.Type == EventGalleryScanDone || ev.Type == EventGalleryScanFailed) {
				t.Fatalf("removed source published %s: %s", ev.Type, ev.Message)
			}
		case <-deadline:
			break drain
		}
	}
	if list, _ := a.ListGallerySources(); len(list) != 0 {
		t.Fatalf("sources after remove = %d", len(list))
	}
	if items, _ := a.DB.ListGalleryItemsBySource(srcID); len(items) != 0 {
		t.Fatalf("orphan index rows = %d", len(items))
	}
	if dirs, _ := a.DB.GalleryDirs(srcID); len(dirs) != 0 {
		t.Fatalf("orphan dir rows = %d", len(dirs))
	}
	// A late thumbnail ask / write cannot resurrect the bucket.
	res, err := a.GalleryThumbnail(context.Background(), srcID, m.ID, "a.jpg", "a.jpg",
		"image", 10, "2026-12-26T00:00:00Z", 320)
	if err != nil || !res.Placeholder {
		t.Fatalf("thumb for removed source = %+v err=%v", res, err)
	}
	svc, err := a.galleryThumbs()
	if err != nil {
		t.Fatal(err)
	}
	svc.writeCache(a, galleryThumbBucket(srcID), "latekey", []byte("x"))
	info, err := a.GalleryThumbCacheInfo()
	if err != nil || info.FileCount != 0 || len(info.Sources) != 0 {
		t.Fatalf("cache info after remove = %+v err=%v", info, err)
	}
	// An orphan bucket left by an older build is pruned by the
	// settings read instead of listed as a dead source.
	orphan := filepath.Join(svc.dir, "gal-orphan")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "x.img"), []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err = a.GalleryThumbCacheInfo()
	if err != nil || len(info.Sources) != 0 {
		t.Fatalf("orphan bucket listed: %+v err=%v", info, err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("orphan bucket not pruned")
	}
}

// galleryFailThumber: native thumbnail always fails with err.
type galleryFailThumber struct {
	*galleryStubProvider
	err   error
	calls int
}

func (p *galleryFailThumber) Thumbnail(_ context.Context, _ string) (string, error) {
	p.calls++
	return "", p.err
}

// TestGalleryThumbPlaceholderReasons: auth/network failures
// are retryable placeholders with the reason named and no
// negative marker; a broken file is definitive, keeps its
// reason, and a rescan clears the marker so it retries.
func TestGalleryThumbPlaceholderReasons(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ctx := context.Background()
	mt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	// Auth-expired native video: reason auth, retried next ask.
	a := newTestApp(t)
	th := &galleryFailThumber{
		galleryStubProvider: &galleryStubProvider{listings: map[string][]domain.Node{}},
		err:                 errorString("401 unauthorized: token expired"),
	}
	now := time.Now().UTC()
	m := &domain.Mount{ID: "mnt-auth", DisplayName: "od", Provider: domain.ProviderOneDrive,
		AccountID: secretIDFor("mnt-auth"), Status: domain.MountOK, CreatedAt: now, UpdatedAt: now}
	if err := a.DB.SaveMount(m, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	a.setHandle(m.ID, MountHandle{Mount: m, Provider: th})
	for i := 0; i < 2; i++ {
		res, err := a.GalleryThumbnail(ctx, "", m.ID, "clip.mp4", "clip.mp4", "video",
			10, mt.Format(time.RFC3339), 320)
		if err != nil || !res.Placeholder || res.Reason != "auth" {
			t.Fatalf("auth video thumb = %+v err=%v", res, err)
		}
	}
	if th.calls != 2 {
		t.Fatalf("auth placeholder was negative-cached: calls=%d", th.calls)
	}

	// Broken image on a generated-tier drive: reason broken,
	// marker remembers it, rescan clears the marker.
	p := &galleryStubProvider{listings: map[string][]domain.Node{
		"": {{Ref: "bad.jpg", Path: "/bad.jpg", Name: "bad.jpg", Size: 100, ModTime: mt}},
	}}
	galleryStubMount(t, a, "mnt-broken", domain.ProviderS3, p)
	srcID := galleryAddAndScan(t, a, "mnt-broken")
	res, err := a.GalleryThumbnail(ctx, srcID, "mnt-broken", "bad.jpg", "bad.jpg", "image",
		100, mt.Format(time.RFC3339), 320)
	if err != nil || !res.Placeholder || res.Reason != "broken" {
		t.Fatalf("broken thumb = %+v err=%v", res, err)
	}
	opens := p.opens
	res, _ = a.GalleryThumbnail(ctx, srcID, "mnt-broken", "bad.jpg", "bad.jpg", "image",
		100, mt.Format(time.RFC3339), 320)
	if res.Reason != "broken" || p.opens != opens {
		t.Fatalf("negative marker lost reason or re-downloaded: %+v opens=%d", res, p.opens)
	}
	row, err := a.DB.GallerySourceByID(srcID)
	if err != nil {
		t.Fatal(err)
	}
	a.runGalleryScan(row) // rescan: markers cleared
	if _, err := a.GalleryThumbnail(ctx, srcID, "mnt-broken", "bad.jpg", "bad.jpg", "image",
		100, mt.Format(time.RFC3339), 320); err != nil {
		t.Fatal(err)
	}
	if p.opens <= opens {
		t.Fatal("rescan did not clear the negative marker (no retry)")
	}
}
