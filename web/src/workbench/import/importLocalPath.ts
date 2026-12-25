import type { ExecutionNodeSummary } from '@/api/browser'

// 保留输入框原文，保存和预检查统一使用节点本地路径，不推断目录存在或访问权限。
export function importLocalPath(path: string, platform?: ExecutionNodeSummary['platform']): string {
  if (platform !== 'WINDOWS_AMD64') return path
  const local = path.replace(/^\/(?=[a-zA-Z]:\/)/, '')
  return /^[a-zA-Z]:[\\/]/.test(local) ? local.replaceAll('/', '\\') : path
}
