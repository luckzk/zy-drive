// SPDX-License-Identifier: MPL-2.0
package s3

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/luckzk/zy-drive/internal/storage"
)

// imagehost.go — S3/R2 image hosting (v0.72.26).
//
// Unlike OneDrive there is no per-file share to mint: the
// object is reachable only when the bucket itself allows
// public access under some domain (a custom domain bound to
// the bucket, or R2's pub-xxx.r2.dev address). The mount
// therefore carries an optional public domain; the direct
// link is simply domain + object key. Without the domain the
// driver refuses with ErrImageHostNeedsPublicDomain so the UI
// can say what to fill in instead of handing out a dead link.
// There is no revoke: the link dies when the object is
// deleted or public access is turned off — the UI says so.
//
// Expiry rides on bucket lifecycle rules: uploads with a
// chosen lifetime land under an expire-<n>d/ sub-prefix and
// EnsureImageHostExpiry merges one expiration rule for that
// prefix into the bucket's lifecycle configuration, keeping
// every unrelated rule exactly as it was.

// NormalizePublicDomain canonicalizes a user-typed public
// domain: surrounding space and trailing slashes dropped, a
// missing scheme defaults to https. "" stays "".
func NormalizePublicDomain(raw string) string {
	d := strings.TrimSpace(raw)
	d = strings.TrimRight(d, "/")
	if d == "" {
		return ""
	}
	if !strings.Contains(d, "://") {
		d = "https://" + d
	}
	return d
}

// ImageHostReady implements storage.ImageHostPreflight.
func (p *Provider) ImageHostReady() error {
	if p.publicDomain == "" {
		return storage.ErrImageHostNeedsPublicDomain
	}
	return nil
}

// ImageDirectLink implements storage.ImageHoster: public
// domain + the object's full key (mount prefix included),
// each path segment escaped so names with spaces or CJK
// survive. ShareURL stays empty — there is no separate share
// page, the direct link is the public thing.
func (p *Provider) ImageDirectLink(_ context.Context, ref string) (storage.ImageHostLinks, error) {
	if err := p.ImageHostReady(); err != nil {
		return storage.ImageHostLinks{}, err
	}
	key := p.key(ref)
	parts := strings.Split(key, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return storage.ImageHostLinks{DirectURL: p.publicDomain + "/" + strings.Join(parts, "/")}, nil
}

// imageHostRuleID is the deterministic lifecycle rule id for
// one (prefix, days) pair, so re-running the merge replaces
// our own rule instead of stacking duplicates. The prefix is
// hashed because rule ids cannot carry slashes/CJK safely.
func imageHostRuleID(prefix string, days int) string {
	sum := sha256.Sum256([]byte(prefix))
	return fmt.Sprintf("zydrive-imagehost-expire-%dd-%s", days, hex.EncodeToString(sum[:6]))
}

const imageHostRuleIDPrefix = "zydrive-imagehost-"

// EnsureImageHostExpiry implements storage.ImageHostExpirer:
// merge an expiration rule for prefix (days after creation)
// into the bucket lifecycle configuration. Rules that are not
// ours are preserved verbatim; our own earlier rule for the
// same prefix (any lifetime) is replaced.
func (p *Provider) EnsureImageHostExpiry(ctx context.Context, prefix string, days int) error {
	if days <= 0 {
		return fmt.Errorf("s3: expiry days must be positive, got %d", days)
	}
	fullPrefix := p.key(strings.Trim(prefix, "/"))
	if fullPrefix != "" && !strings.HasSuffix(fullPrefix, "/") {
		fullPrefix += "/"
	}
	var existing []types.LifecycleRule
	out, err := p.client.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{
		Bucket: aws.String(p.bucket),
	})
	if err != nil {
		if !isNoSuchLifecycle(err) {
			return p.expiryError("GetBucketLifecycleConfiguration", err)
		}
		// No lifecycle configuration yet: start from empty.
	} else {
		existing = out.Rules
	}
	ruleID := imageHostRuleID(fullPrefix, days)
	merged := make([]types.LifecycleRule, 0, len(existing)+1)
	for _, r := range existing {
		id := aws.ToString(r.ID)
		if id == ruleID {
			continue // replaced below
		}
		if strings.HasPrefix(id, imageHostRuleIDPrefix) && rulePrefix(r) == fullPrefix {
			continue // our rule for this prefix, other lifetime
		}
		if strings.HasPrefix(id, imageHostRuleIDPrefix) && staleDateRule(rulePrefix(r), time.Now()) {
			continue // date folder long past expiry; rule spent
		}
		merged = append(merged, r)
	}
	merged = append(merged, types.LifecycleRule{
		ID:     aws.String(ruleID),
		Status: types.ExpirationStatusEnabled,
		Filter: &types.LifecycleRuleFilter{Prefix: aws.String(fullPrefix)},
		Expiration: &types.LifecycleExpiration{
			Days: aws.Int32(int32(days)),
		},
	})
	_, err = p.client.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: aws.String(p.bucket),
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{
			Rules: merged,
		},
	})
	if err != nil {
		return p.expiryError("PutBucketLifecycleConfiguration", err)
	}
	return nil
}

// staleDateRule reports whether a rule prefix is one of our
// date-folder expiry prefixes (…/YYYY-MM-DD/expire-<n>d/,
// v0.72.28) whose objects are all long expired: the folder
// date plus the lifetime plus a week's grace for lifecycle
// deletion lag is before today. Without pruning, one rule per
// day per lifetime would stack toward the bucket rule limit.
// Anything not exactly that shape is never stale.
func staleDateRule(prefix string, now time.Time) bool {
	parts := strings.Split(strings.Trim(prefix, "/"), "/")
	if len(parts) < 2 {
		return false
	}
	expireSeg, dateSeg := parts[len(parts)-1], parts[len(parts)-2]
	if !strings.HasPrefix(expireSeg, "expire-") || !strings.HasSuffix(expireSeg, "d") {
		return false
	}
	days, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(expireSeg, "expire-"), "d"))
	if err != nil || days <= 0 {
		return false
	}
	date, err := time.ParseInLocation("2006-01-02", dateSeg, now.Location())
	if err != nil {
		return false
	}
	return date.AddDate(0, 0, days+7).Before(now.Truncate(24 * time.Hour))
}

// rulePrefix reads a rule's filter prefix ("" when the rule
// filters some other way — those are never ours to replace).
func rulePrefix(r types.LifecycleRule) string {
	if r.Filter == nil {
		return ""
	}
	return aws.ToString(r.Filter.Prefix)
}

func isNoSuchLifecycle(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == "NoSuchLifecycleConfiguration"
	}
	return strings.Contains(err.Error(), "NoSuchLifecycleConfiguration")
}

// expiryError classifies a lifecycle failure: permission
// problems (the common object read/write R2 token cannot
// touch lifecycle — that needs Admin) get the sentinel so the
// app layer can explain, everything else passes through.
func (p *Provider) expiryError(op string, err error) error {
	msg := err.Error()
	var apiErr smithy.APIError
	code := ""
	if errors.As(err, &apiErr) {
		code = apiErr.ErrorCode()
	}
	if code == "AccessDenied" || code == "Unauthorized" ||
		strings.Contains(msg, "403") || strings.Contains(msg, "AccessDenied") {
		return fmt.Errorf("%w: %s", storage.ErrImageHostExpiryPermission, msg)
	}
	return &storage.ProviderError{Op: op, Provider: "s3", Err: err}
}

// imageContentTypes maps the 图床 image extensions to their
// MIME types (v0.72.29). Uploads used to set no Content-Type
// at all, so S3/R2 stored the object as
// application/octet-stream and a public 图床 link opened as a
// download instead of displaying — SVG in an <img> tag does
// not render at all without image/svg+xml. Only image
// extensions are typed: everything else keeps the previous
// unset behaviour, so uploading e.g. HTML to a public bucket
// does not silently become a served web page.
var imageContentTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".bmp": "image/bmp",
	".svg": "image/svg+xml", ".avif": "image/avif",
	".heic": "image/heic", ".heif": "image/heif",
	".ico": "image/x-icon", ".tif": "image/tiff", ".tiff": "image/tiff",
}

// imageContentType returns the MIME type for an image ref/key,
// "" for anything else.
func imageContentType(ref string) string {
	return imageContentTypes[strings.ToLower(path.Ext(ref))]
}
