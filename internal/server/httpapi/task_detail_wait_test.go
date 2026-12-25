package httpapi

import (
	"slices"
	"testing"
	"time"

	"ldp/internal/server/store"
)

func Test详情等待原因按策略边界合并(t *testing.T) {
	now := time.Now().UTC()
	srv := &Server{heartbeatTTL: 2 * time.Minute}
	summary := store.TaskSummary{State: "WAITING_SCHEDULE", WaitingReasonCodes: []string{"CREDENTIAL_ROTATED", "WRITE_CONFLICT"}, WaitingLastHeartbeat: now.Add(-2 * time.Minute), WaitingProofUntil: now.Add(time.Nanosecond)}
	if reasons := srv.taskDetailWaitReasons(t.Context(), summary, now); !slices.Equal(reasons, summary.WaitingReasonCodes) {
		t.Fatal("提前判为离线或过期", reasons)
	}
	now = now.Add(time.Nanosecond)
	if reasons := srv.taskDetailWaitReasons(t.Context(), summary, now); !slices.Equal(reasons, []string{"CREDENTIAL_ROTATED", "WRITE_CONFLICT", "NODE_OFFLINE", "PRECHECK_EXPIRED"}) {
		t.Fatal("遗漏并存原因", reasons)
	}
	summary.State = "RUNNING"
	if reasons := srv.taskDetailWaitReasons(t.Context(), summary, now); len(reasons) != 0 {
		t.Fatal("执行中仍展示旧等待原因")
	}
}
