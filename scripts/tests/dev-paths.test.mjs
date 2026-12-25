import assert from 'node:assert/strict'
import { mkdir, mkdtemp, readdir, rm, symlink } from 'node:fs/promises'
import os from 'node:os'
import path from 'node:path'
import test from 'node:test'
import { assertDevelopmentDirectory, developmentPaths } from '../dev/dev-paths.mjs'

for (const [mode, component] of [['server', 'ldp_server'], ['agent', 'ldp_agent']]) {
  test(`开发目录和服务端入口使用正式组件名：${component}`, () => {
    const paths = developmentPaths('repository', mode)
    assert.equal(paths.component, component)
    assert.equal(paths.base, path.join('repository', 'var', 'dev', component))
    assert.equal(paths.serverBase, path.join('repository', 'var', 'dev', 'ldp_server'))
  })
}
test('未知模式不能决定本地状态路径', () => {
  for (const mode of ['control-plane', '../other', '', undefined]) assert.throws(() => developmentPaths('repository', mode))
})
for (const state of ['fresh', 'legacy', 'conflict', 'alias', 'wrong-alias']) {
  test(`旧状态迁移边界：${state}`, async t => {
    const repository = await mkdtemp(path.join(os.tmpdir(), 'ldp-paths-'))
    t.after(() => rm(repository, { recursive: true, force: true }))
    const paths = developmentPaths(repository, 'agent')
    await mkdir(path.dirname(paths.base), { recursive: true })
    if (['conflict', 'alias', 'wrong-alias'].includes(state)) await mkdir(paths.base)
    if (['legacy', 'conflict'].includes(state)) await mkdir(paths.legacyBase)
    if (['alias', 'wrong-alias'].includes(state)) {
      const target = state === 'alias' ? paths.base : path.join(repository, 'other')
      await mkdir(target, { recursive: true })
      await symlink(target, paths.legacyBase, process.platform === 'win32' ? 'junction' : 'dir')
    }
    const before = await readdir(path.dirname(paths.base))
    if (state !== 'fresh') await assert.rejects(assertDevelopmentDirectory(paths), /第二份/)
    else await assertDevelopmentDirectory(paths)
    assert.deepEqual(await readdir(path.dirname(paths.base)), before)
  })
}
