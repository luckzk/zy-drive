// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// mockS3ListBucketsServer answers ListBuckets with a canned bucket
// list (or a 403 when fail is true). The SDK signs the request; the
// server ignores auth — it only proves the client construction,
// parsing and error mapping, with no real account or network.
func mockS3ListBucketsServer(fail bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Owner><ID>test</ID><DisplayName>test</DisplayName></Owner><Buckets><Bucket><Name>zeta</Name><CreationDate>2024-01-01T00:00:00.000Z</CreationDate></Bucket><Bucket><Name>alpha</Name><CreationDate>2024-01-01T00:00:00.000Z</CreationDate></Bucket></Buckets></ListAllMyBucketsResult>`))
	}))
}

func TestListS3Buckets(t *testing.T) {
	a := newTestApp(t)
	srv := mockS3ListBucketsServer(false)
	defer srv.Close()
	names, err := a.ListS3Buckets(context.Background(), AddMountInput{
		Provider: domain.ProviderS3, Endpoint: srv.URL, Region: "us-east-1",
		AccessKey: "AKID", SecretKey: "SECRET",
	})
	if err != nil {
		t.Fatalf("ListS3Buckets: %v", err)
	}
	if len(names) != 2 || names[0] != "alpha" || names[1] != "zeta" {
		t.Fatalf("ListS3Buckets = %v, want [alpha zeta] (sorted)", names)
	}
}

func TestListS3BucketsDeniedPointsAtManualEntry(t *testing.T) {
	a := newTestApp(t)
	srv := mockS3ListBucketsServer(true)
	defer srv.Close()
	_, err := a.ListS3Buckets(context.Background(), AddMountInput{
		Provider: domain.ProviderS3, Endpoint: srv.URL, Region: "us-east-1",
		AccessKey: "AKID", SecretKey: "SECRET",
	})
	if err == nil {
		t.Fatal("ListS3Buckets with a 403 server: expected an error")
	}
	if !strings.Contains(err.Error(), "手输桶名") {
		t.Fatalf("ListS3Buckets 403 error = %q, want it to point at manual entry", err)
	}
}

func TestListS3BucketsRequiresKeys(t *testing.T) {
	a := newTestApp(t)
	_, err := a.ListS3Buckets(context.Background(), AddMountInput{Provider: domain.ProviderS3})
	if err == nil {
		t.Fatal("ListS3Buckets without keys: expected an error")
	}
}
