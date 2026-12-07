import { expect, test, type Page } from '@playwright/test'
import { DATA_SOURCE_UI_FIXTURES } from '../src/workbench/sources/dataSourceUiFixture'
import type { ExportDraftInput } from '../src/api/browser'

test('导出和普通导入都可以选择已验证的 OBServer 直连源', async ({ page }) => {
  const directSource = { ...DATA_SOURCE_UI_FIXTURES[0]!, displayName: '合成 Oracle 直连', compatibilityMode: 'ORACLE',
    connectionKind: 'OBSERVER_DIRECT', port: 2881, clusterName: '', defaultDatabase: '',
  }
  await page.route('**/api/v1/**', route => {
    const pathname = new URL(route.request().url()).pathname
    return route.fulfill({ json: { items: pathname === '/api/v1/data-sources' ? [directSource] : [] } })
  })
  for (const [url, title, nextStep] of [
    ['/exports/new', '新建导出任务', '下一步：导出内容与对象'],
    ['/imports/normal/new', '新建普通导入任务', '下一步：导入文件与格式'],
  ] as const) {
    await page.goto(url)
    await expect(page.getByRole('heading', { name: title, exact: true })).toBeVisible({ timeout: 30000 })
    const option = page.getByRole('radio', { name: /合成 Oracle 直连.*直连 OBServer/ })
    await expect(option).toBeVisible()
    await option.check()
    await expect(option).toBeChecked()
    if (url === '/imports/normal/new') {
      await page.getByRole('textbox', { name: '目标数据库 / Schema', exact: true }).fill('SYNTHETIC_SCHEMA')
    }
    await expect(page.getByRole('button', { name: nextStep, exact: true })).toBeEnabled()
  }
})

async function mockExport(page: Page, singleNode = false) {
  let draft: ExportDraftInput | undefined, revision = 1, nodeName = '合成执行节点'
  const requests: string[] = []
  const envelope = () => ({ item: { ...draft, id: 'synthetic-draft', revision, configFingerprint: 'a'.repeat(64), capabilityVersion: draft?.draftState === 'EDITING' ? 'export-draft-edit-v1' : 'export-odp-single-table-csv-v1', config: { draftState: draft?.draftState, config: draft?.config } } })
  await page.route('**/api/v1/**', async route => {
    const request = route.request(), path = new URL(request.url()).pathname
    requests.push(request.method() + ' ' + path)
    if (path === '/api/v1/data-sources') return route.fulfill({ json: { items: DATA_SOURCE_UI_FIXTURES } })
    if (path === '/api/v1/execution-nodes') return route.fulfill({ json: { items: [{ id: 'synthetic-node', displayName: nodeName, platform: 'WINDOWS_AMD64' }, ...(singleNode ? [] : [{ id: 'synthetic-node-2', displayName: '合成备用节点', platform: 'WINDOWS_AMD64' }])] } })
    if (path === '/api/v1/export-drafts' && request.method() === 'POST') { draft = request.postDataJSON(); return route.fulfill({ status: 201, json: { id: 'synthetic-draft' } }) }
    if (path === '/api/v1/export-drafts/synthetic-draft') {
      if (request.method() === 'PATCH') { draft = request.postDataJSON(); revision++ }
      return route.fulfill({ json: envelope() })
    }
    if (path.endsWith(':preview-command')) return route.fulfill({ json: { command: 'obdumper --csv -p ******', configFingerprint: 'a'.repeat(64) } })
    if (path.endsWith(':precheck')) return route.fulfill({ status: 202, json: { id: 'synthetic-check' } })
    if (path === '/api/v1/prechecks/synthetic-check') return route.fulfill({ json: { item: { id: 'synthetic-check', draftId: 'synthetic-draft', draftRevision: revision, nodeId: draft?.nodeId, configFingerprint: 'a'.repeat(64), status: 'FAILED', integrityStatus: 'COMPLETE', validUntil: '2099-01-01T00:00:00Z', results: [] } } })
    return route.fulfill({ json: { items: [] } })
  })
  return { requests, draft: () => draft, rename: () => { nodeName = '合成节点（已更名）' } }
}

async function step(page: Page, index: number) {
  if (index === 1) await page.locator('.wizard-ant-step-rail .ant-steps-item').first().click()
  else {
    await page.getByRole('button', { name: '全部参数', exact: true }).click()
    const catalog = page.getByRole('dialog', { name: '导出全部参数' })
    await catalog.getByRole('textbox').fill(index === 2 ? 'database' : 'file-path')
    await catalog.getByRole('button', { name: index === 2 ? '导出内容与对象' : '执行与输出', exact: true }).first().click()
  }
  await expect(page).toHaveURL(new RegExp('step=' + index))
}
async function node(page: Page, name = '合成执行节点 · Windows · x86_64') {
  await page.locator('.export-node-select .ant-select').click()
  await page.locator('.ant-select-dropdown:visible .ant-select-item-option-content').getByText(name, { exact: true }).click()
}

test('参数目录重复关闭返回触发器，跳到输出步骤不把空配置标为完成', async ({ page }) => {
  await mockExport(page)
  await page.goto('/exports/new')
  const trigger = page.getByRole('button', { name: '全部参数', exact: true })
  for (let cycle = 0; cycle < 2; cycle++) {
    await trigger.focus(); await page.keyboard.press('Enter')
    await expect(page.getByRole('dialog', { name: '导出全部参数' })).toBeVisible()
    await page.keyboard.press('Escape')
    await expect(trigger).toBeFocused()
  }
  await step(page, 4)
  await expect(page.locator('.wizard-ant-step-rail .ant-steps-item-finish')).toHaveCount(0)
  await expect(page.getByText('待完善', { exact: true })).toHaveCount(3)
})

test('两类参数抽屉在展开动画中关闭与立即重开，也释放背景并返回本次入口', async ({ page }) => {
  await mockExport(page)
  for (const [url, title] of [['/exports/new', '导出全部参数'], ['/imports/normal/new', '普通导入全部参数']]) {
    await page.goto(url!)
    const trigger = page.getByRole('button', { name: '全部参数', exact: true })
    const dialog = page.getByRole('dialog', { name: title!, exact: true })
    for (let cycle = 0; cycle < 5; cycle++) {
      await trigger.focus(); await page.keyboard.press('Enter')
      await expect(dialog).toBeVisible()
      await page.keyboard.press('Escape')
      await expect(trigger).toBeFocused()
      expect(await page.locator('#app').evaluate(element => element.hasAttribute('inert'))).toBe(false)
    }
    await expect(dialog).not.toBeVisible()
  }
})

test('干净草稿离开不确认，更换来源的取消保留当前选择与内容', async ({ page }) => {
  await mockExport(page)
  await page.goto('/exports/new')
  const radios = page.getByRole('radio')
  await radios.first().check()
  await page.getByRole('button', { name: '下一步：导出内容与对象', exact: true }).click()
  await page.getByRole('radiogroup', { name: '导出内容', exact: true }).getByText('仅导出数据', { exact: true }).click()
  await step(page, 1)
  await radios.nth(1).click()
  const confirm = page.getByRole('dialog', { name: '更换导出数据源？' })
  await expect(confirm).toBeVisible()
  await expect(confirm.getByRole('button', { name: '保留当前配置', exact: true })).toBeFocused()
  await page.keyboard.press('Escape')
  await expect(confirm).not.toBeVisible()
  await expect(radios.first()).toBeChecked()
  await page.getByRole('button', { name: '下一步：导出内容与对象', exact: true }).click()
  await expect(page.getByRole('radio', { name: '仅导出数据', exact: true })).toBeChecked()
  await page.getByRole('button', { name: '保存草稿', exact: true }).click()
  await expect(page.getByText('草稿已保存', { exact: true })).toBeVisible()
  await page.getByRole('link', { name: '普通导入', exact: true }).click()
  await expect(page.getByRole('heading', { name: '新建普通导入任务', exact: true })).toBeVisible()
  await expect(page.getByRole('dialog', { name: '离开导出配置？' })).toHaveCount(0)
})

test('单节点候选也保持未选择，刷新不代选，手动选择后同步到输出步骤', async ({ page }, info) => {
  const api = await mockExport(page, true)
  await page.goto('/exports/new')
  await page.getByRole('radio').first().check()
  await page.getByRole('button', { name: '下一步：导出内容与对象', exact: true }).click()
  const selector = page.locator('.export-node-select')
  await expect(selector).toContainText('请选择执行节点')
  await expect(page.getByRole('button', { name: '下一步：选择数据格式', exact: true })).toBeDisabled()
  await selector.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(selector).toContainText('请选择执行节点')
  expect(api.requests.some(request => request.endsWith(':search-export-objects'))).toBe(false)
  await page.screenshot({ path: info.outputPath('export-node-unselected.png'), fullPage: false })
  await node(page)
  await expect(selector).toContainText('合成执行节点 · Windows · x86_64')
  await step(page, 4)
  await expect(selector).toContainText('合成执行节点 · Windows · x86_64')
})

test('导出内容不默认选择，空选择可保存恢复，选择后的草稿继续保留选择', async ({ page }, info) => {
  const api = await mockExport(page, true)
  page.on('dialog', dialog => { if (dialog.type() === 'beforeunload') void dialog.accept() })
  await page.goto('/exports/new')
  await page.getByRole('radio').first().check()
  await page.getByRole('button', { name: '下一步：导出内容与对象', exact: true }).click()
  const content = page.getByRole('radiogroup', { name: '导出内容', exact: true })
  await expect(content.getByRole('radio', { checked: true })).toHaveCount(0)
  await node(page)
  await page.getByRole('button', { name: '手动输入数据库', exact: true }).click()
  const database = page.getByRole('dialog', { name: '手动输入数据库 / Schema' })
  await database.getByRole('textbox').fill('synthetic_database')
  await database.getByRole('button', { name: '使用此名称', exact: true }).click()
  await expect(page.getByRole('button', { name: '下一步：选择数据格式', exact: true })).toBeDisabled()
  await page.getByRole('button', { name: '保存草稿', exact: true }).click()
  await expect(page).toHaveURL(/draft=synthetic-draft/)
  expect(api.draft()?.config.contentSelection.contentKind).toBe('')
  await page.reload()
  await expect(content).toBeVisible()
  await expect(content.getByRole('radio', { checked: true })).toHaveCount(0)
  await expect(page.getByRole('button', { name: '下一步：选择数据格式', exact: true })).toBeDisabled()
  await page.getByRole('button', { name: '查看任务摘要', exact: true }).click()
  const summary = page.getByRole('dialog', { name: '任务摘要', exact: true })
  await expect(summary.getByText('未选择', { exact: true })).toBeVisible()
  await expect(summary.getByText('文件组织与限制', { exact: true })).toHaveCount(0)
  await page.keyboard.press('Escape')
  await expect(summary).not.toBeVisible()
  expect(api.requests.some(request => /:(preview-command|precheck)$/.test(request))).toBe(false)
  await page.screenshot({ path: info.outputPath('export-content-unselected.png'), fullPage: false })
  await content.getByText('仅导出数据', { exact: true }).click()
  await page.getByRole('radio', { name: '整库导出', exact: true }).check()
  await page.getByRole('button', { name: '下一步：选择数据格式', exact: true }).click()
  await expect(page.getByRole('heading', { name: '数据文件设置', exact: true })).toBeVisible()
  await step(page, 2)
  await page.getByRole('button', { name: '保存草稿', exact: true }).click()
  await expect(page.getByText('草稿已保存', { exact: true })).toBeVisible()
  await page.reload()
  await expect(content.getByRole('radio', { name: '仅导出数据', exact: true })).toBeChecked()
})

test('未完成草稿在任意步骤保存、刷新恢复，补齐后更新同一标识', async ({ page }, info) => {
  const api = await mockExport(page)
  page.on('dialog', dialog => { if (dialog.type() === 'beforeunload') void dialog.accept() })
  await page.goto('/exports/new')
  await expect(page.getByRole('button', { name: '保存草稿', exact: true })).toBeDisabled()
  await page.getByRole('radio').first().check()
  await page.getByRole('button', { name: '保存草稿', exact: true }).click()
  await expect(page).toHaveURL(/draft=synthetic-draft/)
  expect(api.draft()?.draftState).toBe('EDITING')
  expect(api.draft()?.nodeId).toBe('')
  await expect(page.getByRole('dialog', { name: '离开导出配置？' })).toHaveCount(0)
  await step(page, 4)
  await page.getByRole('radiogroup', { name: '输出类型' }).getByText('S3', { exact: true }).click()
  await page.getByRole('textbox', { name: 'Bucket', exact: true }).fill('synthetic-bucket')
  await page.getByRole('button', { name: '保存草稿', exact: true }).click()
  await expect(page.getByText('草稿已保存', { exact: true })).toBeVisible()
  await page.reload()
  await expect(page.getByRole('textbox', { name: 'Bucket', exact: true })).toHaveValue('synthetic-bucket')
  await expect(page.locator('.export-node-select')).toContainText('请选择执行节点')
  expect(api.requests.some(request => /:(preview-command|precheck)$/.test(request))).toBe(false)
  await page.getByRole('radiogroup', { name: '输出类型' }).getByText('本地路径', { exact: true }).click()
  await node(page)
  await page.getByRole('textbox', { name: '导出路径', exact: true }).fill('/E:/synthetic-output')
  await step(page, 2)
  await page.getByRole('radiogroup', { name: '导出内容', exact: true }).getByText('仅导出数据', { exact: true }).click()
  await page.getByRole('button', { name: '手动输入数据库', exact: true }).click()
  const database = page.getByRole('dialog', { name: '手动输入数据库 / Schema' })
  await database.getByRole('textbox').fill('synthetic_database')
  await database.getByRole('button', { name: '使用此名称', exact: true }).click()
  await page.getByRole('radio', { name: '整库导出', exact: true }).check()
  await page.getByRole('button', { name: '保存草稿', exact: true }).click()
  await expect(page.getByText('草稿已保存', { exact: true })).toBeVisible()
  expect(api.draft()?.draftState).toBe('READY')
  expect(api.requests.filter(request => request === 'POST /api/v1/export-drafts')).toHaveLength(1)
  await step(page, 4)
  await page.getByRole('button', { name: '查看预检查与命令', exact: true }).click()
  await expect(page.getByRole('heading', { name: '预检查与提交确认' })).toBeVisible()
  await expect.poll(() => api.requests.some(request => request.endsWith(':precheck'))).toBe(true)
  await expect(page.getByRole('button', { name: '提交并启动导出', exact: true })).toBeDisabled()
  await page.screenshot({ path: info.outputPath('export-restored-draft.png'), fullPage: false })
})

test('全部参数可搜索定位，离开确认沿用取消焦点和原生动效', async ({ page }, info) => {
  await mockExport(page)
  await page.goto('/exports/new')
  await page.getByRole('button', { name: '全部参数', exact: true }).click()
  const catalog = page.getByRole('dialog', { name: '导出全部参数' })
  await expect(catalog).toBeVisible()
  await catalog.getByRole('textbox').fill('compression-level')
  await expect(catalog.locator('li')).toHaveCount(1)
  await expect(catalog).toContainText('--compression-level')
  await catalog.getByRole('button', { name: '选择数据格式', exact: true }).click()
  await expect(page).toHaveURL(/step=3/)
  await expect(catalog).not.toBeVisible()
  await step(page, 1)
  await page.getByRole('radio').first().check()
  await page.getByRole('link', { name: '任务中心', exact: true }).click()
  const confirm = page.getByRole('dialog', { name: '离开导出配置？' })
  await expect(confirm).toBeVisible()
  await expect(confirm.getByRole('button', { name: '继续配置', exact: true })).toBeFocused()
  await page.keyboard.press('Escape')
  await expect(confirm).not.toBeVisible()
  await expect(page).toHaveURL(/\/exports\/new/)
  await page.getByRole('link', { name: '任务中心', exact: true }).click()
  await confirm.getByRole('button', { name: '放弃配置并离开', exact: true }).click()
  await expect(page).toHaveURL(/\/tasks$/)
  await page.goto('/exports/new')
  await page.setViewportSize({ width: 720, height: 900 })
  await page.getByRole('button', { name: '全部参数', exact: true }).click()
  await expect(catalog).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await page.screenshot({ path: info.outputPath('export-catalog-mobile.png'), fullPage: false })
})

test('两步节点选择使用同一状态，刷新名称保留选择且控件保持紧凑', async ({ page }, info) => {
  const api = await mockExport(page)
  await page.goto('/exports/new?step=2')
  await node(page)
  api.rename()
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(page.locator('.export-node-select')).toContainText('合成节点（已更名） · Windows · x86_64')
  await step(page, 4)
  await expect(page.locator('.export-node-select')).toContainText('合成节点（已更名） · Windows · x86_64')
  await node(page, '合成备用节点 · Windows · x86_64')
  await step(page, 2)
  await expect(page.locator('.export-node-select')).toContainText('合成备用节点 · Windows · x86_64')
  const select = await page.locator('.export-node-select .ant-select').boundingBox()
  const refresh = await page.getByRole('button', { name: '刷新', exact: true }).boundingBox()
  expect(Math.abs(select!.y - refresh!.y)).toBeLessThan(2)
  expect(refresh!.x - (select!.x + select!.width)).toBeLessThan(13)
  await page.screenshot({ path: info.outputPath('export-node-select.png'), fullPage: false })
})
