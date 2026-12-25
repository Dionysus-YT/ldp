import { expect, test } from '@playwright/test'
import { mockFacts } from './fixtures/facts'

const paths = [
  '/exports/new', '/imports/normal/new', '/imports/direct/new',
  '/data-sources', '/nodes', '/tasks', '/tasks?tab=drafts', '/templates',
  '/data-sources?uiFixture=data-sources',
]

for (const path of paths) {
  test(`${path} 空状态字号一致且相对可见区域水平居中`, async ({ page }) => {
    await mockFacts(page)
    await page.route(/\/api\/v2\/(data-sources|execution-nodes)(\?|$)/, route => route.fulfill({ json: { items: [], total: 0, nextCursor: '' } }))
    await page.route('**/api/v2/tasks?*', route => route.fulfill({ json: { requestId: 'r', items: [], nextCursor: null, totalPages: 0 } }))
    await page.goto(path)
    if (path.includes('uiFixture')) {
      await page.getByRole('textbox', { name: '搜索数据源' }).fill('no-synthetic-match')
    }
    const empty = page.locator('.orch-empty-state:visible')
    await expect(empty.getByRole('heading')).toBeVisible()
    for (const width of [1920, 768]) {
      await page.setViewportSize({ width, height: 900 })
      await expect(empty.locator('h2')).toHaveCSS('font-size', '16px')
      await expect(empty.locator('h2 + p')).toHaveCSS('font-size', '14px')
      await expect.poll(() => empty.evaluate(root => {
        const center = (element: Element) => {
          const rect = element.getBoundingClientRect()
          return rect.left + rect.width / 2
        }
        const target = center(root.closest('.orch-operational-table') ?? root)
        const parts = root.querySelectorAll('.ant-empty-image, h2, p, button')
        return Math.max(...Array.from(parts, element => Math.abs(center(element) - target)))
      })).toBeLessThan(1)
    }
  })
}
