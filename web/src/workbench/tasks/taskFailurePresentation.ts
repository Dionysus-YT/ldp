import type { TaskLog } from '@/api/browser'

// taskFailureSummary 使用日志读取时已识别的最后一条脱敏错误；未读取日志时保留待核对事实。
export function taskFailureSummary(state: string | undefined, lastError: TaskLog | undefined): string | undefined {
  if (state !== 'FAILED') return undefined
  return lastError?.message.trim() ?? '暂未收到可展示的具体工具错误，可在执行日志中核对。'
}
