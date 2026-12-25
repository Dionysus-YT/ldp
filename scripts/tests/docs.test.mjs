import { strict as assert } from 'node:assert'
import { existsSync, readFileSync, readdirSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'

const root = fileURLToPath(new URL('../../', import.meta.url))
const tech = 'docs/03-technical'
const contracts = readdirSync(resolve(root, tech)).filter(name => name.endsWith('-contract.md'))
const read = path => readFileSync(resolve(root, path), 'utf8')
const json = path => JSON.parse(read(path))

// 只检查本地文档入口和技术契约，不访问网络或启动服务。
function linkIssues(file, text) {
  const problems = []
  for (const [, url] of text.matchAll(/\]\(([^)\s]+)\)/g)) {
    if (/^(?:[a-z]+:|\/\/)/i.test(url)) continue
    const [path, id] = url.split('#')
    const target = resolve(root, dirname(file), path || file.split('/').at(-1))
    if (!existsSync(target)) {
      problems.push(file + ' -> ' + url)
    } else if (id && target.endsWith('.md')) {
      const doc = read(target)
      const headings = [...doc.matchAll(/^#+ +(.+)$/gm)].map(([, title]) =>
        title.trim().toLowerCase().replace(/[^\p{L}\p{N} _-]/gu, '').replaceAll(' ', '-'))
      if (!headings.includes(id) && !doc.includes('id="' + id + '"')) problems.push(file + ' -> ' + url)
    }
  }
  return problems
}

test('现行文档入口、契约和章节链接可定位', () => {
  const files = ['AGENTS.md', 'README.md', 'DEVELOPMENT.md', 'docs/README.md',
    'contracts/README.md', 'migrations/README.md', ...readdirSync(resolve(root, tech))
      .filter(name => name.endsWith('.md')).map(name => tech + '/' + name), tech + '/evidence/README.md',
    ...readdirSync(resolve(root, tech, 'evidence')).filter(name => /^previous-.*\.md$/.test(name))
      .map(name => tech + '/evidence/' + name)]
  assert.deepEqual(files.flatMap(file => linkIssues(file, read(file))), [])
})

test('能发现缺失的目标文件和章节', () => {
  assert.equal(linkIssues('README.md', '[x](missing-ldp-doc.md) [y](README.md#missing-ldp-heading)').length, 2)
})

test('开发指南中的命令和构建目标与配置一致', () => {
  const guide = read('DEVELOPMENT.md').replaceAll('\\', '/')
  const { scripts } = json('web/package.json')
  for (const [, name] of guide.matchAll(/npm --prefix web run ([\w:-]+)/g)) assert.ok(scripts[name], name)
  for (const [path] of guide.matchAll(/scripts\/[\w./-]+\.(?:mjs|ps1|sh)\b/g)) assert.ok(existsSync(resolve(root, path)), path)
  const targets = json('scripts/build-targets.json').map(item => item.id)
  const documented = [...guide.matchAll(/`((?:windows|linux)-[\w]+)`/g)].map(match => match[1])
  assert.deepEqual(new Set(documented), new Set(targets))
})

test('新库迁移说明覆盖实际嵌入的 SQL 文件', () => {
  const files = readdirSync(resolve(root, 'migrations/ldp')).filter(name => name.endsWith('.sql'))
  const links = [...read('migrations/README.md').matchAll(/\]\(ldp\/([\w.-]+\.sql)\)/g)]
  assert.deepEqual(links.map(match => match[1]).sort(), files.sort())
})

test('专项契约中的 v2 路径和路径前缀与 OpenAPI 一致', () => {
  const paths = Object.keys(json('contracts/openapi.json').paths)
  const missing = []
  for (const name of contracts) {
    for (const [path] of read(tech + '/' + name).matchAll(/\/(?:api|agent)\/v2\/[\w/:{}-]+/g)) {
      if (!paths.some(full => full === path || full.startsWith(path + '/'))) missing.push(name + ' -> ' + path)
    }
  }
  assert.deepEqual(missing, [])
})
