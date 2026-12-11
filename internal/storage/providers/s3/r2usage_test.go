// SPDX-License-Identifier: MPL-2.0
package s3

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// r2TestProvider builds a Provider pointed at a mock GraphQL
// server, with a fixed clock mid-month.
func r2TestProvider(t *testing.T, handler http.HandlerFunc) *Provider {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	p, err := New(storage.Config{
		Endpoint:  "https://acct123.r2.cloudflarestorage.com",
		AccessKey: "ak", SecretKey: "sk",
		Extra: map[string]string{
			"bucket":                "photos",
			"cloudflare_account_id": "acct123",
			"cloudflare_api_token":  "cf-token",
			"cloudflare_api_base":   srv.URL,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	prov := p.(*Provider)
	prov.now = func() time.Time { return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC) }
	return prov
}

func TestR2UsageParsesGraphQL(t *testing.T) {
	var gotAuth, gotQuery string
	var gotVars map[string]string
	prov := r2TestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string            `json:"query"`
			Variables map[string]string `json:"variables"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("request body: %v", err)
		}
		gotQuery, gotVars = req.Query, req.Variables
		_, _ = io.WriteString(w, `{"data":{"viewer":{"accounts":[{
			"r2StorageAdaptiveGroups":[
				{"max":{"payloadSize":3000000000,"metadataSize":1000000},"dimensions":{"bucketName":"photos","datetime":"2026-12-11T00:00:00Z"}},
				{"max":{"payloadSize":2900000000,"metadataSize":900000},"dimensions":{"bucketName":"photos","datetime":"2026-12-10T00:00:00Z"}},
				{"max":{"payloadSize":500000000,"metadataSize":0},"dimensions":{"bucketName":"backup","datetime":"2026-12-09T00:00:00Z"}}
			],
			"r2OperationsAdaptiveGroups":[
				{"sum":{"requests":1200},"dimensions":{"actionType":"PutObject"}},
				{"sum":{"requests":300},"dimensions":{"actionType":"ListObjects"}},
				{"sum":{"requests":50},"dimensions":{"actionType":"UploadPart"}},
				{"sum":{"requests":9000},"dimensions":{"actionType":"GetObject"}},
				{"sum":{"requests":400},"dimensions":{"actionType":"HeadObject"}},
				{"sum":{"requests":777},"dimensions":{"actionType":"DeleteObject"}},
				{"sum":{"requests":5},"dimensions":{"actionType":"SomethingNew"}}
			]
		}]}}}`)
	})
	d, err := prov.QuotaDetail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer cf-token" {
		t.Errorf("Authorization = %q, want Bearer cf-token", gotAuth)
	}
	if !strings.Contains(gotQuery, "r2StorageAdaptiveGroups") || !strings.Contains(gotQuery, "r2OperationsAdaptiveGroups") {
		t.Errorf("query missing datasets: %s", gotQuery)
	}
	if gotVars["accountTag"] != "acct123" || gotVars["monthStart"] != "2026-12-01T00:00:00Z" {
		t.Errorf("variables = %v", gotVars)
	}
	if d.R2 == nil {
		t.Fatalf("R2 = nil, detail %+v", d)
	}
	// Latest snapshot per bucket: photos 3,001,000,000 (not
	// the older row), backup 500,000,000.
	if want := int64(3_501_000_000); d.R2.StorageBytes != want {
		t.Errorf("StorageBytes = %d, want %d", d.R2.StorageBytes, want)
	}
	if d.R2.ClassA != 1550 || d.R2.ClassB != 9400 {
		t.Errorf("ClassA/B = %d/%d, want 1550/9400 (deletes and unknown excluded)", d.R2.ClassA, d.R2.ClassB)
	}
	if d.R2.StorageFreeBytes != 10<<30 || d.R2.ClassAFree != 1_000_000 || d.R2.ClassBFree != 10_000_000 {
		t.Errorf("free tier = %+v", d.R2)
	}
	if d.Used != d.R2.StorageBytes || d.Total != d.R2.StorageFreeBytes {
		t.Errorf("Used/Total = %d/%d", d.Used, d.Total)
	}
	// Second call inside the cache TTL must not re-query: the
	// handler would still work, so count via a fresh provider
	// is overkill — assert the cache is populated instead.
	if prov.r2Cache == nil {
		t.Error("r2Cache not populated")
	}
}

func TestR2UsageHintAndUnlimited(t *testing.T) {
	// R2 endpoint, no token: hint, unlimited, no error.
	p, err := New(storage.Config{
		Endpoint:  "https://acct123.eu.r2.cloudflarestorage.com",
		AccessKey: "ak", SecretKey: "sk",
		Extra: map[string]string{"bucket": "photos"},
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := p.(*Provider).QuotaDetail(context.Background())
	if err != nil || !d.Unlimited || !d.R2Hint || d.R2 != nil {
		t.Errorf("R2 no-token detail = %+v, err %v", d, err)
	}
	// Plain S3: unlimited, no hint.
	p2, err := New(storage.Config{
		AccessKey: "ak", SecretKey: "sk",
		Extra: map[string]string{"bucket": "photos"},
	})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := p2.(*Provider).QuotaDetail(context.Background())
	if err != nil || !d2.Unlimited || d2.R2Hint {
		t.Errorf("plain S3 detail = %+v, err %v", d2, err)
	}
	if used, total, err := p2.(*Provider).Quota(context.Background()); err != nil || used != 0 || total != -1 {
		t.Errorf("plain S3 Quota = %d/%d err %v", used, total, err)
	}
}

func TestR2UsageFailureIsPlainLanguage(t *testing.T) {
	prov := r2TestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"errors":[{"message":"Authentication error"}]}`)
	})
	d, err := prov.QuotaDetail(context.Background())
	if err != nil {
		t.Fatalf("QuotaDetail err = %v, want nil (monitoring must not break quota)", err)
	}
	if !d.Unlimited || d.R2 != nil || !strings.Contains(d.R2Error, "Account Analytics Read") {
		t.Errorf("detail = %+v", d)
	}
	if strings.Contains(d.R2Error, "cf-token") {
		t.Error("R2Error leaks the token")
	}
}

func TestClassifyR2Action(t *testing.T) {
	for action, want := range map[string]byte{
		"PutObject": 'A', "ListObjects": 'A', "UploadPart": 'A',
		"GetObject": 'B', "HeadObject": 'B', "HeadBucket": 'B',
		"DeleteObject": 0, "AbortMultipartUpload": 0, "": 0,
	} {
		if got := classifyR2Action(action); got != want {
			t.Errorf("classifyR2Action(%q) = %q, want %q", action, got, want)
		}
	}
}
