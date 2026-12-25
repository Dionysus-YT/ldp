import { defineConfig, devices } from '@playwright/test'

// 全局夹具绑定动态回环端口并向工作进程发布 baseURL。
export default defineConfig({
  testDir: './tests',
  fullyParallel: false,
  workers: 1,
  timeout: 90000,
  reporter: [['list']],
  outputDir: '../artifacts/frontend-platform',
  use: { trace: 'retain-on-failure' },
  projects: [{ name: 'chrome', use: { ...devices['Desktop Chrome'], channel: 'chrome' } }],
  globalSetup: './tests/fixtures/local-vite.mjs',
})
