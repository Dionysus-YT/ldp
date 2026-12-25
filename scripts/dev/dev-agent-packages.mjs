import { copyFile, mkdir, mkdtemp, rename, rm, stat } from 'node:fs/promises'
import path from 'node:path'
import buildTargets from '../build-targets.json' with { type: 'json' }

// buildDevelopmentAgentPackages 在独立目录构建三平台下载资源，全部完成后发布；不操作运行数据或 Agent 身份。
export async function buildDevelopmentAgentPackages(repository, controlBase, buildAgent) {
  await mkdir(controlBase, { recursive: true })
  const staging = await mkdtemp(path.join(controlBase, '.agents-build-'))
  const destination = path.join(controlBase, 'agents')
  const previous = `${staging}-previous`
  let retained = false
  try {
    const results = await Promise.allSettled(buildTargets.map(async target => {
      const directory = path.join(staging, target.id)
      await mkdir(directory)
      const binary = path.join(directory, `ldp_agent${target.extension}`)
      await buildAgent(binary, target)
      const info = await stat(binary)
      if (!info.isFile() || info.size === 0) throw new Error(`Agent ${target.id} 构建输出无效`)
      const launchers = target.goos === 'windows' ? ['启动.cmd', 'manage.ps1'] : ['start.sh']
      for (const launcher of launchers) {
        await copyFile(path.join(repository, 'scripts', 'distribution', launcher), path.join(directory, launcher))
      }
    }))
    // 等全部写入结束后才能清理暂存目录，避免失败时其他构建仍在写文件。
    const failed = results.find(result => result.status === 'rejected')
    if (failed) throw failed.reason
    // 失败构建不得替换上一套完整资源；正常开发重建在控制面停服后进入此发布步骤。
    try { await rename(destination, previous); retained = true }
    catch (error) { if (error.code !== 'ENOENT') throw error }
    try { await rename(staging, destination) }
    catch (error) {
      if (retained) await rename(previous, destination)
      throw error
    }
    if (retained) await rm(previous, { recursive: true, force: true })
  } finally {
    // staging 是 controlBase 内由 mkdtemp 创建的本次独占目录，只清除未发布的临时构建。
    await rm(staging, { recursive: true, force: true })
  }
}
