import type { SupportedTaskType, TaskListPageSize } from './browser'
import type { BrowserWriteOptions } from './browserRequest'
import { localError, asRecord, listOf, requiredObject, requiredString, requiredStringAllowEmpty, optionalString, requiredNumber, requiredNonNegativeInteger, optionalNumber, unsafeCommandPattern } from './browserResponse'

export const exportObjectTypes = ['TABLE', 'VIEW', 'FUNCTION', 'PROCEDURE', 'PACKAGE', 'TRIGGER', 'SYNONYM', 'PUBLIC_SYNONYM', 'TYPE', 'SEQUENCE'] as const

export type ExportObjectType = typeof exportObjectTypes[number]

export function isExportObjectType(value: unknown): value is ExportObjectType {
  return typeof value === 'string' && (exportObjectTypes as readonly string[]).includes(value)
}

export type ExportContentKind = 'DATA_ONLY' | 'DDL_ONLY' | 'DDL_AND_DATA'

export type ExportScopeKind = 'ALL' | 'SPECIFIED' | 'QUERY_RESULT'

// EX-I4/EX-I5：数据格式单选；CSV/CUT/POS/SQL 为文本格式，PARQUET/ORC/AVRO 为结构化格式（2026-08-07 接入）。
export type ExportDataFormatKind = 'CSV' | 'CUT' | 'POS' | 'SQL' | 'PARQUET' | 'ORC' | 'AVRO'

// StructuredFormat 判断是否结构化格式：压缩与序列化选项不适用。
export function isStructuredFormat(formatKind: ExportDataFormatKind): boolean {
  return formatKind === 'PARQUET' || formatKind === 'ORC' || formatKind === 'AVRO'
}

export interface ExportObjectExpression {
  readonly objectType?: ExportObjectType
  readonly schema?: string
  readonly name: string
}

export interface ExportObjectScope {
  readonly database: string
  readonly scopeKind: ExportScopeKind
  readonly objectTypes?: readonly ExportObjectType[]
  readonly expressions?: readonly ExportObjectExpression[]
  readonly excludeTables?: readonly string[]
}

export type CsvQuoteMode = 'all' | 'all_not_null' | 'minimal' | 'non_numeric' | 'none'

export type CompressionAlgo = 'zstd' | 'zlib' | 'gzip' | 'snappy'

// CsvOptions 是 EX-I3 启用的 CSV 序列化选项集合；
// EX-I4 起其中的共享文本选项（转义字符、行分隔符、NULL 替换、文件编码、去除空格）
// 随服务端 FORMAT_IN 规则在 CUT/SQL 格式下同样活动；columnSplitter 为 CUT 专属列分隔字符串。
export interface CsvOptions {
  readonly skipHeader?: boolean
  readonly columnSeparator?: string
  readonly columnQuote?: string
  readonly columnQuoteMode?: CsvQuoteMode
  readonly escapeCharacter?: string
  readonly lineSeparator?: string
  readonly nullString?: string
  readonly fileEncoding?: string
  readonly withTrim?: boolean
  readonly columnSplitter?: string
}

// CutOptions 是 EX-I4 启用的 CUT 序列化选项集合；仅数据格式为 CUT 时活动。
export interface CutOptions {
  readonly trailDelimiter?: boolean
  readonly removeNewline?: boolean
}

export interface FilterOptions {
  readonly querySql?: string
  readonly queryResultLimit?: number
  // EX-I7 条件筛选（2026-08-11 实测定版）：--where，与 querySql 互斥。
  readonly where?: string
  // --partition 与 querySql 互斥，--exclude-data-types 为数据内容筛选；
  // enableHiddenPk 保留用于既有草稿解码，浏览器在专用预检查完成前不得构造或提交。
  readonly partition?: string
  readonly excludeDataTypes?: readonly string[]
  readonly enableHiddenPk?: boolean
  readonly includeColumnNames?: readonly string[]
  readonly excludeColumnNames?: readonly string[]
  readonly excludeVirtualColumns?: boolean
  readonly flashbackScn?: number
  readonly flashbackTimestamp?: string
  // EX-I7 一致性（2026-08-11 实测定版）：--snapshot 一致性快照、--weak-read 备库弱读。
  readonly snapshot?: boolean
  readonly weakRead?: boolean
}

// TimestampFormatsOptions 按租户与格式表达导出值格式和 Oracle NLS 会话格式。
export interface TimestampFormatsOptions {
  readonly dateValueFormat?: string
  readonly timeValueFormat?: string
  readonly datetimeValueFormat?: string
  readonly timestampValueFormat?: string
  readonly timestampTzValueFormat?: string
  readonly timestampLtzValueFormat?: string
  readonly nlsDateFormat?: string
  readonly nlsTimestampFormat?: string
  readonly nlsTimestampTzFormat?: string
  readonly preserveZeroDatetime?: boolean
}

export interface PerformanceOptions {
  readonly thread?: number
  readonly pageSize?: number
  readonly parallelMacro?: number
  readonly fetchSize?: number
  readonly jvmMemory?: string
  // EX-I7 文件拆分（2026-08-10）：--block-size（数字 MB 或数字+MB/ROW 后缀），显式传值已受控实测。
  readonly blockSize?: string
  // EX-I7 保存点续跑（2026-08-11 实测定版）：--retry，无保存点时工具失败关闭。
  readonly retry?: boolean
}

// EX-I6 对象存储（2026-08-07）：输出目标类型；对象存储要求受控 URI（凭据走执行槽位，不进 URI）。
export type ExportOutputKind = 'LOCAL' | 'OSS' | 'S3' | 'COS' | 'OBS'

// StorageCredentialReference 是草稿输出配置中的对象存储凭据引用；
// 只引用标识与修订，不携带任何密钥材料。
export interface StorageCredentialReference {
  readonly storageCredentialId: string
  readonly revision: number
}

// DDLBehaviorOptions 只随适用的对象 DDL 携带；附加信息依赖 sys 凭据与权限预检查。
export interface DDLBehaviorOptions {
  readonly dropObject?: boolean
  readonly retainSchema?: boolean
  readonly compactSchema?: boolean
  readonly addExtraMessage?: boolean
  readonly sequencePolicy?: 'PRESERVE' | 'RESTART'
}

export interface GeneralizedExportConfig {
  readonly objectScope: ExportObjectScope
  // 空内容仅表示未完成的编辑草稿，READY 写入仍须完整校验。
  readonly contentSelection: { readonly contentKind: ExportContentKind | '' }
  readonly dataFormat?: {
    readonly formatKind: ExportDataFormatKind
    readonly csvOptions?: CsvOptions
    readonly cutOptions?: CutOptions
    readonly timestampFormats?: TimestampFormatsOptions
  }
  readonly outputConfig: {
    readonly outputKind: ExportOutputKind
    readonly filePath: string
    readonly logPath?: string
    readonly skipCheckDir?: boolean
    readonly noNestedDir?: boolean
    readonly maxFileSize?: number
    readonly retainEmptyFiles?: boolean
    readonly compress?: boolean
    readonly compressionAlgo?: CompressionAlgo
    // EX-I7 压缩等级（2026-08-10）：--compression-level，官方按算法分范围（zstd 1-22、zlib -1~9；gzip/snappy 不支持）。
    readonly compressionLevel?: number
    // EX-I4 POS 定版：控制文件目录（--ctl-path），仅 POS 格式使用。
    readonly controlFilePath?: string
    // EX-I6 对象存储：Multipart 本地临时分块目录（--tmp-path）。
    readonly tmpPath?: string
    // EX-I6 存储凭据槽位（2026-08-14）：对象存储输出的凭据引用；可缺省（依赖 Hadoop 标准配置链），LOCAL 输出不携带。
    readonly storageCredential?: StorageCredentialReference
    // 仅编辑草稿保存未组成 URI 的位置字段；完整配置不得携带。
    readonly storageLocationDraft?: { readonly bucket: string; readonly path: string; readonly endpoint: string; readonly region: string }
  }
  readonly filterConfig?: FilterOptions
  readonly performanceConfig?: PerformanceOptions
  // EX-I7 DDL 行为（2026-08-10）：仅 DDL 内容时携带。
  readonly ddlBehavior?: DDLBehaviorOptions
}

// ExportDraftInput 是向导提交的当前泛化草稿请求；v5 扁平形态仅由历史兼容路径使用。
export interface ExportDraftInput {
  readonly configVersion: 'v6'
  readonly draftState?: 'EDITING' | 'READY'
  readonly dataSourceId: string
  readonly nodeId: string
  readonly config: GeneralizedExportConfig
}

export interface ExportDraft {
  readonly submittedTaskId?: string
  readonly draftState?: 'EDITING' | 'READY'
  readonly sourceTaskId?: string
  readonly sourceDerivation?: 'REBUILD_FROM_CONFIG' | 'RERUN_FROM_SCRATCH'
  readonly id: string
  readonly dataSourceId: string
  readonly nodeId: string
  readonly revision: number
  readonly configVersion: 'v5' | 'v6'
  readonly config: GeneralizedExportConfig
  readonly configFingerprint: string
}

export interface ExportDraftListItem {
  readonly id: string
  readonly type: 'OBDUMPER_EXPORT'
  readonly displayName: string
  readonly dataSourceId: string
  readonly nodeId: string
  readonly revision: number
  readonly sourceTaskId?: string
  readonly sourceDerivation?: 'REBUILD_FROM_CONFIG' | 'RERUN_FROM_SCRATCH'
  readonly createdAt: string
  readonly updatedAt: string
  readonly availableActions: readonly ('CONTINUE_EDIT' | 'SUBMIT' | 'DELETE')[]
}

export interface ExportDraftListPage { readonly items: readonly ExportDraftListItem[]; readonly nextCursor?: string; readonly totalPages: number }

export interface TaskDraftListItem extends Omit<ExportDraftListItem, 'type'> { readonly type: SupportedTaskType }

export interface TaskDraftListPage { readonly items: readonly TaskDraftListItem[]; readonly nextCursor?: string; readonly totalPages: number }

export interface CommandPreview {
  readonly command: string
  readonly configFingerprint: string
}

export interface Precheck {
  readonly submittedTaskId?: string
  readonly id: string
  readonly draftId: string
  readonly draftRevision: number
  readonly configFingerprint: string
  readonly nodeId: string
  readonly status: string
  readonly integrityStatus: string
	readonly results: readonly PrecheckResult[]
  readonly validUntil: string
}

export interface PrecheckResult {
	readonly check: 'DATABASE_CONNECTIVITY' | 'OBJECT_ACCESS' | 'TOOL_ENVIRONMENT' | 'NODE_RESOURCE' | 'OUTPUT_PATH' | 'OUTPUT_EMPTY' | 'AVAILABLE_SPACE' | 'STORAGE_CONNECTIVITY' | 'STORAGE_AUTH' | 'STORAGE_WRITE'
	readonly status: 'PASSED' | 'FAILED' | 'UNKNOWN'
	readonly evidenceCode: string
}

export interface ExportDraftApi {
  createExportDraft(input: ExportDraftInput): Promise<string>
  listExportDrafts(limit: TaskListPageSize, keyword?: string, cursor?: string): Promise<ExportDraftListPage>
  listTaskDrafts(limit: TaskListPageSize, keyword?: string, cursor?: string): Promise<TaskDraftListPage>
  deleteExportDraft(draftId: string, revision: number): Promise<void>
  getExportDraft(draftId: string): Promise<ExportDraft>
  updateExportDraft(draft: ExportDraft): Promise<ExportDraft>
  previewExportCommand(draft: ExportDraft): Promise<CommandPreview>
  startPrecheck(draft: ExportDraft): Promise<string>
  getPrecheck(precheckId: string): Promise<Precheck>
  submitExportDraft(draft: ExportDraft, precheckId: string, idempotencyKey?: string): Promise<string>
}

interface ExportDraftTransport {
  read(path: string): Promise<Record<string, unknown>>
  write(path: string, body: unknown, options: BrowserWriteOptions): Promise<Record<string, unknown>>
}

// createExportDraftApi 维护导出草稿和预检查的请求与解码；会话和请求头由浏览器传输提供。
export function createExportDraftApi({ read, write }: ExportDraftTransport): ExportDraftApi {
  return {
    async createExportDraft(input) {
      const body = await write('/api/v1/export-drafts', input, { idempotency: {} })
      return requiredString(body, 'id')
    },
    async listExportDrafts(limit, keyword, cursor) {
      const query = new URLSearchParams({ limit: String(limit) })
      if (keyword) query.set('keyword', keyword)
      if (cursor) query.set('cursor', cursor)
      const body = await read(`/api/v1/export-drafts?${query}`)
      return { items: listOf(body, 'items').map(parseExportDraftListItem), nextCursor: optionalString(body, 'nextCursor'), totalPages: requiredNonNegativeInteger(body, 'totalPages') }
    },
    async listTaskDrafts(limit, keyword, cursor) {
      const query = new URLSearchParams({ limit: String(limit) })
      if (keyword) query.set('keyword', keyword)
      if (cursor) query.set('cursor', cursor)
      const body = await read(`/api/v1/task-drafts?${query}`)
      return { items: listOf(body, 'items').map(parseTaskDraftListItem), nextCursor: optionalString(body, 'nextCursor'), totalPages: requiredNonNegativeInteger(body, 'totalPages') }
    },
    async deleteExportDraft(draftId, revision) {
      const body = await write(`/api/v1/export-drafts/${encodeURIComponent(draftId)}`, {}, { revision, method: 'DELETE', idempotency: {} })
      if (body['deleted'] !== true) throw localError('RESPONSE_INVALID', '草稿删除结果无效。')
    },
    async getExportDraft(draftId) {
      const body = await read(`/api/v1/export-drafts/${encodeURIComponent(draftId)}`)
      return parseExportDraft(requiredObject(body, 'item'))
    },
    async updateExportDraft(draft) {
      // 草稿更新必须提交完整 v6 写请求；服务端按 configVersion 路由并重新失败关闭校验。
      const input: ExportDraftInput = { configVersion: 'v6', ...(draft.draftState ? { draftState: draft.draftState } : {}), dataSourceId: draft.dataSourceId, nodeId: draft.nodeId, config: draft.config }
      const body = await write(`/api/v1/export-drafts/${encodeURIComponent(draft.id)}`, input, { revision: draft.revision, method: 'PATCH' })
      return parseExportDraft(requiredObject(body, 'item'))
    },
    async previewExportCommand(draft) {
      const body = await write(`/api/v1/export-drafts/${encodeURIComponent(draft.id)}:preview-command`, {}, { revision: draft.revision })
      const command = requiredString(body, 'command')
      if (unsafeCommandPattern.test(command)) {
        throw localError('UNSAFE_COMMAND_RESPONSE', '命令预览包含未隐藏的密码，已拒绝展示。')
      }
      return { command, configFingerprint: requiredString(body, 'configFingerprint') }
    },
    async startPrecheck(draft) {
      const body = await write(`/api/v1/export-drafts/${encodeURIComponent(draft.id)}:precheck`, {}, { revision: draft.revision, idempotency: {} })
      return requiredString(body, 'id')
    },
    async getPrecheck(precheckId) {
      const body = await read(`/api/v1/prechecks/${encodeURIComponent(precheckId)}`)
      return parsePrecheck(requiredObject(body, 'item'))
    },
    async submitExportDraft(draft, precheckId, idempotencyKey) {
      const body = await write(`/api/v1/export-drafts/${encodeURIComponent(draft.id)}:submit`, { precheckId }, { revision: draft.revision, idempotency: { key: idempotencyKey } })
      return requiredString(body, 'id')
    },
  }
}

function parseExportDraftListItem(raw: unknown): ExportDraftListItem {
  const item = parseTaskDraftListItem(raw)
  if (item.type !== 'OBDUMPER_EXPORT') throw localError('RESPONSE_INVALID', '导出草稿类型无效。')
  return { ...item, type: 'OBDUMPER_EXPORT' }
}

function parseTaskDraftListItem(raw: unknown): TaskDraftListItem {
  const value = asRecord(raw)
  const type = value['type']
  if (type !== 'OBDUMPER_EXPORT' && type !== 'OBLOADER_NORMAL_IMPORT' && type !== 'OBLOADER_DIRECT_LOAD') throw localError('RESPONSE_INVALID', '草稿类型尚未支持。')
  const availableActions = listOf(value, 'availableActions').map(action => {
    if (action !== 'CONTINUE_EDIT' && action !== 'SUBMIT' && action !== 'DELETE') throw localError('RESPONSE_INVALID', '草稿操作资格无效。')
    return action
  })
  const revision = requiredNumber(value, 'revision')
  if (!Number.isSafeInteger(revision) || revision < 1) throw localError('RESPONSE_INVALID', '草稿版本无效。')
  const sourceDerivation = optionalString(value, 'sourceDerivation')
  if (sourceDerivation !== undefined && sourceDerivation !== 'REBUILD_FROM_CONFIG' && sourceDerivation !== 'RERUN_FROM_SCRATCH') throw localError('RESPONSE_INVALID', '草稿来源无效。')
  return { id: requiredString(value, 'id'), type, displayName: requiredString(value, 'displayName'), dataSourceId: requiredString(value, 'dataSourceId'), nodeId: requiredStringAllowEmpty(value, 'nodeId'), revision, sourceTaskId: optionalString(value, 'sourceTaskId'), sourceDerivation, createdAt: requiredString(value, 'createdAt'), updatedAt: requiredString(value, 'updatedAt'), availableActions }
}

function parseExportDraft(value: Record<string, unknown>): ExportDraft {
  const configVersion = requiredString(value, 'configVersion')
  const draftState = value['draftState']
  if (draftState !== undefined && draftState !== 'EDITING' && draftState !== 'READY' || draftState === 'EDITING' && configVersion !== 'v6') throw localError('RESPONSE_INVALID', '导出草稿阶段无效。')
  if ((draftState === 'EDITING') !== (value['capabilityVersion'] === 'export-draft-edit-v1')) throw localError('RESPONSE_INVALID', '导出草稿能力标记不一致。')
  if (configVersion !== 'v5' && configVersion !== 'v6') {
    throw localError('RESPONSE_INVALID', '控制面返回了未知的草稿配置版本。')
  }
  const sourceTaskId = optionalString(value, 'sourceTaskId')
  const sourceDerivation = optionalString(value, 'sourceDerivation')
  if (sourceDerivation !== undefined && sourceDerivation !== 'REBUILD_FROM_CONFIG' && sourceDerivation !== 'RERUN_FROM_SCRATCH') throw localError('RESPONSE_INVALID', '草稿来源无效。')
  if ((sourceTaskId === undefined) !== (sourceDerivation === undefined)) throw localError('RESPONSE_INVALID', '草稿来源不一致。')
  return {
    ...(value.submittedTaskId === undefined ? {} : { submittedTaskId: requiredString(value, 'submittedTaskId') }),
    ...(draftState ? { draftState } : {}),
    ...(sourceTaskId && sourceDerivation ? { sourceTaskId, sourceDerivation } : {}),
    id: requiredString(value, 'id'),
    dataSourceId: requiredString(value, 'dataSourceId'),
    nodeId: draftState === 'EDITING' ? draftEditingString(value, 'nodeId') : requiredString(value, 'nodeId'),
    revision: requiredNumber(value, 'revision'),
    configVersion,
    config: parseDraftInput(requiredObject(value, 'config'), draftState === 'EDITING'),
    configFingerprint: requiredString(value, 'configFingerprint'),
  }
}

// parseDraftInput 解析 v6 标准文档：嵌套泛化配置位于 config 键内，
// 顶层扁平投影键（database/scopeKind/table/contentKind/format/filePath 等）只用于展示，不参与输入重建。
// Go 对 nil 切片序列化为 null，可选数组字段的 null 与缺省等价。
function parseDraftInput(value: Record<string, unknown>, editing = false): GeneralizedExportConfig {
  if (editing && value['draftState'] !== 'EDITING') throw localError('RESPONSE_INVALID', '导出编辑草稿标记不一致。')
  const nested = requiredObject(value, 'config')
  const scope = requiredObject(nested, 'objectScope')
  const scopeKind = requiredString(scope, 'scopeKind')
  if (scopeKind !== 'ALL' && scopeKind !== 'SPECIFIED' && scopeKind !== 'QUERY_RESULT') {
    throw localError('RESPONSE_INVALID', '控制面返回了未知的对象范围。')
  }
  const expressionsRaw = scope['expressions']
  const expressions: ExportObjectExpression[] = []
  if (expressionsRaw !== undefined && expressionsRaw !== null) {
    if (!Array.isArray(expressionsRaw)) throw localError('RESPONSE_INVALID', '控制面返回了无效对象表达式。')
    for (const item of expressionsRaw) {
      if (typeof item !== 'object' || item === null) throw localError('RESPONSE_INVALID', '控制面返回了无效对象表达式。')
      const expression = item as Record<string, unknown>
      const name = expression['name']
      const schema = expression['schema']
      const objectType = expression['objectType']
      if (typeof name !== 'string' || !name) throw localError('RESPONSE_INVALID', '控制面返回了无效对象名称。')
      if (schema !== undefined && typeof schema !== 'string') throw localError('RESPONSE_INVALID', '控制面返回了无效对象 Schema。')
      if (objectType !== undefined && !isExportObjectType(objectType)) throw localError('RESPONSE_INVALID', '控制面返回了无效表达式类型。')
      expressions.push({ name, ...(schema === undefined ? {} : { schema }), ...(objectType === undefined ? {} : { objectType }) })
    }
  }
  const objectTypesRaw = scope['objectTypes']
  const objectTypes: ExportObjectType[] = []
  if (objectTypesRaw !== undefined && objectTypesRaw !== null) {
    if (!Array.isArray(objectTypesRaw)) throw localError('RESPONSE_INVALID', '控制面返回了无效对象类型。')
    for (const item of objectTypesRaw) {
      if (!isExportObjectType(item)) throw localError('RESPONSE_INVALID', '控制面返回了尚未支持的对象类型。')
      objectTypes.push(item)
    }
  }
  const excludeTablesRaw = scope['excludeTables']
  const excludeTables: string[] = []
  if (excludeTablesRaw !== undefined && excludeTablesRaw !== null) {
    if (!Array.isArray(excludeTablesRaw) || excludeTablesRaw.some((item) => typeof item !== 'string')) {
      throw localError('RESPONSE_INVALID', '控制面返回了无效排除表清单。')
    }
    excludeTables.push(...(excludeTablesRaw as string[]))
  }
  const contentSelection = requiredObject(nested, 'contentSelection')
  const contentKind = editing ? draftEditingString(contentSelection, 'contentKind') : requiredString(contentSelection, 'contentKind')
  if (!(editing && contentKind === '') && contentKind !== 'DATA_ONLY' && contentKind !== 'DDL_ONLY' && contentKind !== 'DDL_AND_DATA') {
    throw localError('RESPONSE_INVALID', '控制面返回了未知的导出内容。')
  }
  let dataFormat: GeneralizedExportConfig['dataFormat']
  const dataFormatRaw = nested['dataFormat']
  if (dataFormatRaw !== undefined && dataFormatRaw !== null) {
    const dataFormatObject = requiredObject(nested, 'dataFormat')
    const formatKind = dataFormatObject['formatKind']
    // 仅 DDL 场景服务端会把 formatKind 序列化为空字符串，等价于未选择数据格式。
    if (formatKind !== undefined && formatKind !== null && formatKind !== '') {
      if (formatKind !== 'CSV' && formatKind !== 'CUT' && formatKind !== 'POS' && formatKind !== 'SQL' && formatKind !== 'PARQUET' && formatKind !== 'ORC' && formatKind !== 'AVRO') throw localError('UNSUPPORTED_DRAFT_FORMAT', '当前页面不支持该数据格式。')
      dataFormat = { formatKind, csvOptions: parseCsvOptions(dataFormatObject), cutOptions: parseCutOptions(dataFormatObject), timestampFormats: parseTimestampFormats(dataFormatObject) }
    }
  }
  const outputConfig = requiredObject(nested, 'outputConfig')
  const outputKind = requiredString(outputConfig, 'outputKind')
  // EX-I6：接受本地路径与受控对象存储输出类型；未知输出目标失败关闭。
  if (outputKind !== 'LOCAL' && outputKind !== 'OSS' && outputKind !== 'S3' && outputKind !== 'COS' && outputKind !== 'OBS') {
    throw localError('RESPONSE_INVALID', '控制面返回了尚未支持的输出目标。')
  }
  return {
    objectScope: {
      database: editing ? draftEditingString(scope, 'database', true) : requiredString(scope, 'database'),
      scopeKind,
      objectTypes: objectTypes.length > 0 ? objectTypes : undefined,
      expressions: expressions.length > 0 ? expressions : undefined,
      excludeTables: excludeTables.length > 0 ? excludeTables : undefined,
    },
    contentSelection: { contentKind },
    dataFormat,
    outputConfig: {
      outputKind,
      filePath: editing ? draftEditingString(outputConfig, 'filePath') : requiredString(outputConfig, 'filePath'),
      logPath: optionalDraftString(outputConfig, 'logPath'),
      skipCheckDir: optionalDraftBoolean(outputConfig, 'skipCheckDir'),
      noNestedDir: optionalBoolean(outputConfig, 'noNestedDir'),
      maxFileSize: optionalNumber(outputConfig, 'maxFileSize'),
      retainEmptyFiles: optionalBoolean(outputConfig, 'retainEmptyFiles'),
      compress: optionalBoolean(outputConfig, 'compress'),
      compressionAlgo: parseCompressionAlgo(outputConfig),
      compressionLevel: optionalNumber(outputConfig, 'compressionLevel'),
      // EX-I4 POS 定版：控制文件目录（--ctl-path），仅 POS 格式携带。
      controlFilePath: optionalDraftString(outputConfig, 'controlFilePath'),
      // EX-I6 对象存储：Multipart 本地临时分块目录（--tmp-path）。
      tmpPath: optionalDraftString(outputConfig, 'tmpPath'),
      // EX-I6 存储凭据槽位：对象存储输出的凭据引用往返；LOCAL 输出不携带。
      storageCredential: parseStorageCredentialReference(outputConfig),
      storageLocationDraft: parseExportStorageLocationDraft(outputConfig, editing),
    },
    filterConfig: parseFilterConfig(nested),
    performanceConfig: parsePerformanceConfig(nested),
    ddlBehavior: parseDDLBehavior(nested),
  }
}

// 编辑草稿只允许明确的空字符串；类型错误不能被解释为未填写。
function draftEditingString(value: Record<string, unknown>, key: string, allowMissing = false): string {
  if (allowMissing && value[key] === undefined) return ''
  if (typeof value[key] !== 'string') throw localError('RESPONSE_INVALID', '导出编辑草稿字段类型无效。')
  return value[key]
}

function parseExportStorageLocationDraft(value: Record<string, unknown>, editing: boolean): GeneralizedExportConfig['outputConfig']['storageLocationDraft'] {
  if (value['storageLocationDraft'] === undefined || value['storageLocationDraft'] === null) return undefined
  if (!editing) throw localError('RESPONSE_INVALID', '完整导出配置包含未完成位置。')
  const location = requiredObject(value, 'storageLocationDraft')
  if (Object.keys(location).some(key => !['bucket', 'path', 'endpoint', 'region'].includes(key))) throw localError('RESPONSE_INVALID', '导出存储位置包含未知字段。')
  return { bucket: draftEditingString(location, 'bucket'), path: draftEditingString(location, 'path'), endpoint: draftEditingString(location, 'endpoint'), region: draftEditingString(location, 'region') }
}

// parseTimestampFormats 按固定字段读取值格式与 NLS 配置，禁止草稿恢复静默丢失已保存选项。
function parseTimestampFormats(dataFormat: Record<string, unknown>): TimestampFormatsOptions | undefined {
  const raw = dataFormat['timestampFormats']
  if (raw === undefined || raw === null) return undefined
  const options = asRecord(raw)
  const formats: TimestampFormatsOptions = {
    dateValueFormat: optionalOptionText(options, 'dateValueFormat'),
    timeValueFormat: optionalOptionText(options, 'timeValueFormat'),
    datetimeValueFormat: optionalOptionText(options, 'datetimeValueFormat'),
    timestampValueFormat: optionalOptionText(options, 'timestampValueFormat'),
    timestampTzValueFormat: optionalOptionText(options, 'timestampTzValueFormat'),
    timestampLtzValueFormat: optionalOptionText(options, 'timestampLtzValueFormat'),
    nlsDateFormat: optionalOptionText(options, 'nlsDateFormat'),
    nlsTimestampFormat: optionalOptionText(options, 'nlsTimestampFormat'),
    nlsTimestampTzFormat: optionalOptionText(options, 'nlsTimestampTzFormat'),
    preserveZeroDatetime: optionalBoolean(options, 'preserveZeroDatetime'),
  }
  return Object.values(formats).every(value => value === undefined) ? undefined : formats
}

// parseDDLBehavior 仅保留公开 DDL 参数；未知序列策略失败关闭，不读取内部 sys 槽位。
function parseDDLBehavior(nested: Record<string, unknown>): DDLBehaviorOptions | undefined {
  const raw = nested['ddlBehavior']
  if (raw === undefined || raw === null) return undefined
  const options = asRecord(raw)
  const policy = optionalOptionText(options, 'sequencePolicy')
  if (policy !== undefined && policy !== 'PRESERVE' && policy !== 'RESTART') throw localError('RESPONSE_INVALID', '控制面返回了无效的序列策略。')
  const ddl: DDLBehaviorOptions = { dropObject: optionalBoolean(options, 'dropObject'), retainSchema: optionalBoolean(options, 'retainSchema'), compactSchema: optionalBoolean(options, 'compactSchema'), addExtraMessage: optionalBoolean(options, 'addExtraMessage'), sequencePolicy: policy }
  return Object.values(ddl).every(value => value === undefined) ? undefined : ddl
}

// parseCsvOptions 解析 CSV 序列化选项；缺省、null 或空值视为未设置。
function parseCsvOptions(dataFormat: Record<string, unknown>): CsvOptions | undefined {
  const raw = dataFormat['csvOptions']
  if (raw === undefined || raw === null) return undefined
  const options = asRecord(raw)
  const quoteMode = options['columnQuoteMode']
  if (quoteMode !== undefined && quoteMode !== null && quoteMode !== '' && (quoteMode !== 'all' && quoteMode !== 'all_not_null' && quoteMode !== 'minimal' && quoteMode !== 'non_numeric' && quoteMode !== 'none')) {
    throw localError('RESPONSE_INVALID', '控制面返回了无效的 CSV 包围模式。')
  }
  return {
    skipHeader: optionalBoolean(options, 'skipHeader'),
    columnSeparator: optionalOptionText(options, 'columnSeparator'),
    columnQuote: optionalOptionText(options, 'columnQuote'),
    columnQuoteMode: (quoteMode as CsvQuoteMode | undefined) ?? undefined,
    escapeCharacter: optionalOptionText(options, 'escapeCharacter'),
    lineSeparator: optionalOptionText(options, 'lineSeparator'),
    nullString: optionalOptionText(options, 'nullString'),
    fileEncoding: optionalOptionText(options, 'fileEncoding'),
    withTrim: optionalBoolean(options, 'withTrim'),
    // EX-I4 POS 定版：CUT 列分隔字符串（--column-splitter）随 CUT 格式往返。
    columnSplitter: optionalOptionText(options, 'columnSplitter'),
  }
}

// parseCutOptions 解析 CUT 序列化选项；缺省、null 或全空值视为未设置。
function parseCutOptions(dataFormat: Record<string, unknown>): CutOptions | undefined {
  const raw = dataFormat['cutOptions']
  if (raw === undefined || raw === null) return undefined
  const options = asRecord(raw)
  const trailDelimiter = optionalBoolean(options, 'trailDelimiter')
  const removeNewline = optionalBoolean(options, 'removeNewline')
  if (trailDelimiter === undefined && removeNewline === undefined) return undefined
  return {
    trailDelimiter: trailDelimiter || undefined,
    removeNewline: removeNewline || undefined,
  }
}

// parseCompressionAlgo 校验压缩算法枚举；缺省视为未设置。
function parseCompressionAlgo(outputConfig: Record<string, unknown>): CompressionAlgo | undefined {
  const raw = outputConfig['compressionAlgo']
  if (raw === undefined || raw === null || raw === '') return undefined
  if (raw !== 'zstd' && raw !== 'zlib' && raw !== 'gzip' && raw !== 'snappy') {
    throw localError('RESPONSE_INVALID', '控制面返回了无效的压缩算法。')
  }
  return raw
}

// parseStorageCredentialReference 解析草稿输出配置中的存储凭据引用；缺省或 null 视为未绑定。
// 只接受非空标识与正修订，绝不接受或回显密钥字段。
function parseStorageCredentialReference(outputConfig: Record<string, unknown>): StorageCredentialReference | undefined {
  const raw = outputConfig['storageCredential']
  if (raw === undefined || raw === null) return undefined
  const reference = asRecord(raw)
  const storageCredentialId = requiredString(reference, 'storageCredentialId')
  const revision = requiredNumber(reference, 'revision')
  if (!Number.isSafeInteger(revision) || revision < 1) {
    throw localError('RESPONSE_INVALID', '控制面返回了无效存储凭据引用。')
  }
  return { storageCredentialId, revision }
}

// parseFilterConfig 按固定字段解析筛选及读取选项；缺省或 null 视为未设置。
function parseFilterConfig(nested: Record<string, unknown>): FilterOptions | undefined {
  const raw = nested['filterConfig']
  if (raw === undefined || raw === null) return undefined
  const options = asRecord(raw)
  const querySql = optionalOptionText(options, 'querySql')
  const queryResultLimit = optionalNumber(options, 'queryResultLimit')
  const includeColumnNames = optionalStringList(options, 'includeColumnNames')
  const excludeColumnNames = optionalStringList(options, 'excludeColumnNames')
  const filter: FilterOptions = {
    querySql,
    queryResultLimit,
    includeColumnNames,
    excludeColumnNames,
    excludeVirtualColumns: optionalBoolean(options, 'excludeVirtualColumns'),
    flashbackScn: optionalNumber(options, 'flashbackScn'),
    flashbackTimestamp: optionalOptionText(options, 'flashbackTimestamp'),
    where: optionalOptionText(options, 'where'),
    partition: optionalOptionText(options, 'partition'),
    excludeDataTypes: optionalStringList(options, 'excludeDataTypes'),
    snapshot: optionalBoolean(options, 'snapshot'),
    weakRead: optionalBoolean(options, 'weakRead'),
    enableHiddenPk: optionalBoolean(options, 'enableHiddenPk'),
  }
  return Object.values(filter).every(value => value === undefined) ? undefined : filter
}

// parsePerformanceConfig 解析 EX-I3 资源选项；缺省或 null 视为未设置。
function parsePerformanceConfig(nested: Record<string, unknown>): PerformanceOptions | undefined {
  const raw = nested['performanceConfig']
  if (raw === undefined || raw === null) return undefined
  const options = asRecord(raw)
  const thread = optionalNumber(options, 'thread')
  const pageSize = optionalNumber(options, 'pageSize')
  const parallelMacro = optionalNumber(options, 'parallelMacro')
  const fetchSize = optionalNumber(options, 'fetchSize')
  const jvmMemory = optionalOptionText(options, 'jvmMemory')
  const blockSize = optionalOptionText(options, 'blockSize')
  if (thread === undefined && pageSize === undefined && parallelMacro === undefined && fetchSize === undefined && jvmMemory === undefined && blockSize === undefined) {
    return undefined
  }
  return { thread, pageSize, parallelMacro, fetchSize, jvmMemory, blockSize }
}

function optionalBoolean(value: Record<string, unknown>, field: string): boolean | undefined {
  const raw = value[field]
  if (raw === undefined || raw === null) return undefined
  if (typeof raw !== 'boolean') throw localError('RESPONSE_INVALID', `控制面返回了无效字段：${field}。`)
  return raw
}

function optionalOptionText(value: Record<string, unknown>, field: string): string | undefined {
  const raw = value[field]
  if (raw === undefined || raw === null || raw === '') return undefined
  if (typeof raw !== 'string') throw localError('RESPONSE_INVALID', `控制面返回了无效字段：${field}。`)
  return raw
}

function optionalStringList(value: Record<string, unknown>, field: string): readonly string[] | undefined {
  const raw = value[field]
  if (raw === undefined || raw === null) return undefined
  if (!Array.isArray(raw) || raw.some((entry) => typeof entry !== 'string' || !entry.trim())) {
    throw localError('RESPONSE_INVALID', `控制面返回了无效字段：${field}。`)
  }
  return raw as readonly string[]
}

function optionalDraftString(value: Record<string, unknown>, field: string): string {
  const raw = value[field]
  if (raw === undefined) return ''
  if (typeof raw !== 'string') throw localError('RESPONSE_INVALID', `控制面返回了无效字段：${field}。`)
  return raw
}

function optionalDraftBoolean(value: Record<string, unknown>, field: string): boolean {
  const raw = value[field]
  if (raw === undefined) return false
  if (typeof raw !== 'boolean') throw localError('RESPONSE_INVALID', `控制面返回了无效字段：${field}。`)
  return raw
}

function parsePrecheck(value: Record<string, unknown>): Precheck {
  return {
    ...(value.submittedTaskId === undefined ? {} : { submittedTaskId: requiredString(value, 'submittedTaskId') }),
    id: requiredString(value, 'id'),
    draftId: requiredString(value, 'draftId'),
    draftRevision: requiredNumber(value, 'draftRevision'),
    configFingerprint: requiredString(value, 'configFingerprint'),
    nodeId: requiredString(value, 'nodeId'),
    status: requiredString(value, 'status'),
    integrityStatus: requiredString(value, 'integrityStatus'),
    results: requiredPrecheckResults(value, 'results'),
    validUntil: requiredString(value, 'validUntil'),
  }
}

function requiredPrecheckResults(value: Record<string, unknown>, field: string): readonly PrecheckResult[] {
  const raw = value[field]
  // 当前报告严格使用七项或九项，历史六项只保留读取；提交资格由业务清单与服务端再次复核。
  const localChecks = ['DATABASE_CONNECTIVITY', 'OBJECT_ACCESS', 'TOOL_ENVIRONMENT', 'NODE_RESOURCE', 'OUTPUT_PATH', 'OUTPUT_EMPTY', 'AVAILABLE_SPACE'] as const
  const storageChecks = ['DATABASE_CONNECTIVITY', 'OBJECT_ACCESS', 'TOOL_ENVIRONMENT', 'NODE_RESOURCE', 'OUTPUT_PATH', 'AVAILABLE_SPACE', 'STORAGE_CONNECTIVITY', 'STORAGE_AUTH', 'STORAGE_WRITE'] as const
  const legacyLocal = ['DATABASE_CONNECTIVITY', 'OBJECT_ACCESS', 'TOOL_ENVIRONMENT', 'OUTPUT_PATH', 'OUTPUT_EMPTY', 'AVAILABLE_SPACE'] as const
  const legacyStorage = ['DATABASE_CONNECTIVITY', 'OBJECT_ACCESS', 'TOOL_ENVIRONMENT', 'AVAILABLE_SPACE', 'STORAGE_CONNECTIVITY', 'STORAGE_AUTH'] as const
  const knownChecks = [...localChecks, ...storageChecks] as const
  if (!Array.isArray(raw) || ![6, 7, 9].includes(raw.length)) throw localError('RESPONSE_INVALID', '控制面返回了无效预检查结果。')
  const results = raw.map((item) => {
    const result = asRecord(item)
    const check = requiredString(result, 'check')
    const status = requiredString(result, 'status')
    if (!(knownChecks as readonly string[]).includes(check)) {
      throw localError('RESPONSE_INVALID', '控制面返回了未知预检查项。')
    }
    if (status !== 'PASSED' && status !== 'FAILED' && status !== 'UNKNOWN') {
      throw localError('RESPONSE_INVALID', '控制面返回了无效预检查状态。')
    }
    return { check, status, evidenceCode: requiredString(result, 'evidenceCode') }
  })
  if (new Set(results.map((result) => result.check)).size !== results.length) {
    throw localError('RESPONSE_INVALID', '控制面返回了重复的预检查项。')
  }
  const orderedChecks = results.map((result) => result.check).join(',')
  if (![localChecks, storageChecks, legacyLocal, legacyStorage].some(checks => orderedChecks === checks.join(','))) {
    throw localError('RESPONSE_INVALID', '控制面返回了未知顺序的预检查项。')
  }
  return results as readonly PrecheckResult[]
}
