import { lstat } from 'node:fs/promises'
import path from 'node:path'

// developmentPaths 明确区分启动模式与本地组件目录，不从历史目录名推导程序名。
export function developmentPaths(repository, mode) {
  if (!['server', 'agent'].includes(mode)) throw new Error('开发组件模式无效')
  const component = mode === 'server' ? 'ldp_server' : 'ldp_agent'
  return {
    component,
    base: path.join(repository, 'var', 'dev', component),
    serverBase: path.join(repository, 'var', 'dev', 'ldp_server'),
    legacyBase: path.join(repository, 'var', 'dev', mode === 'server' ? 'control-plane' : 'agent'),
  }
}

// assertDevelopmentDirectory 发现旧路径时停止启动，避免创建第二份数据或身份。
export async function assertDevelopmentDirectory(paths) {
  try { await lstat(paths.legacyBase) }
  catch (error) { if (error.code === 'ENOENT') return; throw error }
  throw new Error(`发现旧开发路径 ${paths.legacyBase}；请先迁移原目录或核对并移除旧链接，不能创建第二份数据或节点身份`)
}
