import { spawn, execFile } from 'node:child_process'
import { promisify } from 'node:util'
import { createHash } from 'node:crypto'
import { once } from 'node:events'
import { mkdir, readFile, writeFile, copyFile, readdir, stat, rm } from 'node:fs/promises'
import { createInterface } from 'node:readline'
import buildTargets from './build-targets.json' with { type: 'json' }
import { developmentSettings } from './dev/dev-settings.mjs'
import { buildDevelopmentAgentPackages } from './dev/dev-agent-packages.mjs'
import { waitForDevelopmentHealth } from './dev/dev-readiness.mjs'
import { developmentPaths, assertDevelopmentDirectory } from './dev/dev-paths.mjs'
import http from 'node:http'
import net from 'node:net'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { setTimeout as delay } from 'node:timers/promises'

const repository = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')
const mode = process.argv[2]
if (!['server', 'agent'].includes(mode) || process.argv.length !== 3) throw new Error('用法：dev.ps1 [-Agent]')
if (process.platform !== 'win32' || process.arch !== 'x64') throw new Error('当前开发入口仅验证 Windows x86_64')
const paths = developmentPaths(repository, mode)
const { base, component, serverBase } = paths
const localTarget = buildTargets.find(target => target.id === 'windows-x86_64')
const executable = path.join(base, `${component}${localTarget.extension}`)
const publicURL = 'http://127.0.0.1:18443'
const environment = Object.fromEntries(Object.entries(process.env).filter(([key]) => !key.startsWith('LDP_')))
// 启动器自身的变动在重新打开终端后生效，不把旧进程生成的产物标为新版。
const buildScripts = createHash('sha256').update(JSON.stringify(buildTargets))
  .update(await readFile(import.meta.filename)).update(await readFile(new URL('./dev/dev-agent-packages.mjs', import.meta.url))).digest()
let child, vite, closing = false, lock, input, reloadRequested = false

async function configure(file) {
  const original = JSON.parse(await readFile(file))
  developmentSettings(original, mode)
}

function launch(command, args, options = {}) {
  const process = spawn(command, args, { cwd: repository, env: environment, stdio: 'inherit', windowsHide: true, ...options })
  // 立即注册退出承诺，避免进程快速退出后才开始等待。
  process.finished = new Promise((resolve, reject) => {
    process.once('error', reject)
    process.once('exit', code => resolve(code))
  })
  process.finished.catch(() => {})
  return process
}
async function command(program, args, options) {
  const result = await launch(program, args, options).finished
  if (result !== 0) throw new Error(`${path.basename(program)} 执行失败 (${result})`)
}
async function exists(file) { try { await stat(file); return true } catch (error) { if (error.code === 'ENOENT') return false; throw error } }
function buildGo(output, componentName, target) {
  const env = { ...environment, CGO_ENABLED: '0', GOOS: target.goos, GOARCH: target.goarch }
  return command('go', ['build', '-trimpath', '-o', output, `./cmd/${componentName}`], { env })
}
async function build() {
  const began = performance.now()
  if (mode === 'agent') {
    await rm(executable, { force: true })
    await buildGo(executable, component, localTarget)
    return
  }
  const [source, { stdout }] = await Promise.all([
    snapshot(),
    promisify(execFile)('go', ['env', '-json', 'GOVERSION', 'GOROOT', 'GOFLAGS', 'GOEXPERIMENT', 'GOAMD64', 'GOARM64', 'GOWORK', 'GOTOOLCHAIN'], { env: environment, windowsHide: true }),
  ])
  const env = JSON.parse(stdout)
  const cacheable = !env.GOFLAGS && (!env.GOWORK || env.GOWORK === 'off')
  const key = createHash('sha256').update(source).update(stdout).update(buildScripts).digest('hex')
  const manifest = path.join(base, 'dev-build.json')
  const outputs = [executable, ...buildTargets.flatMap(target => {
    const files = target.goos === 'windows' ? ['启动.cmd', 'manage.ps1'] : ['start.sh']
    return ['ldp_agent' + target.extension, ...files].map(file => path.join(base, 'agents', target.id, file))
  })]
  const digest = async () => {
    const hash = createHash('sha256')
    for (const file of outputs) hash.update(createHash('sha256').update(await readFile(file)).digest())
    return hash.digest('hex')
  }
  if (cacheable) {
    try {
      const saved = JSON.parse(await readFile(manifest, 'utf8'))
      if (saved?.key === key && saved.digest === await digest()) {
        console.log('复用已校验的控制面与三平台 Agent，耗时 %d ms', Math.round(performance.now() - began))
        return source
      }
    } catch (error) {
      if (!(error instanceof SyntaxError) && error.code !== 'ENOENT') throw error
    }
  }
  await rm(manifest, { force: true })
  console.log('正在构建控制面…')
  await rm(executable, { force: true })
  await buildGo(executable, component, localTarget)
  console.log('控制面构建耗时 %d ms，正在并行构建三平台 Agent…', Math.round(performance.now() - began))
  await buildDevelopmentAgentPackages(repository, serverBase, (output, target) => buildGo(output, 'ldp_agent', target))
  if (source !== await snapshot()) throw new Error('构建中源码发生变化，请重新构建')
  if (cacheable) await writeFile(manifest, JSON.stringify({ key, digest: await digest() }), { flag: 'wx' })
  console.log('构建总耗时 %d ms', Math.round(performance.now() - began))
  return source
}

async function snapshot() {
  const files = []
  async function visit(directory) {
    const entries = await readdir(directory, { withFileTypes: true })
    await Promise.all(entries.map(async entry => {
      const file = path.join(directory, entry.name)
      if (entry.isDirectory()) await visit(file)
      else files.push(file)
    }))
  }
  const directories = [`cmd/${component}`, 'internal', 'contracts', 'migrations']
  if (mode === 'server') directories.push('cmd/ldp_agent', 'scripts/distribution')
  await Promise.all(directories.map(directory => visit(path.join(repository, directory))))
  for (const file of ['go.mod', 'go.sum']) files.push(path.join(repository, file))
  // 包含 go:embed 的图片、登录页和 JDBC 资源；限制并发并按固定顺序合并摘要。
  files.sort()
  const hash = createHash('sha256')
  for (let i = 0; i < files.length; i += 32) {
    const batch = files.slice(i, i + 32)
    const data = await Promise.all(batch.map(file => readFile(file)))
    batch.forEach((file, index) => hash.update(file).update(createHash('sha256').update(data[index]).digest()))
  }
  return hash.digest('hex')
}
async function stop() {
  if (!child || child.exitCode !== null) return
  await writeFile(path.join(base, 'dev.stop'), '')
  const result = await Promise.race([child.finished.then(() => true), delay(25000, null, { ref: false }).then(() => false)])
  if (!result) throw new Error('开发进程未正常停止，已阻止替换二进制；请检查终端')
  child = undefined
}
async function checkPort(port) {
  const server = net.createServer()
  server.listen(port, '127.0.0.1')
  await once(server, 'listening')
  await new Promise(resolve => server.close(resolve))
}
async function health(timeoutMs = 2000) {
  return new Promise((resolve, reject) => {
    const request = http.get(`${publicURL}/healthz`, response => {
      response.resume()
      response.statusCode === 200 ? resolve() : reject(new Error(`健康响应无效（HTTP ${response.statusCode}）`))
    })
    // 从请求创建起计时，覆盖连接和等待响应；完成后清理计时器。
    const timer = setTimeout(() => request.destroy(new Error('健康检查超时')), timeoutMs)
    request.once('close', () => clearTimeout(timer))
    request.on('error', error => reject(new Error(error.code ? `健康连接失败（${error.code}）` : error.message)))
  })
}
async function start() {
  await rm(path.join(base, 'dev.stop'), { force: true })
  if (mode === 'server') await checkPort(18443)
  child = launch(executable, mode === 'server' ? ['-dev-web-url', 'http://127.0.0.1:15173'] : ['-dev-watch'])
  if (mode === 'server') {
    console.log('正在等待开发控制面就绪（最多 120 秒，包含 SQLite 校验与迁移）…')
    await waitForDevelopmentHealth({
      // 编译期间 Vite 已并行预热，确认前后端都能响应后才报告可访问。
      probe: async timeout => {
        await health(timeout)
        const response = await fetch('http://127.0.0.1:15173/@vite/client', { signal: AbortSignal.timeout(Math.ceil(timeout)), redirect: 'error' })
        await response.body?.cancel()
        if (!response.ok) throw new Error('Vite 尚未就绪')
      },
      exited: () => child.exitCode ?? child.signalCode ?? vite.exitCode ?? vite.signalCode,
      canceled: () => closing,
    })
  } else {
    await delay(1000)
    if (child.exitCode !== null) throw new Error('开发 Agent 启动失败')
  }
  console.log(mode === 'server' ? `开发服务：${publicURL}；前端保存即更新。` : '开发 Agent 已启动；首次启动请在「执行节点」核对识别码并确认接入。')
  console.log('Go 改动不会自动重启；结束任务后输入 r 并回车应用修改。')
}
async function initialize() {
  if (mode === 'server') {
    await mkdir(path.join(base, 'web'), { recursive: true })
    await copyFile(path.join(repository, 'web', 'index.html'), path.join(base, 'web', 'index.html'))
    if (!await exists(path.join(base, 'data', 'settings.json'))) {
      // 由 PowerShell 隐藏密码输入，仅通过标准输入传给初始化程序。
      await command('powershell.exe', ['-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', path.join(repository, 'scripts', 'dev', 'dev-initialize.ps1')])
    }
    await configure(path.join(base, 'data', 'settings.json'))
  } else {
    await health()
    const configPath = path.join(base, 'agent-config.json')
    if (!await exists(configPath)) {
      await writeFile(configPath, JSON.stringify({ formatVersion: 'agent-bundle-config-v1', controlPlaneUrl: publicURL, stateDirectory: 'data/agent-security' }))
    }
    await configure(configPath)
    await command(executable, ['-initialize'])
  }
}
async function cleanup() {
  try { await stop() }
  finally { if (vite && vite.exitCode === null) { vite.kill(); await vite.finished } }
}
process.on('SIGINT', () => { closing = true })
process.on('SIGTERM', () => { closing = true })
try {
  await assertDevelopmentDirectory(paths)
  await mkdir(base, { recursive: true })
  // 用本机独占端口防止重复监视器；进程退出后系统释放，不遗留锁文件。
  lock = net.createServer()
  lock.listen(mode === 'server' ? 18444 : 18445, '127.0.0.1')
  await once(lock, 'listening')
  if (mode === 'server') { await checkPort(18443); await checkPort(15173) }
  if (mode === 'server') {
    // Vite 不能与启动器争抢终端输入；r 只触发控制面的正常停止、重建和恢复。
    vite = launch(process.execPath, [path.join(repository, 'web/node_modules/vite/bin/vite.js')], { cwd: path.join(repository, 'web'), stdio: ['ignore', 'inherit', 'inherit'] })
  }
  const built = await build()
  await initialize()
  let previous = built ?? await snapshot()
  await start()
  input = createInterface({ input: process.stdin, terminal: false })
  input.on('line', line => { if (line.trim().toLowerCase() === 'r') reloadRequested = true })
  while (!closing) {
    await delay(1000)
    if (vite && vite.exitCode !== null) throw new Error('Vite 已退出')
    if (child && child.exitCode !== null) throw new Error('开发服务意外退出，请检查日志后重新启动开发入口')
    const current = await snapshot()
    const changed = current !== previous
    previous = current
    if (changed) console.log('检测到 Go/契约源码变化；当前测试继续运行。结束测试后输入 r 并回车重启。')
    if (!reloadRequested) continue
    reloadRequested = false
    await stop()
    try { await build(); if (!closing) await start() }
    catch (error) {
      await stop()
      child = undefined
      console.error(`${error.message}；保留数据，修复后输入 r 并回车重试。`)
    }
  }
} catch (error) {
  console.error(error.message)
  process.exitCode = 1
} finally {
  input?.close()
  try { await cleanup() } catch (error) { console.error(error.message); process.exitCode = 1 }
  if (lock?.listening) lock.close()
}
