// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// redact_test.go — persisted error text is redacted at the
// cache layer (2026-12-18 residual close-out): continuous
// watchstate, fp domain LastError, sync run / run item /
// run detail errors, plus the same-shaped feed-state,
// staging and transfer errors. Functional tokens stored
// beside them (watch cursor, feed cursor, domain token)
// must survive untouched — they are how the next round
// resumes, not diagnostics.

const secretDeltaURL = "https://graph.microsoft.com/v1.0/me/drive/root/delta?token=SECRETDELTA123&$top=100"

func assertRedacted(t *testing.T, what, got string) {
	t.Helper()
	if strings.Contains(got, "SECRETDELTA123") || strings.Contains(got, "SECRETBEARER456") {
		t.Errorf("%s leaked a secret: %q", what, got)
	}
	if !strings.Contains(got, "***") {
		t.Errorf("%s = %q, want a *** mask", what, got)
	}
}

func TestPersistedErrorTextRedacted(t *testing.T) {
	db := openTestDB(t)
	errText := "Get \"" + secretDeltaURL + "\": 401 Authorization: Bearer SECRETBEARER456"

	// Continuous watchstate: error redacted, cursor kept.
	if err := db.SaveSyncWatchState(&SyncWatchState{
		JobID: "job-1", SrcMount: "m1", Cursor: secretDeltaURL,
		Pending: 2, LastError: errText,
	}); err != nil {
		t.Fatal(err)
	}
	ws, ok, err := db.GetSyncWatchState("job-1")
	if err != nil || !ok {
		t.Fatalf("GetSyncWatchState: ok=%v err=%v", ok, err)
	}
	assertRedacted(t, "watchstate LastError", ws.LastError)
	if ws.Cursor != secretDeltaURL {
		t.Errorf("watchstate cursor = %q, want functional cursor untouched", ws.Cursor)
	}
	if ws.Pending != 2 {
		t.Errorf("watchstate pending = %d, want 2", ws.Pending)
	}

	// FP domain: LastError redacted, loopback token kept.
	if err := db.UpsertFPDomain(&FPDomain{
		DomainID: "dom-1", MountID: "m1", DisplayName: "工作",
		State: "error", Token: "domaintoken", LastError: errText,
	}); err != nil {
		t.Fatal(err)
	}
	dom, err := db.FPDomainByMount("m1")
	if err != nil || dom == nil {
		t.Fatalf("FPDomainByMount: %+v %v", dom, err)
	}
	assertRedacted(t, "fp domain LastError", dom.LastError)
	if dom.Token != "domaintoken" || dom.State != "error" {
		t.Errorf("fp domain = %+v, want token/state untouched", dom)
	}

	// Sync run + items + detail.
	now := time.Now().UTC().Truncate(time.Second)
	run := &domain.Run{ID: "run-1", JobID: "job-1", Status: domain.RunFailed,
		StartedAt: now, Error: errText}
	if err := db.SaveRun(run); err != nil {
		t.Fatal(err)
	}
	if run.Error != errText {
		t.Errorf("SaveRun mutated caller run.Error: %q", run.Error)
	}
	if err := db.SaveRunItems("run-1", []domain.RunItem{
		{RunID: "run-1", Path: "a.txt", Action: domain.ActionUpload, Error: errText},
		{RunID: "run-1", Path: "b.txt", Action: domain.ActionUpload},
	}); err != nil {
		t.Fatal(err)
	}
	gotRun, found, err := db.GetRun("run-1")
	if err != nil || !found {
		t.Fatalf("GetRun: found=%v err=%v", found, err)
	}
	assertRedacted(t, "run Error", gotRun.Error)
	items, err := db.ListRunItems("run-1")
	if err != nil || len(items) != 2 {
		t.Fatalf("ListRunItems: %v %+v", err, items)
	}
	assertRedacted(t, "run item Error", items[0].Error)
	if items[1].Error != "" {
		t.Errorf("clean item error = %q, want empty", items[1].Error)
	}
	detail := `{"lastError":"` + errText + `","log":["sync a.txt ok"],"failed":1}`
	if err := db.SaveRunDetail("run-1", "job-1", detail); err != nil {
		t.Fatal(err)
	}
	gotDetail, found, err := db.GetRunDetail("run-1")
	if err != nil || !found {
		t.Fatalf("GetRunDetail: found=%v err=%v", found, err)
	}
	assertRedacted(t, "run detail", gotDetail)
	if !strings.Contains(gotDetail, "sync a.txt ok") {
		t.Errorf("run detail lost its ordinary log line: %q", gotDetail)
	}

	// Feed state (already redacted at the changefeed call
	// site; the cache layer must not depend on that).
	if err := db.SetFeedState("m1", secretDeltaURL, errText); err != nil {
		t.Fatal(err)
	}
	if cur, err := db.FeedCursor("m1"); err != nil || cur != secretDeltaURL {
		t.Errorf("feed cursor = %q err=%v, want functional cursor untouched", cur, err)
	}
	var feedErr string
	if err := db.SQL.QueryRow(
		`SELECT last_err FROM change_feed_state WHERE mount_id = 'm1'`).Scan(&feedErr); err != nil {
		t.Fatal(err)
	}
	assertRedacted(t, "feed last_err", feedErr)

	// FP staging error message (insert + update).
	st := &FPStagingTask{TaskID: "st-1", DomainID: "dom-1", ItemID: "i1",
		Direction: "download", State: "failed", ErrorCode: "io", ErrorMessage: errText}
	if err := db.InsertFPStagingTask(st); err != nil {
		t.Fatal(err)
	}
	gotSt, err := db.FPStagingTaskByID("st-1")
	if err != nil || gotSt == nil {
		t.Fatalf("FPStagingTaskByID: %+v %v", gotSt, err)
	}
	assertRedacted(t, "staging ErrorMessage", gotSt.ErrorMessage)
	st.ErrorMessage = "retry: " + errText
	if err := db.UpdateFPStagingTask(st); err != nil {
		t.Fatal(err)
	}
	gotSt, _ = db.FPStagingTaskByID("st-1")
	assertRedacted(t, "staging ErrorMessage after update", gotSt.ErrorMessage)

	// Transfer error.
	tr := &domain.Transfer{ID: "tr-1", Kind: domain.TransferCopy,
		SrcMount: "m1", DstMount: "m2", Status: domain.TransferFailed,
		Error: errText, CreatedAt: now, UpdatedAt: now}
	if err := db.SaveTransfer(tr); err != nil {
		t.Fatal(err)
	}
	if tr.Error != errText {
		t.Errorf("SaveTransfer mutated caller Error: %q", tr.Error)
	}
	loaded, err := db.LoadTransfers(domain.TransferFailed)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("LoadTransfers: %v %+v", err, loaded)
	}
	assertRedacted(t, "transfer Error", loaded[0].Error)
}

// Ordinary error text (no credential shapes) must round-trip
// byte-identical — redaction is not a diagnostics tax.
func TestPersistedOrdinaryErrorUnchanged(t *testing.T) {
	db := openTestDB(t)
	plain := "sync: 目标盘空间不足（剩余 12MB），已暂停"
	if err := db.SaveSyncWatchState(&SyncWatchState{
		JobID: "job-9", SrcMount: "m1", LastError: plain,
	}); err != nil {
		t.Fatal(err)
	}
	ws, ok, _ := db.GetSyncWatchState("job-9")
	if !ok || ws.LastError != plain {
		t.Errorf("watchstate LastError = %q, want unchanged %q", ws.LastError, plain)
	}
}
