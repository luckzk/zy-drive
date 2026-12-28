// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/providers/dropbox"
	"github.com/luckzk/zy-drive/internal/storage/providers/local"
	"github.com/luckzk/zy-drive/internal/storage/providers/s3"
)

// TestMountQuotasIsolatesFailures: one batch call covers a local
// mount (disk space), an S3 mount (no quota API -> unlimited) and
// a broken mount (quota fetch fails). A failure on one mount must
// not block the others, and the call itself must not error.
func TestMountQuotasIsolatesFailures(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()

	dir := t.TempDir()
	localProv, err := local.New(storage.Config{Extra: map[string]string{"root": dir}})
	if err != nil {
		t.Fatalf("local.New: %v", err)
	}
	s3Prov, err := s3.New(storage.Config{Extra: map[string]string{"bucket": "b"}})
	if err != nil {
		t.Fatalf("s3.New: %v", err)
	}
	gone := filepath.Join(t.TempDir(), "gone")
	if err := os.MkdirAll(gone, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	goneProv, err := local.New(storage.Config{Extra: map[string]string{"root": gone}})
	if err != nil {
		t.Fatalf("local.New (gone): %v", err)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatalf("remove: %v", err)
	}

	now := time.Now()
	mk := func(id string, kind domain.ProviderKind, at time.Time) *domain.Mount {
		return &domain.Mount{ID: id, DisplayName: id, Provider: kind, Status: domain.MountOK, CreatedAt: at, UpdatedAt: at}
	}
	a.mounts["m-local"] = MountHandle{Mount: mk("m-local", domain.ProviderLocal, now), Provider: localProv}
	a.mounts["m-s3"] = MountHandle{Mount: mk("m-s3", domain.ProviderS3, now.Add(time.Second)), Provider: s3Prov}
	a.mounts["m-gone"] = MountHandle{Mount: mk("m-gone", domain.ProviderLocal, now.Add(2*time.Second)), Provider: goneProv}

	quotas := a.MountQuotas(ctx)
	if len(quotas) != 3 {
		t.Fatalf("MountQuotas: got %d entries, want 3", len(quotas))
	}
	byID := map[string]*domain.MountQuota{}
	for _, q := range quotas {
		byID[q.MountID] = q
	}
	lq := byID["m-local"]
	if lq == nil || !lq.IsLocalDisk || lq.Total <= 0 || lq.Used < 0 || lq.Used > lq.Total || lq.Error != "" {
		t.Fatalf("local quota: %+v", lq)
	}
	sq := byID["m-s3"]
	if sq == nil || !sq.Unlimited || sq.Error != "" {
		t.Fatalf("s3 quota must be unlimited without error: %+v", sq)
	}
	gq := byID["m-gone"]
	if gq == nil || gq.Error == "" {
		t.Fatalf("broken mount quota must carry an error: %+v", gq)
	}
}

// TestFriendlyQuotaError: the reason shown next to "容量暂不可用"
// must name the cause and the one next action — a missing scope
// is a re-authorize, an expired token is a re-authorize, a network
// failure is a network/proxy check. Anything else passes through.
func TestFriendlyQuotaError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want []string
		not  []string
	}{
		{
			name: "dropbox missing_scope",
			err:  fmt.Errorf("storage: dropbox Quota: dropbox api 403: missing_scope/"),
			want: []string{"account_info.read", "重新授权"},
		},
		{
			name: "expired token",
			err:  fmt.Errorf("storage: dropbox Quota: dropbox api 401: expired_access_token/"),
			want: []string{"重新授权"},
		},
		{
			name: "refresh rejected (invalid_grant)",
			err:  fmt.Errorf("storage: dropbox.Quota: http: token refresh failed: storage: saved session expired: oauth: refresh failed: invalid_grant: refresh token is dead"),
			want: []string{"重新授权"},
		},
		{
			name: "network failure",
			err:  fmt.Errorf("storage: drime Quota: Get \"https://app.drime.cloud/api/v1/user/space-usage\": dial tcp: connection refused"),
			want: []string{"网络问题", "设置 → 网络"},
		},
		{
			name: "unknown error is generic human text, raw stays in the log",
			err:  fmt.Errorf("storage: local Quota: something odd happened"),
			want: []string{"容量暂时查不到", "请稍后再试"},
			not:  []string{"something odd happened"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := friendlyQuotaError(tc.err)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Fatalf("want %q in %q", w, got)
				}
			}
			for _, w := range tc.not {
				if strings.Contains(got, w) {
					t.Fatalf("want no %q in %q", w, got)
				}
			}
		})
	}
}

// TestMountQuotaAuthExpiredConverges (2026-12-04): a Dropbox mount
// whose refresh token is dead (invalid_grant) must be probed once,
// marked auth_expired, and never probed or logged again — the
// user's log showed the same 401 on every quota poll. The second
// MountQuotas still reports the re-authorise reason, from the
// converged branch, with no network call and no log line.
func TestMountQuotaAuthExpiredConverges(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	logBuf := captureLog(t)

	quotaCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2/users/get_space_usage":
			quotaCalls++
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error_summary": "expired_access_token/"})
		case "/oauth2/token":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant", "error_description": "refresh token is dead"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	dbxProv, err := dropbox.New(storage.Config{Token: "stale-token", Extra: map[string]string{
		"refresh_token": "dead-refresh", "token_url": srv.URL + "/oauth2/token", "client_id": "x",
		"api_base": srv.URL, "content_base": srv.URL,
	}})
	if err != nil {
		t.Fatalf("dropbox.New: %v", err)
	}
	now := time.Now()
	a.mounts["m-db"] = MountHandle{Mount: &domain.Mount{
		ID: "m-db", DisplayName: "m-db", Provider: domain.ProviderDropbox,
		Status: domain.MountOK, CreatedAt: now, UpdatedAt: now,
	}, Provider: dbxProv}

	first := a.MountQuotas(ctx)
	if len(first) != 1 || first[0].Error == "" || !strings.Contains(first[0].Error, "重新授权") {
		t.Fatalf("first MountQuotas: %+v — want the re-authorise reason", first)
	}
	if st := a.mounts["m-db"].Mount.Status; st != domain.MountAuthExpired {
		t.Fatalf("mount status after dead-credential quota failure: got %q, want auth_expired", st)
	}
	second := a.MountQuotas(ctx)
	if len(second) != 1 || second[0].Error == "" || !strings.Contains(second[0].Error, "重新授权") {
		t.Fatalf("second MountQuotas: %+v — want the re-authorise reason without another probe", second)
	}
	if quotaCalls != 1 {
		t.Fatalf("quota HTTP calls after two MountQuotas: got %d, want 1 (converged)", quotaCalls)
	}
	if n := strings.Count(logBuf.String(), "quota: mount=m-db"); n != 1 {
		t.Fatalf("quota log lines for m-db: got %d, want exactly 1:\n%s", n, logBuf.String())
	}
}

// TestMountQuotaTransientFailureDoesNotMarkAuthExpired: a quota
// failure that is NOT auth (a deleted local root) must leave the
// mount MountOK and keep probing on the next poll — convergence
// is auth-only, never for blips.
func TestMountQuotaTransientFailureDoesNotMarkAuthExpired(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()

	gone := filepath.Join(t.TempDir(), "gone")
	if err := os.MkdirAll(gone, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	goneProv, err := local.New(storage.Config{Extra: map[string]string{"root": gone}})
	if err != nil {
		t.Fatalf("local.New (gone): %v", err)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatalf("remove: %v", err)
	}
	now := time.Now()
	a.mounts["m-gone"] = MountHandle{Mount: &domain.Mount{
		ID: "m-gone", DisplayName: "m-gone", Provider: domain.ProviderLocal,
		Status: domain.MountOK, CreatedAt: now, UpdatedAt: now,
	}, Provider: goneProv}

	first := a.MountQuotas(ctx)
	second := a.MountQuotas(ctx)
	if len(first) != 1 || first[0].Error == "" {
		t.Fatalf("first MountQuotas: %+v — want an error", first)
	}
	if len(second) != 1 || second[0].Error == "" {
		t.Fatalf("second MountQuotas: %+v — want the probe to run again for a transient failure", second)
	}
	if st := a.mounts["m-gone"].Mount.Status; st != domain.MountOK {
		t.Fatalf("mount status after transient quota failure: got %q, want MountOK (no auth marking for blips)", st)
	}
}

// slowQuotaProvider sleeps in Quota so the parallel batch is
// observable: four 300ms probes must not take the serial 1.2s.
type slowQuotaProvider struct{ stubProvider }

func (slowQuotaProvider) Quota(context.Context) (int64, int64, error) {
	time.Sleep(300 * time.Millisecond)
	return 1, 10, nil
}

// First-screen cache batch: quota probes run in parallel (bounded)
// and results stay in ListMounts order — one slow mount no longer
// delays every later mount's capacity line at startup.
func TestMountQuotasProbesInParallel(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	for i, id := range []string{"m-1", "m-2", "m-3", "m-4"} {
		at := now.Add(time.Duration(i) * time.Second)
		m := &domain.Mount{ID: id, DisplayName: id, Provider: domain.ProviderDropbox,
			AccountID: secretIDFor(id), Status: domain.MountOK, CreatedAt: at, UpdatedAt: at}
		// Four different accounts (distinct refresh tokens):
		// the per-account lock must not serialise them.
		saveMountWithCreds(t, a, m, nil, mountCredentials{RefreshToken: "refresh-" + id})
		a.mounts[id] = MountHandle{Mount: m, Provider: slowQuotaProvider{}}
	}
	start := time.Now()
	quotas := a.MountQuotas(context.Background())
	if took := time.Since(start); took > 900*time.Millisecond {
		t.Fatalf("MountQuotas of 4x300ms probes took %s, want parallel (<900ms)", took)
	}
	for i, want := range []string{"m-1", "m-2", "m-3", "m-4"} {
		if quotas[i].MountID != want || quotas[i].Used != 1 || quotas[i].Total != 10 || quotas[i].Error != "" {
			t.Fatalf("quota %d = %+v, want %s 1/10 in order", i, quotas[i], want)
		}
	}
}
