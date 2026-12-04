// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"context"

	"github.com/luckzk/zy-drive/internal/storage"
)

// Quota implements storage.QuotaSource via
// GET {API}/portal/getUserSizeInfo.action (plan §2.9): the
// personal cloud's used/total come from cloudCapacityInfo. On a
// family mount the family cloud's used/total come from
// familyCapacityInfo instead — same endpoint, same call, the
// other half of the answer. A total <= 0 means the provider
// reports no total — callers must not invent one (see the
// QuotaSource contract).
func (p *Provider) Quota(ctx context.Context) (used, total int64, err error) {
	var resp CapacityResp
	if _, err := p.api.get(ctx, "/portal/getUserSizeInfo.action", nil, &resp); err != nil {
		return 0, 0, p.wrap("Quota", err)
	}
	if p.family {
		info := resp.FamilyCapacityInfo
		return info.UsedSize, info.TotalSize, nil
	}
	info := resp.CloudCapacityInfo
	return info.UsedSize, info.TotalSize, nil
}

// Compile-time check: Quota is only advertised through Caps when
// the interface is really there (contracttest pins it).
var _ storage.QuotaSource = (*Provider)(nil)
