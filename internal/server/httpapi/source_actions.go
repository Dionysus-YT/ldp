package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"ldp/internal/credential"
	"ldp/internal/executionbudget"
	"ldp/internal/server/identity"
	"ldp/internal/server/store"
)

func parseDataSourceConnectionTestAction(path string) (string, bool) {
	const prefix = "/api/v2/data-sources/"
	const suffix = ":test-connection"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}
	dataSourceID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	return dataSourceID, dataSourceID != "" && !strings.Contains(dataSourceID, "/")
}

// validDataSourceConnectionTestPathID 限制测试状态资源只接受不含路径语义的服务端标识。
// 这避免查询路径被误解释为节点、命令或本地文件位置。
func validDataSourceConnectionTestPathID(value string) bool {
	return validAgentPrecheckPathID(value)
}

// parseExecutionNodeEnvironmentAction 只识别固定环境检查和启用两个已登记动作。
// 路径后缀不能变成通用的 Agent 控制、远程命令或文件操作入口。
func parseExecutionNodeEnvironmentAction(path string) (string, string, bool) {
	const prefix = "/api/v2/execution-nodes/"
	for suffix, action := range map[string]string{":environment-check": "environment-check", ":enable": "enable"} {
		if strings.HasPrefix(path, prefix) && strings.HasSuffix(path, suffix) {
			nodeID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
			if nodeID != "" && !strings.Contains(nodeID, "/") {
				return nodeID, action, true
			}
		}
	}
	return "", "", false
}

// parseDataSourceStateAction 只识别已登记的启停动作，避免把路径后缀解释成通用命令。
func parseDataSourceStateAction(path string) (string, string, bool) {
	const prefix = "/api/v2/data-sources/"
	for suffix, targetState := range map[string]string{":disable": "DISABLED", ":enable": "ENABLED"} {
		if strings.HasPrefix(path, prefix) && strings.HasSuffix(path, suffix) {
			dataSourceID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
			if dataSourceID != "" && !strings.Contains(dataSourceID, "/") {
				return dataSourceID, targetState, true
			}
		}
	}
	return "", "", false
}

// parseDataSourceArchiveAction 只识别数据源的显式归档动作。
// 它不允许 DELETE 路径或任意后缀被解释为归档。
func parseDataSourceArchiveAction(path string) (string, bool) {
	const prefix = "/api/v2/data-sources/"
	const suffix = ":archive"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}
	dataSourceID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	return dataSourceID, dataSourceID != "" && !strings.Contains(dataSourceID, "/")
}

type dataSourceCreateRequest struct {
	DisplayName       string `json:"displayName"`
	Environment       string `json:"environment"`
	ConnectionKind    string `json:"connectionKind"`
	CompatibilityMode string `json:"compatibilityMode"`
	Host              string `json:"host"`
	Port              int    `json:"port"`
	ClusterName       string `json:"clusterName"`
	TenantName        string `json:"tenantName"`
	Username          string `json:"username"`
	DefaultDatabase   string `json:"defaultDatabase"`
	Password          string `json:"password"`
	// SysUser/SysPassword 是可选的 sys 凭据（参考 ODC 数据源高级设置）；
	// 两者要么同时提供（创建 SYS_PASSWORD 加密修订），要么同时为空（不配置 sys 凭据）。
	SysUser     string `json:"sysUser"`
	SysPassword string `json:"sysPassword"`
}

// dataSourceUpdateRequest 使用指针与 RawMessage 保留 PATCH 的字段存在语义。
// 密码仅用于本次加密，不能被写回请求结构或安全响应。
type dataSourceUpdateRequest struct {
	DisplayName       *string         `json:"displayName"`
	Environment       *string         `json:"environment"`
	ConnectionKind    *string         `json:"connectionKind"`
	CompatibilityMode *string         `json:"compatibilityMode"`
	Host              *string         `json:"host"`
	Port              *int            `json:"port"`
	ClusterName       *string         `json:"clusterName"`
	TenantName        *string         `json:"tenantName"`
	Username          *string         `json:"username"`
	DefaultDatabase   json.RawMessage `json:"defaultDatabase"`
	Password          *string         `json:"password"`
	// SysUser/SysPassword 是可选的 sys 凭据（参考 ODC 数据源高级设置）：
	// 缺省表示保持现状；两者同空表示清除；两者同非空表示设置/轮换。
	SysUser     *string `json:"sysUser"`
	SysPassword *string `json:"sysPassword"`
}

// normalizeDataSourceCreateRequest 只修剪非秘密结构化字段；密码原文保持原样进入短生命周期加密流程。
func normalizeDataSourceCreateRequest(request *dataSourceCreateRequest) {
	request.DisplayName = strings.TrimSpace(request.DisplayName)
	request.Environment = strings.TrimSpace(request.Environment)
	request.ConnectionKind = strings.TrimSpace(request.ConnectionKind)
	request.CompatibilityMode = strings.TrimSpace(request.CompatibilityMode)
	request.Host = strings.TrimSpace(request.Host)
	request.ClusterName = strings.TrimSpace(request.ClusterName)
	request.TenantName = strings.TrimSpace(request.TenantName)
	request.Username = strings.TrimSpace(request.Username)
	request.DefaultDatabase = strings.TrimSpace(request.DefaultDatabase)
	request.SysUser = strings.TrimSpace(request.SysUser)
}

// normalizeDataSourceUpdateRequest 保留 PATCH 字段存在语义，只修剪已提交的非秘密字段。
func normalizeDataSourceUpdateRequest(request *dataSourceUpdateRequest) {
	trim := func(value **string) {
		if *value == nil {
			return
		}
		trimmed := strings.TrimSpace(**value)
		*value = &trimmed
	}
	trim(&request.DisplayName)
	trim(&request.Environment)
	trim(&request.ConnectionKind)
	trim(&request.CompatibilityMode)
	trim(&request.Host)
	trim(&request.ClusterName)
	trim(&request.TenantName)
	trim(&request.Username)
	trim(&request.SysUser)
}

// validateDataSourceCreateRequest 把浏览器可修正的结构化字段错误绑定到表单字段。
func validateDataSourceCreateRequest(request dataSourceCreateRequest, passwordProvided, sysPasswordProvided bool) []fieldErrorResponse {
	fieldErrors := validateDataSourceWriteFields(dataSourceWritableFields{
		DisplayName:       request.DisplayName,
		Environment:       request.Environment,
		ConnectionKind:    request.ConnectionKind,
		CompatibilityMode: request.CompatibilityMode,
		Host:              request.Host,
		Port:              request.Port,
		ClusterName:       request.ClusterName,
		TenantName:        request.TenantName,
		Username:          request.Username,
		DefaultDatabase:   request.DefaultDatabase,
		SysUser:           request.SysUser,
	})
	if !passwordProvided {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "password", Code: "PASSWORD_REQUIRED", Message: "请输入数据源密码"})
	}
	if (request.SysUser == "") != !sysPasswordProvided {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "sysPassword", Code: "SYS_CREDENTIAL_REQUIRED_PAIR", Message: "sys 账号与密码必须同时提供或同时留空"})
	}
	return fieldErrors
}

// validateMergedDataSourceUpdate 校验 PATCH 合并后的最终普通字段；密码缺失仍表示保留现状。
func validateMergedDataSourceUpdate(summary store.DataSourceSummary) []fieldErrorResponse {
	return validateDataSourceWriteFields(dataSourceWritableFields{
		DisplayName:       summary.DisplayName,
		Environment:       summary.Environment,
		ConnectionKind:    summary.ConnectionKind,
		CompatibilityMode: summary.CompatibilityMode,
		Host:              summary.Host,
		Port:              summary.Port,
		ClusterName:       summary.ClusterName,
		TenantName:        summary.TenantName,
		Username:          summary.Username,
		DefaultDatabase:   summary.DefaultDatabase,
		SysUser:           summary.SysUser,
	})
}

type dataSourceWritableFields struct {
	DisplayName       string
	Environment       string
	ConnectionKind    string
	CompatibilityMode string
	Host              string
	Port              int
	ClusterName       string
	TenantName        string
	Username          string
	DefaultDatabase   string
	SysUser           string
}

func validateDataSourceWriteFields(fields dataSourceWritableFields) []fieldErrorResponse {
	fieldErrors := make([]fieldErrorResponse, 0, 8)
	if fields.DisplayName == "" || len(fields.DisplayName) > 200 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "displayName", Code: "DATA_SOURCE_NAME_INVALID", Message: "请输入不超过 200 个字符的数据源名称"})
	}
	if fields.Environment != "DEVELOPMENT" && fields.Environment != "TEST" && fields.Environment != "STAGING" && fields.Environment != "PRODUCTION" {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "environment", Code: "DATA_SOURCE_ENVIRONMENT_INVALID", Message: "请选择有效的数据源环境"})
	}
	if fields.ConnectionKind != "ODP" && fields.ConnectionKind != "OBSERVER_DIRECT" {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "connectionKind", Code: "DATA_SOURCE_CONNECTION_KIND_INVALID", Message: "请选择通过 ODP 连接或直连 OBServer"})
	}
	if fields.CompatibilityMode != "MYSQL" && fields.CompatibilityMode != "ORACLE" {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "compatibilityMode", Code: "DATA_SOURCE_COMPATIBILITY_MODE_INVALID", Message: "请选择 OceanBase MySQL 或 OceanBase Oracle"})
	}
	if fields.Host == "" || len(fields.Host) > 255 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "host", Code: "DATA_SOURCE_HOST_INVALID", Message: "请输入不超过 255 个字符的连接地址"})
	}
	if fields.Port < 1 || fields.Port > 65535 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "port", Code: "DATA_SOURCE_PORT_INVALID", Message: "SQL 端口必须是 1 到 65535 之间的整数"})
	}
	if len(fields.ClusterName) > 255 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "clusterName", Code: "DATA_SOURCE_CLUSTER_INVALID", Message: "集群名不能超过 255 个字符"})
	}
	if fields.ConnectionKind == "OBSERVER_DIRECT" && fields.ClusterName != "" {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "clusterName", Code: "DATA_SOURCE_CLUSTER_INVALID", Message: "直连 OBServer 不填写 ODP 集群名"})
	}
	if fields.TenantName == "" || len(fields.TenantName) > 255 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "tenantName", Code: "DATA_SOURCE_TENANT_INVALID", Message: "请输入不超过 255 个字符的租户名称"})
	}
	if fields.Username == "" || len(fields.Username) > 512 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "username", Code: "DATA_SOURCE_USERNAME_INVALID", Message: "请输入不超过 512 个字符的用户名"})
	}
	if len(fields.DefaultDatabase) > 512 || (fields.CompatibilityMode == "ORACLE" && fields.DefaultDatabase != "") {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "defaultDatabase", Code: "DATA_SOURCE_DEFAULT_DATABASE_INVALID", Message: "默认数据库仅适用于 MySQL 模式，且不能超过 512 个字符"})
	}
	if len(fields.SysUser) > 256 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "sysUser", Code: "DATA_SOURCE_SYS_USER_INVALID", Message: "sys 账号不能超过 256 个字符"})
	}
	return fieldErrors
}

// executionNodeWriteRequest 只接收节点管理员在注册时声明的固定本机配置。
// Agent 会在首次关联后本机复核；心跳、资源采样和检查结论仍不能由浏览器写入。
type executionNodeWriteRequest struct {
	BudgetPolicy *executionbudget.Policy `json:"budgetPolicy,omitempty"`
	DisplayName  string                  `json:"displayName"`
	Platform     string                  `json:"platform"`
	AllowedRoots []string                `json:"allowedRoots"`
	ToolHome     string                  `json:"toolHome"`
	JavaPath     string                  `json:"javaPath"`
}

// createDataSource 从不渲染或持久化密码本身。
// 幂等摘要只记录是否提供过密码，避免保留由密码派生的哈希。
func (s *Server) createDataSource(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.creator == nil || s.encryptor == nil || s.csrf == nil || s.roles == nil || strings.TrimSpace(s.keyID) == "" {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源创建依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if identity.HasRole(r.Context(), s.roles, principal, identity.RoleDataSourceAdmin) != nil {
		writeError(w, http.StatusForbidden, "ROLE_REQUIRED", "当前身份不具备数据源管理能力", false)
		return
	}
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(idempotencyKey) < 16 || len(idempotencyKey) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	var request dataSourceCreateRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	normalizeDataSourceCreateRequest(&request)
	password := []byte(request.Password)
	request.Password = ""
	defer credential.Zero(password)
	sysPassword := []byte(request.SysPassword)
	request.SysPassword = ""
	defer credential.Zero(sysPassword)
	if fieldErrors := validateDataSourceCreateRequest(request, len(password) > 0, len(sysPassword) > 0); len(fieldErrors) > 0 {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "DATA_SOURCE_FIELDS_INVALID", "数据源字段不符合要求", false, fieldErrors)
		return
	}
	if len(password) == 0 {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "PASSWORD_REQUIRED", "密码不能为空", false, []fieldErrorResponse{{Field: "password", Code: "PASSWORD_REQUIRED", Message: "密码不能为空"}})
		return
	}
	// 可选的 sys 凭据必须成对提供（参考 ODC 数据源高级设置）。
	if (request.SysUser == "") != (request.SysPassword == "") {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "SYS_CREDENTIAL_REQUIRED_PAIR", "sys 账号与密码必须同时提供或同时留空", false, []fieldErrorResponse{{Field: "sysPassword", Code: "SYS_CREDENTIAL_REQUIRED_PAIR", Message: "sys 账号与密码必须同时提供或同时留空"}})
		return
	}
	dataSourceID, credentialID, err := newOpaqueID(), newOpaqueID(), error(nil)
	if dataSourceID == "" || credentialID == "" {
		err = errors.New("generate identifier")
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true, err)
		return
	}
	// 可选的 sys 凭据加密（AAD 绑定 dataSourceID，与解密时一致）。
	var sysEnvelope *credential.Envelope
	var sysCredentialID string
	if request.SysUser != "" {
		sysCredentialID = newOpaqueID()
		if sysCredentialID == "" {
			writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
			return
		}
		encrypted, encryptErr := s.encryptor.Encrypt(s.keyID, credential.Reference{CredentialID: sysCredentialID, Revision: 1, SecretType: credential.SysPassword, DataSourceID: dataSourceID}, sysPassword)
		if encryptErr != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据安全上下文不可用", true, encryptErr)
			return
		}
		defer credential.Zero(encrypted.Nonce)
		defer credential.Zero(encrypted.Ciphertext)
		sysEnvelope = &encrypted
	}
	envelope, err := s.encryptor.Encrypt(s.keyID, credential.Reference{CredentialID: credentialID, Revision: 1, SecretType: credential.DatabasePassword, DataSourceID: dataSourceID}, password)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据安全上下文不可用", true, err)
		return
	}
	defer credential.Zero(envelope.Nonce)
	defer credential.Zero(envelope.Ciphertext)
	// 可选的 sys 凭据信封（创建时修订恒为 1）。
	var sysPasswordEnvelope *store.EncryptedDataSourcePassword
	if sysEnvelope != nil {
		sysPasswordEnvelope = &store.EncryptedDataSourcePassword{CredentialID: sysCredentialID, Revision: 1, KeyID: sysEnvelope.KeyID, Nonce: sysEnvelope.Nonce, Ciphertext: sysEnvelope.Ciphertext}
	}
	result, err := s.creator.CreateDataSource(r.Context(), store.DataSourceCreate{
		DataSourceID: dataSourceID, CredentialID: credentialID, CreatorSubjectID: principal.ID,
		DisplayName: request.DisplayName, NormalizedName: normalizeName(request.DisplayName),
		Environment: request.Environment, ConnectionKind: request.ConnectionKind, CompatibilityMode: request.CompatibilityMode,
		Host: request.Host, Port: request.Port, ClusterName: request.ClusterName, TenantName: request.TenantName, Username: request.Username, DefaultDatabase: request.DefaultDatabase,
		KeyID: envelope.KeyID, Nonce: envelope.Nonce, Ciphertext: envelope.Ciphertext,
		SysUser: request.SysUser, SysPassword: sysPasswordEnvelope,
		RequestID: requestID(w), IdempotencyKey: idempotencyKey, RequestDigest: createRequestDigest(request), CreatedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrIdempotencyConflict) {
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		return
	}
	if errors.Is(err, store.ErrDataSourceNameUnavailable) {
		writeDataSourceNameUnavailable(w)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "DATA_SOURCE_CREATE_REJECTED", "数据源字段不符合要求", false)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"requestId": requestID(w), "id": result.DataSourceID, "replayed": result.Replayed})
}

// updateDataSource 先完成对象授权与当前安全摘要读取，再合并 PATCH 字段。
// 密码轮换产生新的加密 revision；缺失密码严格表示保持现有凭据不变。
func (s *Server) updateDataSource(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID string) {
	if s.dataSource == nil || s.updater == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源更新依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的数据版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	current, err := s.dataSource.GetDataSourceSummary(r.Context(), dataSourceID)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_QUERY_UNAVAILABLE", "数据源暂时不可用", true, err)
		return
	}
	var request dataSourceUpdateRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	normalizeDataSourceUpdateRequest(&request)
	if !request.hasChanges() {
		writeError(w, http.StatusUnprocessableEntity, "UPDATE_EMPTY", "至少需要更新一个数据源字段", false)
		return
	}
	merged, err := request.merge(current)
	if err != nil {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "DATA_SOURCE_FIELDS_INVALID", "数据源字段不符合要求", false, dataSourceMergeFieldErrors(err))
		return
	}
	if fieldErrors := validateMergedDataSourceUpdate(merged); len(fieldErrors) > 0 {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "DATA_SOURCE_FIELDS_INVALID", "数据源字段不符合要求", false, fieldErrors)
		return
	}
	update := store.DataSourceUpdate{
		DataSourceID: dataSourceID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		DisplayName: merged.DisplayName, NormalizedName: normalizeName(merged.DisplayName), Environment: merged.Environment,
		ConnectionKind: merged.ConnectionKind, CompatibilityMode: merged.CompatibilityMode, Host: merged.Host,
		Port: merged.Port, ClusterName: merged.ClusterName, TenantName: merged.TenantName, Username: merged.Username, DefaultDatabase: merged.DefaultDatabase,
		SysUser:   merged.SysUser,
		RequestID: requestID(w), UpdatedAt: time.Now().UTC(),
	}
	if request.Password != nil {
		if s.credentials == nil || s.encryptor == nil || strings.TrimSpace(s.keyID) == "" {
			writeError(w, http.StatusServiceUnavailable, "CREDENTIAL_UPDATE_NOT_CONFIGURED", "当前环境尚未配置凭据轮换依赖", false)
			return
		}
		password := []byte(*request.Password)
		*request.Password = ""
		defer credential.Zero(password)
		if len(password) == 0 {
			writeErrorWithFields(w, http.StatusUnprocessableEntity, "PASSWORD_REQUIRED", "密码不能为空", false, []fieldErrorResponse{{Field: "password", Code: "PASSWORD_REQUIRED", Message: "密码不能为空"}})
			return
		}
		reference, refErr := s.credentials.GetDataSourceCredentialReference(r.Context(), dataSourceID)
		if errors.Is(refErr, store.ErrDataSourceNotFound) {
			notFound(w, r)
			return
		}
		if refErr != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_REFERENCE_UNAVAILABLE", "凭据引用暂时不可用", true, refErr)
			return
		}
		envelope, encryptErr := s.encryptor.Encrypt(s.keyID, credential.Reference{CredentialID: reference.CredentialID, Revision: reference.Revision + 1, SecretType: credential.DatabasePassword, DataSourceID: dataSourceID}, password)
		if encryptErr != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据安全上下文不可用", true, encryptErr)
			return
		}
		defer credential.Zero(envelope.Nonce)
		defer credential.Zero(envelope.Ciphertext)
		update.Password = &store.EncryptedDataSourcePassword{CredentialID: envelope.Reference.CredentialID, Revision: envelope.Reference.Revision, KeyID: envelope.KeyID, Nonce: envelope.Nonce, Ciphertext: envelope.Ciphertext}
	}
	// 可选的 sys 凭据更新（参考 ODC 数据源高级设置）：账号与密码同空表示清除，同非空表示设置/轮换。
	if request.SysUser != nil || request.SysPassword != nil {
		if s.credentials == nil || s.encryptor == nil || strings.TrimSpace(s.keyID) == "" {
			writeError(w, http.StatusServiceUnavailable, "CREDENTIAL_UPDATE_NOT_CONFIGURED", "当前环境尚未配置凭据轮换依赖", false)
			return
		}
		if merged.SysUser == "" && *request.SysPassword == "" {
			// 清除 sys 凭据：账号已由 merge 置空，仓储将 ACTIVE 的 sys 修订标记 REVOKED。
			update.ClearSysCredential = true
		} else {
			sysPassword := []byte(*request.SysPassword)
			*request.SysPassword = ""
			defer credential.Zero(sysPassword)
			if len(sysPassword) == 0 {
				writeErrorWithFields(w, http.StatusUnprocessableEntity, "PASSWORD_REQUIRED", "密码不能为空", false, []fieldErrorResponse{{Field: "sysPassword", Code: "PASSWORD_REQUIRED", Message: "密码不能为空"}})
				return
			}
			// 复用当前 sys 凭据版本以轮换，未配置过则新建凭据标识。
			sysCredentialID := current.SysCredentialID
			if sysCredentialID == "" {
				sysCredentialID = newOpaqueID()
				if sysCredentialID == "" {
					writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
					return
				}
			}
			sysEnvelope, encryptErr := s.encryptor.Encrypt(s.keyID, credential.Reference{CredentialID: sysCredentialID, Revision: current.SysCredentialRevision + 1, SecretType: credential.SysPassword, DataSourceID: dataSourceID}, sysPassword)
			if encryptErr != nil {
				writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据安全上下文不可用", true, encryptErr)
				return
			}
			defer credential.Zero(sysEnvelope.Nonce)
			defer credential.Zero(sysEnvelope.Ciphertext)
			update.SysUser = merged.SysUser
			update.SysPassword = &store.EncryptedDataSourcePassword{CredentialID: sysCredentialID, Revision: sysEnvelope.Reference.Revision, KeyID: sysEnvelope.KeyID, Nonce: sysEnvelope.Nonce, Ciphertext: sysEnvelope.Ciphertext}
		}
	}
	result, err := s.updater.UpdateDataSource(r.Context(), update)
	if errors.Is(err, store.ErrCredentialStartPending) {
		writeCredentialStartPending(w)
		return
	}
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "DATA_SOURCE_REVISION_CONFLICT", "数据源已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrDataSourceNameUnavailable) {
		writeDataSourceNameUnavailable(w)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "DATA_SOURCE_UPDATE_REJECTED", "数据源字段不符合要求", false)
		return
	}
	if refreshed, refreshErr := s.dataSource.GetDataSourceSummary(r.Context(), dataSourceID); refreshErr == nil && refreshed.Revision == result.Revision {
		writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": newDataSourceDetailResponse(refreshed, true)})
		return
	}
	current.DisplayName, current.Environment, current.ConnectionKind, current.CompatibilityMode = merged.DisplayName, merged.Environment, merged.ConnectionKind, merged.CompatibilityMode
	current.Host, current.Port, current.ClusterName, current.TenantName, current.Username, current.DefaultDatabase = merged.Host, merged.Port, merged.ClusterName, merged.TenantName, merged.Username, merged.DefaultDatabase
	current.Revision, current.CredentialRevision = result.Revision, result.CredentialRevision
	if result.ConnectionTestInvalidated {
		current.State = "DISABLED"
		current.LastTestStatus = ""
		current.LastTestedAt = nil
		current.LastTestSafeSummaryJSON = ""
	}
	// PATCH 已完成同一对象的管理范围校验，因此成功响应复用可回显业务用户名的详情投影。
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": newDataSourceDetailResponse(current, true)})
}

func (r dataSourceUpdateRequest) hasChanges() bool {
	return r.DisplayName != nil || r.Environment != nil || r.ConnectionKind != nil || r.CompatibilityMode != nil || r.Host != nil || r.Port != nil || r.ClusterName != nil || r.TenantName != nil || r.Username != nil || r.DefaultDatabase != nil || r.Password != nil || r.SysUser != nil || r.SysPassword != nil
}

func (r dataSourceUpdateRequest) merge(current store.DataSourceSummary) (store.DataSourceSummary, error) {
	merged := current
	if r.DisplayName != nil {
		merged.DisplayName = *r.DisplayName
	}
	if r.Environment != nil {
		merged.Environment = *r.Environment
	}
	if r.ConnectionKind != nil {
		merged.ConnectionKind = *r.ConnectionKind
	}
	if r.CompatibilityMode != nil {
		merged.CompatibilityMode = *r.CompatibilityMode
	}
	if r.Host != nil {
		merged.Host = *r.Host
	}
	if r.Port != nil {
		merged.Port = *r.Port
	}
	if r.ClusterName != nil {
		merged.ClusterName = *r.ClusterName
	}
	if r.TenantName != nil {
		merged.TenantName = *r.TenantName
	}
	if r.Username != nil {
		merged.Username = *r.Username
	}
	if r.DefaultDatabase != nil {
		var value *string
		if err := json.Unmarshal(r.DefaultDatabase, &value); err != nil {
			return store.DataSourceSummary{}, errors.New("default database must be string or null")
		}
		if value == nil {
			merged.DefaultDatabase = ""
		} else {
			merged.DefaultDatabase = *value
		}
	}
	// 可选的 sys 凭据（参考 ODC 数据源高级设置）：账号与密码必须同时更新；合并后的账号空值表示清除。
	if (r.SysUser == nil) != (r.SysPassword == nil) {
		return store.DataSourceSummary{}, errors.New("sys credential must be updated as a pair")
	}
	if r.SysUser != nil {
		merged.SysUser = strings.TrimSpace(*r.SysUser)
	}
	return merged, nil
}

func dataSourceMergeFieldErrors(err error) []fieldErrorResponse {
	if err != nil && strings.Contains(err.Error(), "default database") {
		return []fieldErrorResponse{{Field: "defaultDatabase", Code: "DATA_SOURCE_DEFAULT_DATABASE_INVALID", Message: "默认数据库必须是字符串或 null"}}
	}
	return []fieldErrorResponse{{Field: "sysPassword", Code: "SYS_CREDENTIAL_REQUIRED_PAIR", Message: "sys 账号与密码必须同时提供或同时留空"}}
}

// changeDataSourceState 执行幂等的启停动作。对象授权先于存储读取，
// 因此无权主体无法通过状态接口枚举数据源是否存在。
func (s *Server) changeDataSourceState(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID, targetState string) {
	if s.stateChanger == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源状态依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的数据版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	result, err := s.stateChanger.ChangeDataSourceState(r.Context(), store.DataSourceStateChange{
		DataSourceID: dataSourceID, ActorSubjectID: principal.ID, TargetState: targetState, ExpectedRevision: expectedRevision,
		RequestID: requestID(w), ChangedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusConflict, "DATA_SOURCE_STATE_CONFLICT", "数据源状态已发生变化，请刷新后重试", true)
		return
	}
	if errors.Is(err, store.ErrDataSourceConnectionTestRequired) {
		writeError(w, http.StatusUnprocessableEntity, "DATA_SOURCE_CONNECTION_TEST_REQUIRED", "当前连接配置尚未通过基础连接测试，不能启用", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_STATE_UNAVAILABLE", "数据源状态暂时不可用", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "id": dataSourceID, "state": result.State,
		"revision": result.Revision, "replayed": result.Replayed,
	})
}

// deleteDataSource 只执行永久删除；历史引用会在事务内再次核验并返回当前资格冲突。
// 调用方如需保留引用历史，必须明确请求 archiveDataSource。
func (s *Server) deleteDataSource(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID string) {
	if s.deleter == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源删除依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的数据版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	result, err := s.deleter.DeleteDataSource(r.Context(), store.DataSourceDeletion{
		DataSourceID: dataSourceID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		RequestID: requestID(w), DeletedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "DATA_SOURCE_REVISION_CONFLICT", "数据源已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrDataSourceDeleteIneligible) {
		s.writeDataSourceLifecycleConflict(w, r, dataSourceID, "DATA_SOURCE_DELETE_INELIGIBLE", "数据源存在未完成或状态待核对的任务，请等待任务结束后删除")
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_DELETE_UNAVAILABLE", "数据源删除暂时不可用", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "id": dataSourceID, "outcome": result.Outcome, "revision": result.Revision,
	})
}

// archiveDataSource 只执行显式归档；无历史引用时拒绝，不能将归档变成隐藏的软删除。
func (s *Server) archiveDataSource(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID string) {
	if s.deleter == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源归档依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的数据版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	result, err := s.deleter.ArchiveDataSource(r.Context(), store.DataSourceArchive{
		DataSourceID: dataSourceID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		RequestID: requestID(w), ArchivedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "DATA_SOURCE_REVISION_CONFLICT", "数据源已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrDataSourceArchiveIneligible) {
		s.writeDataSourceLifecycleConflict(w, r, dataSourceID, "DATA_SOURCE_ARCHIVE_INELIGIBLE", "数据源没有需要保留的历史引用，请永久删除")
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_ARCHIVE_UNAVAILABLE", "数据源归档暂时不可用", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "id": dataSourceID, "outcome": result.Outcome, "revision": result.Revision,
	})
}

// writeDataSourceLifecycleConflict 返回已获管理范围主体的最新动作资格。
// 资格不包含历史对象标识，浏览器必须刷新列表而非用旧投影重试。
func (s *Server) writeDataSourceLifecycleConflict(w http.ResponseWriter, r *http.Request, dataSourceID, code string, message safeErrorMessage) {
	if s.dataSource == nil {
		writeError(w, http.StatusConflict, code, message, false)
		return
	}
	summary, err := s.dataSource.GetDataSourceSummary(r.Context(), dataSourceID)
	if err != nil {
		writeError(w, http.StatusConflict, code, message, false)
		return
	}
	setHTTPFailure(w, code, message, false, nil)
	writeJSON(w, http.StatusConflict, map[string]any{
		"requestId": requestID(w), "code": code, "message": message, "retryable": false,
		"fieldErrors": []fieldErrorResponse{}, "safeDetails": map[string]any{},
		"lifecycleEligibility": newDataSourceLifecycleEligibilityResponse(summary.LifecycleEligibility),
	})
}

// dataSourceConnectionTestRequest 只允许浏览器选择一个已授权节点。
// 连接地址、用户名、密码、URL、命令和任意 SQL 都不能通过该请求进入 Agent 协议。
type dataSourceConnectionTestRequest struct {
	NodeID string `json:"nodeId"`
}

// testDataSourceConnection 在短事务中冻结一次节点绑定的测试意图。
// 服务端只做授权、版本、幂等与租约协调，绝不在此路径连接数据库或读取明文凭据。
func (s *Server) testDataSourceConnection(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID string) {
	if s.connectionTests == nil || s.authorizer == nil || s.csrf == nil || s.connectionTestTTL <= 0 || s.heartbeatTTL <= 0 {
		writeError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_UNAVAILABLE", "当前环境尚未配置节点侧连接测试", true)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的数据版本号", false)
		return
	}
	var request dataSourceConnectionTestRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	request.NodeID = strings.TrimSpace(request.NodeID)
	if !validDataSourceConnectionTestPathID(request.NodeID) {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "AGENT_CONNECTION_TEST_FIELDS_INVALID", "连接测试节点不可用", false, []fieldErrorResponse{{Field: "nodeId", Code: "CONNECTION_TEST_NODE_REQUIRED", Message: "请选择一个可用的执行节点"}})
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, request.NodeID) != nil {
		notFound(w, r)
		return
	}
	connectionTestID := newOpaqueID()
	if connectionTestID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	result, err := s.connectionTests.RequestDataSourceConnectionTest(r.Context(), store.DataSourceConnectionTestCreate{
		ConnectionTestID: connectionTestID, DataSourceID: dataSourceID, CreatorSubjectID: principal.ID,
		ExpectedDataSourceRevision: expectedRevision, NodeID: request.NodeID, VerificationSource: "AGENT_JDBC",
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: dataSourceConnectionTestCreateDigest(dataSourceID, expectedRevision, request.NodeID),
		CreatedAt: now, HeartbeatFreshAfter: now.Add(-heartbeatTTL), ValidUntil: now.Add(s.connectionTestTTL),
	})
	if errors.Is(err, store.ErrDataSourceNotFound) || errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "DATA_SOURCE_REVISION_CONFLICT", "数据源已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrIdempotencyConflict) {
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		return
	}
	if errors.Is(err, store.ErrDataSourceConnectionTestInvalid) || errors.Is(err, store.ErrDataSourceConnectionTestLeaseRejected) {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "AGENT_CONNECTION_TEST_NODE_UNAVAILABLE", "所选执行节点当前无法接收连接测试", false, []fieldErrorResponse{{Field: "nodeId", Code: "CONNECTION_TEST_NODE_UNAVAILABLE", Message: "请选择已关联且在线的空闲执行节点"}})
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_UNAVAILABLE", "当前无法创建节点侧连接测试", true, err)
		return
	}
	run, err := s.connectionTests.GetDataSourceConnectionTestRun(r.Context(), result.ConnectionTestID)
	if err != nil || run.DataSourceID != dataSourceID || run.NodeID != request.NodeID {
		writeDependencyError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_UNAVAILABLE", "当前无法核对连接测试状态", true, err)
		return
	}
	status := http.StatusAccepted
	if result.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "item": newDataSourceConnectionTestResponse(run), "replayed": result.Replayed})
}

// getDataSourceConnectionTest 仅返回当前数据源范围内的无秘密测试投影。
// 单节点结果不会经此接口推导其他节点、对象权限、性能或导出任务可行性。
func (s *Server) getDataSourceConnectionTest(w http.ResponseWriter, r *http.Request, principal identity.Principal, connectionTestID string) {
	if s.connectionTests == nil || s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_UNAVAILABLE", "当前环境尚未配置节点侧连接测试", true)
		return
	}
	run, err := s.connectionTests.GetDataSourceConnectionTestRun(r.Context(), connectionTestID)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_UNAVAILABLE", "当前无法读取连接测试状态", true, err)
		return
	}
	if run.OperationKind != "" && run.OperationKind != "CONNECTION_TEST" {
		notFound(w, r)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceRead, run.DataSourceID) != nil {
		notFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": newDataSourceConnectionTestResponse(run)})
}

func dataSourceConnectionTestCreateDigest(dataSourceID string, revision int64, nodeID string) string {
	payload := fmt.Sprintf("%s|%d|%s|DATA_SOURCE_CONNECTION_TEST", dataSourceID, revision, nodeID)
	digest := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(digest[:])
}

// getDataSource 先验证读取范围，再将不存在与超出读取范围统一映射为 404。
// 业务用户名只有在同一对象的管理范围已确认时才会进入详情投影。
func (s *Server) getDataSource(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID string) {
	if s.dataSource == nil || s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源 API 依赖", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceRead, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	// 读取范围不能推定为管理范围。拒绝或无法确认管理范围时失败关闭为不回显用户名。
	includeUsername := identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) == nil
	summary, err := s.dataSource.GetDataSourceSummary(r.Context(), dataSourceID)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_QUERY_UNAVAILABLE", "数据源暂时不可用", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": newDataSourceDetailResponse(summary, includeUsername)})
}

// listDataSources 先按对象读取范围过滤，避免通过条目或总数发现无权数据源。
// 已授权列表只额外返回拆分保存的普通业务用户名，不返回 sys、组合身份或任何凭据材料。
func (s *Server) listDataSources(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.dataSource == nil || s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源 API 依赖", false)
		return
	}
	summaries, err := s.dataSource.ListDataSourceSummaries(r.Context())
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_QUERY_UNAVAILABLE", "数据源暂时不可用", true, err)
		return
	}
	items := make([]dataSourceListResponse, 0, len(summaries))
	for _, summary := range summaries {
		if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceRead, summary.DataSourceID) != nil {
			continue
		}
		includeLifecycleEligibility := identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, summary.DataSourceID) == nil
		items = append(items, newDataSourceListResponse(summary, includeLifecycleEligibility))
	}
	if len(r.URL.Query()) > 0 {
		page, next, total, err := dataSourcePage(items, r.URL.Query(), principal.ID)
		if err != nil {
			writeError(w, http.StatusBadRequest, "DATA_SOURCE_QUERY_INVALID", "数据源筛选或游标无效", false)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": page, "nextCursor": next, "total": total})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

func newDataSourceLifecycleActionEligibilityResponse(eligibility store.DataSourceLifecycleActionEligibility) dataSourceLifecycleActionEligibilityResponse {
	return dataSourceLifecycleActionEligibilityResponse{
		Allowed: eligibility.Allowed, ReasonCode: eligibility.ReasonCode,
		Reason: eligibility.Reason, ReferenceCount: eligibility.ReferenceCount,
	}
}

// newDataSourceListResponse 构造已授权列表的普通业务用户名投影。
// 它绝不拼接租户或集群后缀，也不复制 sys 账号或任何凭据材料。
func newDataSourceListResponse(summary store.DataSourceSummary, includeLifecycleEligibility bool) dataSourceListResponse {
	return dataSourceListResponse{
		dataSourceResponse: newDataSourceResponse(summary, includeLifecycleEligibility),
		Username:           summary.Username,
	}
}

// newDataSourceDetailResponse 在已完成对象范围校验后构造详情投影。
// 该函数只复制拆分保存的业务用户名，绝不组装或返回 sys/租户/集群组合身份。
func newDataSourceDetailResponse(summary store.DataSourceSummary, includeManagementProjection bool) dataSourceDetailResponse {
	response := dataSourceDetailResponse{dataSourceResponse: newDataSourceResponse(summary, includeManagementProjection)}
	if includeManagementProjection {
		response.Username = summary.Username
	}
	return response
}

// newDataSourceConnectionTestResponse 固定限制 G2 合成结果的含义。
// 只有已受控配置的 Agent JDBC 终态才会标为真实连接事实，且仍只代表返回的单个节点。
func newDataSourceConnectionTestResponse(run store.DataSourceConnectionTestRun) dataSourceConnectionTestResponse {
	response := dataSourceConnectionTestResponse{
		ID: run.ConnectionTestID, DataSourceID: run.DataSourceID, NodeID: run.NodeID,
		NodeFactsRevision: run.NodeFactsRevision, Status: run.Status, Code: run.ResultCode,
		VerificationSource: run.VerificationSource, CreatedAt: run.CreatedAt.UTC().Format(time.RFC3339Nano),
		RealConnectionVerified:  run.VerificationSource == "AGENT_JDBC" && run.Status == "SUCCEEDED",
		SysCredentialConfigured: run.SysCredentialRevision > 0,
		SysVerificationStatus:   run.SysVerificationStatus, SysResultCode: run.SysResultCode,
	}
	if !run.CompletedAt.IsZero() {
		response.CompletedAt = run.CompletedAt.UTC().Format(time.RFC3339Nano)
	}
	return response
}

func writeCredentialStartPending(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "CREDENTIAL_START_PENDING", "有任务已申请凭据，启动状态尚未确认。请在核对完成后重试轮换。", true)
}
