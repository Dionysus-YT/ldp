package agentwire

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func Test事件补传加密隔离与重启顺序(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agent-security")
	s, err := OpenStateStore(root)
	if err != nil {
		t.Fatal(err)
	}
	id := identityState{FormatVersion: identityStateFormatVersion, ServerURL: "http://control.example.test", ProtocolVersion: Version, AgentID: "synthetic-agent", NodeID: "synthetic-node", MachineCredential: bytes.Repeat([]byte{7}, 32)}
	if err := s.saveState(&id); err != nil {
		t.Fatal(err)
	}
	j, err := s.eventJournal()
	if err != nil {
		t.Fatal(err)
	}
	start := ExecutionEvent{ExecutionID: "synthetic-execution", LeaseID: "synthetic-lease", LeaseEpoch: 1, EnvelopeDigest: strings.Repeat("a", 64), BootID: "old-boot", EventID: "synthetic-start", EventType: "PROCESS_STARTED", EventSeq: 3, SentAt: time.Now(), Evidence: map[string]any{"bootId": "old-boot", "pid": 123, "startedAt": time.Now().UTC().Format(time.RFC3339Nano), "executableDigest": strings.Repeat("c", 64)}}
	exit := start
	exit.EventID, exit.EventSeq, exit.EventType, exit.Evidence = "synthetic-exit", 4, "PROCESS_EXITED", map[string]any{"exitCode": 0}
	for _, e := range []ExecutionEvent{exit, start} {
		if err := j.put(e); err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(j.path(e))
		if err != nil || bytes.Contains(content, []byte(e.ExecutionID)) {
			t.Fatal("未加密保存", err)
		}
	}
	s, err = OpenStateStore(root)
	if err != nil {
		t.Fatal(err)
	}
	j, err = s.eventJournal()
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	err = j.replay(t.Context(), "new-boot", func(ctx context.Context, e ExecutionEvent) error {
		calls++
		if e.EventSeq != 3 || e.BootID != "new-boot" || e.Evidence["bootId"] != "old-boot" || e.EventID != start.EventID {
			t.Fatal("重启事件身份或顺序错误")
		}
		return context.DeadlineExceeded
	})
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatal("首条故障后越序补传", err, calls)
	}
	id.AgentID = "other-agent"
	if err := s.saveState(&id); err != nil {
		t.Fatal(err)
	}
	other, err := s.eventJournal()
	if err != nil {
		t.Fatal(err)
	}
	if err := other.replay(t.Context(), "new-boot", func(ctx context.Context, e ExecutionEvent) error { t.Fatal("身份隔离失败"); return nil }); err != nil {
		t.Fatal(err)
	}
	id.AgentID = "synthetic-agent"
	if err := s.saveState(&id); err != nil {
		t.Fatal(err)
	}
	calls = 0
	for range 2 {
		if err := j.replay(t.Context(), "new-boot", func(ctx context.Context, e ExecutionEvent) error {
			if e.EventSeq != int64(3+calls) {
				t.Fatal("补传顺序错误")
			}
			calls++
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatal("已确认事件重复发送", calls)
	}
	if err := j.put(start); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(j.path(start), j.path(exit)); err != nil {
		t.Fatal(err)
	}
	if _, err := j.read(j.path(exit)); !errors.Is(err, ErrProtocolRejected) {
		t.Fatal("未拒绝替换的密文", err)
	}
}
