// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"context"
	"crypto/aes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/contracttest"
)

// mock189 is a fake 189 backend: one httptest server answers every
// endpoint the driver talks to (login page, appConf, encryptConf,
// needcaptcha, loginSubmit, SMS pair, getUUID, QR poll,
// getSessionForPC, refreshToken, getUserInfo). The test RSA key
// lets the mock decrypt what the driver encrypted — the password
// login is asserted by decryption, never by comparing ciphertext
// (RSA padding is random).
type mock189 struct {
	t *testing.T

	priv   *rsa.PrivateKey
	pubB64 string

	mu sync.Mutex

	loginPageMode string // "redirect" (lt/reqId on the redirect) or "page" (inline vars)
	loginMode     string // "ok" | "sms"
	qrStates      []int  // scripted qrcodeLoginState.do answers
	qrLast        int    // last scripted QR state (repeated when the script runs out)
	refreshMode   string // "ok" | "fake-fail" | "always-invalid"

	// Scripted getUserInfo behaviour: first call returns the
	// session-invalid body, later calls return 200.
	// userInfoFirstInvalidBody, when set, is the verbatim first
	// body — the real server's error ENVELOPE
	// (errorCode InvalidSessionKey); empty keeps the old
	// marker-in-a-success-body shape (res_code 0).
	userInfoFirstInvalid     bool
	userInfoFirstInvalidBody string
	userInfoCalls            int

	// Read-path fixture (Phase 2): a tiny in-memory 189
	// filesystem the mock serves for listFiles/download/quota.
	// fs maps a folder id to its direct children.
	fs                   map[string][]mock189Entry
	listCalls            int
	listFirstInvalid     bool              // first listFiles call returns the session-invalid body
	listFirstInvalidBody string            // verbatim first body (real error envelope); empty keeps the res_code-0 shape
	listErr              string            // listFiles answers res_code 1 with this message
	listErrIDs           map[string]string // folder id -> res_message for a business error
	downloadRedirect     bool              // the direct link 302s to the content URL
	downloadURLFor       map[string]string // file id -> explicit download URL (ampersand test)
	// seenRange records the last Range header /file/ received
	// (Phase 3); ignoreRange makes /file/ answer 200 with the
	// whole file even when a Range was sent, so the driver must
	// reject the response instead of streaming byte 0.
	seenRange   string
	ignoreRange bool
	quotaUsed   int64
	quotaTotal  int64

	refreshCalls   int
	sessionCalls   int
	gotAccount     string
	gotPassword    string
	gotSMS         string
	seenDeviceID   string // Cookie header seen on API calls
	signatureError string // set when a signed call fails verification

	// Write-path state (Phase 3): batch tasks, upload sessions,
	// and the knobs that script them. The mock models the
	// server-side behavior the driver relies on: folder delete is
	// recursive (a single DELETE removes the subtree), a MOVE
	// keeps the id, a COPY mints a new id.
	nextID    int // id allocator for created entries (starts 9000)
	tasks     map[string]*mockBatchTask
	taskSeq   int
	uploads   map[string]*mockUploadSession
	uploadSeq int

	renameReturnsID string            // rename answer carries this id instead of the entry's own
	zeroByteMode    string            // "" | "accept" | "reject": how a 0-byte init is answered
	rapidHit        map[string]string // parentID+"\x00"+name -> existing file id (fileDataExists==1)
	quotaOnUpload   bool              // initMultiUpload answers the quota body
	taskConflict    bool              // first checkBatchTask answers status 2
	taskNeverDone   bool              // checkBatchTask always answers status 3

	// Phase 4 knobs: CAS rapid upload + resume status.
	casHit           map[string]string // file MD5 (uppercase) -> existing file id (checkTransSecond==1)
	casQuota         bool              // checkTransSecond answers the quota body
	failPart         map[int]bool      // part PUTs for these numbers fail with HTTP 500
	uploadStatusMode string            // "" | "badjson": how getUploadFileStatus answers

	batchCreateCalls int  // createBatchTask calls (recursion check: 1 per Delete)
	putPartCalls     int  // part PUTs received
	seenPartHeader   bool // a part PUT carried the server-issued X-Mock-Part header
	seenPartSuffix   bool // a part PUT carried the clientSuffix query params

	// Phase 6 knobs: list sort + getFileInfo spike.
	seenListOrder      []string // orderBy seen on each listFiles call
	seenListDescending []string // descending seen on each listFiles call
	listSorts          bool     // when true the mock applies the requested sort (folders/files groups separately); default false keeps fixture order for the older tests
	getFileInfoCalls   int      // calls to the old web getFileInfo.action (must stay 0: Stat never uses it)

	// Family-cloud knobs (Phase 7): the mock serves the
	// /family/* endpoints with the same fixture map (family root
	// is ""), signed with the family keys (SK-FAM).
	familyList       []FamilyInfoResp // getFamilyList answer; nil = default one family
	familyQuotaUsed  int64
	familyQuotaTotal int64
	seenListFamily   []string      // familyId seen on each family listFiles call
	manageCalls      []managedCall // manageBatchTask calls, in order
	// Family request traces (Phase 7 tests assert the driver
	// really took the family endpoints, not the personal ones).
	seenSessionKeys      []string // SessionKey header on every signed call, in order
	familyListCalls      int
	seenMkdirPaths       []string
	mkdirSawParentIDKey  []bool   // createFolder call carried a "parentId" key (family form)
	seenRename           []string // "METHOD path" of each rename call
	seenDownloadURLPaths []string
	seenUploadInitPaths  []string
	seenInitFamilyID     []string // familyId param decrypted from each initMultiUpload
}

// managedCall is one manageBatchTask call, with the dealWays the
// driver asked for (transfer tests assert keep-both vs
// overwrite here).
type managedCall struct {
	taskID         string
	targetFolderID string
	dealWays       []int
}

// mockBatchTask is one in-flight batch task. The effect (move /
// copy / delete) is applied when the task transitions to done —
// the second check — so the driver must poll to make anything
// happen. resultIDs are the ids the effect produced (the moved
// id, the copy's fresh id, the deleted id): the done answer
// reports them as successedFileIdList.
type mockBatchTask struct {
	taskType       string
	targetFolderID string
	infos          []BatchTaskInfo
	other          map[string]string
	checks         int
	done           bool
	resultIDs      []int64
}

// mockUploadSession is one in-flight chunked upload.
type mockUploadSession struct {
	uploadFileID string
	parentID     string
	name         string
	size         int64
	sliceSize    int64
	parts        map[int][]byte
	rapidHitID   string // existing file id when init answered fileDataExists==1
}

// mock189Entry is one file or folder in the mock filesystem.
// idNumeric emits the id as a JSON number instead of a string
// (the server is inconsistent across endpoints — Str must take
// both forms).
type mock189Entry struct {
	id         string
	idNumeric  bool
	name       string
	isDir      bool
	size       int64
	md5        string
	lastOpTime string
	createDate string
	smallURL   string
	largeURL   string
	max600     string
	content    string // files only
}

// fileJSON renders the entry as a listFiles file object.
func (e mock189Entry) fileJSON() map[string]any {
	var id any = e.id
	if e.idNumeric {
		n, _ := strconv.Atoi(e.id)
		id = n
	}
	m := map[string]any{
		"id": id, "name": e.name, "size": e.size, "md5": e.md5,
		"lastOpTime": e.lastOpTime, "createDate": e.createDate,
	}
	if e.smallURL != "" || e.largeURL != "" || e.max600 != "" {
		m["icon"] = map[string]string{
			"smallUrl": e.smallURL, "largeUrl": e.largeURL,
			"max600": e.max600, "mediumUrl": "",
		}
	}
	return m
}

// folderJSON renders the entry as a listFiles folder object.
func (e mock189Entry) folderJSON() map[string]any {
	var id any = e.id
	if e.idNumeric {
		n, _ := strconv.Atoi(e.id)
		id = n
	}
	return map[string]any{
		"id": id, "parentId": -11, "name": e.name,
		"lastOpTime": e.lastOpTime, "createDate": e.createDate,
	}
}

// findContent returns the stored bytes for a file id.
func (m *mock189) findContent(id string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entries := range m.fs {
		for _, e := range entries {
			if !e.isDir && e.id == id {
				return e.content, true
			}
		}
	}
	return "", false
}

// allocID mints a fresh entry id (9000+ — clear of the fixture).
func (m *mock189) allocID() string {
	m.nextID++
	return strconv.Itoa(m.nextID)
}

// findEntry locates an entry by id across the whole filesystem:
// its parent folder id, its index in that folder's slice, and
// the entry itself.
func (m *mock189) findEntry(id string) (parentID string, idx int, e mock189Entry, ok bool) {
	for pid, entries := range m.fs {
		for i, ent := range entries {
			if ent.id == id {
				return pid, i, ent, true
			}
		}
	}
	return "", -1, mock189Entry{}, false
}

// removeEntry deletes an entry by id; a folder goes down with
// its whole subtree (the server-side recursive delete the driver
// relies on — plan §3.6).
func (m *mock189) removeEntry(id string) {
	parentID, idx, e, ok := m.findEntry(id)
	if !ok {
		return
	}
	entries := m.fs[parentID]
	m.fs[parentID] = append(entries[:idx], entries[idx+1:]...)
	if !e.isDir {
		return
	}
	children := m.fs[id]
	delete(m.fs, id)
	for _, c := range children {
		if c.isDir {
			m.removeEntry(c.id)
		}
	}
}

// cloneEntry copies an entry (and, for a folder, its subtree)
// under a new id into the target folder.
func (m *mock189) cloneEntry(e mock189Entry, targetFolderID string) string {
	newID := m.allocID()
	clone := e
	clone.id = newID
	clone.idNumeric = false
	m.fs[targetFolderID] = append(m.fs[targetFolderID], clone)
	if e.isDir {
		m.fs[newID] = nil
		for _, c := range m.fs[e.id] {
			m.cloneEntry(c, newID)
		}
	}
	return newID
}

// secretForSessionKey is the signing secret behind a SessionKey
// header (SK-1 -> SS-1-..., SK-2 -> SS-2-...).
func secretForSessionKey(sk string) (string, bool) {
	secret, ok := map[string]string{
		"SK-1":   "SS-1-0123456789abcdef",
		"SK-2":   "SS-2-0123456789abcdef",
		"SK-FAM": "SS-FAM-0123456789abcdef",
	}[sk]
	return secret, ok
}

// decryptParams AES-ECB-decrypts the `params` query value with
// the session secret for the request's SessionKey header (key =
// secret[:16], PKCS7) and parses the sorted k=v form into a map
// — the mirror of the driver's EncryptParams.
func (m *mock189) decryptParams(r *http.Request) map[string]string {
	secret, ok := secretForSessionKey(r.Header.Get("SessionKey"))
	if !ok {
		secret = "SS-1-0123456789abcdef"
	}
	raw, err := hex.DecodeString(r.URL.Query().Get("params"))
	if err != nil {
		m.t.Fatalf("mock decrypt params: hex: %v", err)
	}
	block, err := aes.NewCipher([]byte(secret[:16]))
	if err != nil {
		m.t.Fatalf("mock decrypt params: cipher: %v", err)
	}
	if len(raw) == 0 || len(raw)%block.BlockSize() != 0 {
		m.t.Fatalf("mock decrypt params: bad length %d", len(raw))
	}
	plain := make([]byte, len(raw))
	for i := 0; i < len(raw); i += block.BlockSize() {
		block.Decrypt(plain[i:i+block.BlockSize()], raw[i:i+block.BlockSize()])
	}
	pad := int(plain[len(plain)-1])
	if pad < 1 || pad > block.BlockSize() || pad > len(plain) {
		m.t.Fatalf("mock decrypt params: bad padding %d", pad)
	}
	plain = plain[:len(plain)-pad]
	out := map[string]string{}
	for _, kv := range strings.Split(string(plain), "&") {
		if kv == "" {
			continue
		}
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

// md5HexOf is the uppercase hex MD5 of b (commit verification).
func md5HexOf(b []byte) string {
	sum := md5.Sum(b)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// batchStateJSON renders a checkBatchTask answer: taskStatus 1
// init / 2 conflict / 3 running / 4 done. ids is the done
// answer's successedFileIdList.
func batchStateJSON(taskID string, status, process, successed, failed int, ids []int64) map[string]any {
	if ids == nil {
		ids = []int64{}
	}
	return map[string]any{
		"taskId": taskID, "taskStatus": status, "process": process,
		"successedCount": successed, "failedCount": failed,
		"skipCount": 0, "subTaskCount": 1, "successedFileIdList": ids,
	}
}

// applyBatchTask applies a batch task's effect to the mock
// filesystem (MOVE keeps the id, COPY mints a new id, DELETE
// removes the entry — recursively for a folder) and returns the
// ids the effect produced. Called once, when the task
// transitions to done. The caller holds m.mu.
func (m *mock189) applyBatchTask(task *mockBatchTask) []int64 {
	var ids []int64
	for _, info := range task.infos {
		switch task.taskType {
		case "DELETE":
			m.removeEntry(info.FileID)
			if n, err := strconv.Atoi(info.FileID); err == nil {
				ids = append(ids, int64(n))
			}
		case "MOVE":
			parentID, idx, e, ok := m.findEntry(info.FileID)
			if !ok {
				continue
			}
			entries := m.fs[parentID]
			m.fs[parentID] = append(entries[:idx], entries[idx+1:]...)
			m.fs[task.targetFolderID] = append(m.fs[task.targetFolderID], e)
			if n, err := strconv.Atoi(info.FileID); err == nil {
				ids = append(ids, int64(n))
			}
		case "COPY":
			_, _, e, ok := m.findEntry(info.FileID)
			if !ok {
				continue
			}
			newID := m.cloneEntry(e, task.targetFolderID)
			if n, err := strconv.Atoi(newID); err == nil {
				ids = append(ids, int64(n))
			}
		}
	}
	return ids
}

func newMock189(t *testing.T) *mock189 {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return &mock189{
		t:             t,
		priv:          priv,
		pubB64:        base64.StdEncoding.EncodeToString(der),
		loginPageMode: "redirect",
		loginMode:     "ok",
		refreshMode:   "ok",
		nextID:        9000,
		fs:            map[string][]mock189Entry{"-11": {}},
		tasks:         map[string]*mockBatchTask{},
		uploads:       map[string]*mockUploadSession{},
		rapidHit:      map[string]string{},
		casHit:        map[string]string{},
		failPart:      map[int]bool{},
	}
}

func (m *mock189) rsaDecrypt(t *testing.T, v string) string {
	t.Helper()
	v = strings.TrimPrefix(v, "{NRP}")
	raw, err := hex.DecodeString(v)
	if err != nil {
		t.Fatalf("rsa decrypt: hex: %v", err)
	}
	//nolint:staticcheck // mock only: decrypts what the driver encrypted with the protocol-mandated PKCS#1 v1.5
	plain, err := rsa.DecryptPKCS1v15(rand.Reader, m.priv, raw)
	if err != nil {
		t.Fatalf("rsa decrypt: %v", err)
	}
	return string(plain)
}

func (m *mock189) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	_ = json.NewEncoder(w).Encode(v)
}

// verifySignature recomputes the HMAC over the request the way the
// server would, from the Date/SessionKey headers + the params
// query value. The secret is looked up by the SessionKey header
// (SK-1 -> SS-1-..., SK-2 -> SS-2-...). A mismatch records
// signatureError (checked by the test after the call).
func (m *mock189) verifySignature(r *http.Request, _ string) {
	date := r.Header.Get("Date")
	sk := r.Header.Get("SessionKey")
	got := r.Header.Get("Signature")
	m.mu.Lock()
	m.seenSessionKeys = append(m.seenSessionKeys, sk)
	m.mu.Unlock()
	if date == "" || sk == "" || got == "" || r.Header.Get("X-Request-ID") == "" {
		m.mu.Lock()
		m.signatureError = "missing signature headers"
		m.mu.Unlock()
		return
	}
	secret, ok := secretForSessionKey(sk)
	if !ok {
		m.mu.Lock()
		m.signatureError = "unknown session key " + sk
		m.mu.Unlock()
		return
	}
	params := r.URL.Query().Get("params")
	mac := hmac.New(sha1.New, []byte(secret))
	data := fmt.Sprintf("SessionKey=%s&Operate=%s&RequestURI=%s&Date=%s", sk, r.Method, r.URL.Path, date)
	if params != "" {
		data += "&params=" + params
	}
	mac.Write([]byte(data))
	want := strings.ToUpper(hex.EncodeToString(mac.Sum(nil)))
	if got != want {
		m.mu.Lock()
		m.signatureError = fmt.Sprintf("signature mismatch: got %s want %s", got, want)
		m.mu.Unlock()
	}
}

func (m *mock189) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.t.Logf("mock189 %s %s", r.Method, r.URL.Path)
	switch r.URL.Path {
	case "/api/portal/unifyLoginForPC.action":
		if m.loginPageMode == "page" {
			_, _ = w.Write([]byte(`var lt = "LT-PAGE"; var reqId = "REQ-PAGE"; var paramId = "PARAM-PAGE";`))
			return
		}
		http.Redirect(w, r, "/login-page?lt=LT123&reqId=REQ456", http.StatusFound)
	case "/login-page":
		_, _ = w.Write([]byte(`<html>login</html>`))
	case "/api/logbox/oauth2/appConf.do":
		m.writeJSON(w, map[string]any{"result": 0, "msg": "", "data": map[string]string{"paramId": "PARAM789"}})
	case "/api/logbox/config/encryptConf.do":
		m.writeJSON(w, map[string]any{"result": 0, "data": map[string]string{"pre": "{NRP}", "pubKey": m.pubB64}})
	case "/api/logbox/oauth2/needcaptcha.do":
		_, _ = w.Write([]byte("0"))
	case "/api/logbox/oauth2/loginSubmit.do":
		_ = r.ParseForm()
		m.mu.Lock()
		m.gotAccount = m.rsaDecrypt(m.t, r.Form.Get("userName"))
		m.gotPassword = m.rsaDecrypt(m.t, r.Form.Get("password"))
		mode := m.loginMode
		m.mu.Unlock()
		if r.Form.Get("clientType") != "10020" || r.Form.Get("accountType") != "02" {
			m.writeJSON(w, map[string]any{"result": -1, "msg": "bad form"})
			return
		}
		if mode == "sms" {
			m.writeJSON(w, map[string]any{"result": -133, "msg": "", "mobile": "138****0000"})
			return
		}
		w.Header().Set("Set-Cookie", "DEVICEID=DEV-1; Path=/")
		m.writeJSON(w, map[string]any{"result": 0, "msg": "", "toUrl": "https://" + r.Host + "/redir?x=1"})
	case "/api/logbox/oauth2/sendSmsCodeForSecondAuth.do":
		m.writeJSON(w, map[string]any{"result": 0, "msg": ""})
	case "/api/logbox/oauth2/submitForSecondAuth.do":
		_ = r.ParseForm()
		m.mu.Lock()
		m.gotSMS = m.rsaDecrypt(m.t, r.Form.Get("epd"))
		m.mu.Unlock()
		w.Header().Set("Set-Cookie", "DEVICEID=DEV-2; Path=/")
		m.writeJSON(w, map[string]any{"result": 0, "msg": "", "toUrl": "https://" + r.Host + "/redir?x=1"})
	case "/api/logbox/oauth2/getUUID.do":
		m.writeJSON(w, map[string]any{"uuid": "UUID-1", "encodeuuid": "ENC-1", "encryuuid": "ENCRY-1"})
	case "/api/logbox/oauth2/qrcodeLoginState.do":
		m.mu.Lock()
		var st int
		if len(m.qrStates) > 0 {
			st, m.qrStates = m.qrStates[0], m.qrStates[1:]
			m.qrLast = st
		} else {
			// Script exhausted: repeat the last state instead
			// of falling back to -106 (a poll loop outlives
			// any short script).
			st = m.qrLast
			if st == 0 {
				st = -106
			}
		}
		m.mu.Unlock()
		if st == 0 {
			m.writeJSON(w, map[string]any{"status": 0, "redirectUrl": "https://" + r.Host + "/redir?x=1"})
			return
		}
		m.writeJSON(w, map[string]any{"status": st, "msg": fmt.Sprintf("state %d", st)})
	case "/getSessionForPC.action":
		if r.Method == http.MethodPost {
			// Login exchange: redirectURL must be present.
			if r.URL.Query().Get("redirectURL") == "" {
				m.writeJSON(w, map[string]any{"res_code": -1, "res_message": "no redirectURL"})
				return
			}
			m.writeJSON(w, map[string]any{
				"res_code": 0, "accessToken": "AT-1", "refreshToken": "RT-1",
				"sessionKey": "SK-1", "sessionSecret": "SS-1-0123456789abcdef",
				"familySessionKey": "SK-FAM", "familySessionSecret": "SS-FAM-0123456789abcdef",
				"loginName": "test@189.cn",
			})
			return
		}
		// GET = refreshSession.
		m.mu.Lock()
		m.sessionCalls++
		m.mu.Unlock()
		at := r.URL.Query().Get("accessToken")
		if m.refreshMode == "always-invalid" || at == "AT-DEAD" {
			m.writeJSON(w, map[string]any{"res_code": "UserInvalidOpenToken", "res_message": "invalid token"})
			return
		}
		if m.refreshMode == "invalid-session" && at == "AT-1" {
			// The session endpoint itself answers
			// InvalidSessionKey for the stale access token;
			// after the token chain mints AT-2 the same call
			// succeeds (see TestRefreshSessionInvalidBody...).
			m.writeJSON(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "userSessionBO is null or fail to get sessionsecret by sessionkey"})
			return
		}
		m.writeJSON(w, map[string]any{
			"res_code": 0, "sessionKey": "SK-2", "sessionSecret": "SS-2-0123456789abcdef",
			"familySessionKey": "SK-FAM", "familySessionSecret": "SS-FAM-0123456789abcdef",
			"loginName": "test@189.cn",
		})
	case "/api/oauth2/refreshToken.do":
		m.mu.Lock()
		m.refreshCalls++
		mode := m.refreshMode
		m.mu.Unlock()
		if mode == "fake-fail" {
			// The trap: HTTP 200 with a failure body.
			m.writeJSON(w, map[string]any{"result": -1, "msg": "refresh token invalid"})
			return
		}
		m.writeJSON(w, map[string]any{"result": 0, "accessToken": "AT-2", "refreshToken": "RT-2", "expiresIn": 3600})
	case "/getUserInfo.action":
		m.mu.Lock()
		m.userInfoCalls++
		firstInvalid := m.userInfoFirstInvalid && m.userInfoCalls == 1
		if c := r.Header.Get("Cookie"); c != "" {
			m.seenDeviceID = c
		}
		m.mu.Unlock()
		if firstInvalid {
			if m.userInfoFirstInvalidBody != "" {
				_, _ = w.Write([]byte(m.userInfoFirstInvalidBody))
				return
			}
			_, _ = w.Write([]byte(`{"res_code": 0, "res_message": "userSessionBO is null"}`))
			return
		}
		// The probe is signed with the current session keys.
		m.verifySignature(r, "")
		_, _ = w.Write([]byte(`{"res_code": 0}`))
	case "/listFiles.action", "/family/file/listFiles.action":
		m.verifySignature(r, "")
		m.mu.Lock()
		m.listCalls++
		m.seenListOrder = append(m.seenListOrder, r.URL.Query().Get("orderBy"))
		m.seenListDescending = append(m.seenListDescending, r.URL.Query().Get("descending"))
		m.seenListFamily = append(m.seenListFamily, r.URL.Query().Get("familyId"))
		firstInvalid := m.listFirstInvalid && m.listCalls == 1
		listErr := m.listErr
		listErrIDs := m.listErrIDs
		firstInvalidBody := m.listFirstInvalidBody
		m.mu.Unlock()
		if firstInvalid {
			if firstInvalidBody != "" {
				_, _ = w.Write([]byte(firstInvalidBody))
				return
			}
			_, _ = w.Write([]byte(`{"res_code": 0, "res_message": "userSessionBO is null"}`))
			return
		}
		if listErr != "" {
			m.writeJSON(w, map[string]any{"res_code": 1, "res_message": listErr})
			return
		}
		q := r.URL.Query()
		folderID := q.Get("folderId")
		if msg, ok := listErrIDs[folderID]; ok {
			m.writeJSON(w, map[string]any{"res_code": 1, "res_message": msg})
			return
		}
		pageNum, _ := strconv.Atoi(q.Get("pageNum"))
		if pageNum < 1 {
			pageNum = 1
		}
		pageSize, _ := strconv.Atoi(q.Get("pageSize"))
		if pageSize < 1 {
			pageSize = 1000
		}
		// Folders first, then files — the server's order.
		// Snapshot the entries under the lock: tests mutate the
		// fixture between calls (stale-cache tests).
		m.mu.Lock()
		entries := append([]mock189Entry(nil), m.fs[folderID]...)
		listSorts := m.listSorts
		m.mu.Unlock()
		var folders, files []mock189Entry
		for _, e := range entries {
			if e.isDir {
				folders = append(folders, e)
			} else {
				files = append(files, e)
			}
		}
		if listSorts {
			// The mock models a server that honors orderBy:
			// each group is sorted by the requested key. The
			// folders-first grouping itself is NOT part of the
			// sort — the real server's grouping under a
			// non-default order is unprobed, so the mock does
			// not claim it.
			sortGroup := func(es []mock189Entry) {
				orderBy := q.Get("orderBy")
				desc := q.Get("descending") == "true"
				sort.SliceStable(es, func(i, j int) bool {
					var less bool
					switch orderBy {
					case "filesize":
						less = es[i].size < es[j].size
					case "lastOpTime":
						less = es[i].lastOpTime < es[j].lastOpTime
					default: // filename (and any unknown value)
						less = es[i].name < es[j].name
					}
					if desc {
						return !less
					}
					return less
				})
			}
			sortGroup(folders)
			sortGroup(files)
		}
		ordered := append(append([]mock189Entry(nil), folders...), files...)
		start := (pageNum - 1) * pageSize
		if start >= len(ordered) {
			m.writeJSON(w, map[string]any{"fileListAO": map[string]any{
				"count": 0, "fileList": []any{}, "folderList": []any{},
			}})
			return
		}
		end := start + pageSize
		if end > len(ordered) {
			end = len(ordered)
		}
		page := ordered[start:end]
		pageFolders := []map[string]any{}
		pageFiles := []map[string]any{}
		for _, e := range page {
			if e.isDir {
				pageFolders = append(pageFolders, e.folderJSON())
			} else {
				pageFiles = append(pageFiles, e.fileJSON())
			}
		}
		m.writeJSON(w, map[string]any{"fileListAO": map[string]any{
			"count": len(page), "fileList": pageFiles, "folderList": pageFolders,
		}})
	case "/api/portal/getFileInfo.action":
		// The old web-protocol endpoint (plan §2.6 spike): the
		// driver must NEVER call it — Stat stays on List-match.
		// Count calls so TestCloud189StatDoesNotUseGetFileInfo
		// can prove zero; the 404 models "not served on the PC
		// session" (it lives on cloud.189.cn under web cookies,
		// a different session from the PC client's signed API).
		m.mu.Lock()
		m.getFileInfoCalls++
		m.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	case "/getFileDownloadUrl.action", "/family/file/getFileDownloadUrl.action":
		m.verifySignature(r, "")
		m.mu.Lock()
		m.seenDownloadURLPaths = append(m.seenDownloadURLPaths, r.URL.Path)
		m.mu.Unlock()
		fileID := r.URL.Query().Get("fileId")
		m.mu.Lock()
		override := m.downloadURLFor[fileID]
		redirect := m.downloadRedirect
		m.mu.Unlock()
		if override != "" {
			m.writeJSON(w, map[string]any{"fileDownloadUrl": override})
			return
		}
		if redirect {
			m.writeJSON(w, map[string]any{"fileDownloadUrl": "http://" + r.Host + "/redir/" + fileID})
			return
		}
		m.writeJSON(w, map[string]any{"fileDownloadUrl": "http://" + r.Host + "/file/" + fileID})
	case "/portal/getUserSizeInfo.action":
		m.verifySignature(r, "")
		m.mu.Lock()
		used, total := m.quotaUsed, m.quotaTotal
		famUsed, famTotal := m.familyQuotaUsed, m.familyQuotaTotal
		m.mu.Unlock()
		m.writeJSON(w, map[string]any{
			"res_code": 0, "account": "test@189.cn",
			"cloudCapacityInfo": map[string]any{
				"freeSize": total - used, "mail189UsedSize": 0,
				"totalSize": total, "usedSize": used,
			},
			"familyCapacityInfo": map[string]any{
				"freeSize":  famTotal - famUsed,
				"totalSize": famTotal, "usedSize": famUsed,
			},
		})
	case "/family/manage/getFamilyList.action":
		// Family id discovery (Phase 7): the default fixture is
		// one family whose remarkName is contained in the mock
		// loginName ("test@189.cn"), so the pick rule resolves
		// to it. Tests override m.familyList (empty = no family
		// space; non-matching remarkNames = first-one fallback).
		m.verifySignature(r, "")
		m.mu.Lock()
		list := m.familyList
		m.familyListCalls++
		if list == nil {
			list = []FamilyInfoResp{{FamilyID: 777001, RemarkName: "test", Type: 1, UseFlag: 1, UserRole: 1}}
		}
		m.mu.Unlock()
		infos := make([]map[string]any, 0, len(list))
		for _, f := range list {
			infos = append(infos, map[string]any{
				"familyId": f.FamilyID, "remarkName": f.RemarkName,
				"type": f.Type, "useFlag": f.UseFlag, "userRole": f.UserRole,
			})
		}
		m.writeJSON(w, map[string]any{"familyInfoResp": infos})
	case "/createFolder.action", "/family/file/createFolder.action":
		m.verifySignature(r, "")
		q := r.URL.Query()
		name := q.Get("folderName")
		m.mu.Lock()
		m.seenMkdirPaths = append(m.seenMkdirPaths, r.URL.Path)
		_, hasParentID := q["parentId"]
		m.mkdirSawParentIDKey = append(m.mkdirSawParentIDKey, hasParentID)
		m.mu.Unlock()
		parentID := q.Get("parentFolderId")
		if parentID == "" {
			// Family mkdir sends parentId, not parentFolderId.
			parentID = q.Get("parentId")
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, ok := m.fs[parentID]; !ok {
			m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "parent folder not found"})
			return
		}
		for _, e := range m.fs[parentID] {
			if e.name == name {
				// Duplicate name: the driver's Mkdir falls back
				// to a re-check and returns nil.
				m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "folder already exists"})
				return
			}
		}
		newID := m.allocID()
		m.fs[parentID] = append(m.fs[parentID], mock189Entry{id: newID, name: name, isDir: true, lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16"})
		m.fs[newID] = nil
		parentNum, _ := strconv.Atoi(parentID)
		m.writeJSON(w, map[string]any{"id": newID, "parentId": parentNum, "name": name, "lastOpTime": "2026-12-02 14:15:16", "createDate": "2026-12-02 14:15:16"})
	case "/renameFile.action", "/renameFolder.action", "/family/file/renameFile.action", "/family/file/renameFolder.action":
		m.verifySignature(r, "")
		m.mu.Lock()
		m.seenRename = append(m.seenRename, r.Method+" "+r.URL.Path)
		m.mu.Unlock()
		q := r.URL.Query()
		isDir := r.URL.Path == "/renameFolder.action" || r.URL.Path == "/family/file/renameFolder.action"
		id := q.Get("fileId")
		newName := q.Get("destFileName")
		if isDir {
			id = q.Get("folderId")
			newName = q.Get("destFolderName")
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		parentID, idx, e, ok := m.findEntry(id)
		if !ok {
			m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "file not found"})
			return
		}
		for _, other := range m.fs[parentID] {
			if other.id != id && other.name == newName {
				m.writeJSON(w, map[string]any{"res_code": "FileAlreadyExists", "res_message": "file already exists"})
				return
			}
		}
		// The entry's name changes; its id stays put. When the
		// knob is set, the ANSWER carries a different id than
		// the listing holds — deliberately split, so the test can
		// prove the driver adopts the response id (G10) rather
		// than re-listing.
		e.name = newName
		m.fs[parentID][idx] = e
		respID := id
		if m.renameReturnsID != "" {
			respID = m.renameReturnsID
		}
		parentNum, _ := strconv.Atoi(parentID)
		m.writeJSON(w, map[string]any{
			"res_code": 0, "id": respID, "name": newName, "parentId": parentNum,
			"size": e.size, "md5": e.md5,
			"lastOpTime": "2026-12-02 14:15:16", "createDate": "2026-12-02 14:15:16",
		})
	case "/batch/createBatchTask.action":
		m.verifySignature(r, "")
		_ = r.ParseForm()
		m.mu.Lock()
		defer m.mu.Unlock()
		m.batchCreateCalls++
		var infos []BatchTaskInfo
		if err := json.Unmarshal([]byte(r.Form.Get("taskInfos")), &infos); err != nil {
			m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "bad taskInfos"})
			return
		}
		m.taskSeq++
		taskID := fmt.Sprintf("task-%d", m.taskSeq)
		m.tasks[taskID] = &mockBatchTask{
			taskType:       r.Form.Get("type"),
			targetFolderID: r.Form.Get("targetFolderId"),
			infos:          infos,
			other: map[string]string{
				"targetFileName": r.Form.Get("targetFileName"),
				"familyId":       r.Form.Get("familyId"),
				"groupId":        r.Form.Get("groupId"),
				"copyType":       r.Form.Get("copyType"),
				"shareId":        r.Form.Get("shareId"),
			},
		}
		m.writeJSON(w, map[string]any{"taskId": taskID})
	case "/batch/checkBatchTask.action":
		m.verifySignature(r, "")
		_ = r.ParseForm()
		m.mu.Lock()
		defer m.mu.Unlock()
		taskID := r.Form.Get("taskId")
		task, ok := m.tasks[taskID]
		if !ok {
			m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "task not found"})
			return
		}
		if m.taskNeverDone {
			m.writeJSON(w, batchStateJSON(taskID, 3, 50, 0, 0, nil))
			return
		}
		if m.taskConflict && task.checks == 0 {
			task.checks++
			m.writeJSON(w, batchStateJSON(taskID, 2, 0, 0, 0, nil))
			return
		}
		task.checks++
		if task.checks == 1 {
			m.writeJSON(w, batchStateJSON(taskID, 3, 50, 0, 0, nil))
			return
		}
		// Second check: apply the effect once, then done.
		if !task.done {
			task.done = true
			task.resultIDs = m.applyBatchTask(task)
		}
		m.writeJSON(w, batchStateJSON(taskID, 4, 100, 1, 0, task.resultIDs))
	case "/batch/getConflictTaskInfo.action":
		m.verifySignature(r, "")
		_ = r.ParseForm()
		m.writeJSON(w, map[string]any{
			"sessionKey": "", "targetFolderId": 0, "taskId": r.Form.Get("taskId"),
			"taskInfos": []any{}, "taskType": 0,
		})
	case "/batch/manageBatchTask.action":
		m.verifySignature(r, "")
		_ = r.ParseForm()
		m.mu.Lock()
		var infos []BatchTaskInfo
		_ = json.Unmarshal([]byte(r.Form.Get("taskInfos")), &infos)
		var dealWays []int
		for _, info := range infos {
			dealWays = append(dealWays, info.DealWay)
		}
		m.manageCalls = append(m.manageCalls, managedCall{
			taskID:         r.Form.Get("taskId"),
			targetFolderID: r.Form.Get("targetFolderId"),
			dealWays:       dealWays,
		})
		m.mu.Unlock()
		m.writeJSON(w, map[string]any{"res_code": 0})
	case "/person/initMultiUpload", "/family/initMultiUpload":
		m.verifySignature(r, "")
		params := m.decryptParams(r)
		m.mu.Lock()
		m.seenUploadInitPaths = append(m.seenUploadInitPaths, r.URL.Path)
		m.seenInitFamilyID = append(m.seenInitFamilyID, params["familyId"])
		m.mu.Unlock()
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.quotaOnUpload {
			_, _ = w.Write([]byte(`{"code":"UserDayFlowOverLimited","message":"flow is out"}`))
			return
		}
		parentID := params["parentFolderId"]
		name, _ := url.QueryUnescape(params["fileName"])
		size, _ := strconv.ParseInt(params["fileSize"], 10, 64)
		sliceSize, _ := strconv.ParseInt(params["sliceSize"], 10, 64)
		if size == 0 && m.zeroByteMode == "reject" {
			m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "file size is 0, not allowed"})
			return
		}
		m.uploadSeq++
		uploadFileID := fmt.Sprintf("up-%d", m.uploadSeq)
		sess := &mockUploadSession{
			uploadFileID: uploadFileID, parentID: parentID, name: name,
			size: size, sliceSize: sliceSize, parts: map[int][]byte{},
		}
		fileDataExists := 0
		if hit, ok := m.rapidHit[parentID+"\x00"+name]; ok {
			fileDataExists = 1
			sess.rapidHitID = hit
		}
		m.uploads[uploadFileID] = sess
		m.writeJSON(w, map[string]any{"data": map[string]any{
			"uploadType": 1, "uploadHost": "http://" + r.Host,
			"uploadFileId": uploadFileID, "fileDataExists": fileDataExists,
		}})
	case "/person/getMultiUploadUrls", "/family/getMultiUploadUrls":
		m.verifySignature(r, "")
		params := m.decryptParams(r)
		m.mu.Lock()
		defer m.mu.Unlock()
		uploadFileID := params["uploadFileId"]
		partInfo := params["partInfo"]
		partNo := 0
		if dash := strings.Index(partInfo, "-"); dash >= 0 {
			partNo, _ = strconv.Atoi(partInfo[:dash])
		}
		if _, ok := m.uploads[uploadFileID]; !ok {
			m.writeJSON(w, map[string]any{"code": "FAILED", "message": "upload session not found"})
			return
		}
		m.writeJSON(w, map[string]any{
			"code": "SUCCESS",
			"uploadUrls": map[string]any{
				fmt.Sprintf("partNumber_%d", partNo): map[string]any{
					"requestURL":    "http://" + r.Host + "/part/" + uploadFileID + "/" + strconv.Itoa(partNo),
					"requestHeader": "X-Mock-Part=1&Content-Type=application/octet-stream",
				},
			},
		})
	case "/person/commitMultiUploadFile", "/family/commitMultiUploadFile":
		m.verifySignature(r, "")
		params := m.decryptParams(r)
		m.mu.Lock()
		defer m.mu.Unlock()
		sess, ok := m.uploads[params["uploadFileId"]]
		if !ok {
			m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "upload session not found"})
			return
		}
		if sess.rapidHitID != "" {
			// Rapid hit: answer the existing file, create nothing.
			_, _, e, ok := m.findEntry(sess.rapidHitID)
			if !ok {
				m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "rapid-hit file gone"})
				return
			}
			m.writeJSON(w, map[string]any{"file": map[string]any{
				"userFileId": e.id, "fileName": e.name, "fileSize": e.size,
				"fileMd5": e.md5, "createDate": "2026-12-02 14:15:16",
			}})
			return
		}
		// Assemble the parts in order and verify the hashes the
		// driver computed — a wrong sliceMd5 fails the commit.
		count := 0
		if sess.size > 0 {
			count = int((sess.size + sess.sliceSize - 1) / sess.sliceSize)
		}
		var content []byte
		var partHexs []string
		for i := 1; i <= count; i++ {
			part, ok := sess.parts[i]
			if !ok {
				m.writeJSON(w, map[string]any{"res_code": 1, "res_message": fmt.Sprintf("missing part %d", i)})
				return
			}
			content = append(content, part...)
			partHexs = append(partHexs, md5HexOf(part))
		}
		if md5 := params["fileMd5"]; md5 != "" && md5 != md5HexOf(content) {
			m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "file md5 mismatch"})
			return
		}
		if md5 := params["sliceMd5"]; md5 != "" && len(partHexs) > 0 {
			wantSlice := partHexs[0]
			if len(partHexs) > 1 {
				wantSlice = md5HexOf([]byte(strings.Join(partHexs, "\n")))
			}
			if md5 != wantSlice {
				m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "slice md5 mismatch"})
				return
			}
		}
		newID := m.allocID()
		fileMD5 := params["fileMd5"]
		m.fs[sess.parentID] = append(m.fs[sess.parentID], mock189Entry{
			id: newID, name: sess.name, size: int64(len(content)), md5: fileMD5,
			lastOpTime: "2026-12-02 14:15:16", createDate: "2026-12-02 14:15:16",
			content: string(content),
		})
		delete(m.uploads, sess.uploadFileID)
		m.writeJSON(w, map[string]any{"file": map[string]any{
			"userFileId": newID, "fileName": sess.name, "fileSize": len(content),
			"fileMd5": fileMD5, "createDate": "2026-12-02 14:15:16",
		}})
	case "/person/checkTransSecond", "/family/checkTransSecond":
		m.verifySignature(r, "")
		params := m.decryptParams(r)
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.casQuota {
			_, _ = w.Write([]byte(`{"code":"UserDayFlowOverLimited","message":"flow is out"}`))
			return
		}
		sess, ok := m.uploads[params["uploadFileId"]]
		if !ok {
			m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "upload session not found"})
			return
		}
		hit := 0
		if hitID, ok := m.casHit[strings.ToUpper(params["fileMd5"])]; ok {
			// CAS hit: the commit answers the existing file,
			// exactly like the init fileDataExists path.
			hit = 1
			sess.rapidHitID = hitID
		}
		m.writeJSON(w, map[string]any{"data": map[string]any{"fileDataExists": hit}})
	case "/getUploadFileStatus.action", "/family/file/getFamilyFileStatus.action":
		m.verifySignature(r, "")
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.uploadStatusMode == "badjson" {
			_, _ = w.Write([]byte(`{"dataSize":`))
			return
		}
		sess, ok := m.uploads[r.URL.Query().Get("uploadFileId")]
		if !ok {
			m.writeJSON(w, map[string]any{"res_code": 1, "res_message": "upload session not found"})
			return
		}
		// The server cursor is the contiguous prefix of parts
		// received so far (a gap ends the prefix): dataSize is
		// the uploaded bytes, size stays 0 — the driver sums
		// both, per the reference's GetSize.
		var uploaded int64
		for n := 1; ; n++ {
			part, ok := sess.parts[n]
			if !ok {
				break
			}
			uploaded += int64(len(part))
		}
		m.writeJSON(w, map[string]any{
			"uploadFileId": sess.uploadFileID, "dataSize": uploaded, "size": 0,
		})
	default:
		// /part/<uploadFileId>/<n> (unsigned part PUTs) and
		// /redir/<id> (302 to the content URL) and /file/<id>
		// (the content itself) are path-shaped routes.
		if strings.HasPrefix(r.URL.Path, "/part/") {
			rest := strings.TrimPrefix(r.URL.Path, "/part/")
			parts := strings.SplitN(rest, "/", 2)
			if len(parts) != 2 || r.Method != http.MethodPut {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			body, _ := io.ReadAll(r.Body)
			m.mu.Lock()
			defer m.mu.Unlock()
			m.putPartCalls++
			if r.Header.Get("X-Mock-Part") == "1" {
				m.seenPartHeader = true
			}
			if r.URL.Query().Get("clientType") == "TELEPC" {
				m.seenPartSuffix = true
			}
			n, _ := strconv.Atoi(parts[1])
			if m.failPart[n] {
				// Phase 4: scripted part failure (the driver
				// retries 3x, then the attempt fails and the
				// session row keeps the parts uploaded so far).
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if sess, ok := m.uploads[parts[0]]; ok {
				sess.parts[n] = body
			}
			m.writeJSON(w, map[string]any{})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/redir/") {
			id := strings.TrimPrefix(r.URL.Path, "/redir/")
			w.Header().Set("Location", "http://"+r.Host+"/file/"+id)
			w.WriteHeader(http.StatusFound)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/file/") {
			id := strings.TrimPrefix(r.URL.Path, "/file/")
			if content, ok := m.findContent(id); ok {
				if rg := r.Header.Get("Range"); rg != "" {
					m.mu.Lock()
					m.seenRange = rg
					ignore := m.ignoreRange
					m.mu.Unlock()
					if !ignore {
						var start, end int
						if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &start, &end); err != nil || start < 0 || end < start || end >= len(content) {
							w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
							return
						}
						w.Header().Set("Content-Type", "application/octet-stream")
						w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
						w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = w.Write([]byte(content[start : end+1]))
						return
					}
				}
				_, _ = w.Write([]byte(content))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not found: " + r.URL.Path))
	}
}

// testConfig points a driver/login client at the mock server.
func (m *mock189) testConfig(t *testing.T, srv *httptest.Server, extra map[string]string) storage.Config {
	t.Helper()
	cfg := storage.Config{Extra: map[string]string{
		"cloud189_api_base":    srv.URL,
		"cloud189_auth_base":   srv.URL,
		"cloud189_web_base":    srv.URL,
		"cloud189_upload_base": srv.URL,
	}}
	for k, v := range extra {
		cfg.Extra[k] = v
	}
	return cfg
}

func TestPasswordLoginSuccess(t *testing.T) {
	mock := newMock189(t)
	srv := httptest.NewServer(mock)
	defer srv.Close()
	client := NewLoginClient(mock.testConfig(t, srv, nil))
	pending, sess, err := client.LoginPassword(context.Background(), "user@189.cn", "pw123")
	if err != nil {
		t.Fatalf("LoginPassword: %v", err)
	}
	if pending != nil {
		t.Fatal("success must not return a pending login")
	}
	if sess == nil || sess.AccessToken != "AT-1" || sess.RefreshToken != "RT-1" ||
		sess.SessionKey != "SK-1" || sess.SessionSecret != "SS-1-0123456789abcdef" ||
		sess.LoginName != "test@189.cn" {
		t.Fatalf("session = %+v", sess)
	}
	if sess.DeviceID != "DEV-1" {
		t.Fatalf("DEVICEID must be captured from the login response, got %q", sess.DeviceID)
	}
	if sess.UserFinger == "" || len(sess.UserFinger) != 10 {
		t.Fatalf("user-finger must be minted, got %q", sess.UserFinger)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.gotAccount != "user@189.cn" || mock.gotPassword != "pw123" {
		t.Fatalf("decrypted credentials: account=%q password=%q", mock.gotAccount, mock.gotPassword)
	}
}

func TestPasswordLoginOldPageVariant(t *testing.T) {
	mock := newMock189(t)
	mock.loginPageMode = "page"
	srv := httptest.NewServer(mock)
	defer srv.Close()
	client := NewLoginClient(mock.testConfig(t, srv, nil))
	_, sess, err := client.LoginPassword(context.Background(), "user@189.cn", "pw123")
	if err != nil {
		t.Fatalf("LoginPassword (old page): %v", err)
	}
	if sess.AccessToken != "AT-1" {
		t.Fatalf("session = %+v", sess)
	}
}

// -133: the first call sends the SMS and returns ErrNeedSMSCode
// with the pending login; SubmitSMS completes it. The SMS code
// travels RSA-encrypted in `epd` (no separate code field).
func TestPasswordLoginSMSBranch(t *testing.T) {
	mock := newMock189(t)
	mock.loginMode = "sms"
	srv := httptest.NewServer(mock)
	defer srv.Close()
	client := NewLoginClient(mock.testConfig(t, srv, nil))
	pending, sess, err := client.LoginPassword(context.Background(), "user@189.cn", "pw123")
	if !errors.Is(err, ErrNeedSMSCode) {
		t.Fatalf("LoginPassword (-133): err = %v, want ErrNeedSMSCode", err)
	}
	if pending == nil || sess != nil {
		t.Fatalf("pending=%v sess=%v", pending, sess)
	}
	if !strings.Contains(err.Error(), "短信") {
		t.Fatalf("SMS error must be human Chinese, got %q", err.Error())
	}
	got, err := pending.SubmitSMS(context.Background(), "123456")
	if err != nil {
		t.Fatalf("SubmitSMS: %v", err)
	}
	if got.AccessToken != "AT-1" || got.DeviceID != "DEV-2" {
		t.Fatalf("session after SMS = %+v", got)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.gotSMS != "123456" {
		t.Fatalf("decrypted SMS code = %q", mock.gotSMS)
	}
}

// QR five states: waiting -> scanned -> success; expired; error;
// round timeout returns the last waiting status.
func TestQRLoginStates(t *testing.T) {
	qrPollInterval = 10 * time.Millisecond
	qrPollTimeout = 200 * time.Millisecond
	defer func() {
		qrPollInterval = 2 * time.Second
		qrPollTimeout = 20 * time.Second
	}()

	t.Run("waiting-scanned-success", func(t *testing.T) {
		mock := newMock189(t)
		mock.qrStates = []int{-106, -11002, 0}
		srv := httptest.NewServer(mock)
		defer srv.Close()
		client := NewLoginClient(mock.testConfig(t, srv, nil))
		qr, err := client.BeginQR(context.Background())
		if err != nil {
			t.Fatalf("BeginQR: %v", err)
		}
		if qr.UUID() != "UUID-1" {
			t.Fatalf("uuid = %q", qr.UUID())
		}
		st, sess, err := qr.PollRound(context.Background())
		if err != nil {
			t.Fatalf("PollRound: %v", err)
		}
		if st != QRConfirmed || sess == nil || sess.AccessToken != "AT-1" {
			t.Fatalf("status=%v sess=%+v", st, sess)
		}
	})

	t.Run("expired", func(t *testing.T) {
		mock := newMock189(t)
		mock.qrStates = []int{-11001}
		srv := httptest.NewServer(mock)
		defer srv.Close()
		client := NewLoginClient(mock.testConfig(t, srv, nil))
		qr, err := client.BeginQR(context.Background())
		if err != nil {
			t.Fatalf("BeginQR: %v", err)
		}
		st, sess, err := qr.PollRound(context.Background())
		if err != nil || st != QRExpired || sess != nil {
			t.Fatalf("expired: status=%v sess=%v err=%v", st, sess, err)
		}
	})

	t.Run("error status", func(t *testing.T) {
		mock := newMock189(t)
		mock.qrStates = []int{-9999}
		srv := httptest.NewServer(mock)
		defer srv.Close()
		client := NewLoginClient(mock.testConfig(t, srv, nil))
		qr, err := client.BeginQR(context.Background())
		if err != nil {
			t.Fatalf("BeginQR: %v", err)
		}
		if _, _, err := qr.PollRound(context.Background()); err == nil {
			t.Fatal("unknown QR status must fail")
		}
	})

	t.Run("round timeout returns last status", func(t *testing.T) {
		mock := newMock189(t)
		mock.qrStates = []int{-11002, -11002, -11002, -11002, -11002}
		srv := httptest.NewServer(mock)
		defer srv.Close()
		client := NewLoginClient(mock.testConfig(t, srv, nil))
		qr, err := client.BeginQR(context.Background())
		if err != nil {
			t.Fatalf("BeginQR: %v", err)
		}
		st, sess, err := qr.PollRound(context.Background())
		if err != nil || st != QRScanned || sess != nil {
			t.Fatalf("timeout: status=%v sess=%v err=%v", st, sess, err)
		}
	})
}

// The HTTP-200 fake-success trap: refreshToken.do answers 200
// with result != 0, which must be a failure — and the error must
// be the rejected-token sentinel, so the caller clears the stored
// refresh token instead of retrying it forever.
func TestRefreshTokenFakeSuccess(t *testing.T) {
	mock := newMock189(t)
	mock.refreshMode = "fake-fail"
	srv := httptest.NewServer(mock)
	defer srv.Close()
	client := NewLoginClient(mock.testConfig(t, srv, nil))
	_, err := client.RefreshSession(context.Background(), Session{AccessToken: "AT-DEAD", RefreshToken: "RT-OLD"})
	if err == nil {
		t.Fatal("fake-success refresh must fail")
	}
	if !isRefreshTokenDead(err) {
		t.Fatalf("fake-success error must be the rejected-token sentinel, got %v", err)
	}
}

// Refresh success: dead access token -> token chain -> new tokens
// + new session keys.
func TestRefreshTokenSuccess(t *testing.T) {
	mock := newMock189(t)
	srv := httptest.NewServer(mock)
	defer srv.Close()
	client := NewLoginClient(mock.testConfig(t, srv, nil))
	sess, err := client.RefreshSession(context.Background(), Session{AccessToken: "AT-DEAD", RefreshToken: "RT-OLD"})
	if err != nil {
		t.Fatalf("RefreshSession: %v", err)
	}
	if sess.AccessToken != "AT-2" || sess.RefreshToken != "RT-2" ||
		sess.SessionKey != "SK-2" || sess.SessionSecret != "SS-2-0123456789abcdef" {
		t.Fatalf("refreshed session = %+v", sess)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.refreshCalls != 1 {
		t.Fatalf("refreshToken.do calls = %d, want 1", mock.refreshCalls)
	}
}

// Retry cap: the session endpoint keeps answering
// UserInvalidOpenToken while the token endpoint keeps succeeding —
// the chain must stop after 3 token refreshes, not loop forever.
func TestRefreshRetryCap(t *testing.T) {
	mock := newMock189(t)
	mock.refreshMode = "always-invalid"
	srv := httptest.NewServer(mock)
	defer srv.Close()
	client := NewLoginClient(mock.testConfig(t, srv, nil))
	_, err := client.RefreshSession(context.Background(), Session{AccessToken: "AT-DEAD", RefreshToken: "RT-OLD"})
	if err == nil {
		t.Fatal("always-invalid refresh must fail")
	}
	if !isRefreshTokenDead(err) {
		t.Fatalf("capped error must be the rejected-token sentinel, got %v", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.refreshCalls != 3 {
		t.Fatalf("refreshToken.do calls = %d, want 3 (the cap)", mock.refreshCalls)
	}
}

// New restores a saved session, probes it, verifies the signature
// on the wire, and reports the v1 Caps. The DEVICEID cookie from
// the stored session must travel on the API call.
func TestNewSessionRestoreAndProbe(t *testing.T) {
	mock := newMock189(t)
	srv := httptest.NewServer(mock)
	defer srv.Close()
	var updates []storage.SessionUpdate
	cfg := mock.testConfig(t, srv, map[string]string{
		"cloud189_session_key":    "SK-1",
		"cloud189_session_secret": "SS-1-0123456789abcdef",
		"cloud189_device_id":      "DEV-9",
		"cloud189_user_finger":    "1234567890",
		"cloud189_login_name":     "test@189.cn",
	})
	cfg.Token = "AT-1"
	cfg.OnSessionUpdated = func(u storage.SessionUpdate) { updates = append(updates, u) }
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mock.mu.Lock()
	sigErr := mock.signatureError
	seenDevice := mock.seenDeviceID
	mock.mu.Unlock()
	if sigErr != "" {
		t.Fatalf("signed probe failed verification: %s", sigErr)
	}
	if seenDevice != "DEVICEID=DEV-9" {
		t.Fatalf("API call must carry the stored DEVICEID cookie, got %q", seenDevice)
	}
	if len(updates) != 0 {
		t.Fatalf("a healthy restore must not report a session update, got %v", updates)
	}
	caps := p.Caps()
	if !caps.CanMkdir || !caps.CanRename || !caps.CanDelete || !caps.DeleteToTrash ||
		!caps.IDBased {
		t.Fatalf("v1 Caps wrong: %+v", caps)
	}
	if !caps.SupportsServerSideCopy {
		t.Fatalf("Phase 3: Copier.Copy landed, Caps must claim it: %+v", caps)
	}
	if caps.SupportsVersions || caps.SupportsShare || caps.SupportsSearch ||
		caps.SupportsDelta || caps.SupportsMount ||
		caps.SupportsPresignedURL || caps.SupportsEncryption || caps.SupportsStorageClass {
		t.Fatalf("v1 Caps must not claim unimplemented capabilities: %+v", caps)
	}
	if !caps.SupportsThumbnail {
		t.Fatalf("Phase 2: Thumber.Thumbnail landed, Caps must claim it: %+v", caps)
	}
	if !caps.SupportsResumableUpload {
		t.Fatalf("Phase 4: ResumableUploader landed, Caps must claim it: %+v", caps)
	}
	if caps.MaxFileSize != 2<<30 || caps.MinPartSize != 10<<20 {
		t.Fatalf("v1 Caps limits wrong: %+v", caps)
	}
	contracttest.AssertCapsMatchInterfaces(t, p)
	// Phase 3: the write path is implemented (the mock serves
	// the batch-task + upload endpoints too).
	ctx := context.Background()
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List root must work in Phase 2, got %v", err)
	}
	if len(nodes) != 0 {
		t.Fatalf("empty mock root must list empty, got %d nodes", len(nodes))
	}
	if _, err := p.Stat(ctx, "x"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat of a missing name must be ErrNotFound, got %v", err)
	}
	if _, err := p.OpenRead(ctx, "x"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("OpenRead of a missing name must be ErrNotFound, got %v", err)
	}
	if _, err := p.Upload(ctx, "up.txt", strings.NewReader(""), 0); err != nil {
		t.Fatalf("Upload must work in Phase 3, got %v", err)
	}
	if err := p.Mkdir(ctx, "newdir"); err != nil {
		t.Fatalf("Mkdir must work in Phase 3, got %v", err)
	}
	if err := p.Rename(ctx, "a", "b"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Rename of a missing name must be ErrNotFound, got %v", err)
	}
	if err := p.Delete(ctx, "up.txt"); err != nil {
		t.Fatalf("Delete must work in Phase 3, got %v", err)
	}
	// Session export is a local read of the restored session.
	se, ok := p.(storage.SessionExporter)
	if !ok {
		t.Fatal("provider must implement storage.SessionExporter")
	}
	sid, secret, err := se.ExportSession(ctx)
	if err != nil {
		t.Fatalf("ExportSession: %v", err)
	}
	// The fixture stored an access token but no refresh token:
	// the export returns exactly what is stored.
	if sid != "AT-1" || secret != "" {
		t.Fatalf("ExportSession must return the stored session, got %q/%q", sid, secret)
	}
}

// A session-invalid body on the probe refreshes once, replays
// once, and reports the rotated session through OnSessionUpdated.
func TestSessionInvalidBodyRefreshAndReplay(t *testing.T) {
	mock := newMock189(t)
	mock.userInfoFirstInvalid = true
	srv := httptest.NewServer(mock)
	defer srv.Close()
	var updates []storage.SessionUpdate
	cfg := mock.testConfig(t, srv, map[string]string{
		"cloud189_session_key":    "SK-1",
		"cloud189_session_secret": "SS-1-0123456789abcdef",
		"cloud189_device_id":      "DEV-9",
		"cloud189_user_finger":    "1234567890",
	})
	cfg.Token = "AT-1"
	cfg.Extra["refresh_token"] = "RT-1"
	cfg.OnSessionUpdated = func(u storage.SessionUpdate) { updates = append(updates, u) }
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New with session-invalid first probe: %v", err)
	}
	mock.mu.Lock()
	calls := mock.userInfoCalls
	sessions := mock.sessionCalls
	mock.mu.Unlock()
	if calls != 2 {
		t.Fatalf("getUserInfo calls = %d, want 2 (probe + replay)", calls)
	}
	if sessions != 1 {
		t.Fatalf("refreshSession calls = %d, want 1", sessions)
	}
	if len(updates) != 1 {
		t.Fatalf("OnSessionUpdated calls = %d, want 1", len(updates))
	}
	if updates[0]["cloud189_session_key"] != "SK-2" || updates[0]["access_token"] != "AT-1" {
		t.Fatalf("session update = %v", updates[0])
	}
	sess, err := p.(*Provider).ExportCloud189Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sess.SessionKey != "SK-2" {
		t.Fatalf("in-memory session key = %q, want SK-2", sess.SessionKey)
	}
}

// invalidSessionEnvelope is the real server's answer for a dead
// sessionKey, verbatim from the 2026-12-04 user log: an error
// ENVELOPE (errorCode), not a marker inside a success body.
// The old mock shape (res_code 0 + res_message) never reaches
// doOnce's error path, so it refreshed fine while this envelope
// skipped the refresh entirely.
const invalidSessionEnvelope = `{"errorCode": "InvalidSessionKey", "errorMsg": "userSessionBO is null or fail to get sessionsecret by sessionkey"}`

// The same session-invalid probe, but as the real error
// envelope: it must still refresh once, replay once, and report
// the rotated session — not fail New with a generic error.
func TestSessionInvalidEnvelopeRefreshAndReplay(t *testing.T) {
	mock := newMock189(t)
	mock.userInfoFirstInvalid = true
	mock.userInfoFirstInvalidBody = invalidSessionEnvelope
	srv := httptest.NewServer(mock)
	defer srv.Close()
	var updates []storage.SessionUpdate
	cfg := mock.testConfig(t, srv, map[string]string{
		"cloud189_session_key":    "SK-1",
		"cloud189_session_secret": "SS-1-0123456789abcdef",
		"cloud189_device_id":      "DEV-9",
		"cloud189_user_finger":    "1234567890",
	})
	cfg.Token = "AT-1"
	cfg.Extra["refresh_token"] = "RT-1"
	cfg.OnSessionUpdated = func(u storage.SessionUpdate) { updates = append(updates, u) }
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New with session-invalid envelope probe: %v", err)
	}
	mock.mu.Lock()
	calls := mock.userInfoCalls
	sessions := mock.sessionCalls
	mock.mu.Unlock()
	if calls != 2 {
		t.Fatalf("getUserInfo calls = %d, want 2 (probe + replay)", calls)
	}
	if sessions != 1 {
		t.Fatalf("refreshSession calls = %d, want 1", sessions)
	}
	if len(updates) != 1 {
		t.Fatalf("OnSessionUpdated calls = %d, want 1", len(updates))
	}
	if updates[0]["cloud189_session_key"] != "SK-2" || updates[0]["access_token"] != "AT-1" {
		t.Fatalf("session update = %v", updates[0])
	}
	sess, err := p.(*Provider).ExportCloud189Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sess.SessionKey != "SK-2" {
		t.Fatalf("in-memory session key = %q, want SK-2", sess.SessionKey)
	}
}

// The envelope probe plus a dead refresh token: New must fail
// with ErrSessionExpired (so the mount loader marks the mount
// auth_expired with a re-scan entry), not a generic error — and
// the dead refresh token must be reported cleared, exactly once.
func TestSessionInvalidEnvelopeDeadRefreshToken(t *testing.T) {
	mock := newMock189(t)
	mock.userInfoFirstInvalid = true
	mock.userInfoFirstInvalidBody = invalidSessionEnvelope
	mock.refreshMode = "fake-fail"
	srv := httptest.NewServer(mock)
	defer srv.Close()
	var updates []storage.SessionUpdate
	cfg := mock.testConfig(t, srv, map[string]string{
		"cloud189_session_key":    "SK-1",
		"cloud189_session_secret": "SS-1-0123456789abcdef",
		"cloud189_device_id":      "DEV-9",
		"cloud189_user_finger":    "1234567890",
	})
	cfg.Token = "AT-DEAD"
	cfg.Extra["refresh_token"] = "RT-DEAD"
	cfg.OnSessionUpdated = func(u storage.SessionUpdate) { updates = append(updates, u) }
	_, err := New(cfg)
	if err == nil {
		t.Fatal("dead refresh token behind an InvalidSessionKey probe must fail New")
	}
	if !errors.Is(err, storage.ErrSessionExpired) {
		t.Fatalf("err = %v, want ErrSessionExpired", err)
	}
	if len(updates) != 1 || updates[0]["refresh_token"] != "" {
		t.Fatalf("must report refresh_token clear once, got %v", updates)
	}
	mock.mu.Lock()
	calls, sessions, refreshes := mock.userInfoCalls, mock.sessionCalls, mock.refreshCalls
	mock.mu.Unlock()
	if calls != 1 {
		t.Fatalf("getUserInfo calls = %d, want 1 (no replay after a dead refresh)", calls)
	}
	if sessions != 1 {
		t.Fatalf("refreshSession calls = %d, want 1", sessions)
	}
	if refreshes != 1 {
		t.Fatalf("refreshToken.do calls = %d, want 1", refreshes)
	}
}

// getSessionForPC itself answers InvalidSessionKey for the stale
// access token: RefreshSession must escalate to the token chain
// (like UserInvalidOpenToken), not return a generic error.
func TestRefreshSessionInvalidBodyFallsToTokenChain(t *testing.T) {
	mock := newMock189(t)
	mock.refreshMode = "invalid-session"
	srv := httptest.NewServer(mock)
	defer srv.Close()
	client := NewLoginClient(mock.testConfig(t, srv, nil))
	sess, err := client.RefreshSession(context.Background(), Session{AccessToken: "AT-1", RefreshToken: "RT-OLD"})
	if err != nil {
		t.Fatalf("RefreshSession: %v", err)
	}
	if sess.AccessToken != "AT-2" || sess.RefreshToken != "RT-2" ||
		sess.SessionKey != "SK-2" || sess.SessionSecret != "SS-2-0123456789abcdef" {
		t.Fatalf("refreshed session = %+v", sess)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.refreshCalls != 1 {
		t.Fatalf("refreshToken.do calls = %d, want 1", mock.refreshCalls)
	}
}
func TestNewDeadRefreshToken(t *testing.T) {
	mock := newMock189(t)
	mock.refreshMode = "fake-fail"
	srv := httptest.NewServer(mock)
	defer srv.Close()
	var updates []storage.SessionUpdate
	cfg := mock.testConfig(t, srv, nil)
	cfg.Extra["refresh_token"] = "RT-DEAD"
	cfg.OnSessionUpdated = func(u storage.SessionUpdate) { updates = append(updates, u) }
	_, err := New(cfg)
	if err == nil {
		t.Fatal("dead refresh token must fail New")
	}
	if !errors.Is(err, storage.ErrSessionExpired) {
		t.Fatalf("err = %v, want ErrSessionExpired", err)
	}
	if len(updates) != 1 || updates[0]["refresh_token"] != "" {
		t.Fatalf("must report refresh_token clear, got %v", updates)
	}
}

// TestNewNoSession: New with no session at all fails with a login prompt, not a
// network-shaped error.
func TestNewNoSession(t *testing.T) {
	mock := newMock189(t)
	srv := httptest.NewServer(mock)
	defer srv.Close()
	_, err := New(mock.testConfig(t, srv, nil))
	if err == nil || !strings.Contains(err.Error(), "登录") {
		t.Fatalf("err = %v, want a login prompt", err)
	}
}
