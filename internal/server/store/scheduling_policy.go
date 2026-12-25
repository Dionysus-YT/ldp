package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"ldp/internal/server/schedulingpolicy"
)

// readSchedulingPolicy 只读取独立上限与版本，缺失或损坏时失败关闭。
func readSchedulingPolicy(ctx context.Context, reader sqlQueryReader) (schedulingpolicy.Policy, error) {
	var result schedulingpolicy.Policy
	var maximum sql.NullInt64
	var actor, at sql.NullString
	err := reader.QueryRowContext(ctx, `SELECT max_concurrent_executions,revision,modified_by,modified_at FROM platform_scheduling_policy WHERE policy_id='platform-executions'`).Scan(&maximum, &result.Revision, &actor, &at)
	if err != nil {
		return result, err
	}
	result.Source = "UNCONFIGURED"
	result.ApplicationMode = "NEXT_CLAIM"
	if result.Revision < 1 || result.Revision >= 9007199254740991 {
		return result, schedulingpolicy.ErrUnavailable
	}
	if maximum.Valid {
		if maximum.Int64 < 1 || maximum.Int64 > schedulingpolicy.MaxExecutions || !actor.Valid || actor.String == "" || !at.Valid {
			return result, schedulingpolicy.ErrUnavailable
		}
		value := int(maximum.Int64)
		result.MaxConcurrentExecutions = &value
		stamp, err := time.Parse(time.RFC3339Nano, at.String)
		if err != nil || stamp.IsZero() {
			return result, schedulingpolicy.ErrUnavailable
		}
		result.ModifiedBy = actor.String
		result.ModifiedAt = &stamp
		result.Source = "PLATFORM_SETTING"
	} else if actor.Valid || at.Valid {
		return result, schedulingpolicy.ErrUnavailable
	}
	return result, nil
}

// ReadAuthorizedSchedulingPolicy 在同一读取快照内检查当前系统管理员与策略。
func (s *Store) ReadAuthorizedSchedulingPolicy(ctx context.Context, actor string) (schedulingpolicy.Policy, error) {
	if s == nil || s.db == nil {
		return schedulingpolicy.Policy{}, schedulingpolicy.ErrUnavailable
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return schedulingpolicy.Policy{}, err
	}
	defer tx.Rollback()
	if err = permissionManager(ctx, tx, actor); err != nil {
		return schedulingpolicy.Policy{}, schedulingAuthorizationError(err)
	}
	result, err := readSchedulingPolicy(ctx, tx)
	if err != nil {
		return result, err
	}
	result.Usage = schedulingpolicy.Usage{Visibility: "RESTRICTED", ObservedAt: time.Now().UTC()}
	profile, err := permissionProfile(ctx, tx, actor)
	if err != nil {
		return result, err
	}
	if initialGlobalTaskRead(profile) {
		held, running, err := schedulingUsage(ctx, tx)
		if err != nil {
			return result, err
		}
		result.Usage.Visibility = "AVAILABLE"
		result.Usage.HeldExecutions = &held
		result.Usage.RunningExecutions = &running
	}
	if err == nil {
		err = tx.Commit()
	}
	return result, err
}

func schedulingAuthorizationError(err error) error {
	if errors.Is(err, ErrPermissionDenied) {
		return schedulingpolicy.ErrDenied
	}
	return err
}

// ChangeSchedulingPolicy 在短事务内复验权限、版本、降低确认，并与审计及幂等回执同时提交。
func (s *Store) ChangeSchedulingPolicy(ctx context.Context, input schedulingpolicy.Change) (schedulingpolicy.Receipt, error) {
	var result schedulingpolicy.Receipt
	if input.ActorID == "" || input.RequestID == "" || len(input.RequestID) > 200 || input.At.IsZero() || input.ExpectedRevision < 1 || input.ExpectedRevision >= 9007199254740990 || input.IdempotencyKey == "" || len(input.IdempotencyKey) > 128 || strings.TrimSpace(input.IdempotencyKey) != input.IdempotencyKey || strings.ContainsAny(input.IdempotencyKey, "\r\n\t") {
		return result, schedulingpolicy.ErrInvalid
	}
	input.Reason = strings.TrimSpace(input.Reason)
	encoded, _ := json.Marshal(struct {
		Revision  int64
		Maximum   int
		Reason    string
		Confirmed bool
	}{input.ExpectedRevision, input.MaxConcurrentExecutions, input.Reason, input.Confirmed})
	hash := sha256.Sum256(encoded)
	digest := hex.EncodeToString(hash[:])
	records := schedulingChangeRecords{
		operation: "CHANGE_SCHEDULING_POLICY", objectID: "platform-executions",
		auditAction: "SCHEDULING_POLICY_CHANGED", rejectionCode: "SCHEDULING_POLICY_CHANGE_REJECTED",
		actorID: input.ActorID, requestID: input.RequestID, idempotencyKey: input.IdempotencyKey,
		digest: digest, at: input.At,
	}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		if err := permissionManager(ctx, tx, input.ActorID); err != nil {
			return schedulingAuthorizationError(err)
		}
		if replayed, err := records.replay(ctx, tx, &result); err != nil || replayed {
			return err
		}
		before, err := readSchedulingPolicy(ctx, tx)
		if err != nil {
			return err
		}
		if before.Revision != input.ExpectedRevision {
			return schedulingpolicy.ErrRevision
		}
		if input.MaxConcurrentExecutions < 1 || input.MaxConcurrentExecutions > schedulingpolicy.MaxExecutions || validPermissionReason(input.Reason) != nil {
			return schedulingpolicy.ErrInvalid
		}
		if schedulingpolicy.Tightens(before.MaxConcurrentExecutions, input.MaxConcurrentExecutions) && !input.Confirmed {
			return schedulingpolicy.ErrConfirmation
		}
		result = schedulingpolicy.Receipt{Revision: before.Revision, Changed: before.MaxConcurrentExecutions == nil || input.MaxConcurrentExecutions != *before.MaxConcurrentExecutions}
		afterSource := before.Source
		if result.Changed {
			result.Revision++
			afterSource = "PLATFORM_SETTING"
			if _, err = tx.ExecContext(ctx, `UPDATE platform_scheduling_policy SET max_concurrent_executions=?,revision=?,modified_by=?,modified_at=? WHERE policy_id='platform-executions'`, input.MaxConcurrentExecutions, result.Revision, input.ActorID, utcText(input.At)); err != nil {
				return err
			}
		}
		diff := map[string]any{"beforeMaximum": before.MaxConcurrentExecutions, "afterMaximum": input.MaxConcurrentExecutions, "beforeSource": before.Source, "afterSource": afterSource, "revision": result.Revision, "changed": result.Changed, "reason": input.Reason, "confirmed": input.Confirmed}
		return records.recordSuccess(ctx, tx, result, diff)
	})
	if err != nil {
		records.recordFailure(ctx, s)
	}
	return result, err
}
