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

// TestTestMountConfigProbeFailureLogsRaw: a probe failure must
// reach the UI as plain language while the backend log keeps the
// raw cause. The probe runs against a stub S3 endpoint that
// answers 403, so no network is involved.
func TestTestMountConfigProbeFailureLogsRaw(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))
	}))
	defer srv.Close()
	a := newTestApp(t)
	buf := captureLog(t)
	err := a.TestMountConfig(context.Background(), AddMountInput{
		Provider:  domain.ProviderS3,
		Endpoint:  srv.URL,
		Region:    "us-east-1",
		Bucket:    "bkt",
		AccessKey: "ak-test",
		SecretKey: "sk-test",
		PathStyle: true,
	})
	if err == nil {
		t.Fatal("TestMountConfig(S3 403): want an error")
	}
	msg := err.Error()
	if strings.Contains(msg, "403") || strings.Contains(msg, "AccessDenied") {
		t.Fatalf("probe error leaks raw text: %q", msg)
	}
	if !strings.Contains(msg, "S3 拒绝访问") {
		t.Fatalf("probe error should be human, got %q", msg)
	}
	if !strings.Contains(buf.String(), "403") && !strings.Contains(buf.String(), "AccessDenied") {
		t.Fatalf("backend log must keep the raw probe error, got %q", buf.String())
	}
}
