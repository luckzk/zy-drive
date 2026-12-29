// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// quotaFakeProvider adds RemainingQuotaSource / QuotaSource to
// the image-host fake for the 507 preflight tests.
type quotaFakeProvider struct {
	*fakeImageHostProvider
	remaining int64
	state     string
	probeErr  error
	used      int64
	total     int64
}

func (q *quotaFakeProvider) QuotaRemaining(context.Context) (int64, string, error) {
	return q.remaining, q.state, q.probeErr
}
func (q *quotaFakeProvider) Quota(context.Context) (int64, int64, error) {
	return q.used, q.total, q.probeErr
}

var _ storage.RemainingQuotaSource = (*quotaFakeProvider)(nil)

// TestImageHostQuotaPreflight: exceeded state / remaining < size
// refuse before any folder work, in plain language; a failed
// probe never blocks the upload.
func TestImageHostQuotaPreflight(t *testing.T) {
	now := time.Date(2026, 12, 29, 13, 14, 0, 0, time.Local)
	for _, tc := range []struct {
		name string
		q    *quotaFakeProvider
		full bool
	}{
		{"exceeded state", &quotaFakeProvider{remaining: 1 << 30, state: "exceeded"}, true},
		{"remaining too small", &quotaFakeProvider{remaining: 2, state: "critical"}, true},
		{"room enough", &quotaFakeProvider{remaining: 1 << 30, state: "normal"}, false},
		{"probe failure does not block", &quotaFakeProvider{probeErr: errors.New("boom")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.q.fakeImageHostProvider = newFakeImageHostProvider()
			_, err := uploadImageHost(context.Background(), "mnt-test", tc.q, "", "a.png", []byte("png-bytes"), 0, now)
			if tc.full {
				if err == nil || !strings.Contains(err.Error(), "空间已满") ||
					!strings.Contains(err.Error(), "换一个网盘") {
					t.Fatalf("err = %v, want plain-language full refusal", err)
				}
				if len(tc.q.dirs) != 0 {
					t.Fatalf("preflight refusal still created folders: %v", tc.q.dirs)
				}
			} else if err != nil {
				t.Fatalf("upload err = %v, want success", err)
			}
		})
	}
}

// TestEnsureImageHostFolderStatErrorNotMasked: only a provable
// not-found earns a Mkdir; other Stat failures surface as-is.
func TestEnsureImageHostFolderStatErrorNotMasked(t *testing.T) {
	p := &statErrProvider{
		fakeImageHostProvider: newFakeImageHostProvider(),
		statErr:               errors.New("storage: onedrive.Stat: http: server error 507 (quotaLimitReached)"),
	}
	err := ensureImageHostFolder(context.Background(), p, "图床/2026-12-29")
	if err == nil || !strings.Contains(err.Error(), "507") {
		t.Fatalf("err = %v, want the Stat 507 surfaced", err)
	}
	if p.mkdirCalls != 0 {
		t.Fatalf("Mkdir called %d times on a non-not-found Stat error", p.mkdirCalls)
	}
	if !isQuotaError(err) {
		t.Fatal("isQuotaError(507 quotaLimitReached) = false")
	}
}

type statErrProvider struct {
	*fakeImageHostProvider
	statErr    error
	mkdirCalls int
}

func (s *statErrProvider) Stat(context.Context, string) (domain.Node, error) {
	return domain.Node{}, s.statErr
}
func (s *statErrProvider) Mkdir(context.Context, string) error {
	s.mkdirCalls++
	return nil
}
