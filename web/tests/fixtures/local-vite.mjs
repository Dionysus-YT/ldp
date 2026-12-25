import { once } from 'node:events'
import { join } from 'node:path'
import process from 'node:process'
import { fileURLToPath, pathToFileURL, URL } from 'node:url'
import { createServer } from 'vite'

const root = fileURLToPath(new URL('../../', import.meta.url))
const host = '127.0.0.1'

async function startLocalVite() {
  const vite = await createServer({ root, configFile: join(root, 'vite.platform.config.ts'), logLevel: 'silent' })
  try {
    const server = vite.httpServer
    if (!server) throw new Error('缺少测试 HTTP 服务')
    // Vite 的 listen(0) 会选择其默认端口。直接让已有 HTTP 服务绑定 0，不先占用再释放。
    const listening = once(server, 'listening')
    server.listen(0, host)
    await listening
    const address = server.address()
    if (!address || typeof address === 'string' || address.address !== host || !address.port) {
      throw new Error('测试服务未绑定动态 IPv4 回环端口')
    }
    return { origin: `http://${host}:${address.port}`, close: () => vite.close() }
  } catch (error) {
    await vite.close()
    throw error
  }
}

export default async function setup() {
  const fixture = await startLocalVite()
  const previous = process.env.PLAYWRIGHT_TEST_BASE_URL
  process.env.PLAYWRIGHT_TEST_BASE_URL = fixture.origin
  return async () => {
    try {
      await fixture.close()
    } finally {
      if (previous === undefined) delete process.env.PLAYWRIGHT_TEST_BASE_URL
      else process.env.PLAYWRIGHT_TEST_BASE_URL = previous
    }
  }
}

// Go 的隔离 HMR 测试通过标准输入持有子进程，关闭管道即请求完整清理。
if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
  const fixture = await startLocalVite()
  try {
    const stopped = once(process.stdin, 'end')
    process.stdin.resume()
    process.stdout.write(`${fixture.origin}\n`)
    await stopped
  } finally {
    await fixture.close()
  }
}
