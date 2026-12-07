package logstreamtest

import (
	"fmt"
	"sync"

	"ob-data-orch/internal/logstream"
)

type streamState struct {
	nextSeq    int64
	lastDigest string
	accepted   map[string]string
	gaps       map[string]struct{}
}

// BatchLedger 为受控 Agent 测试模拟来源序号、重复上报和缺口确认。
type BatchLedger struct {
	mu      sync.Mutex
	streams map[string]*streamState
}

// NewBatchLedger 创建只供测试服务器使用的内存账本。
func NewBatchLedger() *BatchLedger { return &BatchLedger{streams: make(map[string]*streamState)} }

// Accept 核对批次摘要，按已确认的序号接受或重放批次。
func (l *BatchLedger) Accept(batch logstream.Batch) (logstream.BatchResult, error) {
	sealed, err := logstream.SealBatch(batch)
	if err != nil {
		return logstream.BatchResult{}, err
	}
	if batch.Digest != "" && batch.Digest != sealed.Digest {
		return logstream.BatchResult{}, logstream.ErrBatchConflict
	}
	key := streamKey(sealed.StreamID, sealed.SourceEpoch)
	l.mu.Lock()
	defer l.mu.Unlock()
	state := l.state(key)
	rangeKey := fmt.Sprintf("%d-%d", sealed.FirstSeq, sealed.LastSeq)
	if digest, exists := state.accepted[rangeKey]; exists {
		if digest != sealed.Digest {
			return logstream.BatchResult{}, logstream.ErrBatchConflict
		}
		return logstream.BatchResult{Decision: logstream.BatchDuplicate, ExpectedSeq: state.nextSeq, LastDigest: state.lastDigest}, nil
	}
	if sealed.FirstSeq != state.nextSeq || sealed.PreviousDigest != state.lastDigest {
		return logstream.BatchResult{Decision: logstream.BatchNeedGap, ExpectedSeq: state.nextSeq, LastDigest: state.lastDigest}, logstream.ErrBatchGap
	}
	state.accepted[rangeKey] = sealed.Digest
	state.nextSeq = sealed.LastSeq + 1
	state.lastDigest = sealed.Digest
	return logstream.BatchResult{Decision: logstream.BatchAccepted, ExpectedSeq: state.nextSeq, LastDigest: state.lastDigest}, nil
}

// AcceptGap 只有在缺失范围从当前水位开始时才显式推进来源序号。
// 缺口是完整性事实，不能作为静默重试捷径；来源、策略和解析器身份缺失时必须失败关闭。
func (l *BatchLedger) AcceptGap(gap logstream.GapNotice) (logstream.BatchResult, error) {
	if _, err := logstream.GapDigest(gap); err != nil {
		return logstream.BatchResult{}, err
	}
	key := streamKey(gap.StreamID, gap.SourceEpoch)
	gapKey := fmt.Sprintf("%d-%d-%s", gap.FirstSeq, gap.LastSeq, gap.ReasonCode)
	l.mu.Lock()
	defer l.mu.Unlock()
	state := l.state(key)
	if _, exists := state.gaps[gapKey]; exists {
		return logstream.BatchResult{Decision: logstream.BatchDuplicate, ExpectedSeq: state.nextSeq, LastDigest: state.lastDigest}, nil
	}
	if gap.FirstSeq != state.nextSeq {
		return logstream.BatchResult{Decision: logstream.BatchNeedGap, ExpectedSeq: state.nextSeq, LastDigest: state.lastDigest}, logstream.ErrBatchGap
	}
	state.gaps[gapKey] = struct{}{}
	state.nextSeq = gap.LastSeq + 1
	return logstream.BatchResult{Decision: logstream.BatchAccepted, ExpectedSeq: state.nextSeq, LastDigest: state.lastDigest}, nil
}

func (l *BatchLedger) state(key string) *streamState {
	if state, exists := l.streams[key]; exists {
		return state
	}
	state := &streamState{nextSeq: 1, accepted: make(map[string]string), gaps: make(map[string]struct{})}
	l.streams[key] = state
	return state
}

func streamKey(streamID string, epoch int64) string { return streamID + "|" + fmt.Sprint(epoch) }
