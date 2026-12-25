package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"ldp/internal/logstream"
	"ldp/internal/server/identity"
	"ldp/internal/server/store"
)

// taskLogCursor 将页面游标绑定到单一已授权任务和当前主体。
// 它只保存内部批次位置，不能携带文件路径、SQLite 行号、Agent 序号、配置或秘密引用。
type taskLogCursor struct {
	SubjectDigest string `json:"subjectDigest"`
	TaskDigest    string `json:"taskDigest"`
	SnapshotAt    string `json:"snapshotAt"`
	SnapshotBatch string `json:"snapshotBatch"`
	PositionAt    string `json:"positionAt"`
	PositionBatch string `json:"positionBatch"`
	RecordOffset  int    `json:"recordOffset"`
}

// listTaskLogs 从持久日志段读取固定水位页或最后可靠游标之后的增量。
func (s *Server) listTaskLogs(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.tasks == nil || s.logs == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置日志查询依赖", false)
		return
	}
	_, err := s.readTaskSummary(r.Context(), principal, taskID)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务暂时不可用", true, err)
		return
	}
	cursorValue := strings.TrimSpace(r.URL.Query().Get("cursor"))
	afterValue := strings.TrimSpace(r.URL.Query().Get("after"))
	if cursorValue != "" && afterValue != "" {
		writeError(w, http.StatusBadRequest, "CURSOR_INVALID", "日志游标无效", false)
		return
	}
	var records []logstream.Record
	var next, last *logstream.PageCursor
	if afterValue != "" {
		after, ok := decodeTaskLogCursor(afterValue, principal.ID, taskID)
		if !ok {
			writeError(w, http.StatusBadRequest, "CURSOR_INVALID", "日志游标无效", false)
			return
		}
		records, next, last, err = s.logs.ReadSincePage(r.Context(), taskID, after)
	} else {
		var cursor *logstream.PageCursor
		if cursorValue != "" {
			var ok bool
			cursor, ok = decodeTaskLogCursor(cursorValue, principal.ID, taskID)
			if !ok {
				writeError(w, http.StatusBadRequest, "CURSOR_INVALID", "日志游标无效", false)
				return
			}
		}
		records, next, last, err = s.logs.ReadPage(r.Context(), taskID, cursor)
	}
	if errors.Is(err, logstream.ErrRetentionExpired) {
		writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": []any{}, "integrity": "EXPIRED"})
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "LOG_QUERY_UNAVAILABLE", "日志暂时不可读取", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId":          requestID(w),
		"items":              taskLogResponses(records),
		"nextCursor":         optionalTaskLogCursor(next, principal.ID, taskID),
		"lastReliableCursor": optionalTaskLogCursor(last, principal.ID, taskID),
		"integrity":          "PERSISTED_DOUBLE_REDACTED",
	})
}

// streamTaskLogs 为一个已授权且活动中的任务提供持久日志的单向增量传输。
// SSE 事件只在文件 fsync 与 SQLite 批次登记均成功后发送；连接恢复本身不表示 Agent 端没有缺口。
func (s *Server) streamTaskLogs(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.tasks == nil || s.logs == nil {
		writeError(w, http.StatusServiceUnavailable, "LOG_STREAM_UNAVAILABLE", "当前环境尚未配置持久日志流", true)
		return
	}
	summary, ok := s.loadAuthorizedTaskSummary(w, r, principal, taskID)
	if !ok {
		return
	}
	if summary.State != "STARTING" && summary.State != "RUNNING" {
		writeError(w, http.StatusConflict, "LOG_STREAM_INACTIVE", "当前任务没有活动日志流", false)
		return
	}
	afterValue := strings.TrimSpace(r.URL.Query().Get("after"))
	if afterValue == "" {
		afterValue = strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	}
	var after *logstream.PageCursor
	if afterValue != "" {
		var cursorOK bool
		after, cursorOK = decodeTaskLogCursor(afterValue, principal.ID, taskID)
		if !cursorOK {
			writeError(w, http.StatusBadRequest, "CURSOR_INVALID", "日志游标无效", false)
			return
		}
	}
	flusher, flushOK := responseFlusher(w)
	if !flushOK {
		writeError(w, http.StatusServiceUnavailable, "LOG_STREAM_UNAVAILABLE", "当前环境不支持日志流", true)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, "retry: 2000\n\n"); err != nil {
		return
	}
	flusher.Flush()

	updates, unsubscribe := s.logs.SubscribeTask(taskID)
	defer unsubscribe()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	last := after
	for pending := true; ; {
		if pending {
			next, more, err := s.writeTaskLogStreamPage(w, r, flusher, principal, taskID, last)
			if err != nil {
				recordTaskLogStreamEnd(r, taskID, err)
				return
			}
			last, pending = next, more
			if pending {
				// 同一次通知可对应多页已登记日志，继续补齐并逐页复验授权。
				continue
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-updates:
			pending = true
		case <-heartbeat.C:
			if err := s.verifyTaskLogStream(r, principal, taskID); err != nil {
				recordTaskLogStreamEnd(r, taskID, err)
				return
			}
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) verifyTaskLogStream(r *http.Request, principal identity.Principal, taskID string) error {
	if err := r.Context().Err(); err != nil {
		return err
	}
	// 会话注销、到期或任务授权撤销后关闭长连接，禁止继续发送新记录。
	current, err := s.provider.AuthenticateBrowser(r)
	if err != nil || current != principal {
		return identity.ErrUnauthenticated
	}
	_, err = s.readTaskSummary(r.Context(), current, taskID)
	return err
}

func (s *Server) writeTaskLogStreamPage(w http.ResponseWriter, r *http.Request, flusher http.Flusher, principal identity.Principal, taskID string, after *logstream.PageCursor) (*logstream.PageCursor, bool, error) {
	if err := s.verifyTaskLogStream(r, principal, taskID); err != nil {
		return after, false, err
	}
	page, more, err := s.logs.ReadStreamPage(r.Context(), taskID, after)
	if err != nil || len(page) == 0 {
		return after, false, err
	}
	for _, entry := range page {
		if err := r.Context().Err(); err != nil {
			return after, false, err
		}
		payload, err := json.Marshal(taskLogResponseOf(entry.Record))
		if err != nil {
			return after, false, err
		}
		cursor := encodeTaskLogCursor(&entry.Cursor, principal.ID, taskID)
		if cursor == "" {
			return after, false, logstream.ErrStorageCorrupt
		}
		if _, err := fmt.Fprintf(w, "id: %s\nevent: log\ndata: %s\n\n", cursor, payload); err != nil {
			return after, false, err
		}
		flusher.Flush()
	}
	last := page[len(page)-1].Cursor
	return &last, more, nil
}

// responseFlusher 解开仅附加响应元数据的包装层，保留 SSE 对底层刷新能力的准确判断。
// 包装链异常或超过有限层数时失败关闭，不能把无刷新能力的响应误当作可用日志流。
func responseFlusher(w http.ResponseWriter) (http.Flusher, bool) {
	for depth := 0; depth < 8 && w != nil; depth++ {
		if flusher, ok := w.(http.Flusher); ok {
			return flusher, true
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil, false
		}
		w = unwrapper.Unwrap()
	}
	return nil, false
}

func optionalTaskLogCursor(cursor *logstream.PageCursor, subjectID, taskID string) any {
	if cursor == nil {
		return nil
	}
	encoded := encodeTaskLogCursor(cursor, subjectID, taskID)
	if encoded == "" {
		return nil
	}
	return encoded
}

func decodeTaskLogCursor(value, subjectID, taskID string) (*logstream.PageCursor, bool) {
	if len(value) > 2048 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) > 1024 {
		return nil, false
	}
	var cursor taskLogCursor
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cursor); err != nil {
		return nil, false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, false
	}
	snapshotAt, snapshotOK := parseTaskLogCursorTime(cursor.SnapshotAt)
	positionAt, positionOK := parseTaskLogCursorTime(cursor.PositionAt)
	if !snapshotOK || !positionOK || cursor.RecordOffset < 0 || !validInternalLogID(cursor.SnapshotBatch) || !validInternalLogID(cursor.PositionBatch) ||
		subtle.ConstantTimeCompare([]byte(cursor.SubjectDigest), []byte(taskLogSubjectDigest(subjectID))) != 1 ||
		subtle.ConstantTimeCompare([]byte(cursor.TaskDigest), []byte(taskLogTaskDigest(taskID))) != 1 {
		return nil, false
	}
	return &logstream.PageCursor{
		Snapshot:     logstream.BatchPosition{ReceivedAt: snapshotAt, BatchID: cursor.SnapshotBatch},
		Position:     logstream.BatchPosition{ReceivedAt: positionAt, BatchID: cursor.PositionBatch},
		RecordOffset: cursor.RecordOffset,
	}, true
}

func encodeTaskLogCursor(cursor *logstream.PageCursor, subjectID, taskID string) string {
	if cursor == nil || cursor.RecordOffset < 0 || cursor.Snapshot.ReceivedAt.IsZero() || cursor.Position.ReceivedAt.IsZero() || !validInternalLogID(cursor.Snapshot.BatchID) || !validInternalLogID(cursor.Position.BatchID) {
		return ""
	}
	raw, err := json.Marshal(taskLogCursor{
		SubjectDigest: taskLogSubjectDigest(subjectID), TaskDigest: taskLogTaskDigest(taskID),
		SnapshotAt: cursor.Snapshot.ReceivedAt.UTC().Format(time.RFC3339Nano), SnapshotBatch: cursor.Snapshot.BatchID,
		PositionAt: cursor.Position.ReceivedAt.UTC().Format(time.RFC3339Nano), PositionBatch: cursor.Position.BatchID,
		RecordOffset: cursor.RecordOffset,
	})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func taskLogSubjectDigest(subjectID string) string {
	digest := sha256.Sum256([]byte("task-log-cursor-v1|subject|" + subjectID))
	return hex.EncodeToString(digest[:])
}

func taskLogTaskDigest(taskID string) string {
	digest := sha256.Sum256([]byte("task-log-cursor-v1|task|" + taskID))
	return hex.EncodeToString(digest[:])
}

func parseTaskLogCursorTime(value string) (time.Time, bool) {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	return parsed.UTC(), err == nil
}

func validInternalLogID(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, value := range value {
		if (value < '0' || value > '9') && (value < 'a' || value > 'f') {
			return false
		}
	}
	return true
}

// taskLogResponse 是浏览器日志接口的最小脱敏投影。
// 不能直接序列化领域记录，否则 Go 的导出字段会绕开既定的 lowerCamelCase API 契约。
type taskLogResponse struct {
	SourceSeq     int64  `json:"sourceSeq"`
	Kind          string `json:"kind"`
	Message       string `json:"message"`
	IntegrityCode string `json:"integrityCode"`
	ReceivedAt    string `json:"receivedAt"`
}

func taskLogResponses(records []logstream.Record) []taskLogResponse {
	items := make([]taskLogResponse, 0, len(records))
	for _, record := range records {
		items = append(items, taskLogResponseOf(record))
	}
	return items
}

func taskLogResponseOf(record logstream.Record) taskLogResponse {
	return taskLogResponse{
		SourceSeq:     record.SourceSeq,
		Kind:          string(record.Kind),
		Message:       record.Message,
		IntegrityCode: record.IntegrityCode,
		ReceivedAt:    record.ReceivedAt.UTC().Format(time.RFC3339Nano),
	}
}
