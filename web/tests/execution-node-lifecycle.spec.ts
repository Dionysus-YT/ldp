import { expect, test, type Page, type Route } from '@playwright/test'
import { mockFacts } from './fixtures/facts'

const time = '2026-10-09T00:00:00Z'
function node(id: string, associated = false) {
  return { id, displayName: `合成节点 ${id}`, platform: 'WINDOWS_AMD64', managementState: 'DISABLED', agentAssociationStatus: associated ? 'ASSOCIATED' : 'PENDING', heartbeatStatus: associated ? 'ONLINE' : 'NEVER_CONNECTED', lastHeartbeatAt: associated ? time : null, environmentStatus: associated ? 'EXPIRED' : 'NOT_CHECKED', capacityStatus: associated ? 'AVAILABLE' : 'UNKNOWN', acceptsNewTasks: false, unavailableReasons: [associated ? 'ENVIRONMENT_EXPIRED' : 'AGENT_ASSOCIATION_REQUIRED'], revision: 1, updatedAt: time, createdAt: time, allowedRoots: ['/E:/synthetic-exports'], toolHome: 'E:/synthetic-tools', javaPath: 'C:/synthetic-java' }
}
async function navigate(page: Page, path: string) {
  // 真实路由复用实例，不通过刷新或组件 key 掩盖旧回调问题。
  await page.evaluate(async path => {
    const modulePath = '/src/router/index.ts'
    const { router } = await import(/* @vite-ignore */ modulePath)
    await router.push(path)
  }, path)
}
async function reads(page: Page, associated = false) {
  await mockFacts(page)
  await page.route('**/api/v2/execution-nodes/*', route => {
    const id = new URL(route.request().url()).pathname.split('/').pop()!
    return route.fulfill({ json: { item: node(id, associated) } })
  })
}

test('节点详情同实例隔离迟到刷新，切换不残留对话框', async ({ page }, info) => {
  const errors: string[] = []; page.on('pageerror', error => errors.push(error.message))
  await reads(page); await page.goto('/nodes/A'); await expect(page.getByRole('heading', { name: '合成节点 A' })).toBeVisible()
  await page.locator('.node-detail-header').evaluate(element => element.setAttribute('data-instance', 'retained'))
  const held: Route[] = []
  await page.route('**/api/v2/execution-nodes/A', route => { held.push(route) })
  await page.getByRole('button', { name: '刷新节点详情' }).click(); await expect.poll(() => held.length).toBe(1)
  await navigate(page, '/nodes/B'); await expect(page.getByRole('heading', { name: '合成节点 B' })).toBeVisible()
  await held[0]!.fulfill({ json: { item: node('A') } }).catch(() => {})
  await expect(page.locator('.node-detail-header')).toHaveAttribute('data-instance', 'retained'); await expect(page.getByRole('heading', { name: '合成节点 B' })).toBeVisible()
  await navigate(page, '/nodes/C'); await expect(page.getByRole('heading', { name: '合成节点 C' })).toBeVisible(); await expect(page.getByRole('dialog')).toHaveCount(0)
  expect(await page.evaluate(() => Object.keys(localStorage).some(key => /enrollment|registration/i.test(key)))).toBe(false)
  await page.screenshot({ path: info.outputPath('node-detail-route-isolation.png'), fullPage: true }); expect(errors).toEqual([])
})

test('节点编辑 A → B → C保持实例，保存期阻断切换，迟到读取不能覆盖新表单', async ({ page }, info) => {
  await reads(page); await page.goto('/nodes/A/edit'); await expect(page.getByLabel('节点名称', { exact: true })).toHaveValue('合成节点 A')
  const heading = page.locator('.node-editor h2.ant-drawer-title')
  await heading.evaluate(element => element.setAttribute('data-instance', 'retained'))
  const writes: Route[] = []; await page.route('**/api/v2/execution-nodes/A', route => {
    if (route.request().method() === 'PATCH') writes.push(route)
    else return route.fulfill({ json: { item: node('A') } })
  })
  await page.getByRole('button', { name: '保存修改' }).click(); await expect.poll(() => writes.length).toBe(1)
  await navigate(page, '/nodes/B/edit'); await expect(page).toHaveURL(/\/nodes\/A\/edit$/)
  await writes[0]!.fulfill({ json: { item: { ...node('A'), revision: 2 } } }).catch(() => {})
  await expect(page.getByText(/节点配置已保存/)).toBeVisible()
  await navigate(page, '/nodes/B/edit'); await expect(page.getByLabel('节点名称', { exact: true })).toHaveValue('合成节点 B')
  await expect(heading).toHaveAttribute('data-instance', 'retained')
  const held: Route[] = []; await page.route('**/api/v2/execution-nodes/C', route => { held.push(route) })
  await navigate(page, '/nodes/C/edit'); await expect.poll(() => held.length).toBe(1)
  await navigate(page, '/nodes/A/edit'); await expect(page.getByRole('heading', { name: '编辑执行节点' })).toBeVisible()
  await expect(heading).toHaveAttribute('data-instance', 'retained'); await held[0]!.fulfill({ json: { item: node('C') } }).catch(() => {})
  await expect(page.getByLabel('节点名称', { exact: true })).toHaveValue('合成节点 A'); await expect(page.getByLabel('任务数据目录白名单', { exact: true })).toHaveValue('/E:/synthetic-exports')
  await page.setViewportSize({ width: 640, height: 720 }); expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await page.screenshot({ path: info.outputPath('node-form-mode-reset.png'), fullPage: true })
})

test('审批防重，离开后迟到的批准响应不能打开编辑页', async ({ page }) => {
  await reads(page)
  await page.route('**/api/v2/agent-admissions', route => route.fulfill({ json: { items: [{ id: 'req', hostname: 'host-a', code: '123456789A', sourceIp: '127.0.0.1', platform: 'WINDOWS_AMD64' }] } }))
  const posts: Route[] = []
  await page.route('**/api/v2/agent-admissions/req:approve', route => { posts.push(route) })
  await page.goto('/nodes')
  await page.getByRole('tab', { name: /待接入申请/ }).click()
  const button = page.getByRole('button', { name: '确认接入' })
  await button.click()
  await expect(button).toBeDisabled()
  await expect.poll(() => posts.length).toBe(1)
  await navigate(page, '/nodes/B')
  await posts[0]!.fulfill({ status: 201, json: { id: 'C' } })
  await expect(page.getByRole('heading', { name: '合成节点 B' })).toBeVisible()
})

test('环境操作旧响应不写新节点，单次延迟刷新在离开页面时取消', async ({ page }) => {
  await reads(page, true); await page.clock.install(); const counts = { A: 0, B: 0 }
  await page.route('**/api/v2/execution-nodes/*', route => {
    const id = new URL(route.request().url()).pathname.split('/').pop()! as 'A' | 'B'
    counts[id]++; return route.fulfill({ json: { item: node(id, true) } })
  })
  const operations: Route[] = []; await page.route('**/api/v2/execution-nodes/*:environment-check', route => { operations.push(route) })
  await page.goto('/nodes/A'); await page.getByRole('button', { name: '检查节点环境' }).click(); await expect.poll(() => operations.length).toBe(1)
  await navigate(page, '/nodes/B'); await expect(page.getByRole('heading', { name: '合成节点 B' })).toBeVisible()
  await operations[0]!.fulfill({ json: { item: { ...node('A', true), revision: 2 } } }).catch(() => {})
  await expect(page.getByRole('heading', { name: '合成节点 B' })).toBeVisible(); await page.getByRole('button', { name: '检查节点环境' }).click(); await expect.poll(() => operations.length).toBe(2)
  await operations[1]!.fulfill({ json: { item: { ...node('B', true), revision: 2 } } }); await expect(page.getByText('已请求环境检查。', { exact: true })).toBeVisible()
  await navigate(page, '/nodes'); await page.clock.runFor(3000); expect(counts).toEqual({ A: 1, B: 1 })
})
