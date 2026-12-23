// SPDX-License-Identifier: MPL-2.0
package coreserver

// Write-path RPC contract tests (Swift shell stage 3).
//
// Safety discipline: everything runs against a throwaway App —
// temp DB, temp HOME/XDG cache+config, temp local mounts, fake
// credentials, and httptest mocks for the Agent API, the S3
// endpoint and the OAuth token endpoint. No real cloud account,
// credential, Agent or sync execution is ever touched: sync
// execution methods are only called with an invalid job (the
// validation error fires before any execution), and the two
// write methods that cannot be isolated this way
// (BeginCloud189QRCode, ResetFPData) stay user point-verify
// only — see docs/swift-shell-checklist.md.
//
// Coverage口径 (127 write methods in the checklist):
//   - writeSuccessMethods: success result shape真跑 in isolation
//   - writeErrorOnlyMethods: only the {"error": ...} shape真跑
//     (local rejection: unsupported on a local mount, no player
//     session, unknown id, invalid job, public-build license)
//   - writeUserOnlyMethods: not run at all here
// TestWriteCoverageMatchesChecklist pins the three lists to the
// checklist appendix so the counts cannot drift silently.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"github.com/luckzk/zy-drive/internal/app"
	"github.com/luckzk/zy-drive/internal/auth"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/providers/local"
	"github.com/luckzk/zy-drive/internal/storage/providers/s3"
	"github.com/luckzk/zy-drive/internal/transfer"
)

var writeSuccessMethods = []string{
	"SaveSettings", "SaveProxy", "DeleteProxy",
	"SaveAgent", "RemoveAgent", "SetDefaultAgent", "SaveAgentToken",
	"AddMount", "RemoveMount", "MoveMount", "UpdateMountGroup",
	"UpdateMountMeta", "UpdateMountProxy", "UpdateMountCredentials",
	"UpdateMountRoot", "TestMount", "SetMountSearchLive",
	"SetBrowseState", "SetLastActiveMount", "SetMountEnabled",
	"Mkdir", "RenameNode", "MoveNodes", "DeleteNodes",
	"BatchCopy", "BatchDownload", "UploadFiles",
	"Favorite", "Unfavorite", "CleanupInvalidFavorites",
	"RecordRecent", "RemoveRecent", "CleanupInvalidRecents",
	"CancelTransfer", "RetryTransfer", "RetryFailedTransfers",
	"SaveSyncJob", "DeleteSyncJob", "PushJobToAgent",
	"PushTaskBundleToAgent", "TriggerAgentJob",
	"TriggerAgentJobIncremental", "ControlSyncJob",
	"AgentJobRun", "AgentJobStop", "AgentJobDelete",
	"AgentRollback", "AgentUpdate",
	"ExportAgentBundle", "ExportAgentTaskBundle",
	"BeginOAuth", "CancelOAuth", "ExchangeOAuthCode",
	"SaveCustomOAuthApp", "DeleteCustomOAuthApp",
	"CancelCloud189QRCode",
	"CreateVault", "AddExistingVault", "UnlockVault", "LockVault",
	"RemoveVault", "ChangeVaultPassphrase",
	"RegenerateVaultRecoveryCode",
	"ImportGPGKeyFile", "ImportGPGKeyText", "DeleteGPGKey",
	"RenameGPGKey", "SetDefaultGPGKey", "UnlockGPGKey",
	"LockGPGKey", "DecryptDownload", "DecryptLocalFile",
	"ClearPreviewCache", "ClearMountCache", "CancelMount",
	"FlushMountDirty", "SetFPHelperEnabled",
	"DeleteImageHostRecord", "PlayerVisualizerStop",
}

var writeErrorOnlyMethods = []string{
	"ActivateLicense", "DeactivateLicense", "RefreshLicense",
	"AddCloud189FamilyMount", "AgentUpdateFromGitHub",
	"BeginCloud189PasswordLogin", "SubmitCloud189SMSCode",
	"CleanupIncompleteUploads", "ClearFPCache",
	"DeleteFPLocalCopies",
	"DeleteTrashForever", "EmptyTrash", "RestoreTrash",
	"ImageHostLink", "ImageHostUpload",
	"PlayerClearPlaylist", "PlayerMoveInPlaylist", "PlayerNext",
	"PlayerPause", "PlayerPlay", "PlayerPlayAt", "PlayerPlayAudio",
	"PlayerPlayIndex", "PlayerPrev", "PlayerRemoveFromPlaylist",
	"PlayerResume", "PlayerSeek", "PlayerSetAudioDevice",
	"PlayerSetLoop", "PlayerSetMuted", "PlayerSetVolume",
	"PlayerShuffle", "PlayerStop", "PlayerVisualizerStart",
	"ResolveSyncConfirm", "RestoreVersion", "RetryMount",
	"RevokeImageHostRecord", "RevokeShare", "ShareLink",
	"RunSync", "StartSync", "StartSyncIncremental",
	"SetFPEnabled", "SetOpenAtLogin",
	"TransferCloud189FamilyToPersonal",
}

var writeUserOnlyMethods = []string{
	"BeginCloud189QRCode", // talks to the real 189 login service
	"ResetFPData",         // starts the FP runtime/helper machinery
}

// The three lists must partition the checklist's 127 write
// methods exactly (appendix A, 分类=写).
func TestWriteCoverageMatchesChecklist(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "swift-shell-checklist.md"))
	if err != nil {
		t.Fatalf("read checklist: %v", err)
	}
	text := string(raw)
	start := strings.Index(text, "## 附录 A")
	end := strings.Index(text, "## 附录 B")
	if start < 0 || end < 0 || end < start {
		t.Fatalf("checklist appendix markers not found")
	}
	re := regexp.MustCompile("(?m)^\\| ☐ \\| `(\\w+)` \\|.*\\| 写 \\|")
	checklist := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(text[start:end], -1) {
		checklist[m[1]] = true
	}
	if len(checklist) != 127 {
		t.Fatalf("checklist write methods = %d, want 127", len(checklist))
	}
	seen := map[string]string{}
	for name, list := range map[string][]string{
		"success": writeSuccessMethods, "errorOnly": writeErrorOnlyMethods,
		"userOnly": writeUserOnlyMethods,
	} {
		for _, m := range list {
			if prev, dup := seen[m]; dup {
				t.Errorf("%s in both %s and %s", m, prev, name)
			}
			seen[m] = name
			if !checklist[m] {
				t.Errorf("%s (%s) not a checklist write method", m, name)
			}
		}
	}
	for m := range checklist {
		if _, ok := seen[m]; !ok {
			t.Errorf("checklist write method %s not classified", m)
		}
	}
	t.Logf("write coverage: success=%d errorOnly=%d userOnly=%d total=%d",
		len(writeSuccessMethods), len(writeErrorOnlyMethods),
		len(writeUserOnlyMethods), len(checklist))
}

// --- harness -------------------------------------------------

type writeEnv struct {
	srv       *Server
	root      string
	localDir  string
	localDir2 string
	download  string
	agentHits *[]string
	agentMu   *sync.Mutex
}

func newWriteEnv(t *testing.T) *writeEnv {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	for _, d := range []string{home, filepath.Join(root, "cache"),
		filepath.Join(root, "config"), filepath.Join(root, "local1"),
		filepath.Join(root, "local2"), filepath.Join(root, "download")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Isolate every home/cache/config lookup the app makes
	// (preview cache, mount cache, FP state) and keep loopback
	// mocks off any ambient proxy.
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")

	db, err := cache.Open(filepath.Join(root, "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := storage.NewRegistry()
	reg.Register(domain.ProviderLocal, local.New)
	reg.Register(domain.ProviderS3, s3.New)
	application := app.New(db, reg, transfer.NewQueue(db))
	application.SetConfigDir(filepath.Join(root, "config"))
	secrets, err := auth.NewSecretsStore("test-master-password", []byte("test-salt-16bytes"))
	if err != nil {
		t.Fatalf("NewSecretsStore: %v", err)
	}
	application.SetSecrets(secrets)
	if err := application.LoadCustomOAuthClients(
		filepath.Join(root, "config", "custom-oauth-clients.json")); err != nil {
		t.Fatalf("LoadCustomOAuthClients: %v", err)
	}
	env := &writeEnv{
		srv:       New(application, Options{Token: "test-token"}),
		root:      root,
		localDir:  filepath.Join(root, "local1"),
		localDir2: filepath.Join(root, "local2"),
		download:  filepath.Join(root, "download"),
		agentMu:   &sync.Mutex{},
	}
	hits := []string{}
	env.agentHits = &hits
	return env
}

// call runs one RPC and returns (code, decoded envelope).
func (e *writeEnv) call(t *testing.T, method string, args ...any) (int, map[string]any) {
	t.Helper()
	if args == nil {
		args = []any{}
	}
	body, err := json.Marshal(map[string]any{
		"method": "DesktopService." + method, "args": args})
	if err != nil {
		t.Fatal(err)
	}
	return rpc(t, e.srv, string(body), "test-token")
}

// ok asserts the success envelope: HTTP 200, "result" key
// present (may be null for void methods), no "error" key.
func (e *writeEnv) ok(t *testing.T, method string, args ...any) any {
	t.Helper()
	code, out := e.call(t, method, args...)
	if code != http.StatusOK {
		t.Fatalf("%s: code = %d, out = %v", method, code, out)
	}
	if errText, bad := out["error"]; bad {
		t.Fatalf("%s: unexpected error %v", method, errText)
	}
	res, has := out["result"]
	if !has {
		t.Fatalf("%s: envelope %v has no result key", method, out)
	}
	return res
}

// errShape asserts the method-error envelope: HTTP 200 with a
// non-empty {"error": "..."} and no result (bridge CallError).
func (e *writeEnv) errShape(t *testing.T, method string, args ...any) string {
	t.Helper()
	code, out := e.call(t, method, args...)
	if code != http.StatusOK {
		t.Fatalf("%s: code = %d, want 200 error envelope, out = %v", method, code, out)
	}
	msg, _ := out["error"].(string)
	if msg == "" {
		t.Fatalf("%s: envelope %v has no non-empty error", method, out)
	}
	if _, has := out["result"]; has {
		t.Fatalf("%s: error envelope also carries result: %v", method, out)
	}
	return msg
}

func resultObj(t *testing.T, method string, res any) map[string]any {
	t.Helper()
	obj, isObj := res.(map[string]any)
	if !isObj {
		t.Fatalf("%s: result = %T %v, want object", method, res, res)
	}
	return obj
}

func resultStr(t *testing.T, method string, res any, key string) string {
	t.Helper()
	v, _ := resultObj(t, method, res)[key].(string)
	if v == "" {
		t.Fatalf("%s: result.%s empty in %v", method, key, res)
	}
	return v
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mockAgent is an httptest Agent API: health + every write
// endpoint the dashboard/push paths call. Hits are recorded so
// the test proves the RPC really reached the (mock) Agent.
func (e *writeEnv) mockAgent(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	record := func(w http.ResponseWriter, r *http.Request, body string) {
		e.agentMu.Lock()
		*e.agentHits = append(*e.agentHits, r.Method+" "+r.URL.Path)
		e.agentMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		record(w, r, `{"online":true,"agentVersion":"0.0.0-test","protocolVersion":"1","engineVersion":"0.0.0-test","time":"2026-01-01T00:00:00Z"}`)
	})
	mux.HandleFunc("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		record(w, r, `{"job":{"id":"job-agent-1","name":"mock"}}`)
	})
	mux.HandleFunc("/api/bundles", func(w http.ResponseWriter, r *http.Request) {
		record(w, r, `{"jobName":"mock","jobId":"job-agent-1","mountCount":1}`)
	})
	mux.HandleFunc("/api/jobs/", func(w http.ResponseWriter, r *http.Request) {
		record(w, r, `{}`)
	})
	mux.HandleFunc("/api/update", func(w http.ResponseWriter, r *http.Request) {
		record(w, r, `{"version":"0.0.1-test","message":"ok"}`)
	})
	mux.HandleFunc("/api/update/rollback", func(w http.ResponseWriter, r *http.Request) {
		record(w, r, `{"version":"0.0.0-test","message":"ok"}`)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts.URL
}

func (e *writeEnv) agentHit(t *testing.T, want string) {
	t.Helper()
	e.agentMu.Lock()
	defer e.agentMu.Unlock()
	for _, h := range *e.agentHits {
		if h == want {
			return
		}
	}
	t.Fatalf("mock agent never saw %q; hits = %v", want, *e.agentHits)
}

// mockS3 answers every request with an empty ListObjectsV2
// result — enough for the UpdateMountRoot probe List("").
func mockS3(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>`+
			`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+
			`<Name>fake-bucket</Name><Prefix></Prefix><KeyCount>0</KeyCount>`+
			`<MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`)
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

// Protocol shapes around the write paths: malformed request
// JSON, argument decode and arity problems are 400 with the
// {"error": ...} envelope (the bridge rethrows it as CallError
// keeping the copy); unknown method is 404; a method's own
// error stays 200 {"error": ...}.
func TestRPCProtocolShapes(t *testing.T) {
	env := newWriteEnv(t)
	if code, _ := rpc(t, env.srv, `{"method":`, "test-token"); code != http.StatusBadRequest {
		t.Fatalf("malformed JSON code = %d, want 400", code)
	}
	if code, _ := rpc(t, env.srv,
		`{"method":"DesktopService.NoSuchWrite","args":[]}`, "test-token"); code != http.StatusNotFound {
		t.Fatalf("unknown method code = %d, want 404", code)
	}
	// Argument type mismatch / missing / too many: 400.
	for _, body := range []string{
		`{"method":"DesktopService.SaveSettings","args":["not-an-object"]}`,
		`{"method":"DesktopService.DeleteProxy","args":[]}`,
		`{"method":"DesktopService.DeleteProxy","args":["a","b"]}`,
	} {
		code, out := rpc(t, env.srv, body, "test-token")
		if code != http.StatusBadRequest {
			t.Fatalf("%s code = %d, want 400 (out=%v)", body, code, out)
		}
		if _, ok := out["error"]; !ok {
			t.Fatalf("%s: 400 without error envelope: %v", body, out)
		}
	}
	// Void success still carries "result": null.
	if res := env.ok(t, "CancelMount"); res != nil {
		t.Fatalf("CancelMount result = %v, want null", res)
	}
}

// The stateful success chain: each writeSuccessMethods entry
// runs for real against the isolated env, in dependency order.
func TestWriteSuccessChain(t *testing.T) {
	env := newWriteEnv(t)
	writeFile(t, filepath.Join(env.localDir, "a.txt"), "hello")
	writeFile(t, filepath.Join(env.localDir, "b.txt"), "world")
	writeFile(t, filepath.Join(env.localDir, "del.txt"), "gone")
	writeFile(t, filepath.Join(env.localDir, "move.txt"), "move")
	writeFile(t, filepath.Join(env.localDir, "sub", "c.txt"), "sub")
	uploadSrc := filepath.Join(env.root, "upload-src.txt")
	writeFile(t, uploadSrc, "upload me")

	// Settings + proxy list (local DB only). proxyMode=direct
	// keeps every mock below off ambient proxies.
	settings := resultObj(t, "GetSettings", env.ok(t, "GetSettings"))
	settings["theme"] = "dark"
	settings["downloadDir"] = env.download
	settings["proxyMode"] = "direct"
	env.ok(t, "SaveSettings", settings)
	if got := resultObj(t, "GetSettings", env.ok(t, "GetSettings")); got["theme"] != "dark" {
		t.Fatalf("SaveSettings did not persist theme: %v", got)
	}
	proxy := env.ok(t, "SaveProxy", map[string]any{
		"name": "test-proxy", "type": "http", "addr": "127.0.0.1:7890"})
	proxyID := resultStr(t, "SaveProxy", proxy, "id")
	env.ok(t, "DeleteProxy", proxyID)

	// Agents: one mock, one placeholder; token is fake and
	// only ever stored encrypted in the temp DB.
	agentURL := env.mockAgent(t)
	env.ok(t, "SaveAgent", map[string]any{
		"id": "ag-test", "name": "mock-agent", "address": agentURL})
	env.ok(t, "SaveAgent", map[string]any{
		"id": "ag-spare", "name": "spare", "address": "127.0.0.1:1"})
	env.ok(t, "SetDefaultAgent", "ag-test")
	env.ok(t, "SaveAgentToken", "ag-test", "fake-agent-token")

	// Mounts: two local folders + one fake S3 (skipProbe, fake
	// credentials, mock endpoint — never probed for real).
	local1 := resultStr(t, "AddMount", env.ok(t, "AddMount", map[string]any{
		"displayName": "local-one", "provider": "local",
		"localPath": env.localDir}), "id")
	local2 := resultStr(t, "AddMount", env.ok(t, "AddMount", map[string]any{
		"displayName": "local-two", "provider": "local",
		"localPath": env.localDir2}), "id")
	s3Mount := resultStr(t, "AddMount", env.ok(t, "AddMount", map[string]any{
		"displayName": "fake-s3", "provider": "s3",
		"endpoint": mockS3(t), "region": "us-east-1",
		"bucket": "fake-bucket", "pathStyle": true,
		"accessKey": "fake-access-key", "secretKey": "fake-secret-key",
		"skipProbe": true}), "id")

	env.ok(t, "UpdateMountMeta", local1, "local-one-renamed", "group-a")
	env.ok(t, "UpdateMountGroup", local2, "group-a")
	env.ok(t, "MoveMount", local2, "group-a", 0)
	env.ok(t, "SetMountSearchLive", local1, false)
	env.ok(t, "SetBrowseState", local1, "sub", "/sub")
	env.ok(t, "SetLastActiveMount", local1)
	env.ok(t, "TestMount", local1)
	env.ok(t, "UpdateMountProxy", local1, "direct")
	env.ok(t, "SetMountEnabled", local1, false)
	env.ok(t, "UpdateMountCredentials", s3Mount, map[string]any{
		"displayName": "fake-s3", "provider": "s3",
		"endpoint": mockS3(t), "region": "us-east-1",
		"bucket": "fake-bucket", "pathStyle": true,
		"accessKey": "fake-access-key-2", "secretKey": "fake-secret-key-2",
		"skipProbe": true})
	// Probe List("") hits the mock S3 endpoint only. The stored
	// endpoint is the first mock's URL (still serving).
	rootRes := env.ok(t, "UpdateMountRoot", s3Mount, "fake-bucket", "prefix-a")
	if got := resultObj(t, "UpdateMountRoot", rootRes)["rootLabel"]; got != "fake-bucket/prefix-a" {
		t.Fatalf("UpdateMountRoot rootLabel = %v", got)
	}

	// File writes on the local mount (temp folder only).
	env.ok(t, "Mkdir", local1, "newdir")
	if _, err := os.Stat(filepath.Join(env.localDir, "newdir")); err != nil {
		t.Fatalf("Mkdir did not create folder: %v", err)
	}
	env.ok(t, "Favorite", local1, "a.txt")
	env.ok(t, "RecordRecent", local1, "a.txt", "a.txt", "open", 5, false)
	if got := env.ok(t, "RenameNode", local1, "b.txt", "b2.txt"); got != "b2.txt" {
		t.Fatalf("RenameNode result = %v, want b2.txt", got)
	}
	moveRes := resultObj(t, "MoveNodes",
		env.ok(t, "MoveNodes", local1, []string{"move.txt"}, local1, "newdir"))
	if done, _ := moveRes["done"].([]any); len(done) != 1 {
		t.Fatalf("MoveNodes done = %v", moveRes)
	}

	// Queued transfers: the worker is never started, so these
	// only enqueue rows in the temp DB.
	transferID := func(method string, res any) string {
		t.Helper()
		list, _ := resultObj(t, method, res)["transfers"].([]any)
		if len(list) != 1 {
			t.Fatalf("%s transfers = %v, want 1", method, res)
		}
		id, _ := list[0].(map[string]any)["id"].(string)
		if id == "" {
			t.Fatalf("%s transfer has no id: %v", method, list[0])
		}
		return id
	}
	copyID := transferID("BatchCopy",
		env.ok(t, "BatchCopy", local1, []string{"a.txt"}, local2, ""))
	transferID("BatchDownload",
		env.ok(t, "BatchDownload", local1, []string{"a.txt"}, env.download))
	transferID("UploadFiles",
		env.ok(t, "UploadFiles", local1, "", []string{uploadSrc}))
	cancelled := env.ok(t, "CancelTransfer", copyID)
	if got := resultObj(t, "CancelTransfer", cancelled)["status"]; got != "cancelled" {
		t.Fatalf("CancelTransfer status = %v", got)
	}
	env.ok(t, "RetryTransfer", copyID)
	env.ok(t, "CancelTransfer", copyID)
	if n, _ := env.ok(t, "RetryFailedTransfers").(float64); n < 1 {
		t.Fatalf("RetryFailedTransfers = %v, want >= 1", n)
	}

	// Deletes and list cleanups stay inside the temp folder/DB.
	delRes := resultObj(t, "DeleteNodes",
		env.ok(t, "DeleteNodes", local1, []string{"del.txt"}))
	if done, _ := delRes["done"].([]any); len(done) != 1 {
		t.Fatalf("DeleteNodes done = %v", delRes)
	}
	env.ok(t, "Unfavorite", local1, "a.txt")
	// Favorite + recent rows whose file then vanishes must be
	// cleaned up with a count, not an error.
	writeFile(t, filepath.Join(env.localDir, "gone.txt"), "x")
	env.ok(t, "Favorite", local1, "gone.txt")
	env.ok(t, "RecordRecent", local1, "gone.txt", "gone.txt", "open", 1, false)
	if err := os.Remove(filepath.Join(env.localDir, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	if n, _ := env.ok(t, "CleanupInvalidFavorites").(float64); n < 1 {
		t.Fatalf("CleanupInvalidFavorites = %v, want >= 1", n)
	}
	if n, _ := env.ok(t, "CleanupInvalidRecents").(float64); n < 1 {
		t.Fatalf("CleanupInvalidRecents = %v, want >= 1", n)
	}
	env.ok(t, "RemoveRecent", local1, "a.txt")

	// Sync jobs: save a local draft and delete it (never run);
	// the Agent job only ever talks to the mock Agent.
	draft := env.ok(t, "SaveSyncJob", map[string]any{
		"name": "draft", "srcMount": local1, "srcRef": "sub",
		"dstMount": local2, "dstRef": "", "direction": "copy",
		"compare": "size", "runOn": "local"})
	env.ok(t, "DeleteSyncJob", resultStr(t, "SaveSyncJob", draft, "id"))
	agentJob := env.ok(t, "SaveSyncJob", map[string]any{
		"name": "agent-job", "srcMount": s3Mount, "srcRef": "src",
		"dstMount": s3Mount, "dstRef": "dst", "direction": "copy",
		"compare": "size", "runOn": "agent", "agentId": "ag-test"})
	agentJobID := resultStr(t, "SaveSyncJob", agentJob, "id")

	env.ok(t, "PushJobToAgent", agentJobID)
	env.agentHit(t, "POST /api/jobs")
	env.ok(t, "PushTaskBundleToAgent", agentJobID)
	env.agentHit(t, "POST /api/bundles")
	env.ok(t, "TriggerAgentJob", agentJobID)
	env.agentHit(t, "POST /api/jobs/"+agentJobID+"/run")
	env.ok(t, "TriggerAgentJobIncremental", agentJobID)
	env.agentHit(t, "POST /api/jobs/"+agentJobID+"/run-incremental")
	env.ok(t, "ControlSyncJob", agentJobID, "pause")
	env.agentHit(t, "POST /api/jobs/"+agentJobID+"/control")
	env.ok(t, "AgentJobRun", "ag-test", agentJobID)
	env.ok(t, "AgentJobStop", "ag-test", agentJobID)
	env.ok(t, "AgentJobDelete", "ag-test", agentJobID)
	env.agentHit(t, "DELETE /api/jobs/"+agentJobID)
	rollback := env.ok(t, "AgentRollback", "ag-test")
	resultStr(t, "AgentRollback", rollback, "version")
	fakeBinary := filepath.Join(env.root, "fake-agent-binary")
	writeFile(t, fakeBinary, "not a real binary")
	update := env.ok(t, "AgentUpdate", "ag-test", fakeBinary, "0.0.1-test")
	resultStr(t, "AgentUpdate", update, "version")

	// Bundle exports encrypt fake credentials to the temp
	// download dir (settings downloadDir above).
	for _, method := range []string{"ExportAgentBundle", "ExportAgentTaskBundle"} {
		var res any
		if method == "ExportAgentBundle" {
			res = env.ok(t, method, "ag-test", "fake-passphrase")
		} else {
			res = env.ok(t, method, "ag-test", agentJobID, "fake-passphrase")
		}
		path := resultStr(t, method, res, "path")
		if !strings.HasPrefix(path, env.download) {
			t.Fatalf("%s wrote outside temp download dir: %s", method, path)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s bundle missing: %v", method, err)
		}
	}
	env.ok(t, "DeleteSyncJob", agentJobID)

	// OAuth: fake client, loopback listener only, token
	// exchange against a local mock endpoint.
	env.ok(t, "SaveCustomOAuthApp", "dropbox", "fake-client-id", "fake-client-secret")
	env.ok(t, "DeleteCustomOAuthApp", "dropbox")
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"fake-access","refresh_token":"fake-refresh"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	begin := env.ok(t, "BeginOAuth", "dropbox", "fake-client-id", "")
	state := resultStr(t, "BeginOAuth", begin, "state")
	resultStr(t, "BeginOAuth", begin, "authUrl")
	tokens := env.ok(t, "ExchangeOAuthCode", "dropbox", "fake-client-id",
		"fake-client-secret", "fake-code", state, tokenSrv.URL, "direct")
	resultStr(t, "ExchangeOAuthCode", tokens, "accessToken")
	begin2 := env.ok(t, "BeginOAuth", "dropbox", "fake-client-id", "")
	env.ok(t, "CancelOAuth", resultStr(t, "BeginOAuth", begin2, "state"))
	env.ok(t, "CancelCloud189QRCode", "no-such-login")

	// Vault lifecycle on the local mount (temp folder).
	vaultRes := env.ok(t, "CreateVault", map[string]any{
		"mountId": local1, "parentPath": "", "folderName": "vault-test",
		"passphrase": "test-passphrase-1"})
	vaultObj, _ := resultObj(t, "CreateVault", vaultRes)["vault"].(map[string]any)
	vaultID, _ := vaultObj["id"].(string)
	if vaultID == "" {
		t.Fatalf("CreateVault result = %v", vaultRes)
	}
	resultStr(t, "CreateVault", vaultRes, "recoveryCode")
	env.ok(t, "LockVault", vaultID)
	env.ok(t, "UnlockVault", vaultID, "test-passphrase-1", false)
	env.ok(t, "ChangeVaultPassphrase", vaultID, "test-passphrase-1", "test-passphrase-2")
	if code, _ := env.ok(t, "RegenerateVaultRecoveryCode", vaultID, "test-passphrase-2").(string); code == "" {
		t.Fatal("RegenerateVaultRecoveryCode returned empty code")
	}
	env.ok(t, "RemoveVault", vaultID)
	readded := env.ok(t, "AddExistingVault", map[string]any{
		"mountId": local1, "path": "vault-test", "name": "vault-test"})
	env.ok(t, "RemoveVault", resultStr(t, "AddExistingVault", readded, "id"))

	// GPG lifecycle with throwaway generated keys.
	keyID, entity := importTestGPGKey(t, env, "WriteContract")
	secondID, _ := importTestGPGKeyFile(t, env, "WriteContractSecond")
	env.ok(t, "RenameGPGKey", keyID, "renamed-key")
	env.ok(t, "SetDefaultGPGKey", keyID)
	env.ok(t, "UnlockGPGKey", keyID, "gpg-test-pass", 5)
	env.ok(t, "LockGPGKey", keyID)
	enc := encryptForTest(t, entity, "secret text")
	encLocal := filepath.Join(env.root, "secret.txt.gpg")
	if err := os.WriteFile(encLocal, enc, 0o644); err != nil {
		t.Fatal(err)
	}
	outPath, _ := env.ok(t, "DecryptLocalFile", encLocal, env.download,
		keyID, "gpg-test-pass", 5).(string)
	if plain, err := os.ReadFile(outPath); err != nil || string(plain) != "secret text" {
		t.Fatalf("DecryptLocalFile output = %q, %v", plain, err)
	}
	if err := os.WriteFile(filepath.Join(env.localDir, "enc.txt.gpg"), enc, 0o644); err != nil {
		t.Fatal(err)
	}
	decRes := resultObj(t, "DecryptDownload", env.ok(t, "DecryptDownload",
		local1, []map[string]any{{"ref": "enc.txt.gpg", "keyId": keyID,
			"passphrase": "gpg-test-pass", "rememberMinutes": 5}}, env.download))
	if list, _ := decRes["transfers"].([]any); len(list) != 1 {
		t.Fatalf("DecryptDownload transfers = %v", decRes)
	}
	env.ok(t, "DeleteGPGKey", secondID)
	env.ok(t, "DeleteGPGKey", keyID)

	// Cache / mount / helper misc writes (temp cache dirs; the
	// FP helper switch with no FP domains only persists the
	// setting — it does not start anything).
	clearPreview := resultObj(t, "ClearPreviewCache", env.ok(t, "ClearPreviewCache"))
	if _, has := clearPreview["freedBytes"]; !has {
		t.Fatalf("ClearPreviewCache result = %v", clearPreview)
	}
	env.ok(t, "ClearMountCache")
	env.ok(t, "FlushMountDirty")
	env.ok(t, "SetFPHelperEnabled", true)
	env.ok(t, "DeleteImageHostRecord", "no-such-record")
	env.ok(t, "PlayerVisualizerStop")

	// Removals last: local mount + spare agent.
	env.ok(t, "RemoveMount", local2)
	env.ok(t, "RemoveAgent", "ag-spare")
}

func genTestGPGEntity(t *testing.T, name string) *openpgp.Entity {
	t.Helper()
	e, err := openpgp.NewEntity(name, "", name+"@example.com",
		&packet.Config{RSABits: 2048})
	if err != nil {
		t.Fatalf("NewEntity: %v", err)
	}
	if err := e.EncryptPrivateKeys([]byte("gpg-test-pass"), nil); err != nil {
		t.Fatalf("EncryptPrivateKeys: %v", err)
	}
	return e
}

func armorTestGPGKey(t *testing.T, e *openpgp.Entity) string {
	t.Helper()
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PrivateKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.SerializePrivateWithoutSigning(w, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func importTestGPGKey(t *testing.T, env *writeEnv, name string) (string, *openpgp.Entity) {
	t.Helper()
	e := genTestGPGEntity(t, name)
	res := resultObj(t, "ImportGPGKeyText",
		env.ok(t, "ImportGPGKeyText", armorTestGPGKey(t, e)))
	imported, _ := res["imported"].([]any)
	if len(imported) != 1 {
		t.Fatalf("ImportGPGKeyText imported = %v", res)
	}
	id, _ := imported[0].(map[string]any)["id"].(string)
	if id == "" {
		t.Fatalf("ImportGPGKeyText result = %v", res)
	}
	return id, e
}

func importTestGPGKeyFile(t *testing.T, env *writeEnv, name string) (string, *openpgp.Entity) {
	t.Helper()
	e := genTestGPGEntity(t, name)
	path := filepath.Join(env.root, name+".asc")
	writeFile(t, path, armorTestGPGKey(t, e))
	res := resultObj(t, "ImportGPGKeyFile", env.ok(t, "ImportGPGKeyFile", path))
	imported, _ := res["imported"].([]any)
	if len(imported) != 1 {
		t.Fatalf("ImportGPGKeyFile imported = %v", res)
	}
	id, _ := imported[0].(map[string]any)["id"].(string)
	if id == "" {
		t.Fatalf("ImportGPGKeyFile result = %v", res)
	}
	return id, e
}

func encryptForTest(t *testing.T, e *openpgp.Entity, plaintext string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := openpgp.Encrypt(&buf, []*openpgp.Entity{e}, nil,
		&openpgp.FileHints{FileName: "secret.txt"}, nil)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if _, err := w.Write([]byte(plaintext)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Error-shape-only writes: every call is rejected locally
// (unsupported on a local mount, no player session, unknown
// id, invalid job, empty login fields, public-build license)
// before any cloud/network/real-credential effect. Sync
// execution methods get an invalid job so validation fires
// first — they are never actually run.
func TestWriteErrorShapes(t *testing.T) {
	env := newWriteEnv(t)
	writeFile(t, filepath.Join(env.localDir, "a.txt"), "hello")
	local1 := resultStr(t, "AddMount", env.ok(t, "AddMount", map[string]any{
		"displayName": "local-one", "provider": "local",
		"localPath": env.localDir}), "id")

	// License actions only error-shape in the public build
	// (no license manager registered). With a manager (pro
	// build) they would hit the real license service — skip
	// rather than run them.
	if st := resultObj(t, "LicenseStatus", env.ok(t, "LicenseStatus")); st["state"] == "unavailable" {
		env.errShape(t, "ActivateLicense", "fake-ticket")
		env.errShape(t, "DeactivateLicense")
		env.errShape(t, "RefreshLicense")
	} else {
		t.Logf("license manager present (state=%v); skipping license error shapes", st["state"])
	}

	env.errShape(t, "AddCloud189FamilyMount", local1, "family-1")
	env.errShape(t, "TransferCloud189FamilyToPersonal", local1, "a.txt", "")
	env.errShape(t, "AgentUpdateFromGitHub", "no-such-agent")
	env.errShape(t, "BeginCloud189PasswordLogin", "", "", "")
	env.errShape(t, "SubmitCloud189SMSCode", "no-such-login", "123456")
	env.errShape(t, "CleanupIncompleteUploads", local1, 7)
	env.errShape(t, "ClearFPCache", local1)
	env.errShape(t, "DeleteFPLocalCopies", local1)
	env.errShape(t, "DeleteTrashForever", local1, "a.txt")
	env.errShape(t, "EmptyTrash", local1)
	env.errShape(t, "RestoreTrash", local1, "a.txt")
	env.errShape(t, "ImageHostLink", local1, "a.txt")
	env.errShape(t, "ImageHostUpload", local1, "", "x.png", "aGVsbG8=", 0)
	env.errShape(t, "ShareLink", local1, "a.txt")
	env.errShape(t, "RevokeShare", local1, "a.txt")
	env.errShape(t, "RevokeImageHostRecord", "no-such-record")
	env.errShape(t, "RestoreVersion", local1, "a.txt", "v1")
	env.errShape(t, "RetryMount", local1)
	env.errShape(t, "SetFPEnabled", local1, true)
	env.errShape(t, "SetOpenAtLogin", true)
	env.errShape(t, "ResolveSyncConfirm", "no-such-job", "confirm")

	// Sync execution: invalid job, validation error only.
	invalidJob := map[string]any{"name": "invalid"}
	env.errShape(t, "RunSync", invalidJob, nil)
	env.errShape(t, "StartSync", invalidJob, nil, false)
	env.errShape(t, "StartSyncIncremental", invalidJob)

	// Player controls with no session: all local rejections,
	// mpv is never spawned (Play* fail on the unknown mount
	// or the missing mpv binary, before any spawn).
	for _, method := range []string{
		"PlayerClearPlaylist", "PlayerNext", "PlayerPause",
		"PlayerPrev", "PlayerResume", "PlayerStop",
		"PlayerVisualizerStart",
	} {
		env.errShape(t, method)
	}
	env.errShape(t, "PlayerMoveInPlaylist", 0, 1)
	env.errShape(t, "PlayerPlay", "no-such-mount", "a.mp4", "", false)
	env.errShape(t, "PlayerPlayAt", "no-such-mount", "a.mp4", "", 1.5)
	env.errShape(t, "PlayerPlayAudio", "no-such-mount", "a.mp3", "", false)
	env.errShape(t, "PlayerPlayIndex", 0)
	env.errShape(t, "PlayerRemoveFromPlaylist", 0)
	env.errShape(t, "PlayerSeek", 1.5)
	env.errShape(t, "PlayerSetAudioDevice", "auto")
	env.errShape(t, "PlayerSetLoop", "all")
	env.errShape(t, "PlayerSetMuted", true)
	env.errShape(t, "PlayerSetVolume", 50.0)
	env.errShape(t, "PlayerShuffle", true)
}
