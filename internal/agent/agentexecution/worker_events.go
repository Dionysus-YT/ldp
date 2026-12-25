package agentexecution

import (
	"context"
	"log/slog"

	"ldp/internal/agent/agentwire"
	"ldp/internal/identifier"
	"ldp/internal/servicelog"
)

func (w *Worker) appendStartRejected(ctx context.Context, grant agentwire.ExecutionGrant, stage string, err error) error {
	recordExecutionStartFailure(ctx, stage, err)
	return w.appendEvent(ctx, grant, 3, "START_REJECTED", map[string]any{"noProcess": true, "errorCode": agentwire.ExecutionErrorStartRejected})
}

func (w *Worker) appendEvent(ctx context.Context, grant agentwire.ExecutionGrant, sequence int64, eventType string, evidence map[string]any) error {
	eventID, err := identifier.NewUUIDV4()
	if err != nil {
		servicelog.Event(ctx, slog.LevelError, "execution", "execution.event_id_unavailable", "执行事件标识生成失败，事件未发送",
			slog.String("error_code", "EXECUTION_EVENT_ID_GENERATION_FAILED"), slog.Int64("event_seq", sequence), slog.String("event_type", eventType))
		return ErrExecutionRejected
	}
	w.mu.Lock()
	if w.active != nil && w.active.ExecutionID == grant.ExecutionID {
		w.active.LastEventSeq = max(w.active.LastEventSeq, sequence)
	}
	w.mu.Unlock()
	event := agentwire.ExecutionEvent{BootID: w.BootID, ExecutionID: grant.ExecutionID, LeaseID: grant.LeaseID, LeaseEpoch: grant.LeaseEpoch, EnvelopeDigest: grant.EnvelopeDigest, EventID: eventID, EventSeq: sequence, EventType: eventType, Evidence: evidence, SentAt: w.now()}
	var saved bool
	if journal, ok := w.Protocol.(interface {
		AppendDurableExecutionEvent(context.Context, agentwire.ExecutionEvent) (bool, error)
	}); ok {
		saved, err = journal.AppendDurableExecutionEvent(ctx, event)
	} else {
		err = w.Protocol.AppendExecutionEvent(ctx, event)
	}
	if err != nil {
		recordExecutionProtocolFailure(servicelog.With(ctx, slog.Int64("event_seq", sequence), slog.String("event_type", eventType)), "event_upload", err)
		if saved {
			w.pendingEventErr = err
			return nil
		}
	}
	return err
}
