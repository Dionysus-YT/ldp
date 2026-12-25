package task

import (
	"errors"
	"time"

	"ldp/internal/directload"
	"ldp/internal/importdomain"
	"ldp/internal/importfiles"
)

var ErrPrecheckInvalid = errors.New("precheck is not valid for task submission")

type PrecheckCheckResult struct {
	Check        string `json:"check"`
	Status       string `json:"status"`
	EvidenceCode string `json:"evidenceCode"`
}

type PrecheckRun struct {
	// DirectLoadConfigFingerprint 仅绑定旁路固定配置三键安全投影，不存原文件或秘密。
	DirectLoadConfigFingerprint string
	// SysCredentialID/SysCredentialRevision 只保存冻结引用，不包含 sys 账号或秘密。
	SysCredentialID       string
	SysCredentialRevision int64
	PrecheckID            string
	DraftID               string
	DraftRevision         int64
	ConfigFingerprint     string
	DataSourceID          string
	CredentialID          string
	CredentialRevision    int64
	NodeID                string
	NodeFactsRevision     int64
	BindingAgentID        string
	BindingDigest         string
	Status                string
	IntegrityStatus       string
	Results               []PrecheckCheckResult
	ValidUntil            time.Time
	CreatedAt             time.Time
	// StorageCredentialID/StorageCredentialRevision 是 EX-V1 存储凭据探测预检查
	// 冻结的对象存储凭据引用（对象存储输出草稿绑定凭据时非空，否则为空）。
	StorageCredentialID       string
	StorageCredentialRevision int64
}

type TaskSubmission struct {
	// ExpertConfigRequired 由服务端规范化领域结果给出，不能从浏览器直接赋值。
	// 缺少分类时保守要求专家权限，禁止按元数据版本猜测。
	ExpertConfigRequired *bool
	HeapBytes            uint64
	// TaskType 只允许已准入的固定任务类型；不允许缺省类型。
	TaskType           string
	TaskID             string
	CreatorSubjectID   string
	AuditActorID       string
	DataSourceID       string
	NodeID             string
	PrecheckID         string
	CredentialID       string
	CredentialRevision int64
	// StorageCredentialID/StorageCredentialRevision 是 EX-I6 存储凭据槽位的任务引用
	// （仅对象存储输出任务携带；本地输出为空，Agent 不解析存储槽位）。
	StorageCredentialID       string
	StorageCredentialRevision int64
	ConfigFingerprint         string
	ToolVersion               string
	MetadataVersion           string
	CapabilityVersion         string
	// ParentTaskID/DerivationKind 是 EX-I8 派生任务关系（原始任务为空）。
	// 基于原配置新建 / 从头重新执行 / 从检查点继续均产生新任务 ID 并保留来源关系。
	ParentTaskID   string
	DerivationKind string
	// SnapshotVersion 区分导出 v1/v2 与普通导入 normal-import-v1，不跨类型解释。
	SnapshotVersion        string
	SnapshotJSON           string
	PlannedArgvJSON        string
	PlannedCommandRedacted string
	RequestID              string
	SubmittedAt            time.Time
}

type TaskSubmissionResult struct {
	TaskID   string
	Replayed bool
}

type TaskSubmissionLookup struct {
	SubjectID, TaskType, DraftID, PrecheckID, IdempotencyKey, RequestDigest string
	DraftRevision                                                           int64
}

type NormalImportSnapshot struct {
	ConfigVersion string `json:"configVersion"`
	TaskType      string `json:"taskType"`
	// TaskName 是提交时冻结的展示名称，不改变已预检查的领域配置。
	TaskName      string               `json:"taskName,omitempty"`
	Config        importdomain.Config  `json:"config"`
	InputManifest importfiles.Manifest `json:"inputManifest"`
}

type DirectLoadPrecheckProof struct {
	ID                string                `json:"id"`
	DraftRevision     int64                 `json:"draftRevision"`
	ConfigFingerprint string                `json:"configFingerprint"`
	Results           []PrecheckCheckResult `json:"results"`
}

type DirectLoadSnapshot struct {
	ConfigVersion string                  `json:"configVersion"`
	TaskType      string                  `json:"taskType"`
	TaskName      string                  `json:"taskName"`
	Config        directload.Config       `json:"config"`
	InputManifest importfiles.Manifest    `json:"inputManifest"`
	PrecheckProof DirectLoadPrecheckProof `json:"precheckProof"`
	// DirectLoadConfigFingerprint 只绑定 session.config 的三键安全投影，不含原文件或秘密。
	DirectLoadConfigFingerprint string `json:"directLoadConfigFingerprint"`
}

type TaskCancellationRequest struct {
	TaskID         string
	SubjectID      string
	RequestID      string
	IdempotencyKey string
	RequestDigest  string
	ExecutionID    string
	Now            time.Time
	Deadline       time.Time
}

type TaskCancellationResult struct {
	TaskID                string
	ExecutionID           string
	State                 string
	CancellationRequestID string
	CancellationDeadline  time.Time
	CancelRequested       bool
	Replayed              bool
}

type CheckpointResumeDerivation struct {
	TaskID           string
	CreatorSubjectID string
	AuditActorID     string
	SourceTaskID     string
	RequestID        string
	IdempotencyKey   string
	RequestDigest    string
	Now              time.Time
}

type CheckpointResumeResult struct {
	TaskID   string
	NodeID   string
	Replayed bool
}
