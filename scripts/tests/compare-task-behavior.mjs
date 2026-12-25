// 只对固定提交和工作区的隔离合成夹具做差分，不读取运行目录。
import { execFileSync, spawnSync } from 'node:child_process'
import { mkdtempSync, readdirSync, readFileSync, writeFileSync, rmSync, mkdirSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join, resolve, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

const root = fileURLToPath(new URL('../../', import.meta.url))
const revision = 'e58cd65994eb98c2cc221cac2e37da9509855a25'
const temp = mkdtempSync(join(tmpdir(), 'ldp-diff-'))
const original = join(temp, 'original')
const current = join(root, 'internal/server/store')
const read = p => readFileSync(p, 'utf8').replaceAll('\r\n', '\n')
const cases = [
  'TestExecutionResultSummaryMerge',
  'TestExecutionPlannedActualMismatchFailsClosed',
  'TestDeriveTaskFromCheckpointRejectsResumeOfResumeAndMissingCheckpoint',
  'TestSubmitTaskIdempotentDoesNotCreateSecondTask',
  'TestSubmitTaskRequiresCurrentPersistentPrecheckBinding',
  'TestTaskCancellationQueuedIsIdempotentAndScoped',
  'TestAppendExecutionEventRejectsDuplicateAndWrongLease',
  'TestDeriveTaskFromCheckpoint',
  'Test普通导入显式领取租约秘密与独立结果闭环',
  'Test普通导入日志证据不完整仍可持久化失败结果',
  'Test旁路显式能力租约凭据与提交结果闭环',
]
function generate(old) {
  const cwd = old ? original : root
  const label = old ? 'baseline' : 'current'
  const pkg = join(cwd, 'internal/commandgen')
  const file = join(pkg, 'generator.go')
  const target = join(temp, label+'-generator.go')
  const source = read(file).replace('func (g *Generator) Generate(', 'func (g *Generator) generateForComparison(')
  writeFileSync(target, source)
  const overlay = {
    [file]: target,
    [join(pkg, 'observe.go')]: join(root,'scripts/tests/testdata/observe.go'),
  }
  const packages = ['commandgen','importdomain','directload']
  // 使用相同的现役合成输入，退役版本的拒绝行为交给原生测试验证。
  for (const name of packages) {
    const dir = join(root, 'internal', name)
    for (const test of readdirSync(dir).filter(x=>x.endsWith('_test.go'))) {
      const fixture = join(temp, label+'-'+name+'-'+test)
      const code = read(join(dir,test))
      writeFileSync(fixture, old ? code.replaceAll('"ldp/internal/', '"ob-data-orch/internal/') : code)
      overlay[join(cwd,'internal',name,test)] = fixture
    }
  }
  const map = join(temp,label+'-commands.json')
  writeFileSync(map, JSON.stringify({Replace:overlay}))
  const result = spawnSync('go', ['test','-json','-count=1','-overlay',map,'-skip','^TestGeneralizedRejectsRetiredMetadata$',...packages.map(x=>'./internal/'+x)],
    {cwd, encoding:'utf8', maxBuffer:32*1024*1024, env:{...process.env,GOWORK:'off',GOPROXY:'off'}})
  const rows = []
  for (const line of result.stdout.trim().split('\n')) {
    if (!line.startsWith('{')) continue
    const {Test,Action,Output,Package} = JSON.parse(line)
    if (Action==='fail') console.error(label,Test||Package,'FAIL')
    const row = Output?.match(/LDP_COMMAND ([a-f0-9]{64} (?:true|false) [a-f0-9]{64})/)
    if (row) rows.push(Package.split('/').pop()+' '+row[1])
    else if(Output?.match(/\.go:\d+:/))console.error(label,Test,Output.match(/[\w_]+\.go:\d+:/)?.[0],Output.match(/undefined: [\w.]+/)?.[0])
  }
  if(result.status!==0 || packages.some(name=>!rows.some(x=>x.startsWith(name+' ')))) throw Error(label+' 命令测试不完整')
  return rows.sort()
}
function compareCommands() {
  const a = generate(true), b = generate(false)
  for (const name of ['commandgen','importdomain','directload']) {
    const sample=b.filter(x=>x.startsWith(name+' '))
    console.log(name, sample.length, 'accepted', sample.filter(x=>x.includes(' true ')).length)
  }
  if (b.length < 718) throw Error('命令差分覆盖不足')
  if (JSON.stringify(a)!==JSON.stringify(b)) {
    for(const x of a.filter(x=>!b.includes(x)).slice(0,6)) console.error(x)
    throw Error('命令生成差异')
  }
}
function run(old) {
  const cwd = old ? original : root
  const pkg = old ? 'internal/store' : 'internal/server/store'
  const store = join(cwd, pkg)
  const overlay = {}
  const label = old ? 'baseline' : 'current'
  function replace(file, content) {
    const target = join(temp, label + '-' + file)
    writeFileSync(target, content)
    overlay[join(store, file)] = target
  }
  // 两侧使用相同的普通导入和旁路执行序列，旧版包路径在隔离覆盖文件中映射。
  for (const file of ['normal_import_execution_test.go', 'direct_load_execution_test.go']) {
    let source = read(join(current, file))
      // 旧版没有服务日志包与撤权夹具。这两类断言单独运行当前原生用例。
      .replace(/restoreWrite :?= revokeImportWrite[\s\S]*?restoreWrite\(\)/g,'')
      .replace(/^\s*"(bytes|log\/slog|ldp\/internal\/servicelog)"$/gm,'')
      .replace('var output bytes.Buffer','')
      .replace(/ctx := servicelog.Context.+/,'ctx := context.Background()')
      .replace(/if line := output.String\(\);[^}]+}/,'')
    const submit = 's.SubmitTask(ctx, submission)'
    if (!source.includes(submit)) throw Error('导入受理夹具发生变化')
    source = source.replace(submit, 'submitAndReplay(ctx, s, submission)')
    if (old && file.startsWith('normal')) {
      // 明确验证旧版拒绝的位置和原因。新版仍须通过完整流程。
      source=source.replace('draft, err := s.SaveNormalImportDraft(ctx, w)', 'draft, err := s.SaveNormalImportDraft(ctx, w)\n if direct { if !errors.Is(err,ErrDataSourceNotFound){t.Fatal("直连旧行为变化")}; t.Log("LDP_DIFF DIRECT_REJECTED"); return }')
        .replace('if err = appendEvent("RESULT_FACTS_OBSERVED", result); err != nil {','if !verified {if !errors.Is(appendEvent("RESULT_FACTS_OBSERVED", result), ErrEventRejected){t.Fatal("证据旧行为变化")}; t.Log("LDP_DIFF EVIDENCE_REJECTED"); return }; if err = appendEvent("RESULT_FACTS_OBSERVED", result); err != nil {')
    }
    replace(file, old ? source.replaceAll('"ldp/internal/', '"ob-data-orch/internal/') : source)
  }
  const marker = 'return store, path'
  let source = read(join(store, 'store_test.go'))
  // 旧夹具直接构造带 retry 的任务。两侧改用同一条正式派生路径。
  if (old) {
    const chained = /func TestDeriveTaskFromCheckpointRejectsResumeOfResumeAndMissingCheckpoint\([\s\S]*?\n}/
    const common = read(join(current, 'store_test.go')).match(chained)[0]
      .replace(/assertCount.*task_submissions.*/, '')
    source = source.replace(chained, common)
  }
  if (source.split(marker).length !== 2) throw Error('夹具入口变化')
  replace('store_test.go', source.replace(marker, 't.Cleanup(func(){ compareProjection(t,store) })\n\t'+marker))
  const table = old ? 'tasks' : 'planned_tasks'
  // 比较命令和执行事实，不输出命令、连接、日志、快照或错误正文。
  replace('projection_test.go', read(join(root, 'scripts/tests/testdata/projection_test.go')).replace('TASK_TABLE', table))
  const map = join(temp, label+'.json')
  writeFileSync(map, JSON.stringify({Replace:overlay}))
  const result = spawnSync('go', ['test','-json','-count=1','-overlay',map,'-run','^('+cases.join('|')+')$','./'+pkg],
    {cwd, encoding:'utf8',maxBuffer:32*1024*1024,env:{...process.env,GOWORK:'off',GOPROXY:'off'}})
  const data = {}, passed = new Set()
  for (const line of result.stdout.trim().split('\n')) {
    if (!line.startsWith('{')) continue
    const {Test,Action,Output} = JSON.parse(line)
    if (Action === 'build-output' && Output?.includes('.go:')) {
      console.error(label, Output.match(/[\w_]+\.go:\d+:/)?.[0], Output.match(/undefined: [\w.]+/)?.[0])
    }
    if (!Test) continue
    if (Action==='pass') passed.add(Test)
    if (Action==='fail') console.error(label,Test,'FAIL')
    if (Output?.includes('LDP_DIFF ')) (data[Test]??=[]).push(Output.split('LDP_DIFF ')[1].trim())
    else if (Output?.match(/\.go:\d+:/)) console.error(label, Test, Output.match(/[\w_]+\.go:\d+:/)?.[0])
  }
  if (result.status!==0 || cases.some(name=>!passed.has(name))) throw Error(label+' 合成测试未通过 '+result.status)
  for (const name of passed) if (!data[name] && ![...passed].some(test=>test.startsWith(name+'/'))) throw Error('缺少差分结果 '+name)
  return data
}
// 两项预期差异分别验证旧版拒绝点、新版的终态、事件数和结果。
function expectedChange(name, before, after) {
  if (name === 'Test普通导入显式领取租约秘密与独立结果闭环/OBServer') {
    return before?.join('|') === 'DIRECT_REJECTED|count 0' &&
      after?.length === 2 && after[1] === 'count 1' &&
      after[0].startsWith('OBLOADER_NORMAL_IMPORT SUCCEEDED 0 RELEASED 6 ')
  }
  if (name === 'Test普通导入日志证据不完整仍可持久化失败结果') {
    return before?.length === 3 && before[0] === 'EVIDENCE_REJECTED' &&
      before[1].startsWith('OBLOADER_NORMAL_IMPORT FAILED 0 RELEASED 5 ') &&
      before[2] === 'count 1' && after?.length === 2 && after[1] === 'count 1' &&
      after[0].startsWith('OBLOADER_NORMAL_IMPORT FAILED 0 RELEASED 6 ') &&
      before[1].split(' ')[5] === after[0].split(' ')[5]
  }
  return false
}

function compareTasks() {
  const before = run(true)
  const after = run(false)
  if (Object.keys(before).length !== 16 || Object.keys(after).length !== 16) throw Error('差分样例数量变化')
  let differences = 0
  let expected = 0
  for (const name of new Set([...Object.keys(before), ...Object.keys(after)])) {
    const same = JSON.stringify(before[name]) === JSON.stringify(after[name])
    const changed = expectedChange(name, before[name], after[name])
    const status = same ? 'MATCH' : changed ? 'EXPECTED_CHANGE' : 'DIFF'
    console.log(name, status, JSON.stringify(after[name]))
    if (changed) expected++
    if (status === 'DIFF') {
      differences++
      console.log('baseline', JSON.stringify(before[name]))
    }
  }
  if (differences || expected !== 2) throw Error('任务行为或预期差异发生变化')
}

try {
  mkdirSync(original)
  const archive = join(temp, 'source.tar')
  execFileSync('git', ['archive', '--output=' + archive, revision, 'go.mod', 'go.sum', 'internal', 'migrations', 'contracts'], { cwd: root })
  execFileSync('tar', ['-xf', archive, '-C', original])
  compareCommands()
  if (!process.argv.includes('--commands-only')) compareTasks()
} finally {
  if (dirname(resolve(temp)) === resolve(tmpdir())) rmSync(temp, { recursive: true, force: true })
}
