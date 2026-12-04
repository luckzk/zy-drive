// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
)

// family_test.go — the family cloud (Phase 7, plan §2.9,
// docs/189-family-cloud.md). The mock serves the /family/*
// endpoints with the same in-memory fixture map (family root is
// ""), signed with the family keys (SK-FAM). Every test asserts
// the driver really took the family endpoints with the family
// signing pair — not the personal ones — because a driver that
// silently fell back to personal keys would pass a list test
// while talking to the wrong cloud.
//
// What the mock CANNOT prove (honest scope): whether the test
// account actually has a family space, the real familyId pick
// against several families, and the real server's transfer
// semantics — those are Mac-verification items
// (docs/189-family-cloud.md §4).

// seedFamilyFS fills the mock with the family fixture: a family
// root ("") with one folder, one file and one photo, plus a
// personal root ("-11") with the transfer destination folder.
func seedFamilyFS(m *mock189) {
	m.fs[""] = []mock189Entry{
		{id: "7001", name: "全家照片", isDir: true, lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16"},
		{id: "7002", name: "famfile.txt", size: 9, md5: "d41d8cd98f00b204e9800998ecf8427e", lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16", content: "famfile!\n"},
		{id: "7003", name: "fam.jpg", size: 4, md5: "abcd1234", lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16",
			smallURL: "http://cdn.example.com/small/7003", content: "JPEG"},
	}
	m.fs["7001"] = []mock189Entry{
		{id: "7004", name: "inner.txt", size: 5, md5: "", lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16", content: "inner"},
	}
	m.fs["-11"] = []mock189Entry{
		{id: "1001", name: "dest", isDir: true, lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16"},
	}
	m.fs["1001"] = []mock189Entry{}
}

// newFamilyProvider builds a family provider against the mock:
// the personal pair (SK-1) plus the family pair (SK-FAM), cloud
// type family, no family id (New resolves it via getFamilyList
// unless extra overrides it).
func newFamilyProvider(t *testing.T, mock *mock189, extra map[string]string) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)
	base := map[string]string{
		"cloud189_cloud_type":            "family",
		"cloud189_session_key":           "SK-1",
		"cloud189_session_secret":        "SS-1-0123456789abcdef",
		"cloud189_family_session_key":    "SK-FAM",
		"cloud189_family_session_secret": "SS-FAM-0123456789abcdef",
		"cloud189_device_id":             "DEV-9",
		"cloud189_user_finger":           "1234567890",
		"cloud189_login_name":            "test@189.cn",
	}
	for k, v := range extra {
		base[k] = v
	}
	cfg := mock.testConfig(t, srv, base)
	cfg.Token = "AT-1"
	cfg.Extra["refresh_token"] = "RT-1"
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New (family): %v", err)
	}
	return p.(*Provider), srv
}

// familyKeysSeen reports whether every signed call the mock saw
// carried the family session key — the proof the driver signed
// with the family pair, not the personal one.
func familyKeysSeen(t *testing.T, mock *mock189) {
	t.Helper()
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.seenSessionKeys) == 0 {
		t.Fatal("mock saw no signed calls at all")
	}
	for i, sk := range mock.seenSessionKeys {
		if sk != "SK-FAM" {
			t.Fatalf("signed call %d used SessionKey %q, want SK-FAM (family keys)", i, sk)
		}
	}
	if mock.signatureError != "" {
		t.Fatalf("signature verification failed: %s", mock.signatureError)
	}
}

func TestFamilyNewResolvesFamilyID(t *testing.T) {
	mock := newMock189(t)
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	if !p.IsFamily() {
		t.Fatal("IsFamily must be true")
	}
	// Default mock family: remarkName "test" is contained in
	// loginName "test@189.cn", so the pick rule resolves to it.
	if p.FamilyID() != "777001" {
		t.Fatalf("FamilyID = %q, want 777001", p.FamilyID())
	}
	if mock.familyListCalls != 1 {
		t.Fatalf("getFamilyList calls = %d, want 1", mock.familyListCalls)
	}
}

func TestFamilyNewConfiguredIDSkipsDiscovery(t *testing.T) {
	mock := newMock189(t)
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, map[string]string{"cloud189_family_id": "555"})
	if p.FamilyID() != "555" {
		t.Fatalf("FamilyID = %q, want 555 (configured, not resolved)", p.FamilyID())
	}
	if mock.familyListCalls != 0 {
		t.Fatalf("getFamilyList calls = %d, want 0 (configured id skips discovery)", mock.familyListCalls)
	}
}

func TestFamilyNewNoFamilySpace(t *testing.T) {
	mock := newMock189(t)
	mock.familyList = []FamilyInfoResp{} // the account has no family
	seedFamilyFS(mock)
	srv := httptest.NewServer(mock)
	defer srv.Close()
	cfg := mock.testConfig(t, srv, map[string]string{
		"cloud189_cloud_type":            "family",
		"cloud189_session_key":           "SK-1",
		"cloud189_session_secret":        "SS-1-0123456789abcdef",
		"cloud189_family_session_key":    "SK-FAM",
		"cloud189_family_session_secret": "SS-FAM-0123456789abcdef",
		"cloud189_login_name":            "test@189.cn",
	})
	cfg.Token = "AT-1"
	cfg.Extra["refresh_token"] = "RT-1"
	if _, err := New(cfg); err == nil {
		t.Fatal("New must fail when the account has no family space")
	} else if !strings.Contains(err.Error(), "没有家庭云空间") {
		t.Fatalf("error = %q, want it to say 没有家庭云空间", err.Error())
	}
}

func TestFamilyNewNoFamilyKeys(t *testing.T) {
	// No family pair at all (e.g. an old stored session from
	// before family keys were persisted): New must fail with
	// the plain-language error, never sign with an empty key.
	mock := newMock189(t)
	seedFamilyFS(mock)
	srv := httptest.NewServer(mock)
	defer srv.Close()
	cfg := mock.testConfig(t, srv, map[string]string{
		"cloud189_cloud_type":     "family",
		"cloud189_session_key":    "SK-1",
		"cloud189_session_secret": "SS-1-0123456789abcdef",
		"cloud189_login_name":     "test@189.cn",
	})
	cfg.Token = "AT-1"
	cfg.Extra["refresh_token"] = "RT-1"
	if _, err := New(cfg); err == nil {
		t.Fatal("New must fail when the session carries no family keys")
	} else if !strings.Contains(err.Error(), "没有家庭云空间") {
		t.Fatalf("error = %q, want it to say 没有家庭云空间", err.Error())
	}
}

func TestFamilyListRoot(t *testing.T) {
	mock := newMock189(t)
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	ctx := context.Background()

	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	if len(nodes) != 3 {
		t.Fatalf("root nodes = %d, want 3 (1 folder + 2 files)", len(nodes))
	}
	if nodes[0].Name != "全家照片" || !nodes[0].IsDir || nodes[0].StableID != "7001" {
		t.Fatalf("folder node wrong: %+v", nodes[0])
	}
	if nodes[1].Name != "famfile.txt" || nodes[1].StableID != "7002" || nodes[1].Size != 9 {
		t.Fatalf("file node wrong: %+v", nodes[1])
	}
	// The family root's StableID is "" (plan §2.6), not -11.
	st, err := p.Stat(ctx, "/")
	if err != nil {
		t.Fatalf("Stat root: %v", err)
	}
	if !st.IsDir || st.StableID != "" {
		t.Fatalf("family root Stat = %+v, want IsDir with empty StableID", st)
	}
	familyKeysSeen(t, mock)
}

func TestFamilyListOrderByMapping(t *testing.T) {
	mock := newMock189(t)
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	ctx := context.Background()

	if _, err := p.ListSorted(ctx, "", ListOrder{By: OrderByName}); err != nil {
		t.Fatalf("ListSorted name: %v", err)
	}
	if _, err := p.ListSorted(ctx, "", ListOrder{By: OrderBySize, Descending: true}); err != nil {
		t.Fatalf("ListSorted size: %v", err)
	}
	if _, err := p.ListSorted(ctx, "", ListOrder{By: OrderByModTime}); err != nil {
		t.Fatalf("ListSorted modtime: %v", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	// The three ListSorted calls are the last three list calls
	// (New's probe does not list). Family orderBy is 1/2/3.
	orders := mock.seenListOrder[len(mock.seenListOrder)-3:]
	if orders[0] != "1" || orders[1] != "2" || orders[2] != "3" {
		t.Fatalf("family orderBy = %v, want [1 2 3]", orders)
	}
	for _, fam := range mock.seenListFamily {
		if fam != "777001" {
			t.Fatalf("family list saw familyId %q, want 777001", fam)
		}
	}
	if mock.signatureError != "" {
		t.Fatalf("signature verification failed: %s", mock.signatureError)
	}
}

func TestFamilyQuota(t *testing.T) {
	mock := newMock189(t)
	mock.quotaUsed, mock.quotaTotal = 11, 100
	mock.familyQuotaUsed, mock.familyQuotaTotal = 33, 90
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	ctx := context.Background()

	used, total, err := p.Quota(ctx)
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if used != 33 || total != 90 {
		t.Fatalf("Quota = %d/%d, want family 33/90 (not personal 11/100)", used, total)
	}
	familyKeysSeen(t, mock)
}

func TestFamilyMkdir(t *testing.T) {
	mock := newMock189(t)
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	ctx := context.Background()

	if err := p.Mkdir(ctx, "/新文件夹"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List after Mkdir: %v", err)
	}
	found := false
	for _, n := range nodes {
		if n.Name == "新文件夹" && n.IsDir {
			found = true
		}
	}
	if !found {
		t.Fatalf("new folder missing from family root: %v", nodes)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.seenMkdirPaths) != 1 || mock.seenMkdirPaths[0] != "/family/file/createFolder.action" {
		t.Fatalf("mkdir paths = %v, want [/family/file/createFolder.action]", mock.seenMkdirPaths)
	}
	if len(mock.mkdirSawParentIDKey) != 1 || !mock.mkdirSawParentIDKey[0] {
		t.Fatalf("mkdir must send parentId (family form), saw parentId key = %v", mock.mkdirSawParentIDKey)
	}
}

func TestFamilyRenameUsesGET(t *testing.T) {
	mock := newMock189(t)
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	ctx := context.Background()

	if err := p.Rename(ctx, "/famfile.txt", "/改名后.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := p.Stat(ctx, "/改名后.txt"); err != nil {
		t.Fatalf("Stat after rename: %v", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.seenRename) != 1 || mock.seenRename[0] != "GET /family/file/renameFile.action" {
		t.Fatalf("rename calls = %v, want [GET /family/file/renameFile.action]", mock.seenRename)
	}
}

func TestFamilyOpenRead(t *testing.T) {
	mock := newMock189(t)
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	ctx := context.Background()

	rc, err := p.OpenRead(ctx, "/famfile.txt")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer rc.Close()
	buf := make([]byte, 64)
	n, _ := rc.Read(buf)
	if string(buf[:n]) != "famfile!\n" {
		t.Fatalf("content = %q, want famfile!", buf[:n])
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.seenDownloadURLPaths) != 1 || mock.seenDownloadURLPaths[0] != "/family/file/getFileDownloadUrl.action" {
		t.Fatalf("download URL paths = %v, want [/family/file/getFileDownloadUrl.action]", mock.seenDownloadURLPaths)
	}
}

func TestFamilyUpload(t *testing.T) {
	mock := newMock189(t)
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	ctx := context.Background()

	node, err := p.Upload(ctx, "/上传.txt", strings.NewReader("hello"), 5)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if node.Name != "上传.txt" || node.Size != 5 {
		t.Fatalf("uploaded node = %+v", node)
	}
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List after upload: %v", err)
	}
	found := false
	for _, n := range nodes {
		if n.Name == "上传.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("uploaded file missing from family root: %v", nodes)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.seenUploadInitPaths) != 1 || mock.seenUploadInitPaths[0] != "/family/initMultiUpload" {
		t.Fatalf("upload init paths = %v, want [/family/initMultiUpload]", mock.seenUploadInitPaths)
	}
	if len(mock.seenInitFamilyID) != 1 || mock.seenInitFamilyID[0] != "777001" {
		t.Fatalf("init familyId = %v, want [777001]", mock.seenInitFamilyID)
	}
}

func TestFamilyTransferToPersonal(t *testing.T) {
	mock := newMock189(t)
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	ctx := context.Background()

	newID, err := p.TransferToPersonal(ctx, "/famfile.txt", "1001", false)
	if err != nil {
		t.Fatalf("TransferToPersonal: %v", err)
	}
	if newID == "" {
		t.Fatal("transfer must return the new personal file id")
	}
	if newID == "7002" {
		t.Fatal("new id must differ from the family source id")
	}
	// The copy landed in the personal destination folder (the
	// mock fs is shared across clouds, so the destination
	// folder is directly observable there).
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.fs["1001"]) != 1 || mock.fs["1001"][0].name != "famfile.txt" {
		t.Fatalf("personal dest folder = %v, want the transferred famfile.txt", mock.fs["1001"])
	}
	var task *mockBatchTask
	for _, tk := range mock.tasks {
		task = tk
	}
	if task == nil {
		t.Fatal("no batch task was created")
	}
	if task.taskType != "COPY" {
		t.Fatalf("task type = %q, want COPY", task.taskType)
	}
	if task.targetFolderID != "1001" {
		t.Fatalf("target folder = %q, want 1001 (personal)", task.targetFolderID)
	}
	if task.other["copyType"] != "2" || task.other["groupId"] != "null" || task.other["shareId"] != "null" {
		t.Fatalf("transfer other params = %v, want copyType=2 groupId=null shareId=null", task.other)
	}
	if task.other["familyId"] != "777001" {
		t.Fatalf("task familyId = %q, want 777001", task.other["familyId"])
	}
	if len(mock.manageCalls) != 0 {
		t.Fatalf("no conflict: manageBatchTask must not run, got %v", mock.manageCalls)
	}
}

func TestFamilyTransferConflictKeepsBoth(t *testing.T) {
	mock := newMock189(t)
	mock.taskConflict = true // first check answers status 2
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	ctx := context.Background()

	if _, err := p.TransferToPersonal(ctx, "/famfile.txt", "1001", false); err != nil {
		t.Fatalf("TransferToPersonal (conflict): %v", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.manageCalls) != 1 {
		t.Fatalf("manageBatchTask calls = %d, want 1", len(mock.manageCalls))
	}
	if got := mock.manageCalls[0].dealWays; len(got) != 1 || got[0] != 2 {
		t.Fatalf("conflict dealWay = %v, want [2] (keep both, never overwrite by default)", got)
	}
	if mock.manageCalls[0].targetFolderID != "1001" {
		t.Fatalf("manage target folder = %q, want 1001", mock.manageCalls[0].targetFolderID)
	}
	if len(mock.fs["1001"]) != 1 || mock.fs["1001"][0].name != "famfile.txt" {
		t.Fatalf("personal dest folder = %v, want the transferred file after conflict resolution", mock.fs["1001"])
	}
}

func TestFamilyTransferConflictOverwrite(t *testing.T) {
	mock := newMock189(t)
	mock.taskConflict = true
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	ctx := context.Background()

	if _, err := p.TransferToPersonal(ctx, "/famfile.txt", "1001", true); err != nil {
		t.Fatalf("TransferToPersonal (overwrite): %v", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.manageCalls) != 1 || len(mock.manageCalls[0].dealWays) != 1 || mock.manageCalls[0].dealWays[0] != 3 {
		t.Fatalf("manageBatchTask calls = %v, want one call with dealWay [3]", mock.manageCalls)
	}
}

func TestFamilyTransferFromPersonalMountRejected(t *testing.T) {
	mock := newMock189(t)
	seedFamilyFS(mock)
	p, _ := newReadProvider(t, mock)
	ctx := context.Background()

	if _, err := p.TransferToPersonal(ctx, "/readme.txt", "1001", false); err == nil {
		t.Fatal("TransferToPersonal on a personal mount must fail")
	} else if !strings.Contains(err.Error(), "只能从家庭云挂载发起") {
		t.Fatalf("error = %q, want it to say 只能从家庭云挂载发起", err.Error())
	}
}

func TestFamilyListPickFirstWhenNoRemarkMatch(t *testing.T) {
	mock := newMock189(t)
	mock.familyList = []FamilyInfoResp{
		{FamilyID: 111, RemarkName: "别人家"},
		{FamilyID: 222, RemarkName: "另一家"},
	}
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	if p.FamilyID() != "111" {
		t.Fatalf("FamilyID = %q, want 111 (first family when no remarkName matches)", p.FamilyID())
	}
}

func TestFamilyRefreshKeepsFamilyKeys(t *testing.T) {
	// A session-invalid list forces refreshOnce; after the
	// refresh the driver must still sign with the family pair
	// (SK-FAM), not fall back to the rotated personal pair.
	mock := newMock189(t)
	seedFamilyFS(mock)
	mock.listFirstInvalidBody = `{"errorCode": "InvalidSessionKey", "errorMsg": "userSessionBO is null"}`
	p, _ := newFamilyProvider(t, mock, nil)
	ctx := context.Background()

	if _, err := p.List(ctx, ""); err != nil {
		t.Fatalf("List after refresh: %v", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	// The last signed calls (post-refresh list + replay) must
	// still carry SK-FAM.
	last := mock.seenSessionKeys[len(mock.seenSessionKeys)-1]
	if last != "SK-FAM" {
		t.Fatalf("last SessionKey = %q, want SK-FAM after refresh", last)
	}
	if mock.signatureError != "" {
		t.Fatalf("signature verification failed: %s", mock.signatureError)
	}
}

func TestFamilySessionExportRoundTrip(t *testing.T) {
	// The session the driver holds after login carries both
	// pairs; ExportCloud189Session must report both, so the app
	// can persist the family keys into the credential blob.
	mock := newMock189(t)
	seedFamilyFS(mock)
	p, _ := newFamilyProvider(t, mock, nil)
	sess, err := p.ExportCloud189Session(context.Background())
	if err != nil {
		t.Fatalf("ExportCloud189Session: %v", err)
	}
	if sess.FamilySessionKey != "SK-FAM" || sess.FamilySessionSecret != "SS-FAM-0123456789abcdef" {
		t.Fatalf("exported family keys = %q/%q, want SK-FAM/SS-FAM-...",
			sess.FamilySessionKey, sess.FamilySessionSecret)
	}
	if sess.SessionKey != "SK-1" {
		t.Fatalf("exported personal key = %q, want SK-1", sess.SessionKey)
	}
}
