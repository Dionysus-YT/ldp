package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"ldp/internal/identifier"
	"ldp/internal/server/schedulingpolicy"
)

// schedulingChangeRecords 绑定各调度设置自己的回执命名空间和审计动作。
type schedulingChangeRecords struct {
	operation, objectID, auditAction, rejectionCode string
	actorID, requestID, idempotencyKey, digest      string
	at                                              time.Time
}

// replay 只在领域入口已于同一事务复验权限后读取历史回执。
func (r schedulingChangeRecords) replay(ctx context.Context, tx *sql.Tx, result *schedulingpolicy.Receipt) (bool, error) {
	var storedDigest, response string
	err := tx.QueryRowContext(ctx, `SELECT request_digest,response_json FROM request_idempotency WHERE subject_id=? AND operation=? AND idempotency_key=?`,
		r.actorID, r.operation, r.idempotencyKey).Scan(&storedDigest, &response)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if storedDigest != r.digest {
		return false, schedulingpolicy.ErrIdempotency
	}
	if json.Unmarshal([]byte(response), result) != nil || result.Revision < 1 {
		return false, schedulingpolicy.ErrUnavailable
	}
	result.Replayed = true
	return true, nil
}

// recordSuccess 在设置写事务内依次记录审计和回执，任一失败由调用方回滚。
func (r schedulingChangeRecords) recordSuccess(ctx context.Context, tx *sql.Tx, result schedulingpolicy.Receipt, diff map[string]any) error {
	if err := r.recordAudit(ctx, tx, "SUCCEEDED", diff); err != nil {
		return err
	}
	response, _ := json.Marshal(result)
	_, err := tx.ExecContext(ctx, `INSERT INTO request_idempotency(subject_id,operation,idempotency_key,request_digest,result_status,resource_kind,resource_id,response_json,created_at,expires_at) VALUES(?,?,?,?,200,'PLATFORM_SETTING',?,?,?,?)`,
		r.actorID, r.operation, r.idempotencyKey, r.digest, r.objectID, string(response), utcText(r.at), utcText(r.at.Add(24*time.Hour)))
	return err
}

// recordFailure 在原事务回滚后重新授权，只记录固定原因并保留原业务错误。
func (r schedulingChangeRecords) recordFailure(ctx context.Context, s *Store) {
	_ = s.withWrite(ctx, func(tx *sql.Tx) error {
		if permissionManager(ctx, tx, r.actorID) != nil {
			return nil
		}
		return r.recordAudit(ctx, tx, "FAILED", map[string]any{"reasonCode": r.rejectionCode})
	})
}

func (r schedulingChangeRecords) recordAudit(ctx context.Context, tx *sql.Tx, result string, diff map[string]any) error {
	id, err := identifier.NewUUIDV4()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(diff)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_events(audit_event_id,actor_type,actor_id,action,object_type,object_id,result,request_id,safe_diff_json,occurred_at) VALUES(?,'SUBJECT',?,?,'PLATFORM_SETTING',?,?,?,?,?)`,
		id, r.actorID, r.auditAction, r.objectID, result, r.requestID, string(raw), utcText(r.at))
	return err
}
