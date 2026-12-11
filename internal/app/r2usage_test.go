// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestR2MonitoringEditKeepCreds (v0.72.25): adding Cloudflare
// monitoring to an existing S3/R2 mount through the edit
// dialog must not demand re-typing the S3 keys (keep-creds
// path), the token must land only in the encrypted blob
// (never the plaintext config map), and clearing the account
// id turns monitoring off again.
func TestR2MonitoringEditKeepCreds(t *testing.T) {
	srv := mockS3Server(false)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3,
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials: %v", err)
	}
	if m.CloudflareAccountID != "" || m.HasCloudflareToken {
		t.Fatalf("fresh mount CF state = %q/%v, want empty/false", m.CloudflareAccountID, m.HasCloudflareToken)
	}
	// Half a pair is rejected.
	if _, err := a.UpdateMountCredentials(ctx, m.ID, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3,
		CloudflareAccountID: "acct123",
	}); err == nil || !strings.Contains(err.Error(), "都填") {
		t.Fatalf("half pair: got %v, want pair error", err)
	}
	// Full pair, keys blank: keep-creds edit.
	m2, err := a.UpdateMountCredentials(ctx, m.ID, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3,
		CloudflareAccountID: "acct123", CloudflareAPIToken: "cf-token",
	})
	if err != nil {
		t.Fatalf("UpdateMountCredentials CF pair: %v", err)
	}
	if m2.CloudflareAccountID != "acct123" || !m2.HasCloudflareToken {
		t.Fatalf("mount CF state = %q/%v", m2.CloudflareAccountID, m2.HasCloudflareToken)
	}
	persisted, err := a.DB.ListMounts()
	if err != nil || len(persisted) != 1 {
		t.Fatalf("ListMounts: %v %+v", err, persisted)
	}
	cfg := persisted[0].Config
	if cfg["cloudflare_account_id"] != "acct123" {
		t.Errorf("persisted config account id = %q", cfg["cloudflare_account_id"])
	}
	for k, v := range cfg {
		if strings.Contains(v, "cf-token") || k == "cloudflare_api_token" {
			t.Errorf("token leaked into plaintext config: %s=%q", k, v)
		}
	}
	creds, found, err := a.decryptMountCreds(m2.AccountID)
	if err != nil || !found || creds.CloudflareAPIToken != "cf-token" || creds.AccessKey != "ak-1" {
		t.Fatalf("creds = %+v found=%v err=%v", creds, found, err)
	}
	// Restart: flags rebuilt from config + blob.
	a2 := reopenApp(t, dbPath)
	mounts := a2.ListMounts()
	if len(mounts) != 1 || mounts[0].CloudflareAccountID != "acct123" || !mounts[0].HasCloudflareToken {
		t.Fatalf("after restart: %+v", mounts)
	}
	// Clearing the account id turns monitoring off and drops
	// the stored token.
	m3, err := a2.UpdateMountCredentials(ctx, m.ID, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3,
	})
	if err != nil {
		t.Fatalf("clear CF: %v", err)
	}
	if m3.CloudflareAccountID != "" || m3.HasCloudflareToken {
		t.Fatalf("cleared CF state = %q/%v", m3.CloudflareAccountID, m3.HasCloudflareToken)
	}
	creds, _, err = a2.decryptMountCreds(m3.AccountID)
	if err != nil || creds.CloudflareAPIToken != "" || creds.AccessKey != "ak-1" {
		t.Fatalf("creds after clear = %+v err=%v", creds, err)
	}
}
