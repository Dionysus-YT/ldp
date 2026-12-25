import { execFileSync } from 'node:child_process'

const cwd = new URL('../', import.meta.url)
const roots = ['cmd', 'contracts', 'internal', 'migrations']
const packages = roots.map(root => `./${root}/...`)
// gofmt 的非零退出和输出待格式化文件都必须阻断。
const files = execFileSync('gofmt', ['-l', ...roots], { cwd, encoding: 'utf8' })
if (files) throw new Error(`以下 Go 文件需要格式化：\n${files}`)
for (const command of ['test', 'vet']) {
  execFileSync('go', [command, ...packages], { cwd, stdio: 'inherit' })
}
