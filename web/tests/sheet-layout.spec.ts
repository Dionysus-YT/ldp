import { expect, test } from '@playwright/test'
import { foundation } from '../src/platform/tokens'
import { auditLogFixture } from './fixtures/audit-logs'
import { logRetentionFixture } from './fixtures/log-retention'

test('各模块页签共用面板、标签间距和选中下划线，内容与首个标签对齐', async ({ page }) => {
  await page.route('**/api/v2/**', route => route.fulfill({ json: { items: [] } }))
  await auditLogFixture(page)
  await logRetentionFixture(page)
  for (const [path, content] of [
    ['/nodes', '.node-search'],
    ['/tasks', '.orch-table-meta h2'],
    ['/logs', '.log-query-filters .ant-form-item'],
    ['/settings/platform', 'h2'],
  ] as const) {
    await test.step(path, async () => {
      await page.goto(path)
      const panel = page.locator('.orch-management')
      const nav = panel.getByRole('tablist')
      const active = nav.getByRole('tab', { selected: true })
      await expect(active).toBeVisible()
      await expect(nav).toHaveCSS('padding-inline-start', `${foundation.space[6]}px`)
      await expect(nav).toHaveCSS('margin-bottom', '0px')
      await expect(nav.locator('.ant-tabs-tab').nth(1)).toHaveCSS('margin-inline-start', `${foundation.space[8]}px`)
      const ink = nav.locator('.ant-tabs-ink-bar')
      await expect(ink).toBeVisible()
      await expect(ink).toHaveCSS('background-color', await active.evaluate(el => getComputedStyle(el).color))
      const firstContent = panel.locator(content).first()
      await expect(firstContent).toBeVisible()
      const label = await active.boundingBox()
      const body = await firstContent.boundingBox()
      expect(Math.abs(label!.x - body!.x)).toBeLessThan(1)
    })
  }
})
