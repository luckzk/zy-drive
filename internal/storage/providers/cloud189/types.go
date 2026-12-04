// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"encoding/xml"
	"fmt"
	"sort"
	"strings"
)

// RespErr is the 189 error envelope — and there are four of them
// (plan §2.5): res_code (int or string) + res_message, code +
// message/msg, errorCode + errorMsg, and error. XML shows up on
// the old commit endpoint, so the same struct carries xml tags.
// HasError follows the observed rule: a numeric/string res_code
// other than 0/empty is an error; otherwise code != "" and !=
// "SUCCESS", a non-empty errorCode, or a non-empty error field.
type RespErr struct {
	ResCode    any    `json:"res_code"`
	ResMessage string `json:"res_message"`

	Error_ string `json:"error"`

	XMLName xml.Name `xml:"error"`
	Code    string   `json:"code" xml:"code"`
	Message string   `json:"message" xml:"message"`
	Msg     string   `json:"msg"`

	ErrorCode string `json:"errorCode"`
	ErrorMsg  string `json:"errorMsg"`
}

// HasError reports whether the envelope carries an error.
func (e *RespErr) HasError() bool {
	switch v := e.ResCode.(type) {
	case int, int64, int32:
		return v != 0
	case float64:
		return v != 0
	case string:
		return v != "" && v != "0"
	}
	return (e.Code != "" && e.Code != "SUCCESS") || e.ErrorCode != "" || e.Error_ != ""
}

// Error renders the envelope as one line (no secrets in it: the
// fields are server error codes and messages only).
func (e *RespErr) Error() string {
	switch v := e.ResCode.(type) {
	case int, int64, int32:
		if v != 0 {
			return fmt.Sprintf("res_code: %d, res_msg: %s", v, e.ResMessage)
		}
	case float64:
		if v != 0 {
			return fmt.Sprintf("res_code: %v, res_msg: %s", v, e.ResMessage)
		}
	case string:
		if v != "" && v != "0" {
			return fmt.Sprintf("res_code: %s, res_msg: %s", v, e.ResMessage)
		}
	}
	if e.Code != "" && e.Code != "SUCCESS" {
		if e.Msg != "" {
			return fmt.Sprintf("code: %s, msg: %s", e.Code, e.Msg)
		}
		if e.Message != "" {
			return fmt.Sprintf("code: %s, msg: %s", e.Code, e.Message)
		}
		return "code: " + e.Code
	}
	if e.ErrorCode != "" {
		return fmt.Sprintf("err_code: %s, err_msg: %s", e.ErrorCode, e.ErrorMsg)
	}
	if e.Error_ != "" {
		return fmt.Sprintf("error: %s, message: %s", e.Error_, e.Message)
	}
	return ""
}

// BaseLoginParam is the per-login-attempt state from
// unifyLoginForPC.action: lt/reqId identify the login page,
// Referer is the page address (missing it marks the device
// unknown), ParamId comes from appConf.do, CaptchaToken only on
// the old page form.
type BaseLoginParam struct {
	Lt      string
	ReqId   string
	Referer string

	ParamId string

	CaptchaToken string
}

// QRLoginParam is the getUUID.do answer plus the base params the
// poll needs.
type QRLoginParam struct {
	BaseLoginParam

	UUID       string `json:"uuid"`
	EncodeUUID string `json:"encodeuuid"`
	EncryUUID  string `json:"encryuuid"`
}

// LoginParam is the password-login attempt state: the RSA-encrypted
// username/password, the RSA key + pre prefix from encryptConf.do,
// and the second-device mobile the server returns on -133.
type LoginParam struct {
	RsaUsername string
	RsaPassword string

	rsaKey    string // PEM-wrapped public key
	rsaPrefix string // "pre" from encryptConf.do, e.g. {NRP}

	SecondAuthMobile string

	BaseLoginParam
}

// encryptSecret encrypts a sensitive value the way userName/epd
// are encrypted: pre prefix + RSA PKCS#1 v1.5, uppercase hex.
func (p *LoginParam) encryptSecret(value string) (string, error) {
	enc, err := RsaEncrypt(p.rsaKey, value)
	if err != nil {
		return "", err
	}
	return p.rsaPrefix + enc, nil
}

// EncryptConfResp is encryptConf.do: the RSA public key (bare
// base64, PEM-wrapped by the caller) and the pre prefix.
type EncryptConfResp struct {
	Result int `json:"result"`
	Data   struct {
		UpSmsOn   string `json:"upSmsOn"`
		Pre       string `json:"pre"`
		PreDomain string `json:"preDomain"`
		PubKey    string `json:"pubKey"`
	} `json:"data"`
}

// LoginResp is loginSubmit.do / sendSmsCodeForSecondAuth.do /
// submitForSecondAuth.do: result 0 = OK, -133 = device second
// verification, anything else = failure with msg. ToUrl is the
// redirect to exchange for a session; Mobile is the encrypted
// mobile for the second-device SMS.
type LoginResp struct {
	Msg    string `json:"msg"`
	Result int    `json:"result"`
	ToUrl  string `json:"toUrl"`
	Mobile string `json:"mobile"`
}

// AppConfResp is appConf.do (new login page): paramId lives here.
// Result may be a number or a string, so it is any.
type AppConfResp struct {
	Result any    `json:"result"`
	Msg    string `json:"msg"`
	Data   struct {
		ParamId     string `json:"paramId"`
		AccountType string `json:"accountType"`
		ReturnUrl   string `json:"returnUrl"`
		MailSuffix  string `json:"mailSuffix"`
	} `json:"data"`
}

// Succeeded reports whether appConf.do succeeded (result 0, "0",
// "" or absent).
func (r *AppConfResp) Succeeded() bool {
	switch v := r.Result.(type) {
	case nil:
		return true
	case string:
		return v == "0" || v == ""
	case float64:
		return v == 0
	case int:
		return v == 0
	}
	return false
}

// UserSessionResp is getSessionForPC.action: the signing keys for
// the personal cloud (and the family cloud, v1 unused) plus the
// login name and the keep-alive spans.
type UserSessionResp struct {
	ResCode    int    `json:"res_code"`
	ResMessage string `json:"res_message"`

	LoginName string `json:"loginName"`

	KeepAlive       int `json:"keepAlive"`
	GetFileDiffSpan int `json:"getFileDiffSpan"`
	GetUserInfoSpan int `json:"getUserInfoSpan"`

	SessionKey    string `json:"sessionKey"`
	SessionSecret string `json:"sessionSecret"`

	FamilySessionKey    string `json:"familySessionKey"`
	FamilySessionSecret string `json:"familySessionSecret"`
}

// AppSessionResp is getSessionForPC.action after a login redirect:
// the user session plus the tokens.
type AppSessionResp struct {
	UserSessionResp

	IsSaveName string `json:"isSaveName"`

	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
}

// RefreshTokenResp is refreshToken.do. The trap: a failed refresh
// still answers HTTP 200 with result != 0 / msg — the body must
// be checked, never the status (plan §2.3, OpenList lesson).
type RefreshTokenResp struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    int    `json:"expiresIn"`

	Result int    `json:"result"`
	Msg    string `json:"msg"`
}

// HasError reports a failed refresh: non-zero result, or a
// success-shaped body with no access token.
func (r *RefreshTokenResp) HasError() bool {
	return r.Result != 0 || r.AccessToken == ""
}

// Error renders the refresh failure.
func (r *RefreshTokenResp) Error() string {
	if r.Msg != "" {
		return fmt.Sprintf("refresh token failed, result: %d, msg: %s", r.Result, r.Msg)
	}
	return fmt.Sprintf("refresh token failed, result: %d", r.Result)
}

// QRCodeState is one qrcodeLoginState.do answer.
type QRCodeState struct {
	Status      int    `json:"status"`
	RedirectURL string `json:"redirectUrl"`
	Msg         string `json:"msg"`
}

// QR poll statuses (plan §2.2.2).
const (
	qrStatusSuccess    = 0
	qrStatusWaiting    = -106
	qrStatusScanned    = -11002
	qrStatusExpired    = -11001
	qrSecondDeviceAuth = -133
)

// Cloud189File is one file in listFiles.action.
type Cloud189File struct {
	ID         Str    `json:"id"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	Md5        string `json:"md5"`
	ParentID   string `json:"-"`
	LastOpTime Time   `json:"lastOpTime"`
	CreateDate Time   `json:"createDate"`
	Icon       struct {
		SmallURL  string `json:"smallUrl"`
		LargeURL  string `json:"largeUrl"`
		Max600    string `json:"max600"`
		MediumURL string `json:"mediumUrl"`
	} `json:"icon"`
}

// Cloud189Folder is one folder in listFiles.action.
type Cloud189Folder struct {
	ID         Str    `json:"id"`
	ParentID   int64  `json:"parentId"`
	Name       string `json:"name"`
	LastOpTime Time   `json:"lastOpTime"`
	CreateDate Time   `json:"createDate"`
}

// Cloud189FilesResp is listFiles.action.
type Cloud189FilesResp struct {
	FileListAO struct {
		Count      int              `json:"count"`
		FileList   []Cloud189File   `json:"fileList"`
		FolderList []Cloud189Folder `json:"folderList"`
	} `json:"fileListAO"`
}

// BatchTaskInfo is one entry of a batch task (rename/move/copy/
// delete): DealWay 1 = skip, 2 = keep, 3 = overwrite on conflict.
type BatchTaskInfo struct {
	FileID      string `json:"fileId"`
	FileName    string `json:"fileName"`
	IsFolder    int    `json:"isFolder"`
	SrcParentID string `json:"srcParentId,omitempty"`

	DealWay    int `json:"dealWay,omitempty"`
	IsConflict int `json:"isConflict,omitempty"`
}

// CreateBatchTaskResp is createBatchTask.action.
type CreateBatchTaskResp struct {
	TaskID string `json:"taskId"`
}

// BatchTaskStateResp is checkBatchTask.action. TaskStatus: 1 init,
// 2 conflict, 3 running, 4 done.
type BatchTaskStateResp struct {
	FailedCount         int     `json:"failedCount"`
	Process             int     `json:"process"`
	SkipCount           int     `json:"skipCount"`
	SubTaskCount        int     `json:"subTaskCount"`
	SuccessedCount      int     `json:"successedCount"`
	SuccessedFileIDList []int64 `json:"successedFileIdList"`
	TaskID              string  `json:"taskId"`
	TaskStatus          int     `json:"taskStatus"`
}

// BatchTaskConflictTaskInfoResp is manageBatchTask.action's
// conflict report (Phase 3).
type BatchTaskConflictTaskInfoResp struct {
	SessionKey     string `json:"sessionKey"`
	TargetFolderID int    `json:"targetFolderId"`
	TaskID         string `json:"taskId"`
	TaskInfos      []BatchTaskInfo
	TaskType       int `json:"taskType"`
}

// InitMultiUploadResp is initMultiUpload (Phase 3/4).
type InitMultiUploadResp struct {
	Data struct {
		UploadType     int    `json:"uploadType"`
		UploadHost     string `json:"uploadHost"`
		UploadFileID   string `json:"uploadFileId"`
		FileDataExists int    `json:"fileDataExists"`
	} `json:"data"`
}

// CheckTransSecondResp is checkTransSecond (Phase 4 CAS rapid
// upload): fileDataExists==1 means the bytes are already on the
// server and the upload can commit without sending any part.
type CheckTransSecondResp struct {
	Data struct {
		FileDataExists int `json:"fileDataExists"`
	} `json:"data"`
}

// UploadUrlsResp is getUploadUrls (Phase 3).
type UploadUrlsResp struct {
	Code string                    `json:"code"`
	Data map[string]UploadUrlsData `json:"uploadUrls"`
}

// UploadUrlsData is one part's presigned PUT URL + headers.
type UploadUrlsData struct {
	RequestURL    string `json:"requestURL"`
	RequestHeader string `json:"requestHeader"`
}

// CreateUploadFileResp is createUploadFile (old upload path,
// Phase 3).
type CreateUploadFileResp struct {
	UploadFileID   int64  `json:"uploadFileId"`
	FileUploadURL  string `json:"fileUploadUrl"`
	FileCommitURL  string `json:"fileCommitUrl"`
	FileDataExists int    `json:"fileDataExists"`
}

// GetUploadFileStatusResp is getUploadFileStatus (Phase 4 resume:
// DataSize is the bytes already on the server). It does NOT
// embed CreateUploadFileResp: that struct's UploadFileID is an
// int64 (the old createUploadFile flow mints numeric ids), but
// the multipart initMultiUpload mints a STRING uploadFileId —
// decoding a multipart status answer into the int64 field fails
// ("cannot unmarshal string ... of type int64", caught by the
// Phase 4 mock). The id is a Str here so both forms decode; the
// driver only reads DataSize + Size.
type GetUploadFileStatusResp struct {
	UploadFileID   Str    `json:"uploadFileId"`
	FileUploadURL  string `json:"fileUploadUrl"`
	FileCommitURL  string `json:"fileCommitUrl"`
	FileDataExists int    `json:"fileDataExists"`

	DataSize int64 `json:"dataSize"`
	Size     int64 `json:"size"`
}

// CommitMultiUploadFileResp is commitMultiUploadFile (Phase 3).
type CommitMultiUploadFileResp struct {
	File struct {
		UserFileID Str    `json:"userFileId"`
		FileName   string `json:"fileName"`
		FileSize   int64  `json:"fileSize"`
		FileMd5    string `json:"fileMd5"`
		CreateDate Time   `json:"createDate"`
	} `json:"file"`
}

// FamilyInfoResp is one family in getFamilyList.action
// (plan §2.9): the family id + the display name. FamilyID is
// numeric on the wire (int64); the driver renders it as a
// decimal string, the same shape listFiles uses for folder ids.
type FamilyInfoResp struct {
	Count      int    `json:"count"`
	CreateTime string `json:"createTime"`
	FamilyID   int64  `json:"familyId"`
	RemarkName string `json:"remarkName"`
	Type       int    `json:"type"`
	UseFlag    int    `json:"useFlag"`
	UserRole   int    `json:"userRole"`
}

// FamilyInfoListResp is getFamilyList.action.
type FamilyInfoListResp struct {
	FamilyInfoResp []FamilyInfoResp `json:"familyInfoResp"`
}

// CapacityResp is getUserSizeInfo.action (Phase 2 quota).
type CapacityResp struct {
	ResCode           int    `json:"res_code"`
	ResMessage        string `json:"res_message"`
	Account           string `json:"account"`
	CloudCapacityInfo struct {
		FreeSize     int64 `json:"freeSize"`
		MailUsedSize int64 `json:"mail189UsedSize"`
		TotalSize    int64 `json:"totalSize"`
		UsedSize     int64 `json:"usedSize"`
	} `json:"cloudCapacityInfo"`
	FamilyCapacityInfo struct {
		FreeSize  int64 `json:"freeSize"`
		TotalSize int64 `json:"totalSize"`
		UsedSize  int64 `json:"usedSize"`
	} `json:"familyCapacityInfo"`
	TotalSize uint64 `json:"totalSize"`
}

// RenameResp is the rename/move answer (Phase 3).
type RenameResp struct {
	ResMsg     string `json:"res_message"`
	CreateDate Time   `json:"createDate"`
	FileCata   int    `json:"fileCata"`
	ID         Str    `json:"id"`
	LastOpTime Time   `json:"lastOpTime"`
	MD5        string `json:"md5"`
	MediaType  int    `json:"mediaType"`
	Name       string `json:"name"`
	ParentID   int64  `json:"parentId"`
	Rev        string `json:"rev"`
	Size       int64  `json:"size"`
	ResCode    any    `json:"res_code"`
}

// Params is the business-parameter map for signed calls: sorted
// k=v joined by &, AES-ECB encrypted, sent as the `params`
// query value (plan §2.4).
type Params map[string]string

// Encode renders the sorted k=v form (no URL escaping: the
// encrypted blob is hex, and the signature is computed over this
// exact string).
func (p Params) Encode() string {
	if p == nil {
		return ""
	}
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(p[k])
	}
	return b.String()
}
