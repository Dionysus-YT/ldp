import { afterEach, expect, it, vi } from 'vitest'
import { copyPlainText, requestUUID } from './httpBrowser'

afterEach(() => vi.unstubAllGlobals())

it('内网 HTTP 缺少 randomUUID 时仍生成独立的 UUIDv4', () => {
  vi.stubGlobal('crypto', { getRandomValues: crypto.getRandomValues.bind(crypto) })
  const id = requestUUID()
  expect(id).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/)
  expect(requestUUID()).not.toBe(id)
})

it('无剪贴板接口时复制失败也清理临时输入', async () => {
  const field = { style: {}, value: '', select: vi.fn(), remove: vi.fn() }
  vi.stubGlobal('navigator', {})
  vi.stubGlobal('HTMLElement', class {})
  vi.stubGlobal('document', { createElement: () => field, body: { appendChild: vi.fn() }, execCommand: () => false })
  await expect(copyPlainText('synthetic')).rejects.toThrow('浏览器不支持自动复制')
  expect(field.value).toBe('')
  expect(field.remove).toHaveBeenCalledOnce()
})
