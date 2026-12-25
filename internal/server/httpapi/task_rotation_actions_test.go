package httpapi

import (
	"slices"
	"testing"

	"ldp/internal/server/store"
)

func Test轮换后的新建与取消按现有操作权限投影(t *testing.T) {
	for _, tc := range []struct {
		kind, version string
		cancel        bool
	}{
		{"OBDUMPER_EXPORT", "v2", true}, {"OBLOADER_NORMAL_IMPORT", "normal-import-v1", true}, {"OBLOADER_DIRECT_LOAD", "direct-load-v1", false},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			item := store.TaskListItem{State: "WAITING_SCHEDULE", WaitingReasonCode: "CREDENTIAL_ROTATED", TaskType: tc.kind, SnapshotVersion: tc.version, Operable: true}
			actions := taskListActions(item, true)
			if !slices.Contains(actions, "REBUILD_FROM_CONFIG") || slices.Contains(actions, "CANCEL") != tc.cancel || slices.Contains(actions, "CHECKPOINT_RESUME") || slices.Contains(actions, "RERUN_FROM_SCRATCH") {
				t.Fatalf("轮换后的操作资格不符: %v", actions)
			}
			item.Operable = false
			if actions := taskListActions(item, true); !slices.Equal(actions, []string{"COPY_COMMAND"}) {
				t.Fatalf("只读任务误授操作权限: %v", actions)
			}
			item.Operable = true
			item.ReconciliationRequired = true
			if actions := taskListActions(item, true); !slices.Equal(actions, []string{"COPY_COMMAND"}) {
				t.Fatalf("执行事实不明仍可操作: %v", actions)
			}
		})
	}
}
