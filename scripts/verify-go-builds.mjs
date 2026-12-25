import { spawnSync } from 'node:child_process'
import path from 'node:path'
import buildTargets from './build-targets.json' with { type: 'json' }

const [selection, outputDirectory] = process.argv.slice(2)
const targets = selection === 'all' ? buildTargets : buildTargets.filter(target => target.id === selection)
if (process.argv.length !== 4 || !outputDirectory || targets.length === 0) {
  const supportedTargets = buildTargets.map(target => target.id).join('|')
  throw new Error(`用法 node scripts/verify-go-builds.mjs <all|${supportedTargets}> <输出目录>`)
}

for (const { id, goos, goarch, extension } of targets) {
  const env = { ...process.env, CGO_ENABLED: '0', GOOS: goos, GOARCH: goarch }
  const output = name => path.join(outputDirectory, `${name}-${id}${extension}`)
  const commands = [
    ['build', '-trimpath', '-o', output('ldp_server'), './cmd/ldp_server'],
    ['build', '-trimpath', '-o', output('ldp_agent'), './cmd/ldp_agent'],
    ['test', '-c', '-o', output('migration-test'), './internal/server/migrate'],
  ]
  for (const args of commands) {
    const result = spawnSync('go', args, { env, stdio: 'inherit' })
    if (result.error) throw result.error
    if (result.status !== 0) throw new Error(`${id} 的 ${args.at(-1)} 构建失败`)
  }
}
