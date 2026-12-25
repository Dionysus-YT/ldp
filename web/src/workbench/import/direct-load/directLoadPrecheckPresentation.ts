import type { DirectLoadCheck } from '@/api/directLoad'

/** 修正入口只使用当前证据；环境能力缺失不能引导用户反复修改业务参数，失效或等待结果不沿用旧入口。 */
export function directLoadCheckRecovery(check: DirectLoadCheck | undefined, result: DirectLoadCheck['results'][number] | undefined, expired: boolean) {
  if (!check || expired || ['INVALIDATED', 'EXPIRED', 'PENDING', 'LEASED'].includes(check.status) || !result || result.status === 'PASSED') return undefined
  if (result.evidenceCode === 'DIRECT_LOAD_PROBE_NOT_CONFIGURED') return 'NODE_SETUP' as const
  return result.status === 'FAILED' ? 'CONFIGURATION' as const : undefined
}

export const directLoadCheckItems = [
  { check: 'TOOL_ENVIRONMENT', name: '工具环境', step: 3 }, { check: 'NODE_RESOURCE', name: '节点资源', step: 3 },
  { check: 'INPUT_FILES', name: '单表文件集合', step: 3 }, { check: 'DATABASE_CONNECTIVITY', name: 'SQL 连接', step: 1 },
  { check: 'RPC_CONNECTIVITY', name: 'RPC 连接', step: 1 }, { check: 'DIRECT_LOAD_VERSION', name: '旁路版本矩阵', step: 1 },
  { check: 'WRITE_ACCESS', name: '写入授权与视图访问', step: 2 }, { check: 'DIRECT_LOAD_STRUCTURE', name: '结构与替换条件', step: 2 },
  { check: 'DIRECT_LOAD_CONFIG', name: 'Direct Load 节点配置', step: 4 },
] as const

/** 总览和步骤进度只消费旁路九项当前证据；过期、未返回和请求等待不能复用旧成功。 */
export function directLoadPrecheckProgress(check: DirectLoadCheck | undefined, expired: boolean) {
  if (!check || expired || ['INVALIDATED', 'EXPIRED', 'PENDING', 'LEASED'].includes(check.status)) return 0
  return Math.round(directLoadCheckItems.filter(item => check.results.find(result => result.check === item.check)?.status === 'PASSED').length * 100 / directLoadCheckItems.length)
}

/** 领域检查失败与证据不足均表达阻断。 */
export function directLoadPrecheckOverview(check: DirectLoadCheck | undefined, expired: boolean, checking: boolean) {
  if (check && (expired || ['INVALIDATED', 'EXPIRED'].includes(check.status))) return { type: 'warning' as const, message: '旁路预检查已失效，请重新检查' }
  if (checking || check && ['PENDING', 'LEASED'].includes(check.status)) return { type: 'info' as const, message: '正在核对旁路执行条件' }
  if (!check) return { type: 'info' as const, message: '旁路执行条件尚未全部确认' }
  if (check.results.some(result => result.status === 'FAILED')) return { type: 'error' as const, message: '旁路预检查未通过，提交已阻断' }
  if (check.status !== 'SUCCEEDED' || check.integrityStatus !== 'COMPLETE' || directLoadPrecheckProgress(check, false) !== 100) return { type: 'error' as const, message: '旁路预检查存在无法确认项，提交已阻断' }
  return { type: 'success' as const, message: '当前预检查通过' }
}

/** 安全原因只由固定证据码解释；未知不能映射为通过。 */
export function directLoadCheckPresentation(check: DirectLoadCheck | undefined, result: DirectLoadCheck['results'][number] | undefined, expired: boolean, format?: string) {
  if (!check) return { status: 'default' as const, text: '未开始', detail: '等待检查结果。' }
  if (expired || ['INVALIDATED', 'EXPIRED'].includes(check.status)) return { status: 'warning' as const, text: '已失效', detail: '配置或证据已经变化，请重新预检查。' }
  if (['PENDING', 'LEASED'].includes(check.status)) return { status: 'processing' as const, text: '检查中', detail: '等待 Agent 返回受控事实。' }
  if (result?.status === 'PASSED' && result.check === 'WRITE_ACCESS') return { status: 'success' as const, text: '通过', detail: '已核对账号授权和必要系统视图的读取权限。未试写，目标表是否存在由结构检查确认。' }
  if (result?.status === 'PASSED') return { status: 'success' as const, text: '通过', detail: '当前检查证据已核验；提交前仍须确认风险。' }
  if (result?.check === 'INPUT_FILES' && result.evidenceCode === 'DIRECT_LOAD_NO_MATCHING_FILES') {
    return { status: 'error' as const, text: '未通过', detail: `未匹配到符合命名规则的${format ? ' ' + format + ' ' : ''}数据文件。请核对输入路径、文件格式和文件名。` }
  }
  if (result?.evidenceCode === 'PRECHECK_BLOCKED_BY_INPUT_FILES') return { status: 'warning' as const, text: '前置阻断，未执行', detail: '未取得有效的单表文件集合，本项未执行。请先修正输入文件并重新预检查。' }
  if (result?.check === 'DIRECT_LOAD_VERSION') {
    const reasons: Record<string, string> = {
      DIRECT_LOAD_UNAVAILABLE: '版本信息不完整或组合尚未验证。请核对 OBLOADER 和 OBServer 版本，经 ODP 连接时还需核对 ODP 版本。',
      DIRECT_LOAD_TOOL_VERSION_UNAVAILABLE: '未能核验 OBLOADER 主包版本。请检查执行节点的工具目录、主 JAR 完整性和读取权限。',
      DIRECT_LOAD_OBSERVER_VERSION_UNAVAILABLE: '未取得可识别的 OBServer 版本。请核对当前连接能否读取 OB_VERSION() 的版本号。',
      DIRECT_LOAD_ODP_VERSION_UNAVAILABLE: '未取得可识别的 ODP 版本。请核对连接场景及代理是否支持返回 SHOW PROXYINFO BINARY 版本信息。SQL 和 RPC 连通无法证明代理版本。',
      DIRECT_LOAD_VERSION_UNVERIFIED: '当前 OBServer 版本与连接场景的组合尚未验证，不能提交旁路导入。',
      DIRECT_LOAD_VERSION_UNSUPPORTED: '工具、OBServer 或 ODP 版本不符合当前连接场景的准入条件，请核对版本矩阵。',
    }
    const detail = reasons[result.evidenceCode]
    if (detail) return result.status === 'FAILED' ? { status: 'error' as const, text: '未通过', detail } : { status: 'warning' as const, text: '无法确认', detail }
  }
  const structureReasons: Record<string, string> = {
    DIRECT_LOAD_TABLE_NOT_FOUND: '目标表不存在，请核对 Schema 和表名；旁路不会创建表。',
    DIRECT_LOAD_BIT_BLOCKED: '目标表含 BIT 列，超出当前平台受控范围；请使用其他已验证导入方式。',
    DIRECT_LOAD_BINARY_BLOCKED: '目标表含受限二进制列（如 RAW、BINARY），超出当前平台受控范围；请使用其他已验证导入方式。',
    DIRECT_LOAD_VIRTUAL_BLOCKED: '目标表含虚拟生成列，当前旁路范围不允许该结构。',
    DIRECT_LOAD_REPLACE_INDEX_BLOCKED: '目标表非空且有索引，不能执行当前增量替换；请关闭“替换数据”并重新检查。',
    DIRECT_LOAD_REPLACE_LOB_BLOCKED: '目标表非空且有 LOB 列，不能执行当前增量替换；请关闭“替换数据”并重新检查。',
    DIRECT_LOAD_TABLE_FACT_UNAVAILABLE: '无法确认目标表是否存在或完整读取表结构。请核对库名、表名和元数据权限。旁路导入不会建表。',
  }
  if (result?.check === 'DIRECT_LOAD_STRUCTURE' && structureReasons[result.evidenceCode]) return { status: result.status === 'FAILED' ? 'error' as const : 'warning' as const, text: result.status === 'FAILED' ? '未通过' : '无法确认', detail: structureReasons[result.evidenceCode]! }
  if (result?.evidenceCode.startsWith('PRECHECK_BLOCKED_BY_')) return { status: 'warning' as const, text: '前置阻断，未执行', detail: '依赖的工具或数据库检查未通过，本项未执行。' }
  if (result?.status === 'FAILED') return { status: 'error' as const, text: '未通过', detail: '当前检查事实未满足旁路要求，请修正后重试。' }
  return { status: 'warning' as const, text: '无法确认', detail: result?.evidenceCode === 'DIRECT_LOAD_PROBE_NOT_CONFIGURED' ? '检查能力未配置。' : '当前证据不足，不能提交。' }
}
