package logstream

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// SealBatch 在第一层脱敏完成后计算规范内容摘要。
// 调用方只能上传该安全结构，原始字节不属于批次契约。
func SealBatch(batch Batch) (Batch, error) {
	if err := validateBatch(batch, false); err != nil {
		return Batch{}, err
	}
	copyBatch := batch
	copyBatch.Records = append([]Record(nil), batch.Records...)
	// 新增的进度指针也必须独立复制，调用方不能在密封后改写已经参与摘要的事实。
	for index := range copyBatch.Records {
		if fact := copyBatch.Records[index].Progress; fact != nil {
			cloned := *fact
			if fact.BPS != nil {
				amount := *fact.BPS
				cloned.BPS = &amount
			}
			copyBatch.Records[index].Progress = &cloned
		}
	}
	copyBatch.Digest = ""
	payload, err := json.Marshal(copyBatch)
	if err != nil {
		return Batch{}, fmt.Errorf("encode log batch: %w", err)
	}
	digest := sha256.Sum256(payload)
	copyBatch.Digest = hex.EncodeToString(digest[:])
	return copyBatch, nil
}

type BatchDecision string

const (
	BatchAccepted  BatchDecision = "ACCEPTED"
	BatchDuplicate BatchDecision = "DUPLICATE"
	BatchNeedGap   BatchDecision = "GAP_REQUIRED"
)

type BatchResult struct {
	Decision    BatchDecision
	ExpectedSeq int64
	LastDigest  string
}

func validGapNotice(gap GapNotice) bool {
	if strings.TrimSpace(gap.StreamID) == "" || gap.SourceEpoch <= 0 || gap.FirstSeq <= 0 || gap.LastSeq < gap.FirstSeq ||
		strings.TrimSpace(gap.PolicyVersion) == "" || strings.TrimSpace(gap.ParserVersion) == "" || !validGapReasonCode(gap.ReasonCode) {
		return false
	}
	switch gap.SourceKind {
	case SourceStdout, SourceStderr, SourceFile, SourceLoaderStdout, SourceLoaderStderr:
		return true
	default:
		return false
	}
}

// GapDigest 返回规范化缺口元数据的稳定摘要。
// 该摘要不包含任何日志正文，可用于 Agent 私有队列与控制面确认同一缺口事实。
func GapDigest(gap GapNotice) (string, error) {
	if !validGapNotice(gap) {
		return "", ErrInvalidInput
	}
	return gapDigest(gap), nil
}

func validGapReasonCode(value string) bool {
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

func validateBatch(batch Batch, requireDigest bool) error {
	if strings.TrimSpace(batch.StreamID) == "" || batch.SourceEpoch <= 0 || batch.FirstSeq <= 0 || batch.LastSeq < batch.FirstSeq || strings.TrimSpace(batch.PolicyVersion) == "" || len(batch.Records) == 0 {
		return ErrInvalidInput
	}
	if len(batch.Records) > MaxBatchRecords {
		return ErrBatchTooLarge
	}
	if requireDigest && strings.TrimSpace(batch.Digest) == "" {
		return ErrInvalidInput
	}
	if int64(len(batch.Records)) != batch.LastSeq-batch.FirstSeq+1 {
		return ErrInvalidInput
	}
	batchBytes := 0
	for index, record := range batch.Records {
		if record.StreamID != batch.StreamID || record.SourceEpoch != batch.SourceEpoch || record.SourceSeq != batch.FirstSeq+int64(index) || record.PolicyVersion != batch.PolicyVersion || record.Kind == "" {
			return ErrInvalidInput
		}
		if !utf8.ValidString(record.Message) {
			return ErrInvalidInput
		}
		if !validProgress(record) {
			return ErrInvalidInput
		}
		if len(record.Message) > MaxRecordBytes {
			return ErrRecordTooLarge
		}
		batchBytes += len(record.Message)
		if batchBytes > MaxBatchBytes {
			return ErrBatchTooLarge
		}
	}
	return nil
}
