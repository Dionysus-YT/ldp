import test from 'node:test'
import assert from 'node:assert/strict'
import { developmentSettings } from '../dev/dev-settings.mjs'
import { readFile } from 'node:fs/promises'

const address = 'http://127.0.0.1:18443'
test('开发控制面只校验回环地址，不改写配置', () => {
  const settings = Object.freeze({ publicUrl: address })
  developmentSettings(settings, 'server')
  assert.throws(() => developmentSettings({ publicUrl: 'https://127.0.0.1:18443' }, 'server'))
})

test('开发 Agent 校验固定地址和身份目录', () => {
  const config = Object.freeze({ controlPlaneUrl: address, stateDirectory: 'data/agent-security' })
  developmentSettings(config, 'agent')
  for (const change of [{ controlPlaneUrl: 'http://example.test' }, { stateDirectory: '../existing-identity' }]) {
    assert.throws(() => developmentSettings({ ...config, ...change }, 'agent'))
  }
})

test('开发启动只接受手工重建，不按源码变化自动重启', async () => {
  const source = await readFile(new URL('../dev.mjs', import.meta.url), 'utf8')
  assert.match(source, /if \(!reloadRequested\) continue/)
  assert.doesNotMatch(source, /--real-execution|--normal-import/)
})
