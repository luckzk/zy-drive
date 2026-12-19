// SPDX-License-Identifier: MPL-2.0
package onedrive

// conditional.go — storage.ConditionalUploader for OneDrive
// (v0.73.0, File Provider): PUT /items/{id}/content with
// If-Match: <eTag captured at materialisation>. Graph
// answers 412 when the item changed in between; that maps
// to storage.ErrConflict and the FP layer uploads a conflict
// copy instead of overwriting.
//
// Only the simple-PUT path (<= 4 MiB) can carry the
// precondition: createUploadSession has no If-Match slot.
// Larger files return storage.ErrNotImplemented and the
// caller falls back to Stat+sha1 comparison (the race
// window that leaves is documented in plan §8.1).
// 真账号待验: If-Match behaviour on personal vs work/school
// accounts (M2 session).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

func (p *Provider) UploadConditional(ctx context.Context, ref string, r io.Reader, size int64, baseVersion string) (domain.Node, error) {
	if baseVersion == "" {
		return domain.Node{}, storage.ErrNotImplemented
	}
	if size < 0 || size > simpleUploadLimit {
		return domain.Node{}, storage.ErrNotImplemented
	}
	// resolveLive, not resolve: a stale path->ID cache entry
	// for a remotely deleted file must answer not-found
	// (fileops conflict-copies), not PUT content onto the
	// recycle-bin item (2026-12-19 audit).
	id, err := p.resolveLive(ctx, "UploadConditional", ref)
	if err != nil {
		return domain.Node{}, err
	}
	data, err := io.ReadAll(io.LimitReader(r, simpleUploadLimit+1))
	if err != nil {
		return domain.Node{}, p.wrap("UploadConditional", err)
	}
	u := p.apiBase + "/me/drive/items/" + url.PathEscape(id) + "/content"
	req, err := p.newRequest(ctx, http.MethodPut, u, bytes.NewReader(data))
	if err != nil {
		return domain.Node{}, p.wrap("UploadConditional", err)
	}
	req.Header.Set("Content-Type", mimeOf(ref))
	req.Header.Set("If-Match", baseVersion)
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return domain.Node{}, p.wrap("UploadConditional", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return domain.Node{}, storage.ErrConflict
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return domain.Node{}, p.wrap("UploadConditional", p.readError(resp))
	}
	var it driveItem
	if err := json.NewDecoder(resp.Body).Decode(&it); err != nil {
		return domain.Node{}, p.wrap("UploadConditional", err)
	}
	if it.Size != int64(len(data)) {
		return domain.Node{}, p.wrap("UploadConditional", fmt.Errorf(
			"onedrive: size mismatch after conditional upload: OneDrive says %d, local is %d",
			it.Size, len(data)))
	}
	node := it.node(ref)
	return p.applyUploadModTime(ctx, node)
}
