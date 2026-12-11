// SPDX-License-Identifier: MPL-2.0
package s3

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// r2usage.go — Cloudflare R2 free-tier monitoring (v0.72.25).
//
// The S3 keys themselves cannot report usage: R2 numbers live
// in Cloudflare's GraphQL Analytics API
// (r2StorageAdaptiveGroups / r2OperationsAdaptiveGroups),
// which needs a Cloudflare API token with the Account
// Analytics Read permission plus the Account ID. Both are
// optional per-mount settings (Account ID in the non-secret
// config, token in the encrypted credential blob); without
// them an R2 mount just reports Unlimited with a hint that
// filling a token enables monitoring.
//
// The free tier is per ACCOUNT (10 GB storage, 1M Class A and
// 10M Class B operations a month), so the query deliberately
// has no bucketName filter: the numbers are the account's,
// whichever bucket this mount points at. Several mounts of one
// account therefore show the same figures — the UI labels them
// account usage. Operation classes follow Cloudflare's R2
// pricing page; DeleteObject / DeleteBucket /
// AbortMultipartUpload are free and counted in neither class.
//
// A failed query never fails the quota: QuotaDetail returns
// Unlimited plus a plain-language R2Error, so the mount line
// keeps working and only the monitoring numbers are missing.
// Successful results are cached for r2CacheTTL — the sidebar
// polls quotas every few minutes and analytics data lags
// anyway, so there is nothing to gain from asking more often.

const (
	r2FreeStorageBytes = 10 << 30 // 10 GB free tier
	r2FreeClassA       = 1_000_000
	r2FreeClassB       = 10_000_000
	r2CacheTTL         = 5 * time.Minute
	// Storage snapshots are periodic, not per-request: look
	// back a week and take each bucket's latest snapshot, so
	// a quiet bucket still reports its current size. The
	// operations window is the UTC calendar month (the free
	// tier resets monthly).
	r2StorageLookback = 7 * 24 * time.Hour
)

const defaultCloudflareGraphQL = "https://api.cloudflare.com/client/v4/graphql"

// httpDoer is the slice of *http.Client the usage query needs
// (the mount's proxy-aware client in production, a mock
// transport in tests).
type httpDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// isR2Endpoint reports whether the mount endpoint is a
// Cloudflare R2 endpoint ("<account>.r2.cloudflarestorage.com",
// jurisdiction hosts like "<account>.eu.r2.cloudflarestorage.com"
// included). Anything else (AWS, MinIO, …) has no free tier to
// monitor and never shows the hint.
func isR2Endpoint(endpoint string) bool {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "r2.cloudflarestorage.com" ||
		strings.HasSuffix(host, ".r2.cloudflarestorage.com")
}

// Quota implements storage.QuotaSource via QuotaDetail: with
// R2 monitoring on it reports (account storage, free-tier
// storage); otherwise (0, -1) — no total to invent.
func (p *Provider) Quota(ctx context.Context) (used, total int64, err error) {
	d, err := p.QuotaDetail(ctx)
	if err != nil {
		return 0, 0, err
	}
	if d.R2 != nil {
		return d.R2.StorageBytes, d.R2.StorageFreeBytes, nil
	}
	return 0, -1, nil
}

// QuotaDetail implements storage.DetailedQuotaSource. Plain S3
// (and R2 without a saved token) is Unlimited; R2 without a
// token also sets R2Hint so the UI can invite enabling
// monitoring. With account + token it queries GraphQL and
// fills R2 — or R2Error in plain language when the query
// fails. It never returns an error for the monitoring path:
// a broken token must not turn the whole capacity line into
// "容量暂不可用".
func (p *Provider) QuotaDetail(ctx context.Context) (storage.QuotaDetail, error) {
	d := storage.QuotaDetail{Total: -1, Unlimited: true}
	if !isR2Endpoint(p.endpoint) {
		return d, nil
	}
	if p.cfAccountID == "" || p.cfAPIToken == "" {
		d.R2Hint = true
		return d, nil
	}
	usage, err := p.r2Usage(ctx)
	if err != nil {
		// Log the real reason (never the token): the UI only
		// shows the plain-language version.
		log.Printf("r2 usage: bucket=%s: %v", p.bucket, err)
		d.R2Error = friendlyR2Error(err)
		return d, nil
	}
	d.R2 = usage
	d.Used = usage.StorageBytes
	d.Total = usage.StorageFreeBytes
	return d, nil
}

// r2Usage returns the account usage, from the short cache when
// fresh. The mutex serialises concurrent quota polls so one
// slow GraphQL call is not duplicated.
func (p *Provider) r2Usage(ctx context.Context) (*domain.R2Usage, error) {
	p.r2Mu.Lock()
	defer p.r2Mu.Unlock()
	now := p.now()
	if p.r2Cache != nil && now.Sub(p.r2CacheAt) < r2CacheTTL {
		return p.r2Cache, nil
	}
	usage, err := p.fetchR2Usage(ctx, now)
	if err != nil {
		return nil, err
	}
	p.r2Cache = usage
	p.r2CacheAt = now
	return usage, nil
}

// r2GraphQLQuery is the one query for both datasets. Storage
// rows come back per bucket per snapshot time (newest first);
// operations rows are month-to-date request sums per action.
const r2GraphQLQuery = `query ZyDriveR2Usage($accountTag: string!, $monthStart: Time!, $storageStart: Time!, $now: Time!) {
  viewer {
    accounts(filter: { accountTag: $accountTag }) {
      r2StorageAdaptiveGroups(
        limit: 10000
        filter: { datetime_geq: $storageStart, datetime_leq: $now }
        orderBy: [datetime_DESC]
      ) {
        max { payloadSize metadataSize }
        dimensions { bucketName datetime }
      }
      r2OperationsAdaptiveGroups(
        limit: 10000
        filter: { datetime_geq: $monthStart, datetime_leq: $now }
      ) {
        sum { requests }
        dimensions { actionType }
      }
    }
  }
}`

type r2GraphQLResponse struct {
	Data *struct {
		Viewer struct {
			Accounts []struct {
				Storage []struct {
					Max struct {
						PayloadSize  int64 `json:"payloadSize"`
						MetadataSize int64 `json:"metadataSize"`
					} `json:"max"`
					Dimensions struct {
						BucketName string    `json:"bucketName"`
						Datetime   time.Time `json:"datetime"`
					} `json:"dimensions"`
				} `json:"r2StorageAdaptiveGroups"`
				Operations []struct {
					Sum struct {
						Requests int64 `json:"requests"`
					} `json:"sum"`
					Dimensions struct {
						ActionType string `json:"actionType"`
					} `json:"dimensions"`
				} `json:"r2OperationsAdaptiveGroups"`
			} `json:"accounts"`
		} `json:"viewer"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// fetchR2Usage runs the GraphQL query and folds the rows into
// one account usage. Errors carry no token and no response
// body beyond Cloudflare's own error message.
func (p *Provider) fetchR2Usage(ctx context.Context, now time.Time) (*domain.R2Usage, error) {
	nowUTC := now.UTC()
	monthStart := time.Date(nowUTC.Year(), nowUTC.Month(), 1, 0, 0, 0, 0, time.UTC)
	body, err := json.Marshal(map[string]any{
		"query": r2GraphQLQuery,
		"variables": map[string]string{
			"accountTag":   p.cfAccountID,
			"monthStart":   monthStart.Format(time.RFC3339),
			"storageStart": nowUTC.Add(-r2StorageLookback).Format(time.RFC3339),
			"now":          nowUTC.Format(time.RFC3339),
		},
	})
	if err != nil {
		return nil, err
	}
	endpoint := p.cfAPIBase
	if endpoint == "" {
		endpoint = defaultCloudflareGraphQL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.cfAPIToken)
	req.Header.Set("Content-Type", "application/json")
	client := p.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cloudflare graphql: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("cloudflare graphql: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cloudflare graphql: HTTP %d", resp.StatusCode)
	}
	var out r2GraphQLResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("cloudflare graphql: 解析响应失败: %w", err)
	}
	if len(out.Errors) > 0 {
		return nil, fmt.Errorf("cloudflare graphql: %s", out.Errors[0].Message)
	}
	if out.Data == nil || len(out.Data.Viewer.Accounts) == 0 {
		return nil, fmt.Errorf("cloudflare graphql: 查不到这个账号（Account ID 可能不对，或 Token 没有这个账号的权限）")
	}
	acct := out.Data.Viewer.Accounts[0]
	usage := &domain.R2Usage{
		StorageFreeBytes: r2FreeStorageBytes,
		ClassAFree:       r2FreeClassA,
		ClassBFree:       r2FreeClassB,
	}
	// Storage: rows are newest-first; the first row per bucket
	// is its latest snapshot. Sum payload+metadata over
	// buckets for the account total.
	seen := map[string]bool{}
	for _, row := range acct.Storage {
		bucket := row.Dimensions.BucketName
		if seen[bucket] {
			continue
		}
		seen[bucket] = true
		usage.StorageBytes += row.Max.PayloadSize + row.Max.MetadataSize
	}
	for _, row := range acct.Operations {
		switch classifyR2Action(row.Dimensions.ActionType) {
		case 'A':
			usage.ClassA += row.Sum.Requests
		case 'B':
			usage.ClassB += row.Sum.Requests
		}
	}
	return usage, nil
}

// classifyR2Action maps an R2 actionType to its pricing class
// ('A', 'B', or 0 for free/unknown), per Cloudflare's R2
// pricing page. Unknown actions are ignored rather than
// guessed into a class.
func classifyR2Action(action string) byte {
	switch action {
	case "ListBuckets", "PutBucket", "ListObjects", "ListObjectsV2",
		"PutObject", "CopyObject", "CompleteMultipartUpload",
		"CreateMultipartUpload", "LifecycleStorageTierTransition",
		"ListMultipartUploads", "UploadPart", "UploadPartCopy",
		"ListParts", "PutBucketEncryption", "PutBucketCors",
		"PutBucketLifecycleConfiguration":
		return 'A'
	case "HeadBucket", "HeadObject", "GetObject", "UsageSummary",
		"GetBucketEncryption", "GetBucketLocation", "GetBucketCors",
		"GetBucketLifecycleConfiguration":
		return 'B'
	default:
		// DeleteObject / DeleteBucket / AbortMultipartUpload
		// are free; anything else is unknown — neither class.
		return 0
	}
}

// friendlyR2Error turns a usage-query failure into one
// plain-language reason shown next to the capacity line. The
// raw error stays in the backend log via the caller.
func friendlyR2Error(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "HTTP 401"), strings.Contains(msg, "HTTP 403"),
		strings.Contains(msg, "Authentication"), strings.Contains(msg, "authentication"),
		strings.Contains(msg, "not authorized"), strings.Contains(msg, "permission"):
		return "R2 用量查不到：Cloudflare API Token 无效或权限不够（需要 Account Analytics Read 权限），请在编辑这个网盘时检查 Token"
	case strings.Contains(msg, "查不到这个账号"):
		return "R2 用量查不到：Account ID 可能不对，或 Token 没有这个账号的权限，请在编辑这个网盘时检查"
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"),
		strings.Contains(msg, "connection"), strings.Contains(msg, "no such host"):
		return "R2 用量暂时查不到：网络问题，请检查网络或代理设置"
	default:
		return "R2 用量暂时查不到，请稍后再试"
	}
}
