package controlplane

import (
	"encoding/json"
	"errors"
	"strings"

	"ob-data-orch/internal/exportdomain"
	"ob-data-orch/internal/store"
)

// exportDraftWriteRequest 接受浏览器导出草稿写入，支持 v5 扁平结构与 v6 泛化配置两种版本。
// v5 继续固定首条切片的单表 CSV 输入；v6 只接受嵌套 config 对象，两者字段不得混用。
type exportDraftWriteRequest struct {
	ConfigVersion string              `json:"configVersion,omitempty"`
	DraftState    string              `json:"draftState,omitempty"`
	DataSourceID  string              `json:"dataSourceId"`
	NodeID        string              `json:"nodeId"`
	Database      string              `json:"database"`
	Table         string              `json:"table"`
	Format        string              `json:"format"`
	FilePath      string              `json:"filePath"`
	LogPath       string              `json:"logPath"`
	SkipCheckDir  bool                `json:"skipCheckDir"`
	Config        *store.ExportConfig `json:"config,omitempty"`
}

// exportDraftV5Config 是 v5 草稿持久化的扁平结构，必须与首条切片保持字节级一致，
// 以兼容存量草稿、预检查上下文解析与幂等摘要。
type exportDraftV5Config struct {
	DataSourceID string `json:"dataSourceId"`
	NodeID       string `json:"nodeId"`
	Database     string `json:"database"`
	Table        string `json:"table"`
	Format       string `json:"format"`
	FilePath     string `json:"filePath"`
	LogPath      string `json:"logPath"`
	SkipCheckDir bool   `json:"skipCheckDir"`
}

// storedDraftConfigV6 是 v6 草稿持久化的标准文档：同时内嵌扁平投影键与泛化配置。
// 扁平键供预检查上下文与任务投影使用，不能作为额外命令输入来源。
// Table 存逗号连接的对象清单（ALL 为空），Format 按内容与数据格式投影。
type storedDraftConfigV6 struct {
	ConfigVersion string              `json:"configVersion"`
	DraftState    string              `json:"draftState,omitempty"`
	DataSourceID  string              `json:"dataSourceId"`
	NodeID        string              `json:"nodeId"`
	Database      string              `json:"database"`
	ScopeKind     string              `json:"scopeKind"`
	Table         string              `json:"table"`
	ContentKind   string              `json:"contentKind"`
	Format        string              `json:"format"`
	FilePath      string              `json:"filePath"`
	LogPath       string              `json:"logPath"`
	SkipCheckDir  bool                `json:"skipCheckDir"`
	Config        *store.ExportConfig `json:"config"`
}

// normalizedExportDraft 保留控制面旧名称，实际模型归属 exportdomain，避免 HTTP 适配层重新定义领域事实。
type normalizedExportDraft = exportdomain.Draft

// draftCapability 按归一结果推导泛化能力版本。
// DATA_ONLY 按数据格式选择能力；结构与数据组合按 CSV/CUT/SQL 选择独立能力。
func draftCapability(n normalizedExportDraft) string {
	return exportdomain.CapabilityFor(n.ContentKind, n.Format)
}

// draftDisplayFormat 返回快照与摘要投影使用的格式标识。
// DDL_ONLY 无数据格式；DDL_AND_DATA 与 DATA_ONLY 按实际数据格式投影。
func draftDisplayFormat(contentKind, format string) string {
	return exportdomain.DisplayFormat(contentKind, format)
}

// draftStructuredColumns 是 v6 草稿七个结构化子配置列的序列化结果。
type draftStructuredColumns struct {
	ObjectScopeJSON       string
	ContentSelectionJSON  string
	DataFormatJSON        string
	OutputConfigJSON      string
	PerformanceConfigJSON string
	FilterConfigJSON      string
	DDLBehaviorJSON       string
}

// validateDraftVersionRouting 校验写入请求的版本路由规则，违反即 400 失败关闭。
// configVersion 缺省视为 v5；v5 不得携带 config，v6 不得携带扁平字段。
func validateDraftVersionRouting(request exportDraftWriteRequest) error {
	if request.DraftState != "" && (request.ConfigVersion != "v6" || request.DraftState != "EDITING" && request.DraftState != "READY") {
		return errors.New("导出草稿阶段无效")
	}
	switch request.ConfigVersion {
	case "", "v5":
		if request.Config != nil {
			return errors.New("v5 export draft must not carry generalized config")
		}
		return nil
	case "v6":
		if request.Config == nil {
			return errors.New("v6 export draft requires generalized config")
		}
		if request.Database != "" || request.Table != "" || request.Format != "" || request.FilePath != "" || request.LogPath != "" || request.SkipCheckDir {
			return errors.New("v6 export draft must not carry flat fields")
		}
		return nil
	default:
		return errors.New("export draft config version is unsupported")
	}
}

// normalizeExportDraftRequest 把已通过版本路由校验的写入请求归一为命令生成输入。
// v6 配置必须严格落在已验证能力矩阵内，超出范围即失败关闭。
func normalizeExportDraftRequest(request exportDraftWriteRequest) (normalizedExportDraft, error) {
	if request.ConfigVersion == "v6" {
		return exportdomain.NormalizeConfig(request.Config, request.DataSourceID, request.NodeID)
	}
	return normalizedExportDraft{
		DataSourceID: request.DataSourceID, NodeID: request.NodeID,
		Database: request.Database, ScopeKind: "SPECIFIED", ObjectType: "TABLE", Objects: []string{request.Table},
		ContentKind: "DATA_ONLY", Format: request.Format,
		FilePath: request.FilePath, LogPath: request.LogPath, SkipCheckDir: request.SkipCheckDir,
	}, nil
}

// draftNormalized 按草稿 config_version 重建归一化生成输入。
// v5 草稿按扁平结构解析，v6 标准文档必须含完整扁平投影键，缺失或不匹配即失败关闭。
func draftNormalized(draft store.ExportDraft) (normalizedExportDraft, error) {
	if draft.CapabilityVersion == store.ExportEditingCapabilityVersion {
		return normalizedExportDraft{}, errors.New("导出草稿尚未完成配置")
	}
	switch draft.ConfigVersion {
	case "v5":
		var request exportDraftWriteRequest
		if err := json.Unmarshal([]byte(draft.ConfigJSON), &request); err != nil || request.Config != nil {
			return normalizedExportDraft{}, errors.New("v5 draft configuration is unreadable")
		}
		return normalizedExportDraft{
			DataSourceID: request.DataSourceID, NodeID: request.NodeID,
			Database: request.Database, ScopeKind: "SPECIFIED", ObjectType: "TABLE", Objects: []string{request.Table},
			ContentKind: "DATA_ONLY", Format: request.Format,
			FilePath: request.FilePath, LogPath: request.LogPath, SkipCheckDir: request.SkipCheckDir,
		}, nil
	case "v6":
		var stored storedDraftConfigV6
		if err := json.Unmarshal([]byte(draft.ConfigJSON), &stored); err != nil ||
			stored.ConfigVersion != "v6" || stored.DataSourceID != draft.DataSourceID || stored.NodeID != draft.NodeID || stored.Config == nil {
			return normalizedExportDraft{}, errors.New("v6 draft configuration is unreadable")
		}
		// 嵌套泛化配置必须重新通过能力矩阵校验，并与扁平投影键逐项一致；
		// 数据损坏或语义冲突时失败关闭，不得只按扁平字段执行却冻结矛盾的 v2 快照。
		nested, err := exportdomain.NormalizeConfig(stored.Config, draft.DataSourceID, draft.NodeID)
		if err != nil {
			return normalizedExportDraft{}, errors.New("v6 draft nested configuration is inconsistent")
		}
		if stored.Database != nested.Database || stored.ScopeKind != nested.ScopeKind ||
			stored.Table != strings.Join(nested.Objects, ",") || stored.ContentKind != nested.ContentKind ||
			stored.Format != draftDisplayFormat(nested.ContentKind, nested.Format) ||
			stored.FilePath != nested.FilePath || stored.LogPath != nested.LogPath || stored.SkipCheckDir != nested.SkipCheckDir {
			return normalizedExportDraft{}, errors.New("v6 draft flat projection is inconsistent")
		}
		return nested, nil
	default:
		return normalizedExportDraft{}, errors.New("draft config version is unsupported")
	}
}

// buildDraftPersistence 按版本生成持久化 config_json 与结构化列。
// v5 输出与首条切片字节级一致；v6 输出标准文档并序列化子配置。
func buildDraftPersistence(request exportDraftWriteRequest, normalized normalizedExportDraft) (string, string, draftStructuredColumns, error) {
	if request.ConfigVersion == "v6" {
		stored := storedDraftConfigV6{
			ConfigVersion: "v6", DataSourceID: request.DataSourceID, NodeID: request.NodeID,
			Database: normalized.Database, ScopeKind: normalized.ScopeKind,
			Table: strings.Join(normalized.Objects, ","), ContentKind: normalized.ContentKind,
			Format:   draftDisplayFormat(normalized.ContentKind, normalized.Format),
			FilePath: normalized.FilePath, LogPath: normalized.LogPath, SkipCheckDir: normalized.SkipCheckDir,
			Config: request.Config,
		}
		raw, err := json.Marshal(stored)
		if err != nil {
			return "", "", draftStructuredColumns{}, err
		}
		structured, err := marshalDraftStructuredColumns(request.Config)
		if err != nil {
			return "", "", draftStructuredColumns{}, err
		}
		return "v6", string(raw), structured, nil
	}
	raw, err := json.Marshal(exportDraftV5Config{
		DataSourceID: request.DataSourceID, NodeID: request.NodeID,
		Database: request.Database, Table: request.Table, Format: request.Format,
		FilePath: request.FilePath, LogPath: request.LogPath, SkipCheckDir: request.SkipCheckDir,
	})
	if err != nil {
		return "", "", draftStructuredColumns{}, err
	}
	return "v5", string(raw), draftStructuredColumns{}, nil
}

// marshalDraftStructuredColumns 将 v6 泛化配置的七个子结构分别序列化为结构化列值。
func marshalDraftStructuredColumns(config *store.ExportConfig) (draftStructuredColumns, error) {
	var columns draftStructuredColumns
	pairs := []struct {
		target *string
		value  any
	}{
		{&columns.ObjectScopeJSON, config.ObjectScope},
		{&columns.ContentSelectionJSON, config.ContentSelection},
		{&columns.DataFormatJSON, config.DataFormat},
		{&columns.OutputConfigJSON, config.OutputConfig},
		{&columns.PerformanceConfigJSON, config.PerformanceConfig},
		{&columns.FilterConfigJSON, config.FilterConfig},
		{&columns.DDLBehaviorJSON, config.DDLBehavior},
	}
	for _, pair := range pairs {
		raw, err := json.Marshal(pair.value)
		if err != nil {
			return draftStructuredColumns{}, err
		}
		*pair.target = string(raw)
	}
	return columns, nil
}

func draftResponse(draft store.ExportDraft) map[string]any {
	response := map[string]any{"id": draft.DraftID, "dataSourceId": draft.DataSourceID, "nodeId": draft.NodeID, "revision": draft.Revision, "toolVersion": draft.ToolVersion, "metadataVersion": draft.MetadataVersion, "capabilityVersion": draft.CapabilityVersion, "configVersion": draft.ConfigVersion, "config": json.RawMessage(draft.ConfigJSON), "configFingerprint": draft.ConfigFingerprint, "invalidation": json.RawMessage(draft.InvalidationJSON)}
	response["draftState"] = "READY"
	if draft.CapabilityVersion == store.ExportEditingCapabilityVersion {
		response["draftState"] = "EDITING"
	}
	if draft.SourceTaskID != "" {
		response["sourceTaskId"] = draft.SourceTaskID
		response["sourceDerivation"] = draft.SourceDerivation
	}
	if draft.SubmittedTaskID != "" {
		response["submittedTaskId"] = draft.SubmittedTaskID
	}
	return response
}
