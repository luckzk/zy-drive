// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// family.go — the family cloud (Phase 7, plan §2.9).
//
// A family mount is a SECOND mount of the same 189 account, not
// a mode switch inside the personal mount: mounts are the unit
// of browse state, quota polling, sync tasks and Agent bundles,
// and one Provider holds one session, one idMap and one quota.
// The family instance shares the account's tokens with the
// personal instance (one login mints both signing pairs) and
// only swaps the signing keys + the endpoint prefix
// (/family/file/ instead of /) + the family id.
//
// Free feature (user decision 2026-12-04): the family mount is
// NOT behind any Pro gate — same as the personal mount, it is
// available to every user. The capability matrix says so.
//
// The three family roads:
//  1. session — the family signing pair arrives in the same
//     getSessionForPC response as the personal pair (auth.go)
//     and is refreshed by the same chain; signingKeys() picks
//     the pair by cloud.
//  2. capacity — Quota() reads familyCapacityInfo on a family
//     mount (quota.go).
//  3. transfer — TransferToPersonal() is the server-side
//     family→personal copy (COPY batch task, copyType 2, plan
//     §2.8). The reverse direction (personal→family) has no
//     server-side endpoint in the frozen reference, so it goes
//     through the sync engine (download from the personal mount,
//     upload to the family mount) or a direct upload to the
//     family mount — see docs/189-family-cloud.md.
//
// Family id: getFamilyList.action lists the account's families;
// the pick rule is the reference's — the family whose
// remarkName is contained in the loginName, else the first one.
// No families at all means the account has no family space:
// New fails with a plain-language error (the mount is never
// created), and the UI tells the user to check the 189 app.

// familyOrderBy maps the personal list sort keys to the family
// ones (plan §2.6): filename→1, filesize→2, lastOpTime→3.
// Unknown keys fall back to 1 (filename), the reference's
// default.
func familyOrderBy(by string) string {
	switch by {
	case OrderByName:
		return "1"
	case OrderBySize:
		return "2"
	case OrderByModTime:
		return "3"
	default:
		return "1"
	}
}

// GetFamilyList lists the account's families: GET
// {API}/family/manage/getFamilyList.action → FamilyInfoListResp.
// The call is signed with the family keys (the reference passes
// isFamily=true for it), which is why it only works once the
// session holds a family pair — an account with no family space
// fails earlier, in signingKeys, with the plain-language error.
func (p *Provider) GetFamilyList(ctx context.Context) ([]FamilyInfoResp, error) {
	var resp FamilyInfoListResp
	if _, err := p.api.get(ctx, "/family/manage/getFamilyList.action", nil, &resp); err != nil {
		return nil, p.wrap("FamilyList", err)
	}
	return resp.FamilyInfoResp, nil
}

// ensureFamilyID resolves p.familyID when the mount was created
// without one (the app persists the resolved id into the mount's
// non-secret config, so later loads skip this call). The pick
// rule is the reference's: the family whose remarkName is
// contained in the login name, else the first family in the
// list. An empty list means the account has no family space.
func (p *Provider) ensureFamilyID(ctx context.Context) error {
	if p.familyID != "" {
		return nil
	}
	infos, err := p.GetFamilyList(ctx)
	if err != nil {
		return err
	}
	if len(infos) == 0 {
		return fmt.Errorf("cloud189: 该账号没有家庭云空间，请先在天翼云盘 App 里确认已开通家庭云")
	}
	loginName := p.currentSession().LoginName
	for _, info := range infos {
		if info.RemarkName != "" && strings.Contains(loginName, info.RemarkName) {
			p.familyID = strconv.FormatInt(info.FamilyID, 10)
			return nil
		}
	}
	p.familyID = strconv.FormatInt(infos[0].FamilyID, 10)
	return nil
}

// transferDealWay is the conflict dealWay for a transfer: 3 =
// overwrite, 2 = keep both (rename). The UI path never
// overwrites (plan §2.8: the driver never overwrites on its
// own); overwrite is only available to a caller that asked for
// it explicitly.
func transferDealWay(overwrite bool) int {
	if overwrite {
		return 3
	}
	return 2
}

// TransferToPersonal copies one file or folder from this family
// mount into a personal-cloud folder, server-side (plan §2.8):
// a COPY batch task with other={groupId:"null", copyType:"2",
// shareId:"null"} and the destination personal folder id as
// targetFolderId. dstPersonalFolderID is a PERSONAL-cloud folder
// id — the caller resolves it on the personal mount (Stat
// returns it as StableID); this provider cannot resolve
// personal paths, its idMap is the family cloud's. On success
// it returns the new personal file id ("" when the server did
// not report one — the caller then re-lists the destination).
// A name conflict is resolved with dealWay, never by failing:
// keep-both (2) by default, overwrite (3) only when the caller
// asked for it. The transfer burns no download bandwidth and no
// local disk — the bytes never leave 189's servers.
func (p *Provider) TransferToPersonal(ctx context.Context, srcRef, dstPersonalFolderID string, overwrite bool) (string, error) {
	if !p.family {
		return "", p.wrap("Transfer", fmt.Errorf("cloud189: 转存只能从家庭云挂载发起"))
	}
	if strings.TrimSpace(dstPersonalFolderID) == "" {
		return "", p.wrap("Transfer", fmt.Errorf("cloud189: 目标文件夹无效"))
	}
	srcID, srcNode, err := p.resolveNode(ctx, "Transfer", srcRef)
	if err != nil {
		return "", p.wrap("Transfer", err)
	}
	if srcNode == nil {
		n, err := p.Stat(ctx, srcRef)
		if err != nil {
			return "", p.wrap("Transfer", err)
		}
		srcNode = &n
	}
	_, srcName := splitParentRef(srcRef)
	taskID, err := p.createBatchTask(ctx, batchTaskCopy, dstPersonalFolderID, []BatchTaskInfo{{
		FileID:   srcID,
		FileName: srcName,
		IsFolder: boolInt(srcNode.IsDir),
	}}, map[string]string{"groupId": "null", "copyType": "2", "shareId": "null"})
	if err != nil {
		return "", err
	}
	st, err := p.waitTransferTask(ctx, taskID, dstPersonalFolderID, BatchTaskInfo{
		FileID:   srcID,
		FileName: srcName,
		IsFolder: boolInt(srcNode.IsDir),
		DealWay:  transferDealWay(overwrite),
	})
	if err != nil {
		return "", err
	}
	if len(st.SuccessedFileIDList) > 0 {
		return strconv.FormatInt(st.SuccessedFileIDList[0], 10), nil
	}
	return "", nil
}

// waitTransferTask polls a transfer COPY task until done. It is
// waitBatchTask with the conflict branch resolved instead of
// reported: on status 2 the task is sent to manageBatchTask
// with the caller's dealWay (keep-both by default), then polling
// continues. The same batchTaskTimeout and ctx cancellation
// apply — a transfer that never finishes is a failure, not a
// hang.
func (p *Provider) waitTransferTask(ctx context.Context, taskID, targetFolderID string, info BatchTaskInfo) (*BatchTaskStateResp, error) {
	interval := batchPollInterval(batchTaskCopy)
	deadline := time.Now().Add(batchTaskTimeout)
	for {
		if err := ctx.Err(); err != nil {
			return nil, p.wrap("cloud189.batch", err)
		}
		if time.Now().After(deadline) {
			return nil, p.wrap("cloud189.batch", fmt.Errorf("cloud189: 批量任务 %s 超时（%s 内未完成）", taskID, batchTaskTimeout))
		}
		st, err := p.checkBatchTask(ctx, batchTaskCopy, taskID)
		if err != nil {
			return nil, err
		}
		switch st.TaskStatus {
		case 4: // done
			if st.FailedCount > 0 {
				return nil, p.wrap("cloud189.batch", fmt.Errorf("cloud189: 批量任务完成，但 %d 项失败", st.FailedCount))
			}
			return st, nil
		case 2: // conflict — resolve with dealWay, keep polling
			if err := p.manageBatchTask(ctx, batchTaskCopy, taskID, targetFolderID, []BatchTaskInfo{info}); err != nil {
				return nil, err
			}
		case 1, 3: // init / running
		default:
			return nil, p.wrap("cloud189.batch", fmt.Errorf("cloud189: 批量任务返回未知状态 %d", st.TaskStatus))
		}
		select {
		case <-ctx.Done():
			return nil, p.wrap("cloud189.batch", ctx.Err())
		case <-time.After(interval):
		}
	}
}
