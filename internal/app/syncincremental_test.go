// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestIncrementalSync (v0.72.51): completing a round promotes
// its snapshot to the incremental baseline; 增量同步 then plans
// only source changes since that round (new / modified /
// vanished), and a target file changed since the baseline is
// not deleted. No baseline → human-word error.
func TestIncrementalSync(t *testing.T) {
	a := newTestApp(t)
	srcDir, dstDir := t.TempDir(), t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	deleteOn := true
	job := &domain.SyncJob{
		DeleteEnabled: &deleteOn,
		ID:            "j-inc", Name: "inc mirror",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal, Enabled: true,
	}
	if _, err := a.SaveSyncJob(job); err != nil {
		t.Fatal(err)
	}
	// No baseline yet: incremental refuses in human words.
	if _, err := a.PlanForRunMode(context.Background(), job, nil, nil, true); err == nil ||
		!strings.Contains(err.Error(), "先完整同步一次") {
		t.Fatalf("incremental without baseline err = %v", err)
	}
	// Full round completes → baseline promoted.
	if err := a.StartSyncJobAsync(job, nil, false); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, a, job.ID, "done")
	if !a.HasIncrementalBaseline(job) {
		t.Fatal("no baseline after completed round")
	}
	// Source changes during/after the round: a modified,
	// b vanished, c new.
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("a.txt-longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(srcDir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "c.txt"), []byte("c"), 0o644); err != nil {
		t.Fatal(err)
	}
	var logs []string
	plan, err := a.PlanForRunMode(context.Background(), job, nil,
		func(s string) { logs = append(logs, s) }, true)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Incremental || plan.IncrementalNote == "" {
		t.Fatalf("plan not marked incremental: %+v", plan)
	}
	got := map[string]domain.RunItemAction{}
	for _, it := range plan.Items {
		got[it.Path] = it.Action
	}
	want := map[string]domain.RunItemAction{
		"/a.txt": domain.ActionUpdate,
		"/b.txt": domain.ActionDelete,
		"/c.txt": domain.ActionUpload,
	}
	if len(got) != len(want) {
		t.Fatalf("incremental items = %v, want %v", got, want)
	}
	for p, act := range want {
		if got[p] != act {
			t.Fatalf("incremental item %s = %s, want %s (all: %v)", p, got[p], act, got)
		}
	}
	if !strings.Contains(strings.Join(logs, "\n"), "增量同步") {
		t.Fatalf("incremental not logged: %v", logs)
	}
	// Target-side edit since the baseline protects b.txt from
	// the incremental delete (plan-time recheck).
	if err := a.DB.DeleteSyncSnapshot(job.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "b.txt"), []byte("b-edited-on-target"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan2, err := a.PlanForRunMode(context.Background(), job, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range plan2.Items {
		if it.Action == domain.ActionDelete {
			t.Fatalf("delete planned for target-edited file: %+v", plan2.Items)
		}
	}
}
