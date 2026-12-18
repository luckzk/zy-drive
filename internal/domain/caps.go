// SPDX-License-Identifier: MPL-2.0
package domain

// Caps is the capability table. UI and the sync engine decide what to
// show and what to do by reading Caps only — e.g. a menu item is hidden
// when the capability is absent, never shown greyed-out and dead.
// Professional features (versions, sharing, encryption, presigned URLs)
// live behind Caps: present when the provider supports them, hidden
// otherwise, and shown directly in the file details — never hidden
// behind a fold.
type Caps struct {
	CanMkdir      bool `json:"canMkdir"`
	CanRename     bool `json:"canRename"`
	CanDelete     bool `json:"canDelete"`
	DeleteToTrash bool `json:"deleteToTrash"` // false = permanent delete

	SupportsServerSideCopy bool `json:"supportsServerSideCopy"`
	SupportsVersions       bool `json:"supportsVersions"`
	SupportsShare          bool `json:"supportsShare"`
	// SupportsRevokeShare is the revoke half of sharing: true
	// only when the driver implements storage.ShareRevoker.
	// MEGA shares but cannot revoke (no disable-export call),
	// so it reports SupportsShare=true with this false — the
	// UI then shows the link with the "remove it on the web"
	// note and never offers a dead revoke button.
	SupportsRevokeShare bool `json:"supportsRevokeShare"`
	// SupportsShareList is the list half of sharing: true only
	// when the driver implements storage.ShareLister. Only
	// Dropbox and pCloud have a list-all-links API call (v0.26.0,
	// share page); the rest report false and stay out of the
	// share page's sidebar.
	SupportsShareList bool `json:"supportsShareList"`
	// SupportsImageHost is the image-hosting (图床) half of
	// sharing (v0.72.19 pilot): true only when the driver
	// implements storage.ImageHoster, i.e. it can turn an
	// anonymous view share into a direct content URL that
	// embeds in <img>/Markdown. OneDrive only for now.
	SupportsImageHost bool `json:"supportsImageHost"`
	// SupportsTrashList is the recycle-bin half: true only when
	// the driver implements storage.TrashLister. Google Drive
	// and OneDrive have a list-trash API call (v0.32.0, trash
	// page); Box, pCloud and MEGA joined in v0.68.0; the rest
	// report false and stay out of the trash page's sidebar.
	// Dropbox has no list-trash call, S3 / local have no
	// recycle bin at all.
	SupportsTrashList bool `json:"supportsTrashList"`
	// SupportsSearch means server-side search: the provider
	// answers the query itself. A driver whose Search is only a
	// client-side walk of a local tree (MEGA) reports false —
	// Caps is the single source for "local-only": the search
	// backend, the Settings page and the Inspector's capability
	// list all read this field, never their own per-provider
	// lists.
	SupportsSearch          bool `json:"supportsSearch"`
	SupportsDelta           bool `json:"supportsDelta"` // change cursor (持续同步源端监听, v0.72.57: Google Drive/OneDrive/Dropbox)
	SupportsThumbnail       bool `json:"supportsThumbnail"`
	SupportsResumableUpload bool `json:"supportsResumableUpload"`
	SupportsEncryption      bool `json:"supportsEncryption"` // SSE / SSE-KMS / SSE-C (S3)
	SupportsStorageClass    bool `json:"supportsStorageClass"`
	SupportsPresignedURL    bool `json:"supportsPresignedUrl"`
	// SupportsMount is whether the mount can be exposed as a
	// folder in the FUSE volume ~/ZyDrive (v0.19.0, P0: only
	// Drive, Dropbox and OneDrive set it — the rest get the
	// switch hidden, never greyed-out, per project rules).
	SupportsMount bool `json:"supportsMount"`
	// SupportsFileProvider is whether this mount can be exposed
	// in Finder via Apple File Provider (v0.73.0: OneDrive and
	// Google Drive first, Dropbox joined in P1). The Settings page shows
	// the FP switch only when true; other drives get no switch
	// (capability missing = hidden, never greyed out).
	SupportsFileProvider bool `json:"supportsFileProvider"`
	// SupportsConditionalWrite is whether UploadConditional
	// (storage.ConditionalUploader) is implemented with a real
	// provider precondition (If-Match / rev). False means the
	// File Provider upload path falls back to Stat+hash
	// comparison before uploading.
	SupportsConditionalWrite bool `json:"supportsConditionalWrite"`
	// SupportsPreserveModTime (v0.72.56): upload can carry the
	// source file's modification time and the provider reports
	// it back as the file's ModTime, so size+time comparison
	// across mounts is meaningful. False means the target's
	// ModTime is its upload time (S3/R2, MEGA via go-mega,
	// 天翼云盘) and cross-mount compare must fall back to
	// size only. Evidence per provider: docs/sync-modes.md.
	SupportsPreserveModTime bool `json:"supportsPreserveModTime"`
	// SupportsRecursiveList (v0.72.62): the driver implements
	// storage.RecursiveLister — one server-side recursive
	// listing of a whole subtree (Google Drive files.list
	// global pagination + parent chain, Dropbox list_folder
	// recursive) instead of one List round-trip per folder.
	// The sync scan prefers it and falls back to the
	// per-folder walk on error. Only Google Drive and
	// Dropbox report true for now.
	SupportsRecursiveList bool `json:"supportsRecursiveList"`

	IDBased bool `json:"idBased"` // true for Drive / OneDrive

	// Limits, all explicit per driver — no global constants.
	MaxFileSize   int64    `json:"maxFileSize"`  // 0 = unknown / unlimited
	MinPartSize   int64    `json:"minPartSize"`  // multipart chunk size
	MaxPathLen    int      `json:"maxPathLen"`   // 0 = unknown
	IllegalChars  string   `json:"illegalChars"` // characters forbidden in names
	ReservedNames []string `json:"reservedNames,omitempty"`
}
