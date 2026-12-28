// SPDX-License-Identifier: MPL-2.0
package app

// Regression tests for the 2026-12-28 backend audit batch:
// per-account lock identity, preview-cache case-only rename,
// gallery negative-cache guards, bucket tombstone atomicity,
// source remove/add atomicity, image-host claim safety,
// exit counting, PauseAll copy, ResetFPData honesty, and
// gallery source-path refresh on full scan.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// saveMountWithCreds persists a mount row + encrypted
// credential blob the way AddMount does, so identity-bearing
// code paths (account lock) see the real shape.
func saveMountWithCreds(t *testing.T, a *App, m *domain.Mount, cfg map[string]string, creds mountCredentials) {
	t.Helper()
	if cfg == nil {
		cfg = map[string]string{}
	}
	if err := a.DB.SaveMount(m, cfg); err != nil {
		t.Fatalf("SaveMount %s: %v", m.ID, err)
	}
	if creds.empty() {
		return
	}
	plain, err := json.Marshal(creds)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := a.secrets.Encrypt(plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.DB.SaveSecret(m.AccountID, ct); err != nil {
		t.Fatalf("SaveSecret %s: %v", m.ID, err)
	}
}

func TestAccountLockKeyIdentity(t *testing.T) {
	// Same refresh token on two mounts = one account, one lock.
	k1 := accountLockKey(domain.ProviderDropbox, nil, mountCredentials{RefreshToken: "tok-A"})
	k2 := accountLockKey(domain.ProviderDropbox, nil, mountCredentials{RefreshToken: "tok-A"})
	if k1 != k2 {
		t.Fatalf("same refresh token keys differ: %q vs %q", k1, k2)
	}
	// Different token = different account.
	if k3 := accountLockKey(domain.ProviderDropbox, nil, mountCredentials{RefreshToken: "tok-B"}); k3 == k1 {
		t.Fatal("different refresh tokens share a lock key")
	}
	// The key never carries the identity itself.
	if strings.Contains(k1, "tok-A") {
		t.Fatalf("lock key leaks the token: %q", k1)
	}
	// 189 personal + family: same login, different sessions.
	personal := accountLockKey(domain.ProviderCloud189,
		map[string]string{"cloud189_login_name": "User@Example.com"},
		mountCredentials{Cloud189SessionKey: "sess-1"})
	family := accountLockKey(domain.ProviderCloud189,
		map[string]string{"cloud189_login_name": "user@example.com"},
		mountCredentials{Cloud189SessionKey: "sess-2", RefreshToken: "other"})
	if personal != family {
		t.Fatal("189 personal/family mounts of one login must share the lock")
	}
	// MEGA email identity, case-insensitive.
	m1 := accountLockKey(domain.ProviderMega, map[string]string{"mega_email": "A@B.com"}, mountCredentials{MegaSession: "s1"})
	m2 := accountLockKey(domain.ProviderMega, map[string]string{"mega_email": "a@b.com"}, mountCredentials{MegaSession: "s2"})
	if m1 != m2 {
		t.Fatal("MEGA mounts of one email must share the lock")
	}
	// S3: same access key on different endpoints is not one account.
	s1 := accountLockKey(domain.ProviderS3, map[string]string{"endpoint": "https://a.example"}, mountCredentials{AccessKey: "AK"})
	s2 := accountLockKey(domain.ProviderS3, map[string]string{"endpoint": "https://b.example"}, mountCredentials{AccessKey: "AK"})
	if s1 == s2 {
		t.Fatal("S3 access key on different endpoints must not share the lock")
	}
	// No identity: one shared lock per provider kind.
	u1 := accountLockKey(domain.ProviderDrive, nil, mountCredentials{})
	u2 := accountLockKey(domain.ProviderDrive, nil, mountCredentials{})
	u3 := accountLockKey(domain.ProviderBox, nil, mountCredentials{})
	if u1 != u2 || u1 == u3 {
		t.Fatalf("unidentified fallback = %q %q %q", u1, u2, u3)
	}
}

// concQuotaProvider records peak Quota concurrency.
type concQuotaProvider struct {
	stubProvider
	cur  *atomic.Int32
	peak *atomic.Int32
}

func (p concQuotaProvider) Quota(context.Context) (int64, int64, error) {
	n := p.cur.Add(1)
	for {
		old := p.peak.Load()
		if n <= old || p.peak.CompareAndSwap(old, n) {
			break
		}
	}
	time.Sleep(150 * time.Millisecond)
	p.cur.Add(-1)
	return 1, 10, nil
}

func TestMountQuotasSameAccountSerialises(t *testing.T) {
	a := newTestApp(t)
	now := time.Now().UTC()
	var cur, peak atomic.Int32
	prov := concQuotaProvider{cur: &cur, peak: &peak}
	for _, id := range []string{"m-a1", "m-a2"} {
		m := &domain.Mount{ID: id, DisplayName: id, Provider: domain.ProviderDropbox,
			AccountID: secretIDFor(id), Status: domain.MountOK, CreatedAt: now, UpdatedAt: now}
		// One account added twice: same refresh token.
		saveMountWithCreds(t, a, m, nil, mountCredentials{RefreshToken: "shared-token"})
		a.mounts[id] = MountHandle{Mount: m, Provider: prov}
	}
	quotas := a.MountQuotas(context.Background())
	for _, q := range quotas {
		if q.Error != "" {
			t.Fatalf("quota %s error %q", q.MountID, q.Error)
		}
	}
	if peak.Load() != 1 {
		t.Fatalf("same-account quota probes ran %d-way concurrent, want serial", peak.Load())
	}
}

func TestMountQuotasAccountLockWaitBounded(t *testing.T) {
	a := newTestApp(t)
	now := time.Now().UTC()
	m := &domain.Mount{ID: "m-held", DisplayName: "held", Provider: domain.ProviderDropbox,
		AccountID: secretIDFor("m-held"), Status: domain.MountOK, CreatedAt: now, UpdatedAt: now}
	saveMountWithCreds(t, a, m, nil, mountCredentials{RefreshToken: "held-token"})
	a.mounts[m.ID] = MountHandle{Mount: m, Provider: concQuotaProvider{cur: &atomic.Int32{}, peak: &atomic.Int32{}}}

	// Hold the account lock as a hung same-account build would.
	release, ok := acquireAccountLock(a.mountAccountLockKey(m, nil), time.Second)
	if !ok {
		t.Fatal("could not take the account lock for the test")
	}
	defer release()
	old := quotaAccountLockWait
	quotaAccountLockWait = 60 * time.Millisecond
	defer func() { quotaAccountLockWait = old }()

	start := time.Now()
	quotas := a.MountQuotas(context.Background())
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("MountQuotas blocked %s behind a held account lock", took)
	}
	if len(quotas) != 1 || !strings.Contains(quotas[0].Error, "同账号") {
		t.Fatalf("quotas = %+v, want a retryable same-account error", quotas)
	}
}

// firstBuildBlocksFactory blocks the first provider build
// until released; later builds return at once and record
// when they started.
type firstBuildBlocksFactory struct {
	release   chan struct{}
	calls     atomic.Int32
	secondAt  atomic.Int64 // unix nano
	releaseAt atomic.Int64
}

func (f *firstBuildBlocksFactory) New(storage.Config) (storage.Provider, error) {
	if f.calls.Add(1) == 1 {
		<-f.release
		return stubProvider{}, nil
	}
	f.secondAt.Store(time.Now().UnixNano())
	return stubProvider{}, nil
}

// A build abandoned on timeout keeps the account lock until
// it truly ends: the same-account sibling must not build
// concurrently against the shared token, and must still get
// its turn once the abandoned build finishes.
func TestLoadMountsTimeoutHoldsAccountLock(t *testing.T) {
	oldPer, oldTotal := mountLoadTimeoutPerMount, mountLoadTimeoutTotal
	mountLoadTimeoutPerMount = 100 * time.Millisecond
	mountLoadTimeoutTotal = 5 * time.Second
	defer func() { mountLoadTimeoutPerMount, mountLoadTimeoutTotal = oldPer, oldTotal }()

	factory := &firstBuildBlocksFactory{release: make(chan struct{})}
	reg := storage.NewRegistry()
	reg.Register(domain.ProviderDropbox, factory.New)
	a := newTestAppWithRegistry(t, reg)
	now := time.Now().UTC()
	for _, id := range []string{"mnt-sib-1", "mnt-sib-2"} {
		m := &domain.Mount{ID: id, DisplayName: id, Provider: domain.ProviderDropbox,
			AccountID: secretIDFor(id), Status: domain.MountOK, CreatedAt: now, UpdatedAt: now}
		saveMountWithCreds(t, a, m, nil, mountCredentials{RefreshToken: "sibling-token"})
	}
	go func() {
		time.Sleep(400 * time.Millisecond)
		factory.releaseAt.Store(time.Now().UnixNano())
		close(factory.release)
	}()
	start := time.Now()
	if err := a.LoadMounts(); err != nil {
		t.Fatalf("LoadMounts: %v", err)
	}
	if took := time.Since(start); took < 350*time.Millisecond {
		t.Fatalf("LoadMounts finished in %s: sibling built while the abandoned build still held the account", took)
	}
	if factory.secondAt.Load() < factory.releaseAt.Load() {
		t.Fatal("sibling build started before the abandoned build ended")
	}
	var okCount, errCount int
	for _, m := range a.ListMounts() {
		switch m.Status {
		case domain.MountOK:
			okCount++
		case domain.MountError:
			errCount++
		}
	}
	if okCount != 1 || errCount != 1 {
		t.Fatalf("mounts ok=%d err=%d, want the timed-out one failed and the sibling loaded", okCount, errCount)
	}
}

func TestPreviewCacheCaseOnlyRenameReuses(t *testing.T) {
	a := newTestApp(t)
	pc := &previewCache{dir: t.TempDir(), db: a.DB}
	ctx := context.Background()
	mod := time.Now().UTC().Truncate(time.Second)
	mp := newMemProvider()
	mp.put("ref-1", []byte("hello"), mod)

	p1, _, err := pc.ensure(ctx, mp, nil, "m1", "ref-1", "Foo.txt", 5, mod)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	// Case-only rename, same size+mtime: reuse, no download,
	// and the copy must still exist afterwards (the old code
	// re-downloaded then deleted it as "stale").
	p2, reused, err := pc.ensure(ctx, mp, nil, "m1", "ref-1", "foo.txt", 5, mod)
	if err != nil {
		t.Fatalf("ensure case-rename: %v", err)
	}
	if !reused || mp.opens != 1 {
		t.Fatalf("case-only rename reused=%v opens=%d, want reuse with no download", reused, mp.opens)
	}
	if data, err := os.ReadFile(p2); err != nil || string(data) != "hello" {
		t.Fatalf("cached copy after case-rename: %q err=%v (p1=%q p2=%q)", data, err, p1, p2)
	}
	// Pure rename to a different name also reuses the bytes.
	p3, reused, err := pc.ensure(ctx, mp, nil, "m1", "ref-1", "bar.txt", 5, mod)
	if err != nil || !reused || mp.opens != 1 {
		t.Fatalf("pure rename reused=%v opens=%d err=%v, want reuse", reused, mp.opens, err)
	}
	if filepath.Base(p3) != "bar.txt" {
		t.Fatalf("renamed copy path %q, want bar.txt", p3)
	}
	if _, err := os.Stat(p2); !os.IsNotExist(err) {
		t.Fatal("old-name copy must move, not linger")
	}
}

// Native transient failure + too-large / broken must not
// write the 24h negative marker: the next ask retries native.
func TestGalleryThumbTransientNativeNoNegative(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ctx := context.Background()
	mt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	a := newTestApp(t)
	th := &galleryFailThumber{
		galleryStubProvider: &galleryStubProvider{listings: map[string][]domain.Node{}},
		err:                 errorString("connection refused: network unreachable"),
	}
	now := time.Now().UTC()
	m := &domain.Mount{ID: "mnt-net", DisplayName: "od", Provider: domain.ProviderOneDrive,
		AccountID: secretIDFor("mnt-net"), Status: domain.MountOK, CreatedAt: now, UpdatedAt: now}
	if err := a.DB.SaveMount(m, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	a.setHandle(m.ID, MountHandle{Mount: m, Provider: th})

	// Too large to generate locally.
	for i := 0; i < 2; i++ {
		res, err := a.GalleryThumbnail(ctx, "", m.ID, "huge.jpg", "huge.jpg", "image",
			galleryThumbMaxOriginal+1, mt.Format(time.RFC3339), 320)
		if err != nil || !res.Placeholder || res.Reason != "network" {
			t.Fatalf("too-large transient thumb = %+v err=%v, want network placeholder", res, err)
		}
	}
	if th.calls != 2 {
		t.Fatalf("too-large placeholder was negative-cached over a transient failure: calls=%d", th.calls)
	}
	// Locally broken (stub OpenRead is not an image).
	th.calls = 0
	for i := 0; i < 2; i++ {
		res, err := a.GalleryThumbnail(ctx, "", m.ID, "bad.jpg", "bad.jpg", "image",
			100, mt.Format(time.RFC3339), 320)
		if err != nil || !res.Placeholder || res.Reason != "network" {
			t.Fatalf("broken transient thumb = %+v err=%v, want network placeholder", res, err)
		}
	}
	if th.calls != 2 {
		t.Fatalf("broken placeholder was negative-cached over a transient failure: calls=%d", th.calls)
	}
}

// writeCache racing deleteBucket must never resurrect the
// bucket: after both finish, the directory is gone.
func TestGalleryThumbBucketTombstoneAtomic(t *testing.T) {
	a := newTestApp(t)
	svc := &galleryThumbService{
		dir:            t.TempDir(),
		inflight:       map[string]*galleryThumbCall{},
		native:         map[string]galleryNativeThumb{},
		removedBuckets: map[string]bool{},
	}
	for i := 0; i < 50; i++ {
		bucket := fmt.Sprintf("gal-race-%d", i)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			svc.writeCache(a, bucket, "k1", []byte("img"))
			svc.writeNegative(bucket, "k1", "broken")
		}()
		go func() {
			defer wg.Done()
			svc.deleteBucket(bucket)
		}()
		wg.Wait()
		if _, err := os.Stat(filepath.Join(svc.dir, bucket)); !os.IsNotExist(err) {
			t.Fatalf("iteration %d: bucket resurrected after delete (err=%v)", i, err)
		}
	}
}

// CacheInfo must not tombstone a bucket whose source was
// added after its names snapshot: simulate by a bucket with
// no source row at snapshot time... the re-check reads the
// live list, so a source present by prune time survives.
func TestGalleryThumbCacheInfoKeepsLiveSource(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	a := newTestApp(t)
	p := &galleryStubProvider{listings: map[string][]domain.Node{
		"": {{Ref: "a.jpg", Path: "/a.jpg", Name: "a.jpg", Size: 10, ModTime: time.Now().UTC()}},
	}}
	galleryStubMount(t, a, "mnt-live", domain.ProviderS3, p)
	srcID := galleryAddAndScan(t, a, "mnt-live")
	svc, err := a.galleryThumbs()
	if err != nil {
		t.Fatal(err)
	}
	svc.writeCache(a, galleryThumbBucket(srcID), "k1", []byte("img"))
	if _, err := a.GalleryThumbCacheInfo(); err != nil {
		t.Fatal(err)
	}
	if svc.bucketRemoved(galleryThumbBucket(srcID)) {
		t.Fatal("CacheInfo tombstoned a live source bucket")
	}
	if _, err := os.Stat(filepath.Join(svc.dir, srcID)); err != nil {
		t.Fatalf("live source bucket deleted by CacheInfo: %v", err)
	}
}

// RemoveGallerySource with a failing DB delete must roll
// back the scan tombstone: the source stays scannable.
func TestRemoveGallerySourceFailureRollsBackTombstone(t *testing.T) {
	a := newTestApp(t)
	p := &galleryStubProvider{listings: map[string][]domain.Node{"": {}}}
	galleryStubMount(t, a, "mnt-rm", domain.ProviderS3, p)
	srcID := galleryAddAndScan(t, a, "mnt-rm")

	// Break the DB so the delete fails.
	if err := a.DB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveGallerySource(srcID); err == nil {
		t.Fatal("RemoveGallerySource on a closed DB must fail")
	}
	if a.galleryScans().isCancelled(srcID) {
		t.Fatal("failed removal left the scan tombstone in place: source can never scan again")
	}
}

// A batch add that fails partway (here: second pick overlaps
// a source added concurrently, simulated by pre-adding it
// after the app-level pre-check would pass — instead force
// the store refusal with a same-batch overlap the pre-check
// cannot see: two picks, second overlaps an existing source)
// stores nothing from the batch.
func TestAddGallerySourcesBatchAtomic(t *testing.T) {
	a := newTestApp(t)
	p := &galleryStubProvider{listings: map[string][]domain.Node{"": {}}}
	galleryStubMount(t, a, "mnt-batch", domain.ProviderS3, p)
	// Existing source /照片.
	if _, err := a.AddGallerySources([]GallerySourceInput{
		{MountID: "mnt-batch", Path: "/照片", Ref: "ref-photos"},
	}); err != nil {
		t.Fatalf("seed add: %v", err)
	}
	waitGalleryScanIdle(t, a, mustGallerySourceID(t, a, "mnt-batch"))
	// Batch: a fresh folder + an overlapping child of /照片.
	// The app pre-check refuses this up front; assert nothing
	// from the batch landed either way.
	if _, err := a.AddGallerySources([]GallerySourceInput{
		{MountID: "mnt-batch", Path: "/视频", Ref: "ref-videos"},
		{MountID: "mnt-batch", Path: "/照片/2026", Ref: "ref-2026"},
	}); err == nil {
		t.Fatal("overlapping batch must be refused")
	}
	rows, err := a.DB.ListGallerySources()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Path != "/照片" {
		t.Fatalf("sources after refused batch = %+v, want only the seed", rows)
	}
}

func mustGallerySourceID(t *testing.T, a *App, mountID string) string {
	t.Helper()
	rows, err := a.DB.ListGallerySources()
	if err != nil || len(rows) == 0 {
		t.Fatalf("list sources: %v rows=%d", err, len(rows))
	}
	for _, r := range rows {
		if r.MountID == mountID {
			return r.ID
		}
	}
	t.Fatalf("no source for %s", mountID)
	return ""
}

// Concurrent overlapping adds: exactly one wins, the loser
// gets the human overlap sentence, never SQLITE_BUSY.
func TestAddGallerySourcesConcurrentOverlap(t *testing.T) {
	a := newTestApp(t)
	p := &galleryStubProvider{listings: map[string][]domain.Node{"": {}}}
	galleryStubMount(t, a, "mnt-conc", domain.ProviderS3, p)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	inputs := [][]GallerySourceInput{
		{{MountID: "mnt-conc", Path: "/照片", Ref: "ref-a"}},
		{{MountID: "mnt-conc", Path: "/照片/2026", Ref: "ref-b"}},
	}
	for i := range inputs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = a.AddGallerySources(inputs[i])
		}(i)
	}
	wg.Wait()
	var wins, overlaps int
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case strings.Contains(err.Error(), "重叠"):
			overlaps++
		default:
			t.Fatalf("concurrent add error = %v, want human overlap copy", err)
		}
	}
	if wins != 1 || overlaps != 1 {
		t.Fatalf("wins=%d overlaps=%d errs=%v", wins, overlaps, errs)
	}
	rows, _ := a.DB.ListGallerySources()
	if len(rows) != 1 {
		t.Fatalf("stored sources = %d, want 1", len(rows))
	}
}

// Full scan refreshes a renamed source root's stored path,
// so the overlap guard sees the new location.
func TestGalleryFullScanRefreshesRenamedRootPath(t *testing.T) {
	a := newTestApp(t)
	mt := time.Now().UTC()
	p := &galleryRenamedRootProvider{
		galleryStubProvider: &galleryStubProvider{listings: map[string][]domain.Node{
			"root-id": {{Ref: "a.jpg", Path: "/旧名/a.jpg", Name: "a.jpg", Size: 10, ModTime: mt}},
		}},
		rootPath: "/新名",
		rootName: "新名",
	}
	now := time.Now().UTC()
	m := &domain.Mount{ID: "mnt-ren", DisplayName: "stub盘", Provider: domain.ProviderDrive,
		AccountID: secretIDFor("mnt-ren"), Status: domain.MountOK, CreatedAt: now, UpdatedAt: now}
	if err := a.DB.SaveMount(m, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	a.setHandle(m.ID, MountHandle{Mount: m, Provider: p})
	// Source stored under the pre-rename path.
	row, added, err := a.DB.AddGallerySource(cache.GallerySource{
		ID: "gal-ren", MountID: m.ID, Ref: "root-id", Path: "/旧名", Enabled: true,
	})
	if err != nil || !added {
		t.Fatalf("seed source: added=%v err=%v", added, err)
	}
	a.runGalleryScan(row)
	got, err := a.DB.GallerySourceByID("gal-ren")
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != "/新名" {
		t.Fatalf("stored source path = %q, want /新名 after full scan", got.Path)
	}
	items, _, err := a.DB.ListGalleryItems("gal-ren", 10, 0, true)
	if err != nil || len(items) != 1 || items[0].Path != "/新名/a.jpg" {
		t.Fatalf("items = %+v err=%v, want the photo under the new root", items, err)
	}
	// The overlap guard now sees the renamed location.
	if _, err := a.AddGallerySources([]GallerySourceInput{
		{MountID: m.ID, Path: "/新名/子", Ref: "child-id"},
	}); err == nil || !strings.Contains(err.Error(), "重叠") {
		t.Fatalf("add under renamed root err = %v, want overlap refusal", err)
	}
}

// galleryRenamedRootProvider Stats the source root with its
// current display path (ID-based drive after a rename) while
// child listings still carry the old prefix.
type galleryRenamedRootProvider struct {
	*galleryStubProvider
	rootPath string
	rootName string
}

func (p *galleryRenamedRootProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	if ref == "root-id" {
		return domain.Node{Ref: ref, Path: p.rootPath, Name: p.rootName, IsDir: true}, nil
	}
	return domain.Node{Ref: ref}, nil
}

// Image-host claim: a transient Stat failure aborts instead
// of treating the name as free (which would overwrite).
func TestClaimImageHostRefTransientStatAborts(t *testing.T) {
	p := newFakeImageHostProvider()
	p.files["图床/截图.png"] = []byte("old")
	now := time.Date(2026, 12, 28, 11, 0, 0, 0, time.Local)
	flaky := &flakyStatImageHostProvider{fakeImageHostProvider: p, err: errors.New("connection reset")}
	if _, _, err := claimImageHostRef(context.Background(), "mnt-x", flaky, "图床", "截图.png", now); err == nil ||
		!strings.Contains(err.Error(), "没有上传") {
		t.Fatalf("claim over transient Stat err = %v, want abort naming no upload", err)
	}
	// The claim was released: a healthy retry stamps instead
	// of overwriting the existing file.
	ref, release, err := claimImageHostRef(context.Background(), "mnt-x", p, "图床", "截图.png", now)
	if err != nil {
		t.Fatalf("retry claim: %v", err)
	}
	defer release()
	if ref == "图床/截图.png" {
		t.Fatal("retry claimed the taken name")
	}
	if string(p.files["图床/截图.png"]) != "old" {
		t.Fatal("existing hosted image was touched")
	}
	// Same mount+ref claimed through a DIFFERENT provider
	// instance (mount rebuilt mid-upload) still collides.
	p2 := newFakeImageHostProvider()
	ref2, release2, err := claimImageHostRef(context.Background(), "mnt-x", p2, "图床", "截图.png", now)
	if err != nil {
		t.Fatalf("rebuilt-provider claim: %v", err)
	}
	defer release2()
	if ref2 == ref {
		t.Fatalf("rebuilt provider claimed held ref %q", ref)
	}
}

type flakyStatImageHostProvider struct {
	*fakeImageHostProvider
	err error
}

func (p *flakyStatImageHostProvider) Stat(context.Context, string) (domain.Node, error) {
	return domain.Node{}, p.err
}

// .rm/.rmvb external playbacks count in the exit summary.
func TestExitSummaryCountsRealMediaPlayback(t *testing.T) {
	a := newTestApp(t)
	p := a.previewProxy()
	now := time.Now()
	tok := &previewToken{kind: "external", mime: previewMime("movie.rmvb"), expires: now.Add(time.Hour)}
	tok.lastUsedNano.Store(now.UnixNano())
	p.tokens["rmvb"] = tok
	if got := a.ExitSummary().ExternalPlaybacks; got != 1 {
		t.Fatalf("ExternalPlaybacks = %d, want 1 for .rmvb", got)
	}
}

// Embedded mount uploads in flight count as active
// transfers; with the resident helper they do not (they
// survive the quit).
func TestExitSummaryCountsEmbeddedMountUploads(t *testing.T) {
	a := newTestApp(t)
	if err := a.DB.InsertFPStagingTask(&cache.FPStagingTask{
		TaskID: "task-up-1", DomainID: "dom-1", Direction: "upload", State: "running",
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.DB.InsertFPStagingTask(&cache.FPStagingTask{
		TaskID: "task-down-1", DomainID: "dom-1", Direction: "download", State: "running",
	}); err != nil {
		t.Fatal(err)
	}
	// No runtime: nothing in flight in this process.
	if got := a.ExitSummary().ActiveTransfers; got != 0 {
		t.Fatalf("ActiveTransfers without runtime = %d, want 0", got)
	}
	a.fp = &fpRuntime{}
	if got := a.ExitSummary().ActiveTransfers; got != 1 {
		t.Fatalf("ActiveTransfers embedded = %d, want 1 running upload", got)
	}
	a.fpExternal = true
	if got := a.ExitSummary().ActiveTransfers; got != 0 {
		t.Fatalf("ActiveTransfers with helper = %d, want 0 (uploads survive quit)", got)
	}
}

// A failed Infuse launch revokes the subtitle token with
// the stream token — no live links left behind.
func TestInfuseLaunchFailureRevokesSubtitleToken(t *testing.T) {
	a, prov, _ := externalTestApp(t)
	mod := time.Now().UTC().Truncate(time.Second)
	prov.put("movie.mkv", []byte("0123456789"), mod)
	prov.put("movie.srt", []byte("subtitle-bytes"), mod)
	a.extPlayerLaunch = func(string, string) error {
		return errors.New("open failed")
	}
	if _, err := a.OpenInExternalPlayer(context.Background(), "m1", "movie.mkv", "", "infuse"); err == nil {
		t.Fatal("launch failure must surface")
	}
	p := a.previewProxy()
	p.mu.Lock()
	n := len(p.tokens)
	p.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d preview tokens survive a failed Infuse launch, want 0 (stream + subtitle revoked)", n)
	}
}

// ResetFPData: a domain that fails to unregister is named,
// keeps its row for retry, and the rest still reset.
func TestResetFPDataPartialFailure(t *testing.T) {
	a := newTestApp(t)
	now := time.Now().UTC()
	for _, id := range []string{"mnt-fp-1", "mnt-fp-2"} {
		m := &domain.Mount{ID: id, DisplayName: "盘" + id[len(id)-1:], Provider: domain.ProviderOneDrive,
			AccountID: secretIDFor(id), Status: domain.MountOK, CreatedAt: now, UpdatedAt: now}
		if err := a.DB.SaveMount(m, map[string]string{}); err != nil {
			t.Fatal(err)
		}
		a.setHandle(id, MountHandle{Mount: m, Provider: stubProvider{}})
		if err := a.DB.UpsertFPDomain(&cache.FPDomain{
			DomainID: "dom-" + id, MountID: id, DisplayName: m.DisplayName, State: "on",
		}); err != nil {
			t.Fatal(err)
		}
	}
	a.fpExternal = true // no embedded runtime in the test
	a.fpDomainHook = func(_ context.Context, cmd, domainID, _ string) ([]FPSystemDomain, error) {
		if cmd == "remove" && domainID == "dom-mnt-fp-2" {
			return nil, errors.New("NSFileProviderErrorDomain -1000")
		}
		return nil, nil
	}
	err := a.ResetFPData(context.Background())
	if err == nil {
		t.Fatal("ResetFPData with a failing unregister must not report success")
	}
	if !strings.Contains(err.Error(), "盘2") || !strings.Contains(err.Error(), "已重置 1 个") {
		t.Fatalf("ResetFPData error = %v, want partial success naming 盘2", err)
	}
	if strings.Contains(err.Error(), "dom-mnt") || strings.Contains(err.Error(), "NSFileProvider") {
		t.Fatalf("ResetFPData error leaks internals: %v", err)
	}
	domains, derr := a.DB.ListFPDomains()
	if derr != nil {
		t.Fatal(derr)
	}
	if len(domains) != 1 || domains[0].MountID != "mnt-fp-2" {
		t.Fatalf("remaining domains = %+v, want only the failed one kept for retry", domains)
	}
}
