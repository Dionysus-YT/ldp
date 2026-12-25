import { expect, test, type Page, type Route } from '@playwright/test'

const time = '2026-10-10T00:00:00Z'
function node(id: string) {
  return {
    id, displayName: '合成节点 ' + id, platform: 'WINDOWS_AMD64',
    managementState: 'DISABLED', agentAssociationStatus: 'PENDING', heartbeatStatus: 'NEVER_CONNECTED',
    lastHeartbeatAt: null, environmentStatus: 'NOT_CHECKED', capacityStatus: 'UNKNOWN',
    acceptsNewTasks: false, unavailableReasons: ['AGENT_ASSOCIATION_REQUIRED'],
    revision: 1, updatedAt: time, createdAt: time, allowedRoots: ['/E:/synthetic-exports'],
    toolHome: 'E:/synthetic-tools', javaPath: 'C:/synthetic-java/bin/java.exe',
  }
}
const toolFile = 'ob-loader-dumper-4.3.5-RELEASE.zip'
const openJdk = ['windows-x64-jdk.zip', 'linux-x64.tar.gz', 'linux-aarch64.tar.gz'].map(file => `amazon-corretto-8.514.01.1-${file}`)
const oracleJdk = ['windows-x64.zip', 'linux-x64.tar.gz', 'linux-aarch64.tar.gz'].map(file => `jdk-8u511-${file}`)
async function mockNodes(page: Page) {
  await page.route('**/downloads/index.json', route => route.fulfill({ json: [toolFile, ...openJdk, ...oracleJdk] }))
  const state = {
    items: [node('A'), node('B')], reads: 0, listStatus: 200, writeStatus: 200,
    writes: [] as Record<string, unknown>[], holdUpdates: false, held: [] as Route[], platform: 'WINDOWS_AMD64', approvals: [] as unknown[],
  }
  // 所有 API 均由合成响应接管；隔离端口页面不能向开发服务端发送请求。
  await page.route('**/api/v2/**', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/api/v2/execution-nodes**', async route => {
    const path = new URL(route.request().url()).pathname
    const method = route.request().method()
    if (path === '/api/v2/execution-nodes' && method === 'GET') {
      state.reads++
      return state.listStatus === 200
        ? route.fulfill({ json: { items: state.items } })
        : route.fulfill({ status: state.listStatus, json: { code: 'FORBIDDEN', message: '合成授权失效' } })
    }
    if (method === 'POST' || method === 'PATCH') {
      const input = route.request().postDataJSON() as Record<string, unknown>
      state.writes.push(input)
      if (state.holdUpdates && method === 'PATCH') { state.held.push(route); return }
      if (state.writeStatus !== 200) return route.fulfill({ status: state.writeStatus, json: {
        code: 'VALIDATION_FAILED', message: '合成校验失败', fieldErrors: [{ field: 'budgetPolicy', code: 'EXECUTION_NODE_BUDGET_INVALID', message: '合成预算校验失败' }],
      } })
      const id = path.split('/').pop()!
      const updated = { ...node(id), ...input, revision: 2 } as ReturnType<typeof node>
      state.items = state.items.map(item => item.id === id ? updated : item)
      return route.fulfill({ json: { item: updated } })
    }
    return route.fulfill({ json: { item: state.items.find(item => item.id === path.split('/').pop()) } })
  })
  await page.route('**/api/v2/agent-admissions', route => route.fulfill({ json: { items: [{ id: 'req', hostname: 'host-a', code: '123456789A', sourceIp: '127.0.0.1', platform: state.platform }] } }))
  await page.route('**/api/v2/agent-admissions/req:approve', route => {
    const input = route.request().postDataJSON()
    state.approvals.push(input)
    state.items.push({ ...node('C'), ...input, agentAssociationStatus: 'ASSOCIATED', unavailableReasons: ['NODE_DISABLED'], allowedRoots: [], toolHome: '', javaPath: '' })
    return route.fulfill({ status: 201, json: { id: 'C', revision: 1, managementState: 'DISABLED' } })
  })
  return state
}
async function requestNavigation(page: Page, path: string) {
  await page.evaluate(async target => {
    const modulePath = '/src/router/index.ts'
    const { router } = await import(/* @vite-ignore */ modulePath)
    // 确认前导航处于等待中，不能等待该 Promise 后才操作确认框。
    void router.push(target)
  }, path)
}
async function fillNewNode(page: Page) {
  await page.getByLabel('节点名称', { exact: true }).fill('合成新节点')
  await page.getByLabel('OB Loader/Dumper 安装目录', { exact: true }).fill('E:/synthetic-tools')
  await page.getByLabel('工具专用 Java 8 路径', { exact: true }).fill('C:/synthetic-java/bin/java.exe')
  await page.getByLabel('任务数据目录白名单', { exact: true }).fill('/E:/synthetic-exports')
}

async function approve(page: Page) {
  await page.goto('/nodes')
  await page.getByRole('tab', { name: /待接入申请/ }).click()
  await expect(page.locator('.admission-code').filter({ hasText: '识别码 123456789A' })).toBeVisible()
  await page.getByRole('button', { name: '确认接入' }).click()
  await expect(page.getByLabel('节点名称', { exact: true })).toHaveValue('host-a')
}
test('待接入申请独立分页，后台更新数量并保留两页输入', async ({ page }, info) => {
  await mockNodes(page)
  await page.goto('/nodes')
  const nodes = page.getByRole('tab', { name: '执行节点列表' })
  const requests = page.getByRole('tab', { name: /待接入申请/ })
  await expect(nodes).toHaveAttribute('aria-selected', 'true')
  await expect(requests).toHaveText('待接入申请（1）')
  await expect(requests.locator('.ant-badge')).toHaveCount(0)
  await expect(page.getByText('123456789A')).toBeHidden()
  const filter = page.getByRole('textbox', { name: '搜索节点名称或标识' })
  await filter.fill('合成节点 A')
  await page.screenshot({ path: info.outputPath('list.png') })
  await requests.click()
  await expect(filter).toBeHidden()
  await expect(page.getByRole('button', { name: '刷新执行节点' })).toHaveCount(0)
  const name = page.getByRole('textbox', { name: 'host-a 节点名称' })
  await name.fill('导出节点')
  const reject = page.locator('.admissions .ant-btn-dangerous')
  await expect(reject).toHaveClass(/ant-btn-primary/)
  await expect(reject).not.toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
  await page.screenshot({ path: info.outputPath('pending.png') })
  await nodes.click()
  await expect(filter).toHaveValue('合成节点 A')
  await nodes.press('ArrowRight')
  await expect(name).toHaveValue('导出节点')
  await page.mouse.move(0, 0)
  await page.setViewportSize({ width: 390, height: 780 })
  await expect(requests).toBeInViewport()
  await expect(page.getByRole('button', { name: '确认接入' })).toBeInViewport()
  await page.screenshot({ path: info.outputPath('pending-mobile.png') })
})

test('节点软件下载三个同色入口，六个 Java 包仅从控制面下载', async ({ page }, info) => {
  await mockNodes(page)
  const requests: string[] = []
  await page.route('https://**', route => { requests.push(route.request().url()); return route.abort() })
  await page.goto('/nodes')
  const group = page.getByRole('group', { name: '节点软件下载' })
  const tool = group.getByRole('link', { name: /下载 OB Loader\/Dumper/ })
  const java = group.getByRole('button', { name: '下载 Java 8' })
  const agent = group.getByRole('button', { name: '下载 Agent' })
  const javaLinks = page.locator('a[href^="/downloads/amazon-corretto-"]:visible')
  for (const entry of [tool, java, agent]) await expect(entry).toBeInViewport()
  await expect(javaLinks).toHaveCount(0)
  await expect(tool).toHaveAttribute('href', `/downloads/${toolFile}`)
  await expect(tool).toHaveAttribute('download', toolFile)
  await expect(group.locator('.ant-btn-primary')).toHaveCount(3)
  await expect.poll(async () => group.locator('.ant-btn').evaluateAll(entries => new Set(entries.map(el => getComputedStyle(el).backgroundColor)).size)).toBe(1)
  await tool.hover()
  await expect(page.getByText('OB Loader/Dumper 4.3.5-RELEASE · x86 · ZIP')).toBeVisible()
  await page.screenshot({ path: info.outputPath('node-download-tool.png'), animations: 'disabled' })
  await java.hover()
  await expect(page.getByText('OpenJDK 8 · Corretto 8.514.01.1')).toBeVisible()
  await expect(javaLinks).toHaveCount(3)
  for (const [platform, file] of [['Windows · x86_64', 'windows-x64-jdk.zip'], ['Linux · x86_64', 'linux-x64.tar.gz'], ['Linux · aarch64', 'linux-aarch64.tar.gz']] as const) {
    const link = javaLinks.filter({ hasText: platform })
    await expect(link).toHaveAttribute('href', `/downloads/amazon-corretto-8.514.01.1-${file}`)
    await expect(link).toHaveAttribute('download', `amazon-corretto-8.514.01.1-${file}`)
  }
  await expect(page.getByText('Oracle JDK 8u511', { exact: true })).toBeVisible()
  const oracle = page.locator('a[href^="/downloads/jdk-"]:visible')
  await expect(oracle).toHaveCount(3)
  await expect(page.getByText(/未提供/)).toHaveCount(0)
  for (const [i, file] of oracleJdk.entries()) {
    await expect(oracle.nth(i)).toHaveText(['Windows · x86_64', 'Linux · x86_64', 'Linux · aarch64'][i])
    await expect(oracle.nth(i)).toHaveAttribute('href', `/downloads/${file}`)
    await expect(oracle.nth(i)).toHaveAttribute('download', file)
  }
  await javaLinks.last().hover()
  await page.screenshot({ path: info.outputPath('node-download-java.png'), animations: 'disabled' })
  await page.locator('.node-workspace .orch-page-header').getByRole('heading').hover()
  await expect(javaLinks).toHaveCount(0)
  await java.press('Enter')
  await expect(javaLinks).toHaveCount(3)
  await page.locator('.node-workspace .orch-page-header').getByRole('heading').click()
  await expect(javaLinks).toHaveCount(0)
  await page.setViewportSize({ width: 390, height: 780 })
  for (const entry of [tool, java, agent]) {
    await expect(entry).toBeInViewport({ ratio: 1 })
    await expect.poll(() => entry.evaluate(el => {
      const bounds = el.getBoundingClientRect()
      return [...el.children].every(child => {
        const rect = child.getBoundingClientRect()
        return !rect.width || (rect.left >= bounds.left && rect.right <= bounds.right)
      })
    })).toBe(true)
  }
  await page.screenshot({ path: info.outputPath('node-download-mobile.png'), animations: 'disabled' })
  await java.click()
  await expect(oracle.last()).toBeInViewport({ ratio: 1 })
  await expect(javaLinks.first()).toBeInViewport({ ratio: 1 })
  await page.screenshot({ path: info.outputPath('node-java-mobile.png'), animations: 'disabled' })
  expect(requests).toEqual([])
})

test('节点软件下载按实际文件启用 Oracle JDK，工具缺包或清单失败不提供错误链接', async ({ page }) => {
  await mockNodes(page)
  await page.route('**/downloads/index.json', route => route.fulfill({ json: [...oracleJdk, 'https://example.invalid/redirect'] }))
  await page.route('**/downloads/jdk-*', route => route.fulfill({ contentType: 'application/octet-stream', body: 'synthetic-jdk' }))
  await page.goto('/nodes')
  const java = page.getByRole('button', { name: '下载 Java 8' })
  await java.hover()
  const missing = page.getByRole('menuitem').filter({ hasText: '未提供' })
  await expect(missing).toHaveCount(3)
  await expect(missing.locator('a')).toHaveCount(0)
  for (const file of oracleJdk) await expect(page.locator(`a[download="${file}"]`)).toHaveAttribute('href', `/downloads/${file}`)
  await expect(page.getByRole('button', { name: /下载 OB Loader/ })).toBeDisabled()
  const downloaded = page.waitForEvent('download')
  await page.locator(`a[download="${oracleJdk[0]}"]`).click()
  expect((await downloaded).suggestedFilename()).toBe(oracleJdk[0])
  await page.route('**/downloads/index.json', route => route.fulfill({ status: 503 }))
  await page.reload()
  await java.hover()
  await expect(page.getByText(/清单读取失败/).first()).toBeVisible()
  await expect(page.locator('a[href^="/downloads/"]')).toHaveCount(0)
  await expect(page.getByRole('button', { name: '下载 Agent' })).toBeEnabled()
})

test('右上角悬停或点击下载 Agent，按平台选择原始包', async ({ page }, info) => {
  await mockNodes(page)
  await page.goto('/nodes')
  const header = page.locator('.node-workspace .orch-page-header')
  const button = header.getByRole('button', { name: '下载 Agent' })
  const packages = page.locator('a[download][href^="/ldp_agent-"]:visible')
  await expect(button).toBeVisible()
  await expect(packages).toHaveCount(0)
  const bounds = await header.boundingBox()
  const trigger = await button.boundingBox()
  expect(Math.abs(bounds!.x + bounds!.width - trigger!.x - trigger!.width)).toBeLessThan(2)
  await button.hover()
  await expect(packages).toHaveCount(3)
  for (const [label, file] of [['Windows · x86_64', 'windows-x86_64'], ['Linux · x86_64', 'linux-x86_64'], ['Linux · aarch64', 'linux-aarch64']] as const) {
    await expect(page.getByRole('link', { name: label, exact: true })).toHaveAttribute('href', `/ldp_agent-${file}.zip`)
  }
  await packages.last().hover()
  await expect(packages).toHaveCount(3)
  await page.screenshot({ path: info.outputPath('node-download.png') })
  await header.getByRole('heading').hover()
  await expect(packages).toHaveCount(0)
  await button.focus()
  await page.keyboard.press('Enter')
  await expect(packages).toHaveCount(3)
  await header.getByRole('heading').click()
  await expect(packages).toHaveCount(0)
})

for (const platform of ['WINDOWS_AMD64', 'LINUX_AMD64', 'LINUX_ARM64'] as const) {
  test('自动识别并锁定平台 ' + platform, async ({ page }) => {
    const state = await mockNodes(page)
    state.platform = platform
    await approve(page)
    expect(state.approvals).toEqual([{ displayName: 'host-a', platform }])
    await expect(page.locator('#node-platform')).toBeDisabled()
    await expect(page.locator('#node-cpu-architecture')).toBeDisabled()
    await expect(page.getByLabel('任务数据目录白名单', { exact: true })).toHaveValue('')
    await expect(page.getByLabel('OB Loader/Dumper 安装目录', { exact: true })).toHaveValue('')
  })
}

test('接入后关闭空配置表单仍能从详情继续配置', async ({ page }) => {
  await mockNodes(page)
  await approve(page)
  await page.getByRole('button', { name: '取消', exact: true }).click()
  await page.getByRole('link', { name: 'host-a', exact: true }).click()
  await expect(page.getByText('已接入，等待配置')).toBeVisible()
  await page.getByRole('link', { name: '编辑节点', exact: true }).click()
  await expect(page.getByLabel('节点名称', { exact: true })).toHaveValue('host-a')
})

test('编辑抽屉保留列表筛选，关闭恢复触发焦点', async ({ page }, info) => {
  const errors: string[] = []; page.on('pageerror', error => errors.push(error.message))
  await mockNodes(page); await page.setViewportSize({ width: 1920, height: 1080 }); await page.goto('/nodes')
  await page.getByRole('textbox', { name: '搜索节点名称或标识' }).fill('合成节点 A')
  await page.screenshot({ path: info.outputPath('node-admission-1920.png'), fullPage: true })
  await page.getByRole('button', { name: '合成节点 A 的操作', exact: true }).click()
  await page.getByRole('menuitem', { name: '编辑', exact: true }).click()
  await expect(page.getByRole('dialog', { name: '编辑执行节点', exact: true }).getByLabel('节点名称', { exact: true })).toHaveValue('合成节点 A')
  await page.keyboard.press('Escape')
  await expect(page).toHaveURL(/\/nodes$/)
  expect(await page.evaluate(() => document.getElementById('app')?.inert)).toBe(false)
  await expect(page.getByRole('button', { name: '合成节点 A 的操作', exact: true })).toBeFocused()
  expect(errors).toEqual([])
})

test('未保存关闭和切换节点分别确认，取消保留输入与当前会话', async ({ page }) => {
  const state = await mockNodes(page); await page.goto('/nodes/A/edit')
  const drawer = page.getByRole('dialog', { name: '编辑执行节点', exact: true })
  await drawer.getByLabel('节点名称', { exact: true }).fill('合成未保存')
  await drawer.getByRole('button', { name: '取消', exact: true }).click()
  const confirmation = page.getByRole('dialog', { name: '放弃未保存的节点配置？' })
  await expect(confirmation.getByRole('button', { name: '继续编辑' })).toBeFocused()
  await confirmation.getByRole('button', { name: '继续编辑' }).click()
  await expect(page).toHaveURL(/\/nodes\/A\/edit$/)
  await expect(drawer.getByLabel('节点名称', { exact: true })).toHaveValue('合成未保存')
  await requestNavigation(page, '/nodes/B/edit')
  await expect(confirmation).toBeVisible()
  await confirmation.getByRole('button', { name: '放弃修改' }).click()
  await expect(page).toHaveURL(/\/nodes\/B\/edit$/)
  await expect(drawer.getByLabel('节点名称', { exact: true })).toHaveValue('合成节点 B')
  expect(state.writes).toHaveLength(0)
})

test('接入后校验定位与预算 DTO', async ({ page }) => {
  const state = await mockNodes(page); await approve(page)
  const drawer = page.getByRole('dialog', { name: '编辑执行节点', exact: true })
  await drawer.getByLabel('节点名称', { exact: true }).fill('')
  await drawer.getByRole('button', { name: '保存修改' }).click()
  await expect(drawer.getByText('请检查以下字段')).toBeVisible()
  await drawer.getByRole('link', { name: /^节点名称：/ }).click()
  await expect(drawer.getByLabel('节点名称', { exact: true })).toBeFocused()
  expect(state.writes).toHaveLength(0)
  await fillNewNode(page)
  await drawer.getByRole('button', { name: '执行内存预算（可选）' }).click()
  await drawer.getByLabel('系统与 Agent 预留（GiB）').fill('2')
  await drawer.getByLabel('每任务堆外预算（GiB）').fill('1.25')
  await drawer.getByRole('button', { name: '保存修改' }).click()
  await expect(page.getByText(/节点配置已保存/)).toBeVisible()
  expect(state.writes).toEqual([{
    displayName: '合成新节点', platform: 'WINDOWS_AMD64', allowedRoots: ['/E:/synthetic-exports'],
    toolHome: 'E:/synthetic-tools', javaPath: 'C:/synthetic-java/bin/java.exe',
    budgetPolicy: { systemReservedBytes: 2147483648, taskOverheadBytes: 1342177280 },
  }])
})

test('服务端预算错误展开可选区并定位真实输入，失败保留草稿', async ({ page }) => {
  const state = await mockNodes(page); state.writeStatus = 422; await approve(page)
  await fillNewNode(page)
  const drawer = page.getByRole('dialog', { name: '编辑执行节点', exact: true })
  await drawer.getByRole('button', { name: '保存修改' }).click()
  await expect(drawer.getByLabel('系统与 Agent 预留（GiB）')).toBeVisible()
  await drawer.getByRole('link', { name: /^执行内存预算：/ }).click()
  await expect(drawer.getByLabel('系统与 Agent 预留（GiB）')).toBeFocused()
  await expect(drawer.getByLabel('节点名称', { exact: true })).toHaveValue('合成新节点')
  await expect(drawer.getByText('请输入任务数据目录白名单', { exact: true })).toHaveCount(0)
  await expect(page).toHaveURL(/\/nodes\/C\/edit$/)
})

test('保存入口防重与离开阻断，列表刷新不叠加写事务，成功后更新列表', async ({ page }) => {
  await page.clock.install()
  const state = await mockNodes(page); state.holdUpdates = true; await page.goto('/nodes/A/edit')
  const drawer = page.getByRole('dialog', { name: '编辑执行节点', exact: true })
  await drawer.getByLabel('节点名称', { exact: true }).fill('合成已修改')
  await drawer.getByRole('button', { name: '保存修改' }).click()
  await expect.poll(() => state.held.length).toBe(1)
  await expect(drawer.getByLabel('节点名称', { exact: true })).toBeDisabled()
  await expect(drawer.getByRole('button', { name: '取消', exact: true })).toBeDisabled()
  const reads = state.reads; await page.clock.runFor(180000); expect(state.reads).toBe(reads)
  await requestNavigation(page, '/nodes/B/edit'); await expect(page).toHaveURL(/\/nodes\/A\/edit$/)
  const updated = { ...node('A'), displayName: '合成已修改', revision: 2 }
  state.items[0] = updated
  await state.held[0]!.fulfill({ json: { item: updated } })
  await expect(page.locator('.ant-message').getByText('节点配置已保存。', { exact: true })).toBeVisible()
  await expect(drawer.getByText('节点配置已保存。', { exact: true })).toHaveCount(0)
  await expect(drawer.getByText('修改后由 Agent 在空闲时同步配置，无需重新注册。', { exact: true })).toBeVisible()
  await expect.poll(() => state.reads).toBe(reads + 1)
  await drawer.getByRole('button', { name: '取消', exact: true }).click()
  await expect(page).toHaveURL(/\/nodes$/)
  await expect(page.getByRole('link', { name: '合成已修改', exact: true })).toBeVisible()
  expect(state.writes).toHaveLength(1)
})

test('列表授权失效立即清空打开的编辑配置与提交资格', async ({ page }) => {
  await page.clock.install()
  const state = await mockNodes(page); await page.goto('/nodes/A/edit')
  const drawer = page.getByRole('dialog', { name: '编辑执行节点', exact: true })
  await drawer.getByLabel('节点名称', { exact: true }).fill('合成未保存')
  state.listStatus = 403; await page.clock.runFor(60000)
  await expect(drawer.getByText('节点已不可访问', { exact: true })).toBeVisible()
  await expect(drawer.getByLabel('节点名称', { exact: true })).toHaveCount(0)
  await expect(drawer.getByRole('button', { name: '保存修改' })).toBeDisabled()
  await drawer.getByRole('button', { name: '取消', exact: true }).click()
  await expect(page).toHaveURL(/\/nodes$/)
  await expect(page.getByText('当前身份无权访问执行节点')).toBeVisible()
  expect(state.writes).toHaveLength(0)
})

test('编辑抽屉在桌面、窄屏与 200% 缩放下独立滚动且底部操作可达', async ({ page }, info) => {
  await mockNodes(page); await approve(page)
  const drawer = page.getByRole('dialog', { name: '编辑执行节点', exact: true })
  for (const [width, height] of [[1920, 1080], [1440, 1024], [1280, 720], [640, 720], [320, 640]]) {
    await page.setViewportSize({ width: width!, height: height! })
    await expect(drawer.getByRole('button', { name: '保存修改' })).toBeInViewport()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), String(width)).toBe(true)
    await page.screenshot({ path: info.outputPath('node-registration-' + width + '.png') })
  }
  await page.setViewportSize({ width: 1280, height: 720 })
  await page.evaluate(() => { document.documentElement.style.zoom = '2' })
  await expect(drawer.getByRole('button', { name: '保存修改' })).toBeInViewport()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await page.screenshot({ path: info.outputPath('node-registration-200-percent.png') })
})
