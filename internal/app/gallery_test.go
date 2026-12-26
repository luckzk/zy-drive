// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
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

	page, err := a.ListGalleryItems("", 100, 0)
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
	if page, _ := a.ListGalleryItems("", 100, 0); page.Total != 0 {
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
	page, _ = a.ListGalleryItems("", 100, 0)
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

// TestGalleryThumbTrimLRU: over-cap cache evicts oldest first.
func TestGalleryThumbTrimLRU(t *testing.T) {
	dir := t.TempDir()
	svc := &galleryThumbService{dir: dir}
	old := time.Now().Add(-time.Hour)
	for i, name := range []string{"a.img", "b.img", "c.img"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, 100), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := old.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	svc.trim(150)
	if _, err := os.Stat(filepath.Join(dir, "a.img")); !os.IsNotExist(err) {
		t.Fatal("oldest thumb not evicted")
	}
	if _, err := os.Stat(filepath.Join(dir, "c.img")); err != nil {
		t.Fatal("newest thumb evicted")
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
