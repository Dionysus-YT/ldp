package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ob-data-orch/internal/logstream"
)

// AuthorizeExecutionLogAppend 只为已密封日志批次或无正文缺口复验原执行租约。
// 正常运行要求活动且未过期的租约；终态后仅允许同一 Agent、同一已释放租约和同一冻结信封补传，
// 补传不会恢复执行、延长租约或改变任务终态。过期、撤销、错配或非终态已释放的租约一律拒绝。
func (s *Store) AuthorizeExecutionLogAppend(ctx context.Context, agentID, executionID, leaseID string, leaseEpoch int64, envelopeDigest string, now time.Time) (string, error) {
	if s == nil || s.db == nil || agentID == "" || executionID == "" || leaseID == "" || leaseEpoch < 1 || !isSHA256(envelopeDigest) || now.IsZero() {
		return "", ErrEventRejected
	}
	var taskID, nodeID, configFingerprint, toolVersion, metadataVersion, capabilityVersion, argvJSON string
	err := s.db.QueryRowContext(ctx, `
        SELECT t.task_id, e.node_id, t.config_fingerprint, t.tool_version, t.metadata_version,
               t.capability_version, t.planned_argv_json
        FROM task_executions AS e
        JOIN tasks AS t ON t.task_id = e.task_id
        JOIN execution_leases AS l
          ON l.execution_id = e.execution_id AND l.lease_id = ? AND l.lease_epoch = ?
        WHERE e.execution_id = ? AND e.agent_id = ? AND l.agent_id = ?
          AND (
              (l.status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE') AND l.expires_at > ?)
              OR (l.status = 'RELEASED' AND e.state IN ('SUCCEEDED', 'FAILED'))
          )
    `, leaseID, leaseEpoch, executionID, agentID, agentID, utcText(now)).Scan(
		&taskID, &nodeID, &configFingerprint, &toolVersion, &metadataVersion, &capabilityVersion, &argvJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrEventRejected
	}
	if err != nil {
		return "", fmt.Errorf("read execution log append authorization: %w", err)
	}
	var argv []string
	if err := json.Unmarshal([]byte(argvJSON), &argv); err != nil || !validExecutionArgv(argv) {
		return "", ErrEventRejected
	}
	expectedDigest, err := executionTaskEnvelopeDigest(ctx, s.db, taskID, nodeID, configFingerprint, toolVersion, metadataVersion, capabilityVersion, argv)
	if err != nil || subtle.ConstantTimeCompare([]byte(expectedDigest), []byte(envelopeDigest)) != 1 {
		return "", ErrEventRejected
	}
	return taskID, nil
}

// PrepareLogAppend 在文件追加前核对批次序号并确保存在一个空的活动段索引。
// 它不登记任何正文或批次；调用方必须先 fsync JSONL，再通过 CommitLogAppend 写入短事务。
func (s *Store) PrepareLogAppend(ctx context.Context, input logstream.IndexedBatch) (logstream.AppendPlan, error) {
	if s == nil || s.db == nil || !validLogBatchIndex(input) {
		return logstream.AppendPlan{}, logstream.ErrInvalidInput
	}
	plan := logstream.AppendPlan{}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var expected int64
		var sourceKind, sourceRef string
		var taskID string
		var cleaned bool
		if err := tx.QueryRowContext(ctx, `
			SELECT e.task_id, EXISTS(SELECT 1 FROM log_segment_cleanup c WHERE c.task_id = e.task_id)
			FROM task_executions e WHERE e.execution_id = ?
		`, input.ExecutionID).Scan(&taskID, &cleaned); err != nil {
			return fmt.Errorf("read log execution task: %w", err)
		}
		if cleaned {
			return logstream.ErrRetentionExpired
		}
		err := tx.QueryRowContext(ctx, `SELECT expected_sequence, source_kind, source_ref FROM log_streams WHERE stream_id = ?`, input.StreamID).Scan(&expected, &sourceKind, &sourceRef)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO log_streams(
                    stream_id, execution_id, source_kind, source_ref, stream_epoch,
                    expected_sequence, collection_status, integrity_status, created_at, updated_at
                ) VALUES (?, ?, ?, ?, ?, 1, 'OPEN', 'COMPLETE', ?, ?)
            `, input.StreamID, input.ExecutionID, input.SourceKind, input.SourceRef, input.SourceEpoch, utcText(input.ReceivedAt), utcText(input.ReceivedAt)); err != nil {
				return fmt.Errorf("create log stream: %w", err)
			}
			expected = 1
		case err != nil:
			return fmt.Errorf("read log stream: %w", err)
		case sourceKind != input.SourceKind || sourceRef != input.SourceRef:
			return logstream.ErrStorageCorrupt
		}

		lastDigest, err := logStreamLastDigest(ctx, tx, input.StreamID)
		if err != nil {
			return err
		}
		var existingDigest string
		var existingLast int64
		err = tx.QueryRowContext(ctx, `
            SELECT batch_digest, last_sequence FROM log_batches
            WHERE stream_id = ? AND stream_epoch = ? AND first_sequence = ?
        `, input.StreamID, input.SourceEpoch, input.FirstSequence).Scan(&existingDigest, &existingLast)
		if err == nil {
			if existingDigest != input.Digest || existingLast != input.LastSequence {
				return logstream.ErrBatchConflict
			}
			plan = logstream.AppendPlan{Decision: logstream.BatchDuplicate, ExpectedSequence: expected, LastDigest: lastDigest}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read indexed log batch: %w", err)
		}
		if input.FirstSequence != expected || (input.GapReasonCode == "" && input.PreviousDigest != lastDigest) {
			plan = logstream.AppendPlan{Decision: logstream.BatchNeedGap, ExpectedSequence: expected, LastDigest: lastDigest}
			return nil
		}

		var segmentID string
		var segmentOrdinal, byteLength int64
		err = tx.QueryRowContext(ctx, `
            SELECT segment_id, segment_ordinal, byte_length
            FROM log_segments WHERE stream_id = ? AND state = 'OPEN'
            ORDER BY segment_ordinal DESC LIMIT 1
        `, input.StreamID).Scan(&segmentID, &segmentOrdinal, &byteLength)
		if errors.Is(err, sql.ErrNoRows) {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(segment_ordinal), -1) + 1 FROM log_segments WHERE stream_id = ?`, input.StreamID).Scan(&segmentOrdinal); err != nil {
				return fmt.Errorf("read next log segment ordinal: %w", err)
			}
			segmentID = logSegmentID(input.StreamID, segmentOrdinal)
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO log_segments(
                    segment_id, stream_id, segment_ordinal, storage_key, first_sequence,
                    last_sequence, byte_length, record_count, content_digest, state, retain_until,
                    created_at, sealed_at
			) VALUES (?, ?, ?, ?, ?, NULL, 0, 0, NULL, 'OPEN', ?, ?, NULL)
			`, segmentID, input.StreamID, segmentOrdinal, segmentID+".open", input.FirstSequence, utcText(input.ReceivedAt.Add(f3LogIndexPlaceholderRetention)), utcText(input.ReceivedAt)); err != nil {
				return fmt.Errorf("create log segment: %w", err)
			}
			byteLength = 0
		} else if err != nil {
			return fmt.Errorf("read active log segment: %w", err)
		}
		plan = logstream.AppendPlan{Decision: logstream.BatchAccepted, ExpectedSequence: expected, LastDigest: lastDigest, TaskID: taskID, SegmentID: segmentID, SegmentOrdinal: segmentOrdinal, SegmentByteLength: byteLength}
		return nil
	})
	if err != nil {
		return logstream.AppendPlan{}, err
	}
	return plan, nil
}

// CommitLogAppend 在段文件已经 fsync 后登记范围、摘要和偏移。
// 写入事务重新核对当前水位，避免任何未登记的文件尾部被确认或读出。
func (s *Store) CommitLogAppend(ctx context.Context, input logstream.IndexedBatch) (logstream.BatchResult, error) {
	if s == nil || s.db == nil || !validLogBatchIndex(input) || input.SegmentID == "" || input.SegmentOffsetEnd <= input.SegmentOffsetStart {
		return logstream.BatchResult{}, logstream.ErrInvalidInput
	}
	gapSummary, err := logBatchGapSummary(input.GapReasonCode)
	if err != nil {
		return logstream.BatchResult{}, logstream.ErrInvalidInput
	}
	result := logstream.BatchResult{}
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		var existingDigest string
		var existingLast int64
		err := tx.QueryRowContext(ctx, `
            SELECT batch_digest, last_sequence FROM log_batches
            WHERE stream_id = ? AND stream_epoch = ? AND first_sequence = ?
        `, input.StreamID, input.SourceEpoch, input.FirstSequence).Scan(&existingDigest, &existingLast)
		if err == nil {
			if existingDigest != input.Digest || existingLast != input.LastSequence {
				return logstream.ErrBatchConflict
			}
			expected, lastDigest, err := logStreamWatermark(ctx, tx, input.StreamID)
			if err != nil {
				return err
			}
			result = logstream.BatchResult{Decision: logstream.BatchDuplicate, ExpectedSeq: expected, LastDigest: lastDigest}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read committed log batch: %w", err)
		}
		expected, lastDigest, err := logStreamWatermark(ctx, tx, input.StreamID)
		if err != nil {
			return err
		}
		if input.FirstSequence != expected || (input.GapReasonCode == "" && input.PreviousDigest != lastDigest) {
			return logstream.ErrBatchGap
		}
		var byteLength int64
		err = tx.QueryRowContext(ctx, `SELECT byte_length FROM log_segments WHERE segment_id = ? AND stream_id = ? AND state = 'OPEN'`, input.SegmentID, input.StreamID).Scan(&byteLength)
		if errors.Is(err, sql.ErrNoRows) || byteLength != input.SegmentOffsetStart {
			return logstream.ErrStorageCorrupt
		}
		if err != nil {
			return fmt.Errorf("read log segment offset: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO log_batches(
                batch_id, stream_id, stream_epoch, first_sequence, last_sequence, batch_digest,
                segment_id, segment_offset_start, segment_offset_end, gap_summary_json, received_at,
                policy_version, parser_version, record_count
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        `, input.BatchID, input.StreamID, input.SourceEpoch, input.FirstSequence, input.LastSequence, input.Digest,
			input.SegmentID, input.SegmentOffsetStart, input.SegmentOffsetEnd, gapSummary, utcText(input.ReceivedAt), input.PolicyVersion, input.ParserVersion, input.RecordCount); err != nil {
			return fmt.Errorf("index log batch: %w", err)
		}
		// 水位与批次登记同事务提交，晚到或相同接收时间的批次也不能插入旧查询快照。
		if _, err := tx.ExecContext(ctx, `INSERT INTO log_query_positions(batch_id) VALUES(?)`, input.BatchID); err != nil {
			return fmt.Errorf("index log query position: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
            UPDATE log_segments SET last_sequence = ?, byte_length = ?, record_count = record_count + ? WHERE segment_id = ?
        `, input.LastSequence, input.SegmentOffsetEnd, input.RecordCount, input.SegmentID); err != nil {
			return fmt.Errorf("advance log segment: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE log_streams
			SET expected_sequence = ?, integrity_status = CASE WHEN ? <> '' THEN 'GAPPED' ELSE integrity_status END, updated_at = ?
			WHERE stream_id = ?
		`, input.LastSequence+1, input.GapReasonCode, utcText(input.ReceivedAt), input.StreamID); err != nil {
			return fmt.Errorf("advance log stream: %w", err)
		}
		resultDigest := input.Digest
		if err := commitExecutionProgress(ctx, tx, input); err != nil {
			return err
		}
		if input.GapReasonCode != "" {
			resultDigest = lastDigest
		}
		result = logstream.BatchResult{Decision: logstream.BatchAccepted, ExpectedSeq: input.LastSequence + 1, LastDigest: resultDigest}
		return nil
	})
	if err != nil {
		return logstream.BatchResult{}, err
	}
	return result, nil
}

// LatestTaskLogPosition 返回当前任务最后已确认批次的内部排序位置，不读取日志正文。
func (s *Store) LatestTaskLogPosition(ctx context.Context, taskID string) (logstream.BatchPosition, bool, error) {
	if s == nil || s.db == nil || strings.TrimSpace(taskID) == "" {
		return logstream.BatchPosition{}, false, logstream.ErrInvalidInput
	}
	var batchID, receivedAt string
	err := s.db.QueryRowContext(ctx, `
        SELECT b.batch_id, b.received_at
        FROM task_executions AS execution
        JOIN log_streams AS stream ON stream.execution_id = execution.execution_id
        JOIN log_batches AS b ON b.stream_id = stream.stream_id
        WHERE execution.task_id = ?
        ORDER BY b.received_at DESC, b.batch_id DESC LIMIT 1
    `, taskID).Scan(&batchID, &receivedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return logstream.BatchPosition{}, false, nil
	}
	if err != nil {
		return logstream.BatchPosition{}, false, fmt.Errorf("read task log watermark: %w", err)
	}
	parsed, err := time.Parse(time.RFC3339Nano, receivedAt)
	if err != nil {
		return logstream.BatchPosition{}, false, logstream.ErrStorageCorrupt
	}
	return logstream.BatchPosition{BatchID: batchID, ReceivedAt: parsed.UTC()}, true, nil
}

// NextTaskLogBatch 只返回固定水位内下一批的索引，正文仍由分段文件读取。
func (s *Store) NextTaskLogBatch(ctx context.Context, taskID string, snapshot, after logstream.BatchPosition, includeAfter bool) (logstream.IndexedBatch, bool, error) {
	if s == nil || s.db == nil || strings.TrimSpace(taskID) == "" || snapshot.BatchID == "" || snapshot.ReceivedAt.IsZero() {
		return logstream.IndexedBatch{}, false, logstream.ErrInvalidInput
	}
	query := `
		SELECT b.batch_id, stream.execution_id, stream.stream_id, stream.source_kind, stream.source_ref,
		       b.stream_epoch, b.first_sequence, b.last_sequence, b.batch_digest,
		       COALESCE((
				SELECT prior.batch_digest FROM log_batches AS prior
				WHERE prior.stream_id = b.stream_id AND prior.gap_summary_json IS NULL AND prior.last_sequence < b.first_sequence
				ORDER BY prior.last_sequence DESC LIMIT 1
			), ''), COALESCE(b.gap_summary_json, ''),
               b.policy_version, b.parser_version, b.segment_id, segment.segment_ordinal,
		       segment.storage_key, segment.state, segment.byte_length, b.segment_offset_start, b.segment_offset_end, b.record_count, b.received_at
        FROM task_executions AS execution
        JOIN log_streams AS stream ON stream.execution_id = execution.execution_id
        JOIN log_batches AS b ON b.stream_id = stream.stream_id
        JOIN log_segments AS segment ON segment.segment_id = b.segment_id
        WHERE execution.task_id = ?
          AND (b.received_at < ? OR (b.received_at = ? AND b.batch_id <= ?))
		  AND (? = '' OR b.received_at > ? OR (b.received_at = ? AND b.batch_id ` + logBatchPositionOperator(includeAfter) + ` ?))
        ORDER BY b.received_at ASC, b.batch_id ASC LIMIT 1
	`
	var batch logstream.IndexedBatch
	var receivedAt, gapSummary string
	err := s.db.QueryRowContext(ctx, query, taskID, utcText(snapshot.ReceivedAt), utcText(snapshot.ReceivedAt), snapshot.BatchID,
		after.BatchID, utcText(after.ReceivedAt), utcText(after.ReceivedAt), after.BatchID).Scan(
		&batch.BatchID, &batch.ExecutionID, &batch.StreamID, &batch.SourceKind, &batch.SourceRef,
		&batch.SourceEpoch, &batch.FirstSequence, &batch.LastSequence, &batch.Digest,
		&batch.PreviousDigest, &gapSummary,
		&batch.PolicyVersion, &batch.ParserVersion, &batch.SegmentID, &batch.SegmentOrdinal,
		&batch.SegmentStorageKey, &batch.SegmentState, &batch.SegmentByteLength, &batch.SegmentOffsetStart, &batch.SegmentOffsetEnd, &batch.RecordCount, &receivedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return logstream.IndexedBatch{}, false, nil
	}
	if err != nil {
		return logstream.IndexedBatch{}, false, fmt.Errorf("read indexed task log batch: %w", err)
	}
	if batch.GapReasonCode, err = parseLogGapSummary(gapSummary); err != nil {
		return logstream.IndexedBatch{}, false, err
	}
	parsed, err := time.Parse(time.RFC3339Nano, receivedAt)
	if err != nil {
		return logstream.IndexedBatch{}, false, logstream.ErrStorageCorrupt
	}
	batch.ReceivedAt = parsed.UTC()
	return batch, true, nil
}

// ListLogSegmentBatches 返回恢复时复核已登记正文摘要所需的批次索引。
// 它只面向内部段 ID，不能按浏览器或 Agent 提供的路径、任务标识读取。
func (s *Store) ListLogSegmentBatches(ctx context.Context, segmentID string) ([]logstream.IndexedBatch, error) {
	if s == nil || s.db == nil || !sha256Pattern.MatchString(segmentID) {
		return nil, logstream.ErrInvalidInput
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT b.batch_id, stream.execution_id, stream.stream_id, stream.source_kind, stream.source_ref,
		       b.stream_epoch, b.first_sequence, b.last_sequence, b.batch_digest,
		       COALESCE((
				SELECT prior.batch_digest FROM log_batches AS prior
				WHERE prior.stream_id = b.stream_id AND prior.gap_summary_json IS NULL AND prior.last_sequence < b.first_sequence
				ORDER BY prior.last_sequence DESC LIMIT 1
			), ''), COALESCE(b.gap_summary_json, ''),
		       b.policy_version, b.parser_version, b.segment_id, segment.segment_ordinal,
		       segment.storage_key, segment.state, segment.byte_length, b.segment_offset_start, b.segment_offset_end, b.record_count, b.received_at
		FROM log_batches AS b
		JOIN log_streams AS stream ON stream.stream_id = b.stream_id
		JOIN log_segments AS segment ON segment.segment_id = b.segment_id
		WHERE b.segment_id = ?
		ORDER BY b.segment_offset_start ASC, b.batch_id ASC
	`, segmentID)
	if err != nil {
		return nil, fmt.Errorf("list indexed log segment batches: %w", err)
	}
	defer rows.Close()
	batches := make([]logstream.IndexedBatch, 0)
	for rows.Next() {
		var batch logstream.IndexedBatch
		var receivedAt, gapSummary string
		if err := rows.Scan(
			&batch.BatchID, &batch.ExecutionID, &batch.StreamID, &batch.SourceKind, &batch.SourceRef,
			&batch.SourceEpoch, &batch.FirstSequence, &batch.LastSequence, &batch.Digest,
			&batch.PreviousDigest, &gapSummary,
			&batch.PolicyVersion, &batch.ParserVersion, &batch.SegmentID, &batch.SegmentOrdinal,
			&batch.SegmentStorageKey, &batch.SegmentState, &batch.SegmentByteLength, &batch.SegmentOffsetStart, &batch.SegmentOffsetEnd, &batch.RecordCount, &receivedAt,
		); err != nil {
			return nil, fmt.Errorf("scan indexed log segment batch: %w", err)
		}
		if batch.GapReasonCode, err = parseLogGapSummary(gapSummary); err != nil {
			return nil, err
		}
		parsed, err := time.Parse(time.RFC3339Nano, receivedAt)
		if err != nil {
			return nil, logstream.ErrStorageCorrupt
		}
		batch.ReceivedAt = parsed.UTC()
		batches = append(batches, batch)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate indexed log segment batches: %w", err)
	}
	return batches, nil
}

// ListOpenLogSegments 返回启动恢复所需的活动段元数据，不返回日志正文或本机绝对路径。
func (s *Store) ListOpenLogSegments(ctx context.Context) ([]logstream.IndexedSegment, error) {
	if s == nil || s.db == nil {
		return nil, logstream.ErrInvalidInput
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT segment_id, storage_key, byte_length, state
		FROM log_segments
		WHERE state = 'OPEN'
		ORDER BY stream_id ASC, segment_ordinal ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list open log segments: %w", err)
	}
	defer rows.Close()
	segments := make([]logstream.IndexedSegment, 0)
	for rows.Next() {
		var segment logstream.IndexedSegment
		if err := rows.Scan(&segment.SegmentID, &segment.StorageKey, &segment.ByteLength, &segment.State); err != nil {
			return nil, fmt.Errorf("scan open log segment: %w", err)
		}
		if !validOpenLogSegment(segment) {
			return nil, logstream.ErrStorageCorrupt
		}
		segments = append(segments, segment)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate open log segments: %w", err)
	}
	return segments, nil
}

// SealLogSegment 将已完成原子改名的活动段登记为不可变段。
// 文件长度和摘要必须与 SQLite 当前水位一致，避免把未索引尾部或错误段标记为可读。
func (s *Store) SealLogSegment(ctx context.Context, segment logstream.IndexedSegment, digest string, sealedAt time.Time) error {
	if s == nil || s.db == nil || !validOpenLogSegment(segment) || !sha256Pattern.MatchString(digest) || sealedAt.IsZero() {
		return logstream.ErrInvalidInput
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		var storageKey, state, existingDigest string
		var byteLength int64
		err := tx.QueryRowContext(ctx, `
			SELECT storage_key, byte_length, state, COALESCE(content_digest, '')
			FROM log_segments WHERE segment_id = ?
		`, segment.SegmentID).Scan(&storageKey, &byteLength, &state, &existingDigest)
		if errors.Is(err, sql.ErrNoRows) {
			return logstream.ErrStorageCorrupt
		}
		if err != nil {
			return fmt.Errorf("read log segment for sealing: %w", err)
		}
		if state == "SEALED" {
			if storageKey != segment.SegmentID+".jsonl" || byteLength != segment.ByteLength || existingDigest != digest {
				return logstream.ErrStorageCorrupt
			}
			return nil
		}
		if state != "OPEN" || storageKey != segment.StorageKey || byteLength != segment.ByteLength {
			return logstream.ErrStorageCorrupt
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE log_segments
			SET storage_key = ?, content_digest = ?, state = 'SEALED', sealed_at = ?
			WHERE segment_id = ? AND state = 'OPEN'
		`, segment.SegmentID+".jsonl", digest, utcText(sealedAt), segment.SegmentID); err != nil {
			return fmt.Errorf("seal log segment index: %w", err)
		}
		return nil
	})
}
