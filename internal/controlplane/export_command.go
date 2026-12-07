package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"ob-data-orch/internal/commandgen"
	"ob-data-orch/internal/exportdomain"
	"ob-data-orch/internal/outputpath"
	"ob-data-orch/internal/store"
)

const (
	exportMetadataV5               = "obdumper-4.3.5-slice-v5"
	exportMetadataV6               = "obdumper-4.3.5-slice-v6"
	exportMetadataV7               = "obdumper-4.3.5-slice-v7"
	exportMetadataObjectSelection  = "obdumper-4.3.5-slice-v8-object-selection"
	exportMetadataCombinedObjects  = "obdumper-4.3.5-slice-v9-combined-object-selection"
	exportMetadataDDLTextFormats   = "obdumper-4.3.5-slice-v10-ddl-text-formats"
	exportMetadataExpertParameters = "obdumper-4.3.5-slice-v11-expert-parameters"
	exportMetadataSchemaBoolean    = "obdumper-4.3.5-slice-v12-schema-boolean"
	exportMetadataOracleObjects    = "obdumper-4.3.5-slice-v13-oracle-objects"
)

// errGeneralizedGeneratorUnavailable 表示泛化能力请求缺少对应的生成器依赖，必须失败关闭。
var errGeneralizedGeneratorUnavailable = errors.New("generalized export generator is not configured")

// exportCommandVersion 区分新写入的版本选型与按持久化版本复算。
type exportCommandVersion struct {
	selectCurrent  bool
	frozenMetadata string
}

// generateNewExportDraft 为尚未冻结版本的草稿选择适用的参数目录。
func (s *Server) generateNewExportDraft(ctx context.Context, input normalizedExportDraft) (commandgen.Result, store.DataSourceSummary, ExecutionNodeFact, error) {
	return s.generateExportCommand(ctx, input, exportCommandVersion{selectCurrent: true})
}

// replayFrozenExportDraft 按指定目录复算命令；预检与提交指纹依赖该版本。
func (s *Server) replayFrozenExportDraft(ctx context.Context, input normalizedExportDraft, metadataVersion string) (commandgen.Result, store.DataSourceSummary, ExecutionNodeFact, error) {
	return s.generateExportCommand(ctx, input, exportCommandVersion{frozenMetadata: metadataVersion})
}

func (s *Server) generateExportCommand(ctx context.Context, input normalizedExportDraft, version exportCommandVersion) (commandgen.Result, store.DataSourceSummary, ExecutionNodeFact, error) {
	if err := s.authorizeExpertConfiguration(ctx, input.NeedsExpertMetadata()); err != nil {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, err
	}
	if input.DataSourceID == "" || input.NodeID == "" || input.Database == "" || input.FilePath == "" || (input.ScopeKind == "SPECIFIED" && len(input.Objects) == 0) {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, errors.New("export draft fields are incomplete")
	}
	source, err := s.dataSource.GetDataSourceSummary(ctx, input.DataSourceID)
	if err != nil {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, err
	}
	if source.State != "ENABLED" || source.LastTestStatus != "SUCCEEDED" || !store.ValidLocalConnectionKind(source.ConnectionKind, source.ClusterName) {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, errors.New("export data source is not eligible")
	}
	if err := exportdomain.ValidateObjectCompatibility(input, source.CompatibilityMode); err != nil {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, err
	}
	if input.ScopeKind == "QUERY_RESULT" {
		if input.QueryResultLimit == nil {
			return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, errors.New("export query result row limit is missing")
		}
		query, queryErr := exportdomain.WrapResultQuery(source.CompatibilityMode, input.QuerySql, *input.QueryResultLimit)
		if queryErr != nil {
			return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, queryErr
		}
		input.QuerySql = query
	}
	// 闪回时间点仅适用于 Oracle 兼容模式（EX-F079），MySQL 模式失败关闭。
	if input.FlashbackTimestamp != "" && source.CompatibilityMode != "ORACLE" {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, errors.New("flashback timestamp requires oracle compatibility mode")
	}
	if input.FetchSize != nil && source.CompatibilityMode != "ORACLE" {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, errors.New("fetch size requires oracle compatibility mode")
	}
	if err := exportdomain.ValidateExpertCompatibility(input, source.CompatibilityMode, source.SysCredentialID != "" && source.SysCredentialRevision > 0 && source.SysUser != ""); err != nil {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, err
	}
	node, err := s.nodes.GetExecutionNodeFact(ctx, input.NodeID)
	if err != nil {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, err
	}
	// EX-I6 对象存储（2026-08-07）：本地输出要求节点平台绝对路径；
	// 对象存储输出只接受归一化阶段已校验的受控 URI，日志路径仍为节点本地路径。
	if (input.OutputKind == "" || input.OutputKind == "LOCAL") && !outputpath.IsExportOutputPath(string(node.Platform), input.FilePath) {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, errors.New("export output path is invalid")
	}
	if input.LogPath != "" && !outputpath.IsExportOutputPath(string(node.Platform), input.LogPath) {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, errors.New("export log path is invalid")
	}
	credentialReference, err := s.credentials.GetDataSourceCredentialReference(ctx, input.DataSourceID)
	if err != nil {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, err
	}
	commandUsername, ok := store.PrivateODPCommandIdentity(source.Username, source.TenantName, source.ClusterName)
	if !ok {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, errors.New("local export command identity is invalid")
	}
	connectionFields := []commandgen.FieldInput{
		{Name: "--host", Source: commandgen.SourceDataSource, Value: commandgen.Value{Kind: commandgen.ValueString, String: source.Host}}, {Name: "--port", Source: commandgen.SourceDataSource, Value: commandgen.Value{Kind: commandgen.ValueInteger, Integer: int64(source.Port)}}, {Name: "--user", Source: commandgen.SourceDataSource, Value: commandgen.Value{Kind: commandgen.ValueString, String: commandUsername}}, {Name: "--password", Source: commandgen.SourceSecurity, Value: commandgen.Value{Kind: commandgen.ValueSecretReference, Secret: &commandgen.CredentialReference{CredentialID: credentialReference.CredentialID, Revision: credentialReference.Revision}}}, {Name: "--database", Source: commandgen.SourceUser, Value: commandgen.Value{Kind: commandgen.ValueString, String: input.Database}},
	}
	if input.AddExtraMessage {
		connectionFields = append(connectionFields,
			commandgen.FieldInput{Name: "--sys-user", Source: commandgen.SourceSecurity, Value: commandgen.Value{Kind: commandgen.ValueString, String: source.SysUser}},
			commandgen.FieldInput{Name: "--sys-password", Source: commandgen.SourceSecurity, Value: commandgen.Value{Kind: commandgen.ValueSecretReference, Secret: &commandgen.CredentialReference{CredentialID: source.SysCredentialID, Revision: source.SysCredentialRevision}}},
		)
	}
	requestBase := commandgen.Request{Tool: "OBDUMPER", ToolVersion: "4.3.5-RELEASE", ConnectionKind: commandgen.ConnectionKind(source.ConnectionKind), DataSourceFactVersion: fmt.Sprintf("ds-rev-%d", source.Revision), NodeFactVersion: node.FactsVersion, TargetPlatform: node.Platform, OutputKind: input.OutputKind}
	metadataVersion := version.frozenMetadata
	if version.selectCurrent {
		metadataVersion = selectNewExportMetadata(input, source.CompatibilityMode)
	}
	// 冻结单表 CSV 形状继续使用 v5 元数据与已验证能力，保证指纹与 argv 逐字节不变。
	if input.IsFrozenSingleTableCSV() && metadataVersion == exportMetadataV5 {
		fields := append(append([]commandgen.FieldInput(nil), connectionFields...),
			commandgen.FieldInput{Name: "--table", Source: commandgen.SourceUser, Value: commandgen.Value{Kind: commandgen.ValueString, String: input.Objects[0]}},
			commandgen.FieldInput{Name: "--csv", Source: commandgen.SourceFormat, Value: commandgen.Value{Kind: commandgen.ValueBoolean, Boolean: true}},
			commandgen.FieldInput{Name: "--file-path", Source: commandgen.SourceUser, Value: commandgen.Value{Kind: commandgen.ValueString, String: input.FilePath}},
		)
		// 空日志路径保持 OBDUMPER 默认行为；显式路径才进入冻结 argv 与 Agent 预检查。
		if input.LogPath != "" {
			fields = append(fields, commandgen.FieldInput{Name: "--log-path", Source: commandgen.SourceUser, Value: commandgen.Value{Kind: commandgen.ValueString, String: input.LogPath}})
		}
		fields = append(fields, commandgen.FieldInput{Name: "--skip-check-dir", Source: commandgen.SourceUser, Value: commandgen.Value{Kind: commandgen.ValueBoolean, Boolean: input.SkipCheckDir}})
		requestBase.MetadataVersion = exportMetadataV5
		requestBase.CapabilityVersion = "export-odp-single-table-csv-v1"
		requestBase.Fields = fields
		result, err := s.generator.Generate(requestBase)
		return result, source, node, err
	}
	if s.generalGenerator == nil {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, errGeneralizedGeneratorUnavailable
	}
	if metadataVersion == exportMetadataSchemaBoolean {
		input, err = input.ResolveSchemaStrategy(source.CompatibilityMode)
		if err != nil {
			return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, err
		}
	}
	generalizedFields, err := exportdomain.BuildGeneralizedFields(input)
	if err != nil {
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, err
	}
	fields := append(append([]commandgen.FieldInput(nil), connectionFields...), generalizedFields...)
	switch metadataVersion {
	case exportMetadataV6, exportMetadataV7, exportMetadataObjectSelection, exportMetadataCombinedObjects,
		exportMetadataDDLTextFormats, exportMetadataExpertParameters, exportMetadataSchemaBoolean, exportMetadataOracleObjects:
		requestBase.MetadataVersion = metadataVersion
	default:
		return commandgen.Result{}, store.DataSourceSummary{}, ExecutionNodeFact{}, errors.New("export draft metadata version is unsupported")
	}
	requestBase.CapabilityVersion = draftCapability(input)
	requestBase.Fields = fields
	result, err := s.generalGenerator.Generate(requestBase)
	return result, source, node, err
}

// selectNewExportMetadata 优先选择配置所需的专用语法，再按内容与对象形状选择目录。
func selectNewExportMetadata(input normalizedExportDraft, compatibilityMode string) string {
	switch {
	case input.IsFrozenSingleTableCSV():
		return exportMetadataV5
	case input.NeedsSchemaBooleanMetadata(compatibilityMode):
		return exportMetadataSchemaBoolean
	case input.NeedsOracleObjectMetadata():
		return exportMetadataOracleObjects
	case input.NeedsExpertMetadata() || (compatibilityMode == "ORACLE" && input.TimestampFormats != (store.TimestampFormatConfig{})):
		return exportMetadataExpertParameters
	case input.ContentKind == "DDL_AND_DATA" && input.Format != "CSV":
		return exportMetadataDDLTextFormats
	case input.ObjectsByType != nil || (input.ScopeKind == "SPECIFIED" && input.ObjectType != "TABLE" && input.ObjectType != "VIEW"):
		return exportMetadataCombinedObjects
	default:
		return exportMetadataV7
	}
}

// browserPreviewArgv 返回命令预览对应的独立参数副本。
// 密码不属于 argv；其余参数可按当前产品规则展示，但该副本仍不能作为 Agent 执行输入。
func browserPreviewArgv(argv []string) []string {
	preview := append([]string(nil), argv...)
	for index, token := range preview {
		if token == "--sys-user" && index+1 < len(preview) {
			preview[index+1] = "******"
		}
	}
	return preview
}

// exportDraftDigest 基于持久化 config_json 计算幂等摘要。
// v5 的 config_json 与首条切片字节级一致，因此存量幂等记录的摘要保持可比。
func exportDraftDigest(configJSON string) string {
	digest := sha256.Sum256([]byte(configJSON))
	return hex.EncodeToString(digest[:])
}
