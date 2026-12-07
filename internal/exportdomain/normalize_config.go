package exportdomain

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"ob-data-orch/internal/precheckcontract"
	"ob-data-orch/internal/store"
)

// maxExportOptionEntries 限制高级筛选参数的条目数；导出对象选择不受此上限约束。
const maxExportOptionEntries = 100

// validateExportObjectName 校验单个对象名称：非空、长度受限、无通配符与分隔符、无控制字符且无首尾空白。
func validateExportObjectName(name string) error {
	if name == "" || len(name) > 256 || name != strings.TrimSpace(name) {
		return errors.New("export object name is invalid")
	}
	if strings.ContainsAny(name, "*,\x00\r\n") {
		return errors.New("export object name contains forbidden characters")
	}
	return nil
}

// NormalizeConfig 校验 configVersion=v6 的泛化配置只能表达当前能力矩阵；
// 多库 schema 前缀、通配符、门禁对象类型与任何尚未验证的选项均失败关闭。
// 参数元数据版本由草稿单独冻结，不能从 configVersion 推断为历史 v6 或当前 v7。
func NormalizeConfig(config *store.ExportConfig, dataSourceID, nodeID string) (Draft, error) {
	if config != nil && config.OutputConfig.StorageLocationDraft != nil {
		return Draft{}, errors.New("未完成的存储位置不能生成命令")
	}
	selection, err := NormalizeSelection(config, validateExportObjectName)
	if err != nil {
		return Draft{}, err
	}
	normalized := Draft{
		DataSourceID: dataSourceID, NodeID: nodeID,
		Database: selection.Database, ScopeKind: selection.ScopeKind, ObjectType: selection.ObjectType,
		Objects: selection.Objects, ObjectsByType: selection.ObjectsByType, ExcludeTables: selection.ExcludeTables,
		ContentKind: selection.ContentKind, Format: selection.Format,
	}
	output := config.OutputConfig
	// EX-I6 对象存储（2026-08-07）：输出类型接受 LOCAL 与受控对象存储（OSS/S3/COS/OBS）。
	// 本地输出要求本地路径形态；对象存储要求受控 URI（scheme/参数白名单，拒绝密钥参数，密钥走凭据槽位）。
	normalized.OutputKind = output.OutputKind
	switch output.OutputKind {
	case "LOCAL":
		if output.FilePath == "" {
			return Draft{}, errors.New("v6 output config must be a local file path only")
		}
		// 本地输出没有对象存储凭据语义，携带引用即失败关闭。
		if output.StorageCredential != nil {
			return Draft{}, errors.New("v6 storage credential requires object storage output")
		}
	case "OSS", "S3", "COS", "OBS":
		if err := ValidateControlledStorageURI(output.OutputKind, output.FilePath); err != nil {
			return Draft{}, err
		}
		// EX-I6 存储凭据槽位：引用可缺省（依赖 Hadoop 标准配置链）；携带时只接受完整标识与正修订。
		if output.StorageCredential != nil {
			if output.StorageCredential.StorageCredentialID == "" || len(output.StorageCredential.StorageCredentialID) > 256 || output.StorageCredential.Revision < 1 {
				return Draft{}, errors.New("v6 storage credential reference is invalid")
			}
			normalized.StorageCredential = &store.StorageCredentialBinding{
				StorageCredentialID: output.StorageCredential.StorageCredentialID,
				Revision:            output.StorageCredential.Revision,
			}
		}
	default:
		return Draft{}, errors.New("v6 output kind is unsupported")
	}
	if output.MaxFileSize != nil && *output.MaxFileSize < 1 {
		return Draft{}, errors.New("v6 max file size must be positive")
	}
	if output.CompressionAlgo != "" {
		if !output.Compress {
			return Draft{}, errors.New("v6 compression algorithm requires compression enabled")
		}
		if !containsString(compressionAlgoValues, output.CompressionAlgo) {
			return Draft{}, errors.New("v6 compression algorithm is unsupported")
		}
	}
	// EX-I7 压缩等级（2026-08-10）：官方按算法分范围——zstd 1~22（默认 3）、zlib -1~9（默认 -1），
	// gzip/snappy 不支持指定等级；未启用压缩或算法未选择时携带等级即失败关闭。
	if output.CompressionLevel != nil {
		if !output.Compress || output.CompressionAlgo == "" {
			return Draft{}, errors.New("v6 compression level requires compression and an algorithm")
		}
		switch output.CompressionAlgo {
		case "zstd":
			if *output.CompressionLevel < 1 || *output.CompressionLevel > 22 {
				return Draft{}, errors.New("v6 zstd compression level must be within 1..22")
			}
		case "zlib":
			if *output.CompressionLevel < -1 || *output.CompressionLevel > 9 {
				return Draft{}, errors.New("v6 zlib compression level must be within -1..9")
			}
		default:
			// gzip/snappy 官方不支持指定压缩等级。
			return Draft{}, errors.New("v6 compression level is unsupported for this algorithm")
		}
	}
	normalized.NoNestedDir, normalized.MaxFileSize, normalized.RetainEmptyFiles = output.NoNestedDir, output.MaxFileSize, output.RetainEmptyFiles
	normalized.Compress, normalized.CompressionAlgo = output.Compress, output.CompressionAlgo
	normalized.CompressionLevel = output.CompressionLevel
	// EX-I4 POS：控制文件目录（--ctl-path）只允许 POS 格式携带；其他格式携带即失败关闭。
	normalized.ControlFilePath = output.ControlFilePath
	if normalized.Format == "POS" {
		if strings.TrimSpace(normalized.ControlFilePath) == "" {
			return Draft{}, errors.New("v6 pos format requires a control file path")
		}
		if len(normalized.ControlFilePath) > 4096 || strings.ContainsRune(normalized.ControlFilePath, 0) || strings.ContainsAny(normalized.ControlFilePath, "\r\n") {
			return Draft{}, errors.New("v6 control file path is invalid")
		}
	} else if normalized.ControlFilePath != "" {
		return Draft{}, errors.New("v6 control file path requires pos format")
	}
	// EX-I6：对象存储 Multipart 本地临时分块目录（--tmp-path）必须是安全的节点本地路径形态。
	normalized.TmpPath = output.TmpPath
	if normalized.TmpPath != "" {
		if len(normalized.TmpPath) > 4096 || strings.ContainsRune(normalized.TmpPath, 0) || strings.ContainsAny(normalized.TmpPath, "\r\n") {
			return Draft{}, errors.New("v6 tmp path is invalid")
		}
	}

	performance := config.PerformanceConfig
	// --retry 只能由 EX-I8 的失败任务恢复流程在验证 dump.ckpt 与原快照后派生；
	// 新建草稿携带该开关必须失败关闭，不能把已知的工具失败推迟到执行阶段。
	if performance.Retry {
		return Draft{}, errors.New("v6 retry option requires the checkpoint recovery flow")
	}
	normalized.Thread, normalized.PageSize, normalized.ParallelMacro, normalized.FetchSize = performance.Thread, performance.PageSize, performance.ParallelMacro, performance.FetchSize
	for _, value := range []*int{normalized.Thread, normalized.PageSize, normalized.ParallelMacro, normalized.FetchSize} {
		if value != nil && *value < 1 {
			return Draft{}, errors.New("v6 performance values must be positive")
		}
	}
	if performance.JvmMemory != "" && !memSizePattern.MatchString(performance.JvmMemory) {
		return Draft{}, errors.New("v6 jvm memory must match the official K/M/G/T form")
	}
	normalized.JvmMemory = performance.JvmMemory
	// EX-I7 文件拆分（2026-08-10）：--block-size 显式传值按 MB/ROW 生效（2026-08-07 受控实测）；
	// 值为正整数或正整数+MB/ROW 后缀，默认值 0/1024MB 的官方冲突只影响未显式设置场景，不阻断显式传值。
	if performance.BlockSize != "" && !blockSizePattern.MatchString(performance.BlockSize) {
		return Draft{}, errors.New("v6 block size must be a positive integer with optional MB/ROW suffix")
	}
	normalized.BlockSize = performance.BlockSize

	filter := config.FilterConfig
	// EX-I7 剩余参数第一批（2026-08-11 受控实测定版）：--where 条件筛选与 --snapshot 一致性快照已启用；
	// 弱读和隐藏主键由领域资格规则校验；执行前还须固定探针验证副本、版本、表结构和权限。
	normalized.WeakRead = filter.WeakRead != nil && *filter.WeakRead
	normalized.Where = filter.Where
	normalized.Snapshot = filter.Snapshot != nil && *filter.Snapshot
	normalized.QuerySql = filter.QuerySql
	normalized.QueryResultLimit = filter.QueryResultLimit
	normalized.ExcludeVirtualColumns = filter.ExcludeVirtualColumns != nil && *filter.ExcludeVirtualColumns
	normalized.FlashbackScn, normalized.FlashbackTimestamp = filter.FlashbackScn, filter.FlashbackTimestamp
	normalized.Partition = filter.Partition
	normalized.ExcludeDataTypes = append([]string(nil), filter.ExcludeDataTypes...)
	normalized.EnableHiddenPk = filter.EnableHiddenPk != nil && *filter.EnableHiddenPk
	// query-sql 是普通高级筛选，不是通用 SQL 执行入口；它仍须在服务端保持官方已确认的互斥约束。
	if normalized.QuerySql != "" {
		if len(normalized.QuerySql) > 64<<10 || strings.ContainsRune(normalized.QuerySql, '\x00') || strings.Contains(strings.ToLower(normalized.QuerySql), "file://") {
			return Draft{}, errors.New("v6 query sql is invalid")
		}
		if normalized.FlashbackScn != nil || normalized.FlashbackTimestamp != "" {
			return Draft{}, errors.New("v6 query sql conflicts with flashback options")
		}
		if normalized.Where != "" {
			return Draft{}, errors.New("v6 query sql conflicts with where option")
		}
		if normalized.Partition != "" {
			return Draft{}, errors.New("v6 query sql conflicts with partition option")
		}
	}
	if normalized.ScopeKind == "QUERY_RESULT" {
		if normalized.QueryResultLimit == nil {
			return Draft{}, errors.New("v6 query result scope requires a row limit")
		}
		query, err := NormalizeResultQuery(normalized.QuerySql, *normalized.QueryResultLimit)
		if err != nil {
			return Draft{}, err
		}
		normalized.QuerySql = query
		if normalized.Where != "" || normalized.Partition != "" || normalized.Snapshot || len(filter.IncludeColumnNames) != 0 || len(filter.ExcludeColumnNames) != 0 || len(filter.ExcludeDataTypes) != 0 || filter.ExcludeVirtualColumns != nil || filter.EnableHiddenPk != nil || filter.FlashbackScn != nil || filter.FlashbackTimestamp != "" || filter.WeakRead != nil {
			return Draft{}, errors.New("v6 query result scope cannot carry object filters or consistency options")
		}
	} else if normalized.QueryResultLimit != nil {
		return Draft{}, errors.New("v6 row limit requires query result scope")
	}
	if normalized.Where != "" && validateOptionText(normalized.Where, 64<<10) != nil {
		return Draft{}, errors.New("v6 where option is invalid")
	}
	// OBDUMPER 4.3.5 的 --where 只允许与明确的 --table 范围搭配；
	// --all 或视图范围携带时必须在生成命令前失败关闭。
	if normalized.Where != "" && (normalized.ScopeKind != "SPECIFIED" || normalized.ObjectType != "TABLE") {
		return Draft{}, errors.New("v6 where option requires specified table scope")
	}
	// EX-F072：--partition 分区筛选（2026-08-13 实测：HASH 分区表按分区导出生效）
	// 只配合明确的表数据范围；分区名仅接受字母数字下划线，逗号分隔多个分区。
	if normalized.Partition != "" {
		if normalized.ContentKind == "DDL_ONLY" || normalized.ScopeKind != "SPECIFIED" || normalized.ObjectType != "TABLE" {
			return Draft{}, errors.New("v6 partition option requires specified table data scope")
		}
		if len(normalized.Partition) > 4096 || len(strings.Split(normalized.Partition, ",")) > maxExportOptionEntries || !partitionPattern.MatchString(normalized.Partition) {
			return Draft{}, errors.New("v6 partition option is invalid")
		}
	}
	// EX-F075：--exclude-data-types 类型排除（2026-08-13 实测：decimal 列被排除生效），只配合数据内容。
	if len(normalized.ExcludeDataTypes) > maxExportOptionEntries {
		return Draft{}, errors.New("v6 exclude data types exceed the supported limit")
	}
	for _, dataType := range normalized.ExcludeDataTypes {
		if dataType == "" || len(dataType) > 64 || !excludeDataTypePattern.MatchString(dataType) {
			return Draft{}, errors.New("v6 exclude data type is invalid")
		}
	}
	if len(normalized.ExcludeDataTypes) != 0 && normalized.ContentKind == "DDL_ONLY" {
		return Draft{}, errors.New("v6 exclude data types require data content")
	}
	if normalized.FlashbackScn != nil && *normalized.FlashbackScn < 1 {
		return Draft{}, errors.New("v6 flashback scn must be positive")
	}
	// --snapshot 与闪回参数的组合尚未完成受控实测；在确认前保持互斥，避免生成语义不明的一致性命令。
	if normalized.Snapshot && (normalized.FlashbackScn != nil || normalized.FlashbackTimestamp != "") {
		return Draft{}, errors.New("v6 snapshot conflicts with flashback options")
	}
	if normalized.FlashbackTimestamp != "" && validateOptionText(normalized.FlashbackTimestamp, 256) != nil {
		return Draft{}, errors.New("v6 flashback timestamp is invalid")
	}
	normalized.IncludeColumns = append([]string(nil), filter.IncludeColumnNames...)
	normalized.ExcludeColumns = append([]string(nil), filter.ExcludeColumnNames...)
	if len(normalized.IncludeColumns) != 0 && len(normalized.ExcludeColumns) != 0 {
		return Draft{}, errors.New("v6 include and exclude column names are mutually exclusive")
	}
	// 固定元数据协议拒绝重复列；草稿入口同步失败关闭，避免保存无法被探针验证的选择列表。
	if !precheckcontract.ValidSelectionIdentifiers(normalized.IncludeColumns) || !precheckcontract.ValidSelectionIdentifiers(normalized.ExcludeColumns) {
		return Draft{}, errors.New("v6 column selection identifiers are invalid")
	}
	for _, column := range append(append([]string(nil), normalized.IncludeColumns...), normalized.ExcludeColumns...) {
		if err := validateExportObjectName(column); err != nil {
			return Draft{}, errors.New("v6 column name is invalid")
		}
	}
	ddl := config.DDLBehavior
	// EX-I7 DDL 行为（2026-08-10）：--drop-object/--retain-schema 仅在 DDL 内容时活动并随 DDL 能力发射；
	// --compact-schema（2026-08-11 受控实测定版：show create table 检索文本）同样仅限 DDL 内容；
	// 附加定义信息与序列策略的对象资格由领域规则复验；sys 槽位只能从数据源事实派生。
	normalized.SequencePolicy = ddl.SequencePolicy
	normalized.AddExtraMessage = ddl.AddExtraMessage != nil && *ddl.AddExtraMessage
	if (ddl.DropObject != nil && *ddl.DropObject) || (ddl.RetainSchema != nil && *ddl.RetainSchema) || ddl.CompactSchema != nil {
		if normalized.ContentKind == "DATA_ONLY" {
			return Draft{}, errors.New("v6 ddl behavior requires ddl content")
		}
		if ddl.CompactSchema != nil && *ddl.CompactSchema && normalized.ScopeKind == "SPECIFIED" && normalized.ObjectType != "TABLE" {
			return Draft{}, errors.New("v6 compact schema requires table ddl scope")
		}
		normalized.DropObject = ddl.DropObject != nil && *ddl.DropObject
		normalized.RetainSchema = ddl.RetainSchema != nil && *ddl.RetainSchema
		normalized.CompactSchema = ddl.CompactSchema != nil && *ddl.CompactSchema
		if ddl.CompactSchema != nil {
			value := *ddl.CompactSchema
			normalized.CompactSchemaValue = &value
		}
	}
	// EX-I4：序列化选项按格式适用性校验；跨格式文本选项随 FORMAT_IN 激活，
	// CSV/CUT 专属字段越界即失败关闭，防止命令生成器收到不可能的参数组合。
	switch normalized.Format {
	case "CSV":
		if err := validateCsvOptions(config.DataFormat.CsvOptions); err != nil {
			return Draft{}, err
		}
		if config.DataFormat.CsvOptions.ColumnSplitter != "" {
			// --column-splitter 为 CUT 专属（POS 定版后仍保持），CSV 携带失败关闭。
			return Draft{}, errors.New("v6 column splitter requires cut format")
		}
		normalized.CsvOptions = config.DataFormat.CsvOptions
		if config.DataFormat.CutOptions != (store.CutOptions{}) {
			return Draft{}, errors.New("v6 cut options require cut format")
		}
	case "CUT":
		csv := config.DataFormat.CsvOptions
		if csv.SkipHeader || csv.ColumnSeparator != "" || csv.ColumnQuote != "" || csv.ColumnQuoteMode != "" {
			return Draft{}, errors.New("v6 csv-only options require csv format")
		}
		if err := validateSharedTextOptions(csv); err != nil {
			return Draft{}, err
		}
		normalized.CsvOptions = csv
		normalized.CutOptions = config.DataFormat.CutOptions
	case "SQL":
		csv := config.DataFormat.CsvOptions
		if csv.SkipHeader || csv.ColumnSeparator != "" || csv.ColumnQuote != "" || csv.ColumnQuoteMode != "" || csv.EscapeCharacter != "" || csv.NullString != "" || csv.WithTrim || csv.ColumnSplitter != "" {
			return Draft{}, errors.New("v6 csv-only options require csv format")
		}
		if err := validateSharedTextOptions(csv); err != nil {
			return Draft{}, err
		}
		normalized.CsvOptions = csv
		if config.DataFormat.CutOptions != (store.CutOptions{}) {
			return Draft{}, errors.New("v6 cut options require cut format")
		}
	case "POS":
		// EX-I4 POS 定版（2026-08-07 实测）：POS 首版只启用 --pos 与 --ctl-path；
		// 共享文本序列化参数对 POS 的适用性未取证，任何 csvOptions/cutOptions 越界即失败关闭。
		if config.DataFormat.CsvOptions != (store.CsvOptions{}) || config.DataFormat.CutOptions != (store.CutOptions{}) {
			return Draft{}, errors.New("v6 serialization options require csv or cut format")
		}
	case "PARQUET", "ORC", "AVRO":
		// EX-I5 结构化格式：官方格式表只列文件编码与闪回等读取层参数；
		// 允许文件编码随 FORMAT_IN 活动，其余序列化选项越界失败关闭；
		// 压缩仅支持可读格式（CSV/CUT/POS/SQL），结构化格式携带压缩即失败关闭。
		csv := config.DataFormat.CsvOptions
		if csv.SkipHeader || csv.ColumnSeparator != "" || csv.ColumnQuote != "" || csv.ColumnQuoteMode != "" || csv.EscapeCharacter != "" || csv.LineSeparator != "" || csv.NullString != "" || csv.WithTrim || csv.ColumnSplitter != "" {
			return Draft{}, errors.New("v6 serialization options require csv or cut format")
		}
		if err := validateOptionText(csv.FileEncoding, 256); err != nil {
			return Draft{}, errors.New("v6 file encoding is invalid")
		}
		normalized.CsvOptions = csv
		if config.DataFormat.CutOptions != (store.CutOptions{}) {
			return Draft{}, errors.New("v6 cut options require cut format")
		}
		if normalized.Compress || normalized.CompressionAlgo != "" {
			return Draft{}, errors.New("v6 compression requires a readable format")
		}
	default:
		// DDL_ONLY 无数据格式：任何序列化选项都失败关闭。
		if config.DataFormat.CsvOptions != (store.CsvOptions{}) || config.DataFormat.CutOptions != (store.CutOptions{}) {
			return Draft{}, errors.New("v6 serialization options require a data format")
		}
	}
	normalized.FilePath, normalized.LogPath, normalized.SkipCheckDir = output.FilePath, output.LogPath, output.SkipCheckDir
	normalized.TimestampFormats = config.DataFormat.TimestampFormats
	if err := ValidateExpertParameters(normalized); err != nil {
		return Draft{}, err
	}
	return normalized, nil
}

// validateSharedTextOptions 校验 CUT/SQL 与 CSV 共享的文本序列化选项：
// 文本长度受限且不含控制字符，转义字符限单字符，列分隔字符串限 CUT 且长度受限。
func validateSharedTextOptions(csv store.CsvOptions) error {
	for _, option := range []struct {
		name  string
		value string
	}{
		{"--line-separator", csv.LineSeparator},
		{"--null-string", csv.NullString},
		{"--file-encoding", csv.FileEncoding},
		{"--column-splitter", csv.ColumnSplitter},
	} {
		if err := validateOptionText(option.value, 256); err != nil {
			return fmt.Errorf("v6 %s is invalid", option.name)
		}
	}
	if csv.EscapeCharacter != "" && (len(csv.EscapeCharacter) != 1 || strings.ContainsAny(csv.EscapeCharacter, "\x00\r\n")) {
		return errors.New("v6 escape character must be a single character")
	}
	return nil
}

// csvQuoteModeValues 是官方 CSV 包围模式的固定枚举。
var csvQuoteModeValues = []string{"all", "all_not_null", "minimal", "non_numeric", "none"}

// compressionAlgoValues 是官方压缩算法的固定枚举。
var compressionAlgoValues = []string{"zstd", "zlib", "gzip", "snappy"}

// memSizePattern 匹配官方 JVM 内存表达：数字加可选 K/M/G/T 后缀。
var memSizePattern = regexp.MustCompile(`^[1-9][0-9]*[KMGTP]?$`)

// blockSizePattern 匹配官方 --block-size 表达：正整数（MB）或正整数+MB/ROW 后缀；
// 不支持 1GB/1M 等格式（2026-08-07 受控实测确认）。
var blockSizePattern = regexp.MustCompile(`^[1-9][0-9]*(MB|ROW)?$`)

// partitionPattern 匹配 EX-F072 --partition 分区名表达：字母数字下划线的分区名，逗号分隔多个分区
// （2026-08-13 受控实测：HASH 分区表 p0 与 p0,p2 均生效）。
var partitionPattern = regexp.MustCompile(`^[A-Za-z0-9_]+(,[A-Za-z0-9_]+)*$`)

// excludeDataTypePattern 匹配 EX-F075 --exclude-data-types 已取证的类型名形态：仅字母数字下划线
// （2026-08-13 受控实测：decimal 列被排除生效）。
var excludeDataTypePattern = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// timestampFormatPattern 只接受可见 ASCII 时间格式字符和普通空格。
// 制表符与 CR/LF 必须在控制面失败关闭，避免草稿通过后才被 Agent 的 argv 边界拒绝。
var timestampFormatPattern = regexp.MustCompile(`^[A-Za-z0-9 \-/:.'TZ]+$`)

// validateOptionText 校验选项文本：非空时长度受限且不含控制字符。
func validateOptionText(value string, maxLength int) error {
	if value == "" {
		return nil
	}
	if len(value) > maxLength || strings.ContainsAny(value, "\x00\r\n") || value != strings.TrimSpace(value) {
		return errors.New("option text is invalid")
	}
	return nil
}

// containsString 判断字符串切片是否包含目标值。
func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// validateCsvOptions 校验 CSV 序列化选项的枚举与边界；4.3.5 的字段分隔符、包围符和转义符均仅支持单字符。
func validateCsvOptions(options store.CsvOptions) error {
	for _, option := range []struct {
		name  string
		value string
	}{
		{"--column-separator", options.ColumnSeparator},
		{"--column-quote", options.ColumnQuote},
		{"--line-separator", options.LineSeparator},
		{"--null-string", options.NullString},
		{"--file-encoding", options.FileEncoding},
	} {
		if err := validateOptionText(option.value, 256); err != nil {
			return fmt.Errorf("v6 %s is invalid", option.name)
		}
	}
	if options.ColumnQuoteMode != "" && !containsString(csvQuoteModeValues, options.ColumnQuoteMode) {
		return errors.New("v6 column quote mode is unsupported")
	}
	// 官方 CSV NONE 模式没有包围符保护，必须显式指定转义字符才能构造有效序列化器。
	if options.ColumnQuoteMode == "none" && options.EscapeCharacter == "" {
		return errors.New("v6 csv none quote mode requires an escape character")
	}
	if (options.ColumnSeparator != "" && utf8.RuneCountInString(options.ColumnSeparator) != 1) || (options.ColumnQuote != "" && utf8.RuneCountInString(options.ColumnQuote) != 1) {
		return errors.New("v6 csv column separator and quote must be a single character")
	}
	if options.EscapeCharacter != "" && (len(options.EscapeCharacter) != 1 || strings.ContainsAny(options.EscapeCharacter, "\x00\r\n")) {
		return errors.New("v6 escape character must be a single character")
	}
	return nil
}
