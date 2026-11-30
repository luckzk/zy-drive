// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// ScanTargetForFile returns the target-side snapshot for a sync job
// whose source root is a single file: exactly the file the job
// expects on the target, at DstRef/name. It Stats that one path —
// no recursive walk of the target directory — so a target folder
// holding thousands of unrelated files costs one API call, and
// files that are not the sync target never enter the snapshot. In
// particular a Mirror plan can no longer propose deleting them
// (Compare only sees target-only nodes that are actually in the
// snapshot; before this, a single-file Mirror preview carried a
// delete item for every unrelated file in the target folder).
//
//   - file exists → a snapshot with that one node, keyed "/"+name
//     (the same relative key a full scan would give it, so Compare
//     and the plan builders see an unchanged world);
//   - file provably absent (storage.IsNotFound) → an empty
//     snapshot, nil error: the plan is a plain copy;
//   - any other Stat error → the error, never an empty snapshot.
//     An ambiguous failure must never be mistaken for "missing":
//     a bidirectional plan built on a mistaken-empty snapshot
//     would silently drop conflict detection and overwrite the
//     target's newer copy.
//
// A target path that turns out to be a directory of the same name
// is kept as that one directory node, exactly as a full scan
// would report it — Compare then flags file-vs-directory as
// modified, and the upload fails at execution like before. The
// helper does not invent a friendlier answer for that case.
//
// name is the source file's basename; it is never a path, so the
// join below cannot escape DstRef. DstRef keeps its scheme
// ("local://..." included): path.Join would collapse the "//",
// so the join is a plain string concatenation.
func ScanTargetForFile(ctx context.Context, p storage.Provider, dstRef, name string) (*Snapshot, error) {
	name = path.Base(strings.Trim(name, "/"))
	if name == "" || name == "." || name == "/" {
		return nil, fmt.Errorf("sync: ScanTargetForFile needs a file name, got %q", name)
	}
	targetRef := strings.TrimRight(dstRef, "/")
	if targetRef == "" {
		targetRef = "/" + name
	} else {
		targetRef = targetRef + "/" + name
	}
	node, err := p.Stat(ctx, targetRef)
	if err != nil {
		if storage.IsNotFound(err) {
			return &Snapshot{Nodes: map[string]domain.Node{}}, nil
		}
		return nil, err
	}
	if node.Name == "" && node.Ref == "" {
		// A Stat that returns a zero node with nil error carries
		// no information (a test mock does this) — it is not
		// evidence the file exists, so it fails instead of
		// seeding a phantom node. Same rule as Scan.
		return nil, fmt.Errorf("sync: ScanTargetForFile: Stat(%q) returned an empty node", targetRef)
	}
	nn := node
	nn.Path = "/" + name
	return &Snapshot{Nodes: map[string]domain.Node{nn.Path: nn}}, nil
}
