package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"ldp/internal/logstream"
)

func logBatchPositionOperator(includeAfter bool) string {
	if includeAfter {
		return ">="
	}
	return ">"
}

func validLogBatchIndex(input logstream.IndexedBatch) bool {
	return input.BatchID != "" && input.ExecutionID != "" && input.StreamID != "" && input.SourceRef != "" &&
		(input.SourceKind == "STDOUT" || input.SourceKind == "STDERR" || input.SourceKind == "TOOL_FILE" || input.SourceKind == "AGENT_EVENT") &&
		input.SourceEpoch > 0 && input.FirstSequence > 0 && input.LastSequence >= input.FirstSequence &&
		sha256Pattern.MatchString(input.Digest) && input.PolicyVersion != "" && input.ParserVersion != "" && input.RecordCount > 0 && !input.ReceivedAt.IsZero() &&
		(input.GapReasonCode == "" || validLogGapReasonCode(input.GapReasonCode))
}

func validOpenLogSegment(segment logstream.IndexedSegment) bool {
	return sha256Pattern.MatchString(segment.SegmentID) && segment.StorageKey == segment.SegmentID+".open" && segment.ByteLength >= 0 && segment.State == "OPEN"
}

func validLogGapReasonCode(value string) bool {
	if len(value) < 1 || len(value) > 64 {
		return false
	}
	for _, character := range value {
		if (character < 'A' || character > 'Z') && (character < '0' || character > '9') && character != '_' {
			return false
		}
	}
	return true
}

func logBatchGapSummary(reasonCode string) (any, error) {
	if reasonCode == "" {
		return nil, nil
	}
	if !validLogGapReasonCode(reasonCode) {
		return nil, logstream.ErrInvalidInput
	}
	value, err := json.Marshal(struct {
		ReasonCode string `json:"reasonCode"`
	}{ReasonCode: reasonCode})
	if err != nil {
		return nil, err
	}
	return string(value), nil
}

func parseLogGapSummary(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	var summary struct {
		ReasonCode string `json:"reasonCode"`
	}
	if err := json.Unmarshal([]byte(value), &summary); err != nil || !validLogGapReasonCode(summary.ReasonCode) {
		return "", logstream.ErrStorageCorrupt
	}
	return summary.ReasonCode, nil
}

func logStreamWatermark(ctx context.Context, tx *sql.Tx, streamID string) (int64, string, error) {
	var expected int64
	if err := tx.QueryRowContext(ctx, `SELECT expected_sequence FROM log_streams WHERE stream_id = ?`, streamID).Scan(&expected); err != nil {
		return 0, "", fmt.Errorf("read log stream watermark: %w", err)
	}
	digest, err := logStreamLastDigest(ctx, tx, streamID)
	return expected, digest, err
}

func logStreamLastDigest(ctx context.Context, tx *sql.Tx, streamID string) (string, error) {
	var digest string
	err := tx.QueryRowContext(ctx, `SELECT batch_digest FROM log_batches WHERE stream_id = ? AND gap_summary_json IS NULL ORDER BY last_sequence DESC LIMIT 1`, streamID).Scan(&digest)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read last log digest: %w", err)
	}
	return digest, nil
}

func logSegmentID(streamID string, ordinal int64) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("log-segment|%s|%d", streamID, ordinal)))
	return hex.EncodeToString(digest[:])
}
