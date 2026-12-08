// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"fmt"
	"sort"
	"strings"

	"github.com/luckzk/zy-drive/internal/domain"
)

// searchLocalFetchLimit bounds the candidate rows read before the
// filename filter + relevance sort (S9): the SQL LIKE is deliberately
// broad (path substring), so more rows than the final limit are
// fetched, filtered by file name in Go, sorted, and only then
// truncated — truncating before sorting would keep an arbitrary
// path-ordered slice instead of the best matches.
const searchLocalFetchLimit = 500

// SearchLocal searches the node cache by file NAME substring (S9).
// Results are explicitly local-cache results: the UI labels them
// "本地结果" when the provider has no server-side search (see
// storage.Searcher).
//
// Name, not path, is matched — the same semantics as every live
// search: searching a folder name returns the folder itself, not
// everything underneath it (the old path-substring match returned
// all children of a matching folder). The SQL LIKE still prefilters
// on the path (SQLite has no basename function worth the
// contortion); the name filter runs in Go over at most
// searchLocalFetchLimit candidates.
func (db *DB) SearchLocal(mountID, query string, limit int) ([]domain.Node, error) {
	if db.vaultMount(mountID) {
		return db.searchLocalVault(mountID, query, limit)
	}
	if limit <= 0 {
		limit = 50
	}
	fetch := limit * 10
	if fetch < searchLocalFetchLimit {
		fetch = searchLocalFetchLimit
	}
	rows, err := db.SQL.Query(`SELECT path, ref, is_dir, size, mod_time, hash, hash_kind, mime,
		storage_class, created_at, shared, thumb_url, stable_id,
		web_url, shared_read_only, not_downloadable
		FROM nodes WHERE mount_id = ? AND path LIKE ? ORDER BY path ASC LIMIT ?`,
		mountID, "%"+escapeLike(query)+"%", fetch)
	if err != nil {
		return nil, fmt.Errorf("cache: search local: %w", err)
	}
	defer rows.Close()
	var out []domain.Node
	q := strings.ToLower(query)
	for rows.Next() {
		var n domain.Node
		var isDir int
		var modTime string
		var shared, sharedReadOnly, notDownloadable int
		if err := rows.Scan(&n.Path, &n.Ref, &isDir, &n.Size, &modTime, &n.Hash, &n.HashKind, &n.Mime,
			&n.StorageClass, &n.CreatedAt, &shared, &n.ThumbURL, &n.StableID,
			&n.WebURL, &sharedReadOnly, &notDownloadable); err != nil {
			return nil, err
		}
		n.IsDir = isDir != 0
		n.Shared = shared != 0
		n.SharedReadOnly = sharedReadOnly != 0
		n.NotDownloadable = notDownloadable != 0
		// v0.25.0 E9/#7: ModTime was never parsed here at all
		// (zero time on every local-search hit); parse it at
		// full precision like ListCached does.
		n.ModTime = parseModTime(modTime)
		n.Name = baseName(n.Path)
		// Filename match only: a folder-name hit must not drag
		// in everything stored under that folder.
		if !strings.Contains(strings.ToLower(n.Name), q) {
			continue
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Sort by relevance first, then truncate (S9): the caller
	// gets the best matches, not the first 50 in path order.
	SortSearchNodes(out, query)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// SortSearchNodes orders search results by relevance to the query
// — the one ordering every search source shares (S9), so a live
// list and a local list read the same way: an exact name match
// first, then names starting with the query, then names containing
// it; ties break by name (case-insensitive), then path. No
// directory-first bias: live providers do not order that way, and
// a folder that matches is just a match.
func SortSearchNodes(nodes []domain.Node, query string) {
	q := strings.ToLower(strings.TrimSpace(query))
	rank := func(name string) int {
		n := strings.ToLower(name)
		switch {
		case n == q:
			return 0
		case strings.HasPrefix(n, q):
			return 1
		case strings.Contains(n, q):
			return 2
		default:
			return 3
		}
	}
	sort.SliceStable(nodes, func(i, j int) bool {
		ri, rj := rank(nodes[i].Name), rank(nodes[j].Name)
		if ri != rj {
			return ri < rj
		}
		ni, nj := strings.ToLower(nodes[i].Name), strings.ToLower(nodes[j].Name)
		if ni != nj {
			return ni < nj
		}
		return nodes[i].Path < nodes[j].Path
	})
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}
