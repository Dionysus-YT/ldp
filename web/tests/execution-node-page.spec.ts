import { expect, test } from '@playwright/test'

const fixedTime = '2026-09-16T00:00:00Z'
const pendingNode = {
  id: 'synthetic-node', displayName: '合成执行节点', platform: 'WINDOWS_AMD64',
  managementState: 'DISABLED', agentAssociationStatus: 'PENDING', heartbeatStatus: 'NEVER_CONNECTED',
  lastHeartbeatAt: null, environmentStatus: 'NOT_CHECKED', capacityStatus: 'UNKNOWN',
  acceptsNewTasks: false, unavailableReasons: ['AGENT_ASSOCIATION_REQUIRED'],
  revision: 1, updatedAt: fixedTime,
}
test('执行节点列表保留可信事实，并区分刷新错误与权限错误', async ({ page }, info) => {
  await page.route('**/api/v2/agent-admissions', route => route.fulfill({ json: { items: [] } }))
  let response: 'ok' | 'error' | 'restricted' = 'ok'
  await page.route('**/api/v2/execution-nodes', route => {
    if (response === 'error') return route.fulfill({ status: 503, json: { code: 'TEMPORARY', message: '合成读取失败' } })
    if (response === 'restricted') return route.fulfill({ status: 403, json: { code: 'FORBIDDEN', message: '无权限' } })
    return route.fulfill({ json: { items: [pendingNode] } })
  })
  await page.route('**/api/v2/execution-nodes/synthetic-node', route => route.fulfill({ json: { item: { ...pendingNode, createdAt: fixedTime, allowedRoots: ['/E:/synthetic-exports'], toolHome: 'E:/synthetic-tools', javaPath: 'C:/java/bin/java.exe' } } }))
  await page.setViewportSize({ width: 1280, height: 720 })
  await page.goto('/nodes')
  await expect(page.getByRole('link', { name: '合成执行节点' })).toBeVisible()
  await expect(page.getByText('需要完成 Agent 关联')).toBeVisible()
  await expect(page.getByRole('combobox', { name: '管理状态' })).toBeVisible()
  await page.getByRole('button', { name: '合成执行节点 的操作', exact: true }).click()
  await page.getByRole('menuitem', { name: '编辑', exact: true }).click()
  await expect(page).toHaveURL(/\/nodes\/synthetic-node\/edit$/)
  await page.goBack()
  await expect(page.getByRole('link', { name: '合成执行节点' })).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await page.screenshot({ path: info.outputPath('node-list-1280.png'), fullPage: true })
  for (const width of [1440, 1920]) {
    await page.setViewportSize({ width, height: 900 })
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `${width}px`).toBe(true)
  }
  await page.setViewportSize({ width: 640, height: 720 })
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), '640px').toBe(true)
  await page.setViewportSize({ width: 1280, height: 720 })
  await page.getByRole('textbox', { name: '搜索节点名称或标识' }).fill('不存在')
  await expect(page.getByText('没有匹配的执行节点')).toBeVisible()
  await page.getByRole('region', { name: '当前已加载的授权执行节点' }).getByRole('button', { name: '清除筛选' }).click()
  response = 'error'
  await page.getByRole('button', { name: '刷新执行节点' }).click()
  await expect(page.getByText('当前仍展示上一次加载的节点')).toBeVisible()
  await expect(page.getByRole('link', { name: '合成执行节点' })).toBeVisible()
  response = 'restricted'
  await page.getByRole('button', { name: '刷新执行节点' }).click()
  await expect(page.getByText('当前身份无权访问执行节点')).toBeVisible()
  await expect(page.getByRole('link', { name: '合成执行节点' })).toHaveCount(0)
})

test('拒绝接入需要明确确认，成功后清除申请', async ({ page }) => {
  let rejected = false
  await page.route('**/api/v2/**', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/api/v2/agent-admissions', route => route.fulfill({ json: { items: rejected ? [] : [{ id: 'req', hostname: 'host-a', code: '123456789A', sourceIp: '127.0.0.1', platform: 'WINDOWS_AMD64' }] } }))
  await page.route('**/api/v2/agent-admissions/req:reject', route => {
    rejected = true
    return route.fulfill({ json: { requestId: 'request' } })
  })
  await page.goto('/nodes')
  await page.getByRole('tab', { name: /待接入申请/ }).click()
  const button = page.locator('.admissions button.ant-btn-dangerous')
  await button.click()
  await page.locator('.ant-popconfirm').getByText('取消').click()
  expect(rejected).toBe(false)
  await button.click()
  await page.locator('.ant-popconfirm').getByText('拒绝', { exact: true }).click()
  await expect(page.getByText('123456789A', { exact: true })).toHaveCount(0)
  await expect(page.getByText('暂无待接入申请')).toBeVisible()
  await expect(page.getByRole('tab', { name: '待接入申请', exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: '下载 Agent' })).toBeVisible()
  expect(rejected).toBe(true)
})
