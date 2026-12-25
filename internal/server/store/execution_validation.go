package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ldp/internal/directload"
	"ldp/internal/executionargv"
	"ldp/internal/importdomain"
)

func validateTaskSubmission(input TaskSubmission) error {
	if input.CapabilityVersion == ExportEditingCapabilityVersion {
		return errors.New("editing draft cannot be submitted")
	}
	if input.TaskID == "" || input.CreatorSubjectID == "" || input.AuditActorID == "" || input.DataSourceID == "" || input.NodeID == "" || input.PrecheckID == "" || input.CredentialID == "" || input.CredentialRevision < 1 || input.ToolVersion == "" || input.MetadataVersion == "" || input.CapabilityVersion == "" || input.RequestID == "" || input.SubmittedAt.IsZero() {
		return errors.New("task submission identity is invalid")
	}
	if !oneOf(input.TaskType, "OBDUMPER_EXPORT", importdomain.TaskType, directload.TaskType) || input.TaskType == directload.TaskType && !validateDirectLoadSubmission(input) || input.TaskType == importdomain.TaskType && !validateNormalImportSubmission(input) || input.TaskType == "OBDUMPER_EXPORT" && !oneOf(input.SnapshotVersion, "v1", "v2") {
		return errors.New("task snapshot version is invalid")
	}
	if !isSHA256(input.ConfigFingerprint) {
		return errors.New("task configuration fingerprint is invalid")
	}
	if err := validateSafeObjectJSON(input.SnapshotJSON); err != nil {
		return fmt.Errorf("task snapshot is invalid: %w", err)
	}
	if err := validateArgvJSON(input.PlannedArgvJSON); err != nil {
		return fmt.Errorf("planned argv is invalid: %w", err)
	}
	if strings.TrimSpace(input.PlannedCommandRedacted) == "" || strings.Contains(input.PlannedCommandRedacted, "--password") {
		return errors.New("planned command must be redacted")
	}
	return nil
}

func validateExecutionClaimNext(input ExecutionClaimNext) error {
	if input.TaskType != "OBDUMPER_EXPORT" && input.TaskType != importdomain.TaskType && input.TaskType != directload.TaskType {
		return ErrClaimIneligible
	}
	if !isSHA256(input.RequestDigest) {
		return errors.New("execution claim digest is invalid")
	}
	if input.AgentID == "" || input.NodeID == "" || input.ExecutionID == "" || input.LeaseID == "" || input.ScheduledEventID == "" || input.RequestID == "" || input.LeaseTTL <= 0 || input.HeartbeatFreshAfter.IsZero() || input.Now.IsZero() {
		return errors.New("execution claim-next identity is invalid")
	}
	return nil
}

func validTaskCancellationRequest(input TaskCancellationRequest) bool {
	return validAgentOpaqueValue(input.TaskID, 256) && validAgentOpaqueValue(input.SubjectID, 256) &&
		validAgentOpaqueValue(input.RequestID, 256) && validAgentOpaqueValue(input.IdempotencyKey, 256) &&
		validAgentOpaqueValue(input.ExecutionID, 256) && isSHA256(input.RequestDigest) &&
		!input.Now.IsZero() && !input.Deadline.IsZero() && input.Deadline.After(input.Now) && input.Deadline.Sub(input.Now) <= 2*time.Minute
}

func validExecutionControlPoll(input ExecutionControlPoll) bool {
	return validAgentOpaqueValue(input.AgentID, 256) && validAgentOpaqueValue(input.ExecutionID, 256) &&
		validAgentOpaqueValue(input.LeaseID, 256) && input.LeaseEpoch > 0 && isSHA256(input.EnvelopeDigest) && !input.Now.IsZero()
}

func validateExecutionSecretResolutionRequest(input ExecutionSecretResolutionRequest) error {
	if input.AgentID == "" || input.ExecutionID == "" || input.LeaseID == "" || input.LeaseEpoch < 1 || !isSHA256(input.EnvelopeDigest) || input.RequestID == "" || !isSHA256(input.RequestDigest) || input.Now.IsZero() {
		return errors.New("execution secret resolution request is invalid")
	}
	return nil
}

func validateExecutionSecretResolutionOutcome(input ExecutionSecretResolutionOutcome) error {
	if input.AgentID == "" || input.ExecutionID == "" || input.LeaseID == "" || input.LeaseEpoch < 1 || !isSHA256(input.EnvelopeDigest) || input.RequestID == "" || !isSHA256(input.RequestDigest) || input.Now.IsZero() {
		return errors.New("execution secret resolution outcome is invalid")
	}
	return nil
}

func validExecutionArgv(argv []string) bool {
	return executionargv.Valid(argv)
}

// executionArgvDigest 对冻结信封中的 argv 做稳定摘要；摘要比较不保存也不返回命令内容。
func executionArgvDigest(argv []string) (string, error) {
	raw, err := json.Marshal(argv)
	if err != nil {
		return "", fmt.Errorf("encode argv evidence: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func validateExecutionEvent(input ExecutionEvent) error {
	if input.EventID == "" || input.ExecutionID == "" || input.LeaseID == "" || input.LeaseEpoch < 1 || input.EventSeq < 1 || strings.TrimSpace(input.EventType) == "" || input.ReceivedAt.IsZero() {
		return errors.New("execution event identity is invalid")
	}
	if err := validateSafeObjectJSON(input.PayloadJSON); err != nil {
		return fmt.Errorf("execution event payload is invalid: %w", err)
	}
	return nil
}
