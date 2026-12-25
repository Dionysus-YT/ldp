import assert from 'node:assert/strict'
import { execFileSync, spawnSync } from 'node:child_process'
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'

test('扫描拒绝无仓库和未跟踪的合成命中，报告不回显原文', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'ldp-scan-'))
  t.after(() => rmSync(cwd, { recursive: true, force: true }))
  const [command, ...args] = process.platform === 'win32'
    ? ['powershell.exe', '-NoProfile', '-NonInteractive', '-File', join(import.meta.dirname, '../check-secrets.ps1')]
    : ['sh', join(import.meta.dirname, '../check-secrets.sh')]
  const scan = () => {
    const result = spawnSync(command, args, { cwd, encoding: 'utf8' })
    if (result.error) throw result.error
    return { status: result.status, output: result.stdout + result.stderr }
  }
  const outside = scan()
  assert.notEqual(outside.status, 0)
  assert.doesNotMatch(outside.output, /Secret scan passed/)

  execFileSync('git', ['init', '-q'], { cwd })
  mkdirSync(join(cwd, 'cmd'))
  const file = join(cwd, 'cmd', 'sample file.txt')
  writeFileSync(file, 'mysql --custom-placeholder=value')
  assert.equal(scan().status, 0)
  writeFileSync(file, 'BEGIN PRIVATE KEY synthetic-marker')
  const hit = scan()
  assert.notEqual(hit.status, 0)
  // Windows PowerShell 会按终端列宽折行。
  const message = hit.output.replace(/\s/g, '')
  assert.match(message, /samplefile\.txt/)
  assert.doesNotMatch(message, /synthetic-marker|Secretscanpassed/)
})
