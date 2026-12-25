package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"ldp/internal/credential"
	"ldp/internal/server/identity"
	"ldp/internal/server/store"
)

// parseStorageCredentialAction 解析 /api/v2/storage-credentials/<id>[:rotate] 路径后缀。
func parseStorageCredentialAction(suffix string) (string, string, bool) {
	parts := strings.Split(suffix, ":")
	switch len(parts) {
	case 1:
		if parts[0] != "" && !strings.Contains(parts[0], "/") {
			return parts[0], "", true
		}
	case 2:
		if parts[0] != "" && parts[1] == "rotate" {
			return parts[0], "rotate", true
		}
	}
	return "", "", false
}

// storageCredentialWriteRequest 是创建/轮换的请求体。
// accessKey/secretKey 明文只存在于该请求体内存中，加密后立即清零，绝不进入响应、日志、审计或快照。
type storageCredentialWriteRequest struct {
	DisplayName string `json:"displayName"`
	Provider    string `json:"provider"`
	AccessKey   string `json:"accessKey"`
	SecretKey   string `json:"secretKey"`
}

func (r storageCredentialWriteRequest) validate() error {
	if strings.TrimSpace(r.DisplayName) == "" || len(r.DisplayName) > 256 {
		return errors.New("storage credential display name is invalid")
	}
	switch r.Provider {
	case "OSS", "S3", "COS", "OBS":
	default:
		return errors.New("storage credential provider is unsupported")
	}
	if r.AccessKey == "" || len(r.AccessKey) > 4096 || strings.ContainsAny(r.AccessKey, "\x00\r\n") {
		return errors.New("storage access key is invalid")
	}
	if r.SecretKey == "" || len(r.SecretKey) > 4096 || strings.ContainsAny(r.SecretKey, "\x00\r\n") {
		return errors.New("storage secret key is invalid")
	}
	return nil
}

// storageCredentialResponse 是存储凭据的安全投影：绝不含 access-key/secret-key 明文或信封材料。
type storageCredentialResponse struct {
	ID              string `json:"id"`
	DisplayName     string `json:"displayName"`
	Provider        string `json:"provider"`
	CurrentRevision int64  `json:"currentRevision"`
	Revision        int64  `json:"revision"`
	UpdatedAt       string `json:"updatedAt"`
}

func newStorageCredentialResponse(credential store.StorageCredential) storageCredentialResponse {
	return storageCredentialResponse{
		ID: credential.StorageCredentialID, DisplayName: credential.DisplayName, Provider: credential.Provider,
		CurrentRevision: credential.CurrentRevision, Revision: credential.Revision,
		UpdatedAt: credential.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// encryptStorageSecrets 把请求体中的两个密钥明文加密为信封并在返回后清零副本。
func (s *Server) encryptStorageSecrets(storageCredentialID string, revision int64, request storageCredentialWriteRequest) (accessKey, secretKey store.EncryptedStorageSecret, err error) {
	if s.encryptor == nil || s.keyID == "" {
		return store.EncryptedStorageSecret{}, store.EncryptedStorageSecret{}, errors.New("credential encryption is unavailable")
	}
	accessPlaintext := []byte(request.AccessKey)
	secretPlaintext := []byte(request.SecretKey)
	defer credential.Zero(accessPlaintext)
	defer credential.Zero(secretPlaintext)
	accessEnvelope, err := s.encryptor.Encrypt(s.keyID, credential.Reference{
		CredentialID: newOpaqueID(), Revision: revision, SecretType: credential.StorageAccessKey, DataSourceID: storageCredentialID,
	}, accessPlaintext)
	if err != nil {
		return store.EncryptedStorageSecret{}, store.EncryptedStorageSecret{}, fmt.Errorf("encrypt storage access key: %w", err)
	}
	secretEnvelope, err := s.encryptor.Encrypt(s.keyID, credential.Reference{
		CredentialID: newOpaqueID(), Revision: revision, SecretType: credential.StorageSecretKey, DataSourceID: storageCredentialID,
	}, secretPlaintext)
	if err != nil {
		return store.EncryptedStorageSecret{}, store.EncryptedStorageSecret{}, fmt.Errorf("encrypt storage secret key: %w", err)
	}
	return store.EncryptedStorageSecret{CredentialID: accessEnvelope.Reference.CredentialID, Revision: revision, KeyID: accessEnvelope.KeyID, Nonce: accessEnvelope.Nonce, Ciphertext: accessEnvelope.Ciphertext},
		store.EncryptedStorageSecret{CredentialID: secretEnvelope.Reference.CredentialID, Revision: revision, KeyID: secretEnvelope.KeyID, Nonce: secretEnvelope.Nonce, Ciphertext: secretEnvelope.Ciphertext}, nil
}

// listStorageCredentials 返回当前主体拥有的存储凭据安全投影。
func (s *Server) listStorageCredentials(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.storageCredentials == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置对象存储凭据管理", false)
		return
	}
	credentials, err := s.storageCredentials.ListStorageCredentials(r.Context(), principal.ID)
	if err != nil {
		writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_QUERY_FAILED", "对象存储凭据查询失败", true, err)
		return
	}
	items := make([]storageCredentialResponse, 0, len(credentials))
	for _, credential := range credentials {
		items = append(items, newStorageCredentialResponse(credential))
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

// createStorageCredential 创建主体拥有的存储凭据：请求体密钥加密为信封后持久化。
// 与其他浏览器写操作同口径要求 CSRF；缺省失败关闭，不能因凭据对象独立而绕过安全上下文。
func (s *Server) createStorageCredential(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.storageCredentials == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置对象存储凭据管理", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	var request storageCredentialWriteRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	if err := request.validate(); err != nil {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	storageCredentialID := newOpaqueID()
	accessKey, secretKey, err := s.encryptStorageSecrets(storageCredentialID, 1, request)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据加密暂时不可用", true, err)
		return
	}
	now := time.Now().UTC()
	result, err := s.storageCredentials.CreateStorageCredential(r.Context(), store.StorageCredentialCreate{
		StorageCredentialID: storageCredentialID, OwnerSubjectID: principal.ID, DisplayName: strings.TrimSpace(request.DisplayName), Provider: request.Provider,
		AccessKey: accessKey, SecretKey: secretKey,
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: storageCredentialDigest(request), CreatedAt: now,
	})
	if err != nil {
		if errors.Is(err, store.ErrIdempotencyConflict) {
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
			return
		}
		writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_CREATE_FAILED", "对象存储凭据创建失败", true, err)
		return
	}
	reference, err := s.storageCredentials.GetStorageCredentialReference(r.Context(), result.StorageCredentialID)
	if err != nil {
		writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_QUERY_FAILED", "对象存储凭据查询失败", true, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"requestId": requestID(w), "replayed": result.Replayed,
		"item": storageCredentialResponse{ID: reference.StorageCredentialID, DisplayName: strings.TrimSpace(request.DisplayName), Provider: reference.Provider, CurrentRevision: reference.Revision, Revision: reference.Revision, UpdatedAt: now.Format(time.RFC3339Nano)},
	})
}

// rotateStorageCredential 轮换凭据的两个密钥：新明文加密为新修订，旧修订标记 SUPERSEDED。
// 需要 CSRF、If-Match 乐观锁与幂等键；幂等键由仓储层写回执，缺失或格式无效在入口失败关闭。
func (s *Server) rotateStorageCredential(w http.ResponseWriter, r *http.Request, principal identity.Principal, storageCredentialID string) {
	if s.storageCredentials == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置对象存储凭据管理", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	reference, err := s.storageCredentials.GetStorageCredentialReference(r.Context(), storageCredentialID)
	if err != nil {
		if errors.Is(err, store.ErrStorageCredentialNotFound) {
			notFound(w, r)
			return
		}
		writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_QUERY_FAILED", "对象存储凭据查询失败", true, err)
		return
	}
	if reference.OwnerSubjectID != principal.ID {
		notFound(w, r)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusPreconditionFailed, "REVISION_REQUIRED", "需要有效的凭据版本号", false)
		return
	}
	var request storageCredentialWriteRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	if err := request.validate(); err != nil {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	newRevision := reference.Revision + 1
	accessKey, secretKey, err := s.encryptStorageSecrets(storageCredentialID, newRevision, request)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据加密暂时不可用", true, err)
		return
	}
	now := time.Now().UTC()
	rotated, err := s.storageCredentials.RotateStorageCredential(r.Context(), store.StorageCredentialRotate{
		StorageCredentialID: storageCredentialID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		AccessKey: accessKey, SecretKey: secretKey,
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: storageCredentialDigest(request), UpdatedAt: now,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrStorageCredentialNotFound):
			notFound(w, r)
			return
		case errors.Is(err, store.ErrStorageCredentialForbidden):
			notFound(w, r)
			return
		case errors.Is(err, store.ErrCredentialStartPending):
			writeCredentialStartPending(w)
			return
		case errors.Is(err, store.ErrIdempotencyConflict):
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同轮换请求", false)
			return
		case errors.Is(err, store.ErrStorageCredentialRevision):
			writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "凭据版本已变化，请刷新后重试", false)
			return
		default:
			writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_ROTATE_FAILED", "对象存储凭据轮换失败", true, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": newStorageCredentialResponse(rotated)})
}

// deleteStorageCredential 删除主体拥有的凭据；历史任务快照只保留引用标识。
// 与其他浏览器写操作同口径要求 CSRF 与 If-Match 乐观锁。
func (s *Server) deleteStorageCredential(w http.ResponseWriter, r *http.Request, principal identity.Principal, storageCredentialID string) {
	if s.storageCredentials == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置对象存储凭据管理", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	reference, err := s.storageCredentials.GetStorageCredentialReference(r.Context(), storageCredentialID)
	if err != nil {
		if errors.Is(err, store.ErrStorageCredentialNotFound) {
			notFound(w, r)
			return
		}
		writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_QUERY_FAILED", "对象存储凭据查询失败", true, err)
		return
	}
	if reference.OwnerSubjectID != principal.ID {
		notFound(w, r)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusPreconditionFailed, "REVISION_REQUIRED", "需要有效的凭据版本号", false)
		return
	}
	if err := s.storageCredentials.DeleteStorageCredential(r.Context(), store.StorageCredentialDeletion{
		StorageCredentialID: storageCredentialID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		RequestID: requestID(w), DeletedAt: time.Now().UTC(),
	}); err != nil {
		switch {
		case errors.Is(err, store.ErrStorageCredentialNotFound), errors.Is(err, store.ErrStorageCredentialForbidden):
			notFound(w, r)
			return
		case errors.Is(err, store.ErrStorageCredentialRevision):
			writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "凭据版本已变化，请刷新后重试", false)
			return
		default:
			writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_DELETE_FAILED", "对象存储凭据删除失败", true, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "deleted": true})
}

// storageCredentialDigest 基于显示字段与密钥存在性生成幂等摘要。
// 密钥明文绝不进入摘要（与数据源密码同口径，避免持久化秘密派生哈希形成新的敏感面）。
func storageCredentialDigest(request storageCredentialWriteRequest) string {
	payload := fmt.Sprintf("%s|%s|accessKey=true|secretKey=true", strings.TrimSpace(request.DisplayName), request.Provider)
	digest := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(digest[:])
}

// CredentialDecryptor 仅供受控 Agent 秘密槽位解析使用。
// 它不映射为浏览器能力，也不向普通数据源读取路径开放明文。
type CredentialDecryptor interface {
	Decrypt(credential.Envelope) ([]byte, error)
}

// CSRFValidator is intentionally separate from authentication because a valid
// browser session alone must not authorize a state-changing request.
type CSRFValidator interface {
	ValidateCSRF(*http.Request) error
}
