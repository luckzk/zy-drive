// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"context"
	"fmt"

	"github.com/luckzk/zy-drive/internal/storage"
)

// Thumbnail implements storage.Thumber from the icon tiers the
// list already returned (plan §2.9/§3.2): no extra request. The
// preview tier is max600 first, then largeUrl, then the list
// smallUrl in Node.ThumbURL. G11: max600 is documented as an
// iconOption-10 tier while the list asks iconOption=5, so it may
// be empty — fall through instead of failing. A file with no
// tier at all (and no smallUrl) has no thumbnail.
func (p *Provider) Thumbnail(ctx context.Context, ref string) (string, error) {
	n, err := p.Stat(ctx, ref)
	if err != nil {
		return "", err
	}
	if n.IsDir {
		return "", p.wrap("Thumbnail", fmt.Errorf("cloud189: 文件夹没有缩略图"))
	}
	if u := n.Extra["icon_max600"]; u != "" {
		return u, nil
	}
	if u := n.Extra["icon_large"]; u != "" {
		return u, nil
	}
	if n.ThumbURL != "" {
		return n.ThumbURL, nil
	}
	return "", p.wrap("Thumbnail", fmt.Errorf("cloud189: 没有缩略图：%s", ref))
}

// Compile-time check: Thumbnail is only advertised through Caps
// when the interface is really there (contracttest pins it).
var _ storage.Thumber = (*Provider)(nil)
