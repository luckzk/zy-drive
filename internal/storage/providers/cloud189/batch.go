// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// batch.go — the async batch-task API (plan §2.8): MOVE / COPY /
// DELETE / CLEAR_RECYCLE are all one shape — createBatchTask,
// then poll checkBatchTask until taskStatus 4 (done) or 2
// (conflict). The reference's WaitBatchTask loops FOREVER;
// ZyDrive must not: waitBatchTask has a timeout
// (batchTaskTimeout) and honours ctx cancellation.
//
// Conflict policy (plan §2.8): the driver NEVER overwrites on
// its own. A conflicted task (status 2) returns errBatchConflict
// to the caller — the UI decides. ManageBatchTask /
// getConflictTaskInfo exist in the API for a future
// conflict-resolution flow; Phase 3 deliberately does not call
// them (see the plan's Phase 3 deviation list).

// batchTaskType is the `type` form value of a batch task.
type batchTaskType string

const (
	batchTaskMove         batchTaskType = "MOVE"
	batchTaskCopy         batchTaskType = "COPY"
	batchTaskDelete       batchTaskType = "DELETE"
	batchTaskClearRecycle batchTaskType = "CLEAR_RECYCLE"
)

// batchPollInterval is the checkBatchTask poll interval per task
// type (plan §2.8, taken from the reference).
func batchPollInterval(t batchTaskType) time.Duration {
	switch t {
	case batchTaskMove:
		return 400 * time.Millisecond
	case batchTaskCopy:
		return time.Second
	case batchTaskDelete:
		return 200 * time.Millisecond
	default:
		return time.Second
	}
}

// batchTaskTimeout bounds waitBatchTask: a task that never
// finishes is a failure, not a hang. A var (not const) so tests
// can shrink it; 5 minutes covers a large folder delete/copy.
var batchTaskTimeout = 5 * time.Minute

// createBatchTask is POST {API}/batch/createBatchTask.action:
// `type` + `taskInfos` (a JSON array of BatchTaskInfo) + optional
// `targetFolderId` + extra form fields (e.g. targetFileName for
// MOVE/COPY, the destination folder's name — plan §2.8). Returns
// the taskId.
func (p *Provider) createBatchTask(ctx context.Context, taskType batchTaskType, targetFolderID string, infos []BatchTaskInfo, other map[string]string) (string, error) {
	taskInfos, err := json.Marshal(infos)
	if err != nil {
		return "", p.wrap("cloud189.batch", fmt.Errorf("cloud189: 序列化批量任务失败：%w", err))
	}
	form := url.Values{}
	form.Set("type", string(taskType))
	form.Set("taskInfos", string(taskInfos))
	if targetFolderID != "" {
		form.Set("targetFolderId", targetFolderID)
	}
	// A family mount's batch tasks run in the family cloud:
	// the server keys the task off familyId (and the call is
	// signed with the family keys — the reference passes
	// familyID != "" as its isFamily flag for the same reason).
	if p.family {
		form.Set("familyId", p.familyID)
	}
	for k, v := range other {
		form.Set(k, v)
	}
	var resp CreateBatchTaskResp
	if _, err := p.api.postForm(ctx, "/batch/createBatchTask.action", form, &resp); err != nil {
		return "", p.wrap("cloud189.batch", err)
	}
	if strings.TrimSpace(resp.TaskID) == "" {
		return "", p.wrap("cloud189.batch", errors.New("cloud189: 创建批量任务失败（未返回任务 id）"))
	}
	return resp.TaskID, nil
}

// checkBatchTask is POST {API}/batch/checkBatchTask.action:
// `type` + `taskId` → the task state (taskStatus 1 init / 2
// conflict / 3 running / 4 done).
func (p *Provider) checkBatchTask(ctx context.Context, taskType batchTaskType, taskID string) (*BatchTaskStateResp, error) {
	form := url.Values{}
	form.Set("type", string(taskType))
	form.Set("taskId", taskID)
	var resp BatchTaskStateResp
	if _, err := p.api.postForm(ctx, "/batch/checkBatchTask.action", form, &resp); err != nil {
		return nil, p.wrap("cloud189.batch", err)
	}
	return &resp, nil
}

// manageBatchTask is POST {API}/batch/manageBatchTask.action:
// `targetFolderId` + `type` + `taskId` + `taskInfos` (a JSON
// array of BatchTaskInfo, each carrying its dealWay). It is the
// conflict-resolution step of a batch task: dealWay 1 = skip,
// 2 = keep both (rename), 3 = overwrite. Only the family→
// personal transfer uses it (family.go): the v1 conflict policy
// everywhere else is still "report the conflict, never
// auto-resolve" (plan §2.8).
func (p *Provider) manageBatchTask(ctx context.Context, taskType batchTaskType, taskID, targetFolderID string, infos []BatchTaskInfo) error {
	taskInfos, err := json.Marshal(infos)
	if err != nil {
		return p.wrap("cloud189.batch", fmt.Errorf("cloud189: 序列化批量任务失败：%w", err))
	}
	form := url.Values{}
	form.Set("targetFolderId", targetFolderID)
	form.Set("type", string(taskType))
	form.Set("taskId", taskID)
	form.Set("taskInfos", string(taskInfos))
	if _, err := p.api.postForm(ctx, "/batch/manageBatchTask.action", form, nil); err != nil {
		return p.wrap("cloud189.batch", err)
	}
	return nil
}

// waitBatchTask polls checkBatchTask until the task is done
// (status 4), conflicts (status 2 → errBatchConflict), the
// timeout fires, or ctx is cancelled. A done task with failed
// items is an error: every Phase 3 batch task is single-item, so
// failedCount > 0 means the one item failed. On success it
// returns the final state — callers use successedFileIdList to
// learn the id a COPY minted (the listing alone cannot tell the
// copy from the source when both share a name and a folder).
func (p *Provider) waitBatchTask(ctx context.Context, taskType batchTaskType, taskID string) (*BatchTaskStateResp, error) {
	interval := batchPollInterval(taskType)
	deadline := time.Now().Add(batchTaskTimeout)
	for {
		if err := ctx.Err(); err != nil {
			return nil, p.wrap("cloud189.batch", err)
		}
		if time.Now().After(deadline) {
			return nil, p.wrap("cloud189.batch", fmt.Errorf("cloud189: 批量任务 %s 超时（%s 内未完成）", taskID, batchTaskTimeout))
		}
		st, err := p.checkBatchTask(ctx, taskType, taskID)
		if err != nil {
			return nil, err
		}
		switch st.TaskStatus {
		case 4: // done
			if st.FailedCount > 0 {
				return nil, p.wrap("cloud189.batch", fmt.Errorf("cloud189: 批量任务完成，但 %d 项失败", st.FailedCount))
			}
			return st, nil
		case 2: // conflict — never auto-resolve
			return nil, p.wrap("cloud189.batch", errBatchConflict)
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
