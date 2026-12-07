package logstreamtest

import (
	"errors"
	"testing"

	"ob-data-orch/internal/logstream"
)

func Test批次账本接受重复拒绝冲突并要求显式缺口(t *testing.T) {
	ledger := NewBatchLedger()
	first := syntheticBatch(1, 2, "")
	sealed, err := logstream.SealBatch(first)
	if err != nil {
		t.Fatalf("logstream.SealBatch() error = %v", err)
	}
	accepted, err := ledger.Accept(sealed)
	if err != nil || accepted.Decision != logstream.BatchAccepted || accepted.ExpectedSeq != 3 {
		t.Fatalf("Accept(first) = %#v, %v", accepted, err)
	}
	duplicate, err := ledger.Accept(sealed)
	if err != nil || duplicate.Decision != logstream.BatchDuplicate {
		t.Fatalf("Accept(duplicate) = %#v, %v", duplicate, err)
	}
	conflict := sealed
	conflict.Records[0].Message = "different-synthetic-message"
	conflict.Digest = ""
	if _, err := ledger.Accept(conflict); !errors.Is(err, logstream.ErrBatchConflict) {
		t.Fatalf("Accept(conflict) error = %v", err)
	}
	late := syntheticBatch(4, 4, accepted.LastDigest)
	if result, err := ledger.Accept(late); !errors.Is(err, logstream.ErrBatchGap) || result.ExpectedSeq != 3 {
		t.Fatalf("Accept(gap) = %#v, %v", result, err)
	}
	gap, err := ledger.AcceptGap(logstream.GapNotice{StreamID: "stream-1", SourceKind: logstream.SourceStdout, SourceEpoch: 1, FirstSeq: 3, LastSeq: 3, ReasonCode: "LOCAL_SPOOL_LIMIT", PolicyVersion: "synthetic-v1", ParserVersion: "synthetic-parser-v1"})
	if err != nil || gap.ExpectedSeq != 4 {
		t.Fatalf("AcceptGap() = %#v, %v", gap, err)
	}
	late, err = logstream.SealBatch(late)
	if err != nil {
		t.Fatalf("logstream.SealBatch(late) error = %v", err)
	}
	if result, err := ledger.Accept(late); err != nil || result.Decision != logstream.BatchAccepted {
		t.Fatalf("Accept(after gap) = %#v, %v", result, err)
	}
}

func syntheticBatch(first, last int64, previous string) logstream.Batch {
	records := make([]logstream.Record, 0, last-first+1)
	for seq := first; seq <= last; seq++ {
		records = append(records, logstream.Record{StreamID: "stream-1", SourceKind: logstream.SourceStdout, SourceEpoch: 1, SourceSeq: seq, Kind: logstream.RecordLog, Message: "safe", PolicyVersion: "synthetic-v1"})
	}
	return logstream.Batch{StreamID: "stream-1", SourceEpoch: 1, FirstSeq: first, LastSeq: last, PreviousDigest: previous, PolicyVersion: "synthetic-v1", Records: records}
}
