// SPDX-License-Identifier: MPL-2.0
// Package s3 implements storage.Provider for S3-compatible storage
// (Amazon S3, Cloudflare R2, MinIO, Wasabi, VersityGW) using the
// official aws-sdk-go-v2. It is the first driver: the one that validates
// the Provider interface, because S3 is prefix-based while Dropbox is
// path-based and Drive/OneDrive are ID-based.
package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	tmtypes "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/netproxy"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

const (
	// minPartSize is the S3 multipart minimum (5 MiB).
	minPartSize = 5 << 20
	// maxFileSize is the S3 single-object maximum (5 TiB).
	maxFileSize = 5 << 40
)

// Provider is an S3-backed storage.Provider. Refs are keys relative to
// the bucket root; "" is the root. S3 has no real folders: a "folder" is
// a key prefix, and Mkdir writes a zero-byte placeholder object.
type Provider struct {
	client *s3.Client
	bucket string
	prefix string // key prefix inside the bucket, "" for the whole bucket

	// R2 free-tier monitoring (v0.72.25, r2usage.go): the
	// endpoint decides whether this mount is Cloudflare R2 at
	// all; cfAccountID (non-secret config) + cfAPIToken
	// (decrypted credential, memory only) enable the GraphQL
	// usage query. cfAPIBase overrides the GraphQL endpoint
	// (tests only — the wizard never sets it). httpClient is
	// the mount's proxy-aware client, shared with the SDK.
	endpoint     string
	publicDomain string // 图床公开访问域名 (v0.72.26), "" = not set up
	cfAccountID  string
	cfAPIToken   string
	cfAPIBase    string
	httpClient   httpDoer
	now          func() time.Time
	r2Mu         sync.Mutex
	r2Cache      *domain.R2Usage
	r2CacheAt    time.Time

	mountID string       // "" while the mount is unsaved; keys resume sessions
	store   upload.Store // nil = resume disabled (fresh multipart, no persistence)

	// resumeMu serialises UploadResumable per ref: two attempts
	// for the same file must never interleave their part uploads,
	// or they would overwrite each other's persisted session.
	// Different files still upload in parallel.
	resumeMu    sync.Mutex
	resumeLocks map[string]*sync.Mutex

	// folderCache memoises placeholder-object ModTimes by full
	// key ("sub/"), zero time included (no placeholder). List
	// fills folder ModTimes with one HeadObject per folder;
	// without this, every browse refresh and every sync scan
	// re-HEADs every folder (a folder-heavy scan roughly
	// doubles its request count for a display-only date).
	// A placeholder's LastModified only moves when the
	// placeholder is rewritten, so positive entries live an
	// hour; negative ones (folder exists only as a prefix)
	// five minutes, so a placeholder created elsewhere shows
	// up soon. Our own Mkdir/Delete/Copy forget the keys they
	// touch, so in-app changes never wait out the TTL.
	folderMu    sync.Mutex
	folderCache map[string]folderModEntry
}

type folderModEntry struct {
	mtime   time.Time
	found   bool // placeholder object exists
	expires time.Time
}

const (
	folderModTTL    = time.Hour
	folderModNegTTL = 5 * time.Minute
	folderCacheMax  = 20000
)

// OpenReadRange implements storage.RangedReader (Phase 3).
var _ storage.RangedReader = (*Provider)(nil)

// NewClient builds an *s3.Client from cfg without requiring a
// bucket: ListBuckets is a service-level call (no bucket in the
// request), so the add-mount wizard's bucket refresh uses this
// instead of New. Region still defaults to us-east-1 — the SDK
// needs one for signing even for custom endpoints.
func NewClient(cfg storage.Config) (*s3.Client, error) {
	if cfg.Extra == nil {
		cfg.Extra = map[string]string{}
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	opts := []func(*config.LoadOptions) error{
		config.WithRegion(region),
	}
	if cfg.AccessKey != "" {
		opts = append(opts, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			cfg.AccessKey, cfg.SecretKey, "")))
	}
	awsCfg, err := config.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return nil, &storage.ProviderError{Op: "New", Provider: "s3", Err: err}
	}
	return s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
		o.UsePathStyle = cfg.Extra["pathStyle"] == "true"
		// Proxy-aware HTTP client (Settings -> Network): S3/R2
		// requests follow the mount's own proxy when one is set
		// (cfg.Proxy, v0.18.0), else the global setting — like
		// every other driver. Set here, not via
		// config.WithHTTPClient: LoadDefaultConfig tries to add
		// custom RootCAs to a plain *http.Client and fails when
		// the environment carries any (sandbox MITM CA). No
		// timeout: the SDK default had none either.
		o.HTTPClient = netproxy.NewClientFor(cfg.Proxy, 0)
	}), nil
}

// New builds an S3 provider. cfg.Endpoint may point at any S3-compatible
// service (R2, MinIO...); cfg.Region is required by the SDK even for
// custom endpoints. cfg.Extra["pathStyle"]="true" enables path-style
// addressing for MinIO and most self-hosted gateways.
func New(cfg storage.Config) (storage.Provider, error) {
	if cfg.Extra == nil {
		cfg.Extra = map[string]string{}
	}
	bucket := cfg.Extra["bucket"]
	if bucket == "" {
		return nil, fmt.Errorf("s3: bucket is required (cfg.Extra[\"bucket\"])")
	}
	client, err := NewClient(cfg)
	if err != nil {
		return nil, err
	}
	return &Provider{client: client, bucket: bucket, prefix: strings.Trim(cfg.Extra["prefix"], "/"),
		endpoint:     cfg.Endpoint,
		publicDomain: NormalizePublicDomain(cfg.Extra["public_domain"]),
		cfAccountID:  strings.TrimSpace(cfg.Extra["cloudflare_account_id"]),
		cfAPIToken:   strings.TrimSpace(cfg.Extra["cloudflare_api_token"]),
		cfAPIBase:    strings.TrimSpace(cfg.Extra["cloudflare_api_base"]),
		httpClient:   netproxy.NewClientFor(cfg.Proxy, 0),
		now:          time.Now,
		mountID:      cfg.MountID, store: cfg.ResumeStore, resumeLocks: map[string]*sync.Mutex{}}, nil
}

// Caps declares S3 capabilities. Versions and server-side copy are
// real (Versions/Restore/Copy below); Versions() returns an empty
// list — not an error — when the bucket has versioning off, so the
// UI shows "no versions" instead of failing the Inspector.
func (p *Provider) Caps() domain.Caps {
	return domain.Caps{
		CanMkdir: true, CanRename: true, CanDelete: true, DeleteToTrash: false,
		SupportsServerSideCopy:  true,
		SupportsVersions:        true,
		SupportsShare:           false, // no per-object share links on S3/R2 (bucket policy is account-level, not a file link); the shareable thing here is the presigned URL below
		SupportsRevokeShare:     false,
		SupportsSearch:          false,
		SupportsDelta:           false, // no cursor; full scan + ETag compare
		SupportsThumbnail:       false,
		SupportsResumableUpload: true, // v0.23.0: hand-written multipart with a persisted session (resume.go); small files still go through the transfer manager
		SupportsEncryption:      true,
		SupportsStorageClass:    true,
		SupportsPresignedURL:    true,
		SupportsImageHost:       true, // v0.72.26: direct link = public domain + key; needs the domain filled in the mount edit (ImageHostReady says so when missing)
		// SupportsPreserveModTime stays false (v0.72.56): S3/R2
		// LastModified is a server-assigned system field —
		// PutObject/CopyObject take no parameter to set it, and
		// user metadata (x-amz-meta-*) is never reported back as
		// ModTime — so an uploaded object's ModTime is its
		// upload time.
		SupportsPreserveModTime: false,
		IDBased:                 false,
		MaxFileSize:             maxFileSize,
		MinPartSize:             minPartSize,
	}
}

// key converts a display ref into a full object key.
func (p *Provider) key(ref string) string {
	ref = strings.Trim(ref, "/")
	if p.prefix == "" {
		return ref
	}
	if ref == "" {
		return p.prefix
	}
	return p.prefix + "/" + ref
}

// List returns direct children of ref. Pagination is consumed inside.
func (p *Provider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	prefix := p.key(ref)
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	paginator := s3.NewListObjectsV2Paginator(p.client, &s3.ListObjectsV2Input{
		Bucket:    aws.String(p.bucket),
		Prefix:    aws.String(prefix),
		Delimiter: aws.String("/"),
	})
	var out []domain.Node
	// Folder (CommonPrefix) nodes carry no LastModified in the
	// listing itself; their placeholder object ("sub/", written
	// by Mkdir and most S3 tools) does. Collect them and fill
	// ModTime from a HeadObject per folder after pagination —
	// a folder without a placeholder keeps the zero time, which
	// the UI renders as "—" (never an invented date).
	type folderAt struct {
		idx int
		key string
	}
	var folders []folderAt
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, p.wrap("List", err)
		}
		for _, cp := range page.CommonPrefixes {
			key := aws.ToString(cp.Prefix)
			folders = append(folders, folderAt{idx: len(out), key: key})
			out = append(out, domain.Node{
				Ref:   p.displayRef(key),
				Path:  "/" + p.displayRef(key),
				Name:  baseName(strings.TrimSuffix(key, "/")),
				IsDir: true, Size: -1,
			})
		}
		for _, obj := range page.Contents {
			key := aws.ToString(obj.Key)
			if key == prefix { // the directory placeholder itself
				continue
			}
			out = append(out, domain.Node{
				Ref:          p.displayRef(key),
				Path:         "/" + p.displayRef(key),
				Name:         baseName(key),
				Size:         aws.ToInt64(obj.Size),
				ModTime:      aws.ToTime(obj.LastModified),
				Hash:         strings.Trim(aws.ToString(obj.ETag), `"`),
				HashKind:     "etag",
				Mime:         mimeOf(key),
				StorageClass: string(obj.StorageClass),
			})
		}
	}
	// Fill folder ModTimes from placeholder objects, bounded
	// concurrency so a folder-heavy listing (86 date folders)
	// does not fire 86 simultaneous HEADs. A missing placeholder
	// (404) or any HEAD error leaves the zero time — display
	// only, never fail the listing over it. Cached entries
	// (folderModTime) make repeat listings HEAD-free.
	if len(folders) > 0 {
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		for _, f := range folders {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				out[f.idx].ModTime, _ = p.folderModTime(ctx, f.key)
			}()
		}
		wg.Wait()
	}
	return out, nil
}

// folderModTime returns the placeholder object key's
// LastModified and whether the placeholder exists. No
// placeholder (or a failed HEAD — display only, never an
// error) reports found=false with the zero time; a
// placeholder whose HEAD carries no LastModified reports
// found=true with the zero time, so Stat still recognises
// an empty folder. Results are memoised per Provider
// (see folderCache).
func (p *Provider) folderModTime(ctx context.Context, key string) (time.Time, bool) {
	now := time.Now()
	if p.now != nil {
		now = p.now()
	}
	p.folderMu.Lock()
	if e, ok := p.folderCache[key]; ok && now.Before(e.expires) {
		p.folderMu.Unlock()
		return e.mtime, e.found
	}
	p.folderMu.Unlock()

	var mtime time.Time
	head, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(p.bucket), Key: aws.String(key),
	})
	found := err == nil
	if found {
		mtime = aws.ToTime(head.LastModified)
	}
	ttl := folderModTTL
	if !found {
		ttl = folderModNegTTL
	}
	p.folderMu.Lock()
	if p.folderCache == nil {
		p.folderCache = map[string]folderModEntry{}
	}
	if len(p.folderCache) >= folderCacheMax {
		for k, e := range p.folderCache {
			if !now.Before(e.expires) {
				delete(p.folderCache, k)
			}
		}
		if len(p.folderCache) >= folderCacheMax {
			clear(p.folderCache)
		}
	}
	p.folderCache[key] = folderModEntry{mtime: mtime, found: found, expires: now.Add(ttl)}
	p.folderMu.Unlock()
	return mtime, found
}

// forgetFolderMod drops cached placeholder ModTimes for key
// and everything under it, after our own mutation rewrote or
// removed those placeholders.
func (p *Provider) forgetFolderMod(key string) {
	p.folderMu.Lock()
	defer p.folderMu.Unlock()
	for k := range p.folderCache {
		if k == key || strings.HasPrefix(k, key) {
			delete(p.folderCache, k)
		}
	}
}

// Stat returns metadata for one node.
func (p *Provider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	key := p.key(ref)
	out, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(p.bucket), Key: aws.String(key),
	})
	if err != nil {
		if isNotFound(err) {
			// Maybe a directory: its placeholder object ("sub/")
			// carries the folder's LastModified; without one,
			// probe for children under prefix/ and leave the
			// zero time (UI shows "—").
			dir := domain.Node{Ref: ref, Path: "/" + strings.Trim(ref, "/"),
				Name: baseName(strings.TrimSuffix(ref, "/")), IsDir: true, Size: -1}
			if mt, found := p.folderModTime(ctx, strings.TrimSuffix(key, "/")+"/"); found {
				dir.ModTime = mt
				return dir, nil
			}
			children, lerr := p.List(ctx, ref)
			if lerr == nil && len(children) > 0 {
				return dir, nil
			}
			return domain.Node{}, &storage.ProviderError{Op: "Stat", Provider: "s3",
				Err: fmt.Errorf("object not found: %s: %w", ref, storage.ErrNotFound)}
		}
		return domain.Node{}, p.wrap("Stat", err)
	}
	return domain.Node{
		Ref: ref, Path: "/" + strings.Trim(ref, "/"), Name: baseName(key),
		Size:    aws.ToInt64(out.ContentLength),
		ModTime: aws.ToTime(out.LastModified),
		Hash:    strings.Trim(aws.ToString(out.ETag), `"`), HashKind: "etag",
		Mime: aws.ToString(out.ContentType),
		// HeadObject reports the object's storage class; S3 has
		// no creation time, so CreatedAt stays empty.
		StorageClass: string(out.StorageClass),
	}, nil
}

// OpenRead streams a file for download.
func (p *Provider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	out, err := p.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(p.bucket), Key: aws.String(p.key(ref)),
	})
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	return out.Body, nil
}

// OpenReadRange implements storage.RangedReader: exactly
// [offset, offset+length) bytes of the object, via the SDK
// GetObject with a Range input. Range is not one of the SigV4
// signed headers, so it rides on the normal signed request
// unchanged — the presign path (PresignedURL/DirectURL) signs
// only method, host and query, and a ranged presigned GET would
// work the same way, but OpenReadRange reuses the SDK client
// (auth, retry, proxy) instead of minting a URL. The size comes
// from a HeadObject first, so the bounds check and the
// end-of-file clamp are exact. A missing Content-Range on the
// response (server ignored Range and answered 200) or a
// Content-Range that does not start at offset is an error, never
// a misaligned stream.
func (p *Provider) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length <= 0 {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("s3: invalid range offset=%d length=%d", offset, length))
	}
	key := p.key(ref)
	head, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(p.bucket), Key: aws.String(key),
	})
	if err != nil {
		if isNotFound(err) {
			return nil, &storage.ProviderError{Op: "OpenReadRange", Provider: "s3",
				Err: fmt.Errorf("object not found: %s: %w", ref, storage.ErrNotFound)}
		}
		return nil, p.wrap("OpenReadRange", err)
	}
	size := aws.ToInt64(head.ContentLength)
	if offset >= size {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("s3: range offset %d beyond object size %d", offset, size))
	}
	if length > size-offset {
		length = size - offset
	}
	out, err := p.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(p.bucket), Key: aws.String(key),
		Range: aws.String(fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)),
	})
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	if out.ContentRange == nil {
		defer out.Body.Close()
		return nil, p.wrap("OpenReadRange", fmt.Errorf("s3: ranged download returned no Content-Range (server ignored Range)"))
	}
	if err := checkContentRange(aws.ToString(out.ContentRange), offset, length); err != nil {
		defer out.Body.Close()
		return nil, p.wrap("OpenReadRange", err)
	}
	return out.Body, nil
}

// checkContentRange validates a "bytes <start>-<end>/<total>"
// Content-Range against the range that was asked for: the server
// must start exactly at offset and must not return more than
// length bytes (fewer is the end-of-file truncation). A missing
// or unparsable header is an error — a 206 without it cannot be
// trusted to be the requested slice.
func checkContentRange(v string, offset, length int64) error {
	var start, end, total int64
	if _, err := fmt.Sscanf(v, "bytes %d-%d/%d", &start, &end, &total); err != nil {
		return fmt.Errorf("invalid Content-Range %q", v)
	}
	if start != offset {
		return fmt.Errorf("Content-Range starts at %d, want %d", start, offset)
	}
	if end < start || end-start+1 > length {
		return fmt.Errorf("Content-Range %q returns %d bytes, want at most %d", v, end-start+1, length)
	}
	return nil
}

// DirectURL implements storage.DirectURLer: a short-lived (15
// minute) presigned GET URL, signed locally — no network round-trip
// to mint it. The webview loads it directly for in-app preview
// (<img>/<video>/<iframe>), which needs a URL that works without
// extra headers. A presigned URL carries its own signature in the
// query string; it never carries the raw credentials.
func (p *Provider) DirectURL(ctx context.Context, ref string) (string, error) {
	return p.presign(ctx, "DirectURL", ref, 15*time.Minute)
}

// presignTTL is the lifetime of a user-facing presigned URL
// (v0.22.0, storage.Presigner): 1 hour — long enough to copy out
// and open, short enough that a leaked link dies the same day.
// The preview DirectURL keeps its own 15 minutes.
const presignTTL = time.Hour

// PresignedURL implements storage.Presigner: a 1-hour presigned
// GET URL, signed locally like DirectURL. The returned expiry is
// the real one (now + presignTTL), so the UI can show it.
func (p *Provider) PresignedURL(ctx context.Context, ref string) (string, time.Time, error) {
	u, err := p.presign(ctx, "PresignedURL", ref, presignTTL)
	if err != nil {
		return "", time.Time{}, err
	}
	return u, time.Now().Add(presignTTL), nil
}

// presign mints a presigned GET URL for ref with the given TTL.
// Signing is purely local (no network): the URL carries the
// signature in its query string, never the raw credentials.
func (p *Provider) presign(ctx context.Context, op, ref string, ttl time.Duration) (string, error) {
	presigner := s3.NewPresignClient(p.client)
	req, err := presigner.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(p.bucket), Key: aws.String(p.key(ref)),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", p.wrap(op, err)
	}
	return req.URL, nil
}

// Upload writes a file, using multipart upload for large files.
// The transfer manager picks single vs multipart from the size
// automatically; both the part size and the multipart threshold
// are minPartSize (5 MiB), the same split the old
// feature/s3/manager uploader used (deprecated upstream, SA1019).
func (p *Provider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	uploader := transfermanager.New(p.client, func(o *transfermanager.Options) {
		o.PartSizeBytes = minPartSize
		o.MultipartUploadThreshold = minPartSize
	})
	input := &transfermanager.UploadObjectInput{
		Bucket: aws.String(p.bucket), Key: aws.String(p.key(ref)), Body: r,
	}
	if ct := imageContentType(ref); ct != "" {
		input.ContentType = aws.String(ct)
	}
	_, err := uploader.UploadObject(ctx, input)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	return p.Stat(ctx, ref)
}

// Mkdir creates a zero-byte placeholder object for a folder prefix.
func (p *Provider) Mkdir(ctx context.Context, ref string) error {
	key := p.key(ref)
	if !strings.HasSuffix(key, "/") {
		key += "/"
	}
	_, err := p.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(p.bucket), Key: aws.String(key),
		Body: strings.NewReader(""),
	})
	if err == nil {
		p.forgetFolderMod(key)
	}
	return p.wrapErr("Mkdir", err)
}

// Rename copies the object server-side, then deletes the source.
// Directory rename is not a single S3 operation; callers rename files,
// and the app layer renames directories by listing + renaming children.
func (p *Provider) Rename(ctx context.Context, src, dst string) error {
	if err := p.Copy(ctx, src, dst); err != nil {
		return err
	}
	if err := p.Delete(ctx, src); err != nil {
		return p.wrap("Rename", err)
	}
	return nil
}

// Copy implements storage.Copier via CopyObject: a same-bucket,
// same-mount server-side copy — the bytes never leave S3/R2.
// It never deletes the source: Rename and moves delete it
// themselves, after the copy succeeded.
func (p *Provider) Copy(ctx context.Context, src, dst string) error {
	_, err := p.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String(p.bucket),
		Key:        aws.String(p.key(dst)),
		CopySource: aws.String(p.bucket + "/" + p.key(src)),
	})
	if err == nil {
		p.forgetFolderMod(strings.TrimSuffix(p.key(dst), "/") + "/")
	}
	return p.wrapErr("Copy", err)
}

// Versions implements storage.Versioner via ListObjectVersions.
// Each version node names the same object and carries its version
// id in Extra["versionId"]. A bucket with versioning off (or
// suspended) has no history to list: Versions returns an empty
// list, not an error, so the UI can say "no versions" instead of
// failing. Delete markers carry no bytes and are not restorable,
// so they are skipped.
func (p *Provider) Versions(ctx context.Context, ref string) ([]domain.Node, error) {
	ver, err := p.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{
		Bucket: aws.String(p.bucket),
	})
	if err != nil {
		return nil, p.wrap("Versions", err)
	}
	if ver.Status != types.BucketVersioningStatusEnabled {
		return []domain.Node{}, nil
	}
	key := p.key(ref)
	paginator := s3.NewListObjectVersionsPaginator(p.client, &s3.ListObjectVersionsInput{
		Bucket: aws.String(p.bucket),
		Prefix: aws.String(key),
	})
	var out []domain.Node
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, p.wrap("Versions", err)
		}
		for _, v := range page.Versions {
			// Prefix also matches longer keys ("a.txt" matches
			// "a.txt2"); only the exact key is this file's history.
			if aws.ToString(v.Key) != key {
				continue
			}
			versionID := aws.ToString(v.VersionId)
			if versionID == "" {
				continue
			}
			out = append(out, domain.Node{
				Ref:      ref,
				Path:     "/" + strings.Trim(ref, "/"),
				Name:     baseName(key),
				Size:     aws.ToInt64(v.Size),
				ModTime:  aws.ToTime(v.LastModified),
				Hash:     strings.Trim(aws.ToString(v.ETag), `"`),
				HashKind: "etag",
				Mime:     mimeOf(key),
				Extra:    map[string]string{"versionId": versionID},
			})
		}
	}
	return out, nil
}

// Restore implements storage.Versioner: download the named version
// (GetObject with VersionId) and re-upload it as the current head.
// The restored version itself stays in history, so a restore is
// undoable by restoring the previous head. The bytes stream
// GetObject -> transfer manager in 5 MiB parts and are never
// buffered whole in memory; a plain PutObject cannot take this
// unseekable stream (the SDK needs TLS for its trailing
// checksum), which is why the transfer manager does the upload.
// The restore carries the original version's ContentType and
// StorageClass, so the new head keeps the old metadata instead
// of falling back to the bucket defaults.
func (p *Provider) Restore(ctx context.Context, ref, versionID string) error {
	key := p.key(ref)
	head, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket:    aws.String(p.bucket),
		Key:       aws.String(key),
		VersionId: aws.String(versionID),
	})
	if err != nil {
		return p.wrap("Restore", err)
	}
	out, err := p.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket:    aws.String(p.bucket),
		Key:       aws.String(key),
		VersionId: aws.String(versionID),
	})
	if err != nil {
		return p.wrap("Restore", err)
	}
	defer out.Body.Close()
	uploader := transfermanager.New(p.client, func(o *transfermanager.Options) {
		o.PartSizeBytes = minPartSize
		o.MultipartUploadThreshold = minPartSize
	})
	input := &transfermanager.UploadObjectInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(key),
		Body:   out.Body,
	}
	if ct := aws.ToString(head.ContentType); ct != "" {
		input.ContentType = aws.String(ct)
	}
	if sc := head.StorageClass; sc != "" {
		input.StorageClass = tmtypes.StorageClass(sc)
	}
	_, err = uploader.UploadObject(ctx, input)
	return p.wrapErr("Restore", err)
}

// Delete removes one node. For a file it deletes the single
// object; for a folder (a key prefix) it deletes every object
// under the prefix — S3 has no real folders, and deleting only
// the zero-byte placeholder left the contents behind
// (capability matrix §5.1, known gap). The children are listed
// first (one extra ListObjectsV2 per delete, capped at one page
// probe when the prefix is empty) and removed in batches of
// 1000 via DeleteObjects; a batch that reports per-key errors
// fails the call with the failed keys named, never silently
// partial. The bucket root (ref "") is refused: its prefix
// would match the whole mount. A file and a folder can share
// one key on S3 ("sub" the file vs "sub/" the folder); deleting
// the ref removes both — the prefix wins when children exist.
// Other drivers already delete folders recursively (Drive,
// OneDrive, local RemoveAll), so this only brings S3 in line;
// the sync engine deletes deepest-first and enumerates every
// file, so its folder deletes find only the placeholder left.
func (p *Provider) Delete(ctx context.Context, ref string) error {
	if strings.Trim(ref, "/") == "" {
		return p.wrap("Delete", fmt.Errorf("s3: 不能删除根目录"))
	}
	key := p.key(ref)
	children, err := p.listKeysUnder(ctx, key+"/")
	if err != nil {
		return err
	}
	if len(children) > 0 {
		if err := p.deleteObjects(ctx, children); err != nil {
			return err
		}
	}
	// The object itself: the file, or a same-named file that
	// shares the folder's key. DeleteObject is idempotent — a
	// missing key succeeds — so this is also the whole
	// file-delete path when there were no children.
	_, err = p.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(p.bucket), Key: aws.String(key),
	})
	if err == nil {
		p.forgetFolderMod(strings.TrimSuffix(key, "/") + "/")
	}
	return p.wrapErr("Delete", err)
}

// listKeysUnder returns every object key under prefix (no
// delimiter: the whole subtree), paginated.
func (p *Provider) listKeysUnder(ctx context.Context, prefix string) ([]string, error) {
	paginator := s3.NewListObjectsV2Paginator(p.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(p.bucket), Prefix: aws.String(prefix),
	})
	var keys []string
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, p.wrap("Delete", err)
		}
		for _, obj := range page.Contents {
			keys = append(keys, aws.ToString(obj.Key))
		}
	}
	return keys, nil
}

// deleteObjects deletes keys in batches of 1000 (the
// DeleteObjects limit). A response that names per-key failures
// returns an error listing them — a half-deleted folder must
// not report success.
func (p *Provider) deleteObjects(ctx context.Context, keys []string) error {
	const batchSize = 1000
	var failed []string
	for len(keys) > 0 {
		n := min(batchSize, len(keys))
		batch := keys[:n]
		keys = keys[n:]
		ids := make([]types.ObjectIdentifier, 0, len(batch))
		for _, k := range batch {
			ids = append(ids, types.ObjectIdentifier{Key: aws.String(k)})
		}
		out, err := p.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(p.bucket),
			Delete: &types.Delete{Objects: ids},
		})
		if err != nil {
			return p.wrap("Delete", err)
		}
		for _, e := range out.Errors {
			failed = append(failed, fmt.Sprintf("%s (%s)", aws.ToString(e.Key), aws.ToString(e.Code)))
		}
	}
	if len(failed) > 0 {
		return p.wrap("Delete", fmt.Errorf("s3: 删除文件夹时 %d 个对象删除失败：%s", len(failed), strings.Join(failed, "；")))
	}
	return nil
}

// displayRef strips the provider prefix back to a user-facing ref.
func (p *Provider) displayRef(key string) string {
	if p.prefix == "" {
		return strings.TrimSuffix(key, "/")
	}
	rest := strings.TrimPrefix(key, p.prefix+"/")
	return strings.TrimSuffix(rest, "/")
}

func (p *Provider) wrap(op string, err error) error {
	return &storage.ProviderError{Op: op, Provider: "s3", Err: err}
}

func (p *Provider) wrapErr(op string, err error) error {
	if err == nil {
		return nil
	}
	return p.wrap(op, err)
}

func isNotFound(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NotFound", "NoSuchKey", "NoSuchBucket", "404":
			return true
		}
	}
	var nsk *types.NoSuchKey
	return errors.As(err, &nsk)
}

func baseName(key string) string {
	key = strings.TrimSuffix(key, "/")
	return path.Base(key)
}

func mimeOf(key string) string {
	switch strings.ToLower(path.Ext(key)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".mp4":
		return "video/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".pdf":
		return "application/pdf"
	case ".txt", ".md":
		return "text/plain"
	case ".zip":
		return "application/zip"
	default:
		return "application/octet-stream"
	}
}

// Ensure Provider implements storage.Provider at compile time.
// Plain S3 has no quota API: there is no bucket-level
// "used/total" to query, so QuotaDetail reports Unlimited and
// the UI shows "不限量" instead of a made-up number. The one
// exception is Cloudflare R2 with a saved API token, where the
// GraphQL Analytics API reports account usage against the free
// tier (r2usage.go, v0.72.25).
var (
	_ storage.Provider            = (*Provider)(nil)
	_ storage.Copier              = (*Provider)(nil)
	_ storage.Versioner           = (*Provider)(nil)
	_ storage.ResumableUploader   = (*Provider)(nil)
	_ storage.QuotaSource         = (*Provider)(nil)
	_ storage.DetailedQuotaSource = (*Provider)(nil)
	_ storage.ImageHoster         = (*Provider)(nil)
	_ storage.ImageHostPreflight  = (*Provider)(nil)
	_ storage.ImageHostExpirer    = (*Provider)(nil)
)
