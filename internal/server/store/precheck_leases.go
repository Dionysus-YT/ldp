package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ClaimNextPrecheck 由服务端在单个短事务内选择并领取当前 Agent 的下一条固定预检查。
// 请求不接受预检查标识；没有候选时返回 found=false，且不写入回执或租约。
func (s *Store) ClaimNextPrecheck(ctx context.Context, input PrecheckClaimNext) (PrecheckLeaseGrant, bool, error) {
	if err := validatePrecheckClaimNext(input); err != nil {
		return PrecheckLeaseGrant{}, false, err
	}
	var grant PrecheckLeaseGrant
	var claimed bool
	var outcomeErr error
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		if _, err := expirePrechecksTx(ctx, tx, input.Now); err != nil {
			return err
		}
		if err := expireExecutionLeasesTx(ctx, tx, input.Now); err != nil {
			return err
		}
		receipt, replayed, err := readAgentPrecheckReceipt(ctx, tx, input.AgentID, input.RequestID)
		if err != nil {
			return err
		}
		if replayed {
			if receipt.Operation != "CLAIM" || receipt.RequestDigest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			grant, err = replayPrecheckLeaseGrant(ctx, tx, receipt)
			if err == nil {
				claimed = true
			}
			return err
		}

		var precheckID string
		err = tx.QueryRowContext(ctx, `
            SELECT precheck_id
            FROM precheck_runs
            WHERE status = 'PENDING'
              AND node_id = ?
              AND binding_agent_id = ?
              AND valid_until > ?
            ORDER BY created_at ASC, precheck_id ASC
            LIMIT 1
        `, input.NodeID, input.AgentID, utcText(input.Now)).Scan(&precheckID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("find next precheck: %w", err)
		}
		claim := PrecheckClaim{
			AgentID: input.AgentID, NodeID: input.NodeID, PrecheckID: precheckID, LeaseID: input.LeaseID,
			RequestID: input.RequestID, RequestDigest: input.RequestDigest, LeaseTTL: input.LeaseTTL, Now: input.Now,
		}
		grant, outcomeErr = claimPrecheckTx(ctx, tx, claim)
		if errors.Is(outcomeErr, ErrPrecheckLeaseExpired) {
			return nil
		}
		if outcomeErr == nil {
			claimed = true
		}
		return outcomeErr
	})
	if err != nil {
		return grant, claimed, err
	}
	return grant, claimed, outcomeErr
}

// claimPrecheckTx 在已经取得 SQLite 写事务后复验绑定并写入租约与回执。
// 任何状态或事实漂移均失败关闭，调用方只对已标记过期的结果提交事务以保存过期事实。
func claimPrecheckTx(ctx context.Context, tx *sql.Tx, input PrecheckClaim) (PrecheckLeaseGrant, error) {
	run, err := readStoredPrecheck(ctx, tx, input.PrecheckID)
	if err != nil {
		return PrecheckLeaseGrant{}, err
	}
	if run.Status == "EXPIRED" {
		return PrecheckLeaseGrant{}, ErrPrecheckLeaseExpired
	}
	if !run.Binding.ValidUntil.After(input.Now) {
		if err := markPrecheckExpiredTx(ctx, tx, run.Binding.PrecheckID, input.Now); err != nil {
			return PrecheckLeaseGrant{}, err
		}
		return PrecheckLeaseGrant{}, ErrPrecheckLeaseExpired
	}
	if run.Status != "PENDING" || run.Binding.NodeID != input.NodeID {
		return PrecheckLeaseGrant{}, ErrPrecheckLeaseRejected
	}
	if err := validateCurrentPrecheckBinding(ctx, tx, input.AgentID, run.Binding); err != nil {
		return PrecheckLeaseGrant{}, err
	}
	executionContext, err := readPrecheckExecutionContext(ctx, tx, run.Binding)
	if err != nil {
		return PrecheckLeaseGrant{}, err
	}
	if err := ensurePrecheckAgentIdle(ctx, tx, input.AgentID); err != nil {
		return PrecheckLeaseGrant{}, err
	}
	expiresAt := input.Now.Add(input.LeaseTTL)
	if expiresAt.After(run.Binding.ValidUntil) {
		expiresAt = run.Binding.ValidUntil
	}
	if !expiresAt.After(input.Now) {
		if err := markPrecheckExpiredTx(ctx, tx, run.Binding.PrecheckID, input.Now); err != nil {
			return PrecheckLeaseGrant{}, err
		}
		return PrecheckLeaseGrant{}, ErrPrecheckLeaseExpired
	}
	leaseEpoch := int64(1)
	updated, err := tx.ExecContext(ctx, `
        UPDATE precheck_runs
        SET agent_id = ?, status = 'LEASED', lease_id = ?, lease_epoch = ?, lease_expires_at = ?
        WHERE precheck_id = ? AND status = 'PENDING'
    `, input.AgentID, input.LeaseID, leaseEpoch, utcText(expiresAt), input.PrecheckID)
	if err != nil {
		return PrecheckLeaseGrant{}, fmt.Errorf("claim export precheck: %w", err)
	}
	affected, err := updated.RowsAffected()
	if err != nil {
		return PrecheckLeaseGrant{}, fmt.Errorf("read precheck claim result: %w", err)
	}
	if affected != 1 {
		return PrecheckLeaseGrant{}, ErrPrecheckLeaseRejected
	}
	receipt := agentPrecheckReceipt{
		AgentID: input.AgentID, RequestID: input.RequestID, Operation: "CLAIM", RequestDigest: input.RequestDigest,
		PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: leaseEpoch,
		BindingDigest: run.Binding.BindingDigest, Status: "LEASED", ExpiresAt: expiresAt, CreatedAt: input.Now,
	}
	if err := insertAgentPrecheckReceipt(ctx, tx, receipt); err != nil {
		return PrecheckLeaseGrant{}, err
	}
	return PrecheckLeaseGrant{
		PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: leaseEpoch,
		ExpiresAt: expiresAt, Binding: run.Binding, ExecutionContext: executionContext,
	}, nil
}

// AcknowledgePrecheck 持久化 Agent 对固定检查清单和当前租约的确认。
// 确认只记录受控回执；它不接受结果、秘密或任何额外运行参数。
func (s *Store) AcknowledgePrecheck(ctx context.Context, input PrecheckAcknowledgement) (PrecheckLeaseGrant, error) {
	if err := validatePrecheckAcknowledgement(input); err != nil {
		return PrecheckLeaseGrant{}, err
	}
	var grant PrecheckLeaseGrant
	var outcomeErr error
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		if _, err := expirePrechecksTx(ctx, tx, input.Now); err != nil {
			return err
		}
		receipt, found, err := readAgentPrecheckReceipt(ctx, tx, input.AgentID, input.RequestID)
		if err != nil {
			return err
		}
		if found {
			if receipt.Operation != "ACKNOWLEDGE" || receipt.RequestDigest != input.RequestDigest || receipt.PrecheckID != input.PrecheckID ||
				receipt.LeaseID != input.LeaseID || receipt.LeaseEpoch != input.LeaseEpoch ||
				receipt.BindingDigest != input.BindingDigest {
				return ErrIdempotencyConflict
			}
			grant, err = replayPrecheckLeaseGrant(ctx, tx, receipt)
			return err
		}

		run, err := readStoredPrecheck(ctx, tx, input.PrecheckID)
		if err != nil {
			return err
		}
		if run.Status == "EXPIRED" {
			outcomeErr = ErrPrecheckLeaseExpired
			return nil
		}
		if !run.Binding.ValidUntil.After(input.Now) || !run.LeaseExpiresAt.After(input.Now) {
			if err := markPrecheckExpiredTx(ctx, tx, run.Binding.PrecheckID, input.Now); err != nil {
				return err
			}
			outcomeErr = ErrPrecheckLeaseExpired
			return nil
		}
		if run.Status != "LEASED" || run.AgentID != input.AgentID || run.LeaseID != input.LeaseID ||
			run.LeaseEpoch != input.LeaseEpoch || run.Binding.BindingDigest != input.BindingDigest {
			return ErrPrecheckLeaseRejected
		}
		if err := validateCurrentPrecheckBinding(ctx, tx, input.AgentID, run.Binding); err != nil {
			return err
		}
		executionContext, err := readPrecheckExecutionContext(ctx, tx, run.Binding)
		if err != nil {
			return err
		}
		receipt = agentPrecheckReceipt{
			AgentID: input.AgentID, RequestID: input.RequestID, Operation: "ACKNOWLEDGE", RequestDigest: input.RequestDigest,
			PrecheckID: input.PrecheckID, LeaseID: input.LeaseID, LeaseEpoch: input.LeaseEpoch,
			BindingDigest: input.BindingDigest, Status: "ACKNOWLEDGED", ExpiresAt: run.LeaseExpiresAt, CreatedAt: input.Now,
		}
		if err := insertAgentPrecheckReceipt(ctx, tx, receipt); err != nil {
			return err
		}
		grant = PrecheckLeaseGrant{
			PrecheckID: run.Binding.PrecheckID, LeaseID: run.LeaseID, LeaseEpoch: run.LeaseEpoch,
			ExpiresAt: run.LeaseExpiresAt, Binding: run.Binding, ExecutionContext: executionContext,
		}
		return nil
	})
	if err != nil {
		return grant, err
	}
	return grant, outcomeErr
}
