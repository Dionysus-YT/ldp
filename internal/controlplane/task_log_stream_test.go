package controlplane

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ob-data-orch/internal/buildinfo"
	"ob-data-orch/internal/identity"
	"ob-data-orch/internal/logstream"
	"ob-data-orch/internal/store"
)

const testTaskLogStreamPath = "/api/v1/tasks/task-running/logs/stream"

func Test任务日志流一次追加唤醒两个连接并补齐积压(t *testing.T) {
	index := &reconnectLogBatchIndex{emptyReads: make(chan struct{}, 2)}
	logs, err := logstream.NewPersistentStore(t.TempDir(), index)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logs.Close() })
	server := httptest.NewServer(NewHandlerWithDependencies(buildinfo.Info{Version: "test"}, Dependencies{
		Identity: browserOnlyIdentityProvider{}, Tasks: &logStreamTestTasks{}, PersistentLogs: logs,
	}))
	t.Cleanup(server.Close)
	first, closeFirst := connectTestTaskLogStream(t, server, "")
	second, _ := connectTestTaskLogStream(t, server, "")
	for range 2 {
		select {
		case <-index.emptyReads:
		case <-time.After(5 * time.Second):
			t.Fatal("连接未检查初始持久水位")
		}
	}
	otherUpdates, unsubscribe := logs.SubscribeTask("unrelated-task")
	defer unsubscribe()
	appendTestLogBurst(t, logs)
	select {
	case <-otherUpdates:
		t.Fatal("无关任务被唤醒")
	default:
	}
	firstID := readTestLogEvent(t, first, 1)
	closeFirst()
	for seq := int64(1); seq <= 401; seq++ {
		readTestLogEvent(t, second, seq)
	}
	resumed, _ := connectTestTaskLogStream(t, server, firstID)
	for seq := int64(2); seq <= 401; seq++ {
		readTestLogEvent(t, resumed, seq)
	}
}

func Test任务日志流逐页复验浏览器会话与任务授权(t *testing.T) {
	for _, revoked := range []string{"浏览器会话", "任务授权"} {
		t.Run(revoked, func(t *testing.T) {
			logs, err := logstream.NewPersistentStore(t.TempDir(), &reconnectLogBatchIndex{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = logs.Close() })
			appendTestLogBurst(t, logs)
			handler := NewHandlerWithDependencies(buildinfo.Info{Version: "test"}, Dependencies{
				Identity: &logStreamTestIdentity{revoke: revoked == "浏览器会话"},
				Tasks:    &logStreamTestTasks{revoke: revoked == "任务授权"}, PersistentLogs: logs,
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, testTaskLogStreamPath, nil).WithContext(ctx))
			if count := strings.Count(response.Body.String(), "\nevent: log\n"); response.Code != http.StatusOK || count != 200 || ctx.Err() != nil {
				t.Fatalf("撤销后未立即结束流，状态=%d 事件数=%d 请求错误=%v", response.Code, count, ctx.Err())
			}
		})
	}
}

func appendTestLogBurst(t *testing.T, logs *logstream.PersistentStore) {
	t.Helper()
	messages := make([]string, 401)
	for index := range messages {
		messages[index] = "合成日志突发"
	}
	appendReconnectLogBatch(t, logs, 1, "", messages...)
}

func connectTestTaskLogStream(t *testing.T, server *httptest.Server, after string) (*bufio.Scanner, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+testTaskLogStreamPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Last-Event-ID", after)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	closeStream := func() { cancel(); _ = response.Body.Close() }
	t.Cleanup(closeStream)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("日志流状态=%d", response.StatusCode)
	}
	return bufio.NewScanner(response.Body), closeStream
}

func readTestLogEvent(t *testing.T, scanner *bufio.Scanner, sequence int64) string {
	t.Helper()
	var eventID string
	var event taskLogResponse
	for scanner.Scan() {
		line := scanner.Text()
		if value, ok := strings.CutPrefix(line, "id: "); ok {
			eventID = value
		}
		if value, ok := strings.CutPrefix(line, "data: "); ok {
			if err := json.Unmarshal([]byte(value), &event); err != nil {
				t.Fatal(err)
			}
		}
		if line == "" && eventID != "" {
			cursor, ok := decodeTaskLogCursor(eventID, "synthetic-subject", "task-running")
			if !ok || event.SourceSeq != sequence || cursor.RecordOffset != int(sequence-1) {
				t.Fatalf("期望记录 %d，实际 %d，游标=%#v", sequence, event.SourceSeq, cursor)
			}
			return eventID
		}
	}
	t.Fatalf("未收到记录 %d：%v", sequence, scanner.Err())
	return ""
}

type logStreamTestTasks struct {
	recordingTaskStore
	revoke bool
	reads  atomic.Int32
}

func (s *logStreamTestTasks) GetAuthorizedTaskSummary(_ context.Context, taskID, subjectID string) (store.TaskSummary, error) {
	if taskID != "task-running" || (s.revoke && s.reads.Add(1) > 2) {
		return store.TaskSummary{}, store.ErrDataSourceNotFound
	}
	return store.TaskSummary{TaskID: taskID, CreatorSubjectID: subjectID, State: "RUNNING", SubmittedAt: nodeFixtureTime}, nil
}

type logStreamTestIdentity struct {
	browserOnlyIdentityProvider
	revoke bool
	reads  atomic.Int32
}

func (p *logStreamTestIdentity) AuthenticateBrowser(r *http.Request) (identity.Principal, error) {
	if p.revoke && p.reads.Add(1) > 2 {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	return p.browserOnlyIdentityProvider.AuthenticateBrowser(r)
}
