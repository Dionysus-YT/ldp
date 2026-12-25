import { afterEach, describe, expect, it, vi } from 'vitest'
import { effectScope, ref, watch } from 'vue'
import type { RouteLocationRaw } from 'vue-router'
import type { BrowserApi, TaskCommandEvidence, TaskExecution, TaskListItem, TaskLog, TaskLogPage, TaskOverview, TaskSnapshot } from '@/api/browser'
import { taskDetailPrimary } from './taskDetailRules'
import { useTaskDetail } from './useTaskDetail'
import { useTaskListActions } from './useTaskListActions'

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason: unknown) => void
  const promise = new Promise<T>((yes, no) => { resolve = yes; reject = no })
  return { promise, resolve, reject }
}
const time = '2026-01-01T00:00:00Z'
const overview = (id: string): TaskOverview => ({ id, type: 'OBDUMPER_EXPORT', dataSourceId: `source-${id}`, nodeId: `node-${id}`, precheckId: `precheck-${id}`, submittedAt: time })
function actionTask(id: string, state: TaskListItem['state'], availableActions: TaskListItem['availableActions']): TaskListItem {
  return {
    id, type: 'OBDUMPER_EXPORT', dataSourceId: `source-${id}`, nodeId: `node-${id}`, state, availableActions,
    stageEvidence: 'UNAVAILABLE', progressEvidence: 'UNAVAILABLE', reconciliationRequired: false,
    ownedByCurrentUser: true, submittedAt: time, updatedAt: time, displayName: id,
    dataSourceDeleted: false, nodeDeleted: false, cancelRequested: false,
  }
}
const execution = (id: string, state = 'RUNNING'): TaskExecution => ({ state, executionId: id, reconciliationRequired: false, stageEvidence: 'UNAVAILABLE', progressEvidence: 'UNAVAILABLE', updatedAt: time })
const snapshot = (id: string): TaskSnapshot => ({ type: 'OBDUMPER_EXPORT', snapshotVersion: 'v2', dataSourceId: id, nodeId: id, precheckId: id, format: 'CSV', configFingerprint: id, toolVersion: '4.3.5', metadataVersion: id, capabilityVersion: id })
const command = (id: string): TaskCommandEvidence => ({ kind: 'PLANNED', command: id, redaction: 'PASSWORD_ONLY' })
const log = (message: string): TaskLog => ({ sourceSeq: 1, receivedAt: time, kind: 'STDOUT', integrityCode: 'COMPLETE', message })
const logPage = (id: string): TaskLogPage => ({ items: [log(id)], lastReliableCursor: `cursor-${id}`, integrity: 'COMPLETE' })
const scopes: ReturnType<typeof effectScope>[] = []
afterEach(() => { scopes.splice(0).forEach(scope => scope.stop()); vi.useRealTimers() })
async function settle() { for (let i = 0; i < 20; i++) await Promise.resolve() }

function setup(overrides: Partial<BrowserApi> = {}, showLogs = true) {
  vi.useFakeTimers()
  const id = ref('A')
  const logsVisible = ref(showLogs)
  const streams: Array<{ id: string; record: (record: TaskLog, cursor?: string) => void; disconnect: () => void; connect: () => void; close: ReturnType<typeof vi.fn> }> = []
  const api = {
    getTaskOverview: vi.fn(async (id: string) => overview(id)),
    getTaskExecution: vi.fn(async (id: string) => execution(id)),
    getTaskSnapshot: vi.fn(async (id: string) => snapshot(id)),
    getTaskCommandEvidence: vi.fn(async (id: string) => command(id)),
    getTaskLogs: vi.fn(async (id: string) => logPage(id)),
    streamTaskLogs: vi.fn((id, _cursor, record, disconnect, connect) => {
      const stream = { id, record, disconnect, connect: () => connect?.(), close: vi.fn() }
      streams.push(stream)
      return stream
    }),
    rebuildTaskDraft: vi.fn(async (id, derivation) => ({ draftId: `draft-${id}`, sourceTaskId: id, derivation })),
    resumeTaskFromCheckpoint: vi.fn(async id => ({ id: `resume-${id}`, parentTaskId: id, derivationKind: 'CHECKPOINT_RESUME' as const })),
    saveTaskTemplate: vi.fn(async () => 'synthetic-template'),
    ...overrides,
  } satisfies Partial<BrowserApi>
  const signals: AbortSignal[] = []
  const createApi = vi.fn((signal: AbortSignal) => { signals.push(signal); return api as BrowserApi })
  const router = { push: vi.fn<(location: RouteLocationRaw) => void>() }
  const scope = effectScope()
  scopes.push(scope)
  const state = scope.run(() => {
    const detail = useTaskDetail(id, logsVisible, createApi)
    const actions = useTaskListActions({
      navigate: router.push,
      beginMutation: detail.beginMutation,
      endMutation: detail.endMutation,
      createApi: () => api as BrowserApi,
    })
    watch(detail.session, actions.invalidate, { flush: 'sync' })
    return { ...detail, actions }
  })!
  return { id, state, api, scope, router, streams, signals, logsVisible }
}

describe('任务详情会话与读取隔离', () => {
  it('概览不读取日志，打开日志先显示首批，补页不阻塞状态核对，切回继续原快照', async () => {
    const held = deferred<TaskLogPage>()
    const read = vi.fn<BrowserApi['getTaskLogs']>()
      .mockResolvedValueOnce({ ...logPage('首批'), nextCursor: 'page-2' })
      .mockReturnValueOnce(held.promise)
      .mockResolvedValueOnce(logPage('末批'))
    const s = setup({ getTaskLogs: read }, false)
    await settle()
    expect(s.state.loading.value).toBe(false)
    expect(read).not.toHaveBeenCalled()
    s.logsVisible.value = true
    await settle()
    expect(s.state.logs.value.map(item => item.message)).toEqual(['首批'])
    expect(s.state.logsLoading.value).toBe(true)
    expect(s.streams).toHaveLength(0)
    await vi.advanceTimersByTimeAsync(2000)
    expect(s.api.getTaskExecution).toHaveBeenCalledTimes(2)
    expect(read).toHaveBeenCalledTimes(2)
    s.logsVisible.value = false
    held.resolve({ ...logPage('第二批'), nextCursor: 'page-3' })
    await settle()
    expect(read).toHaveBeenCalledTimes(2)
    expect(s.state.logsLoading.value).toBe(false)
    s.logsVisible.value = true
    await settle()
    expect(read).toHaveBeenLastCalledWith('A', 'page-3', undefined)
    expect(s.state.logs.value.map(item => item.message)).toEqual(['首批', '第二批', '末批'])
    expect(s.api.streamTaskLogs).toHaveBeenCalledOnce()
    expect(s.state.logCursor.value).toBe('cursor-末批')
  })

  it('终态日志自动补齐 200 条后的固定快照，再使用增量游标刷新', async () => {
    const records = Array.from({ length: 201 }, (_, index) => ({ ...log(`合成记录 ${index + 1}`), sourceSeq: index + 1 }))
    const read = vi.fn<BrowserApi['getTaskLogs']>()
      .mockResolvedValueOnce({ items: records.slice(0, 200), nextCursor: 'page-2', lastReliableCursor: 'after-200', integrity: 'COMPLETE' })
      .mockResolvedValueOnce({ items: records.slice(200), lastReliableCursor: 'after-201', integrity: 'COMPLETE' })
      .mockResolvedValue({ items: [], lastReliableCursor: 'after-201', integrity: 'COMPLETE' })
    const s = setup({ getTaskLogs: read, getTaskExecution: vi.fn(async id => execution(id, 'FAILED')) })
    await settle()
    expect(s.state.logs.value).toHaveLength(201)
    expect(read.mock.calls.slice(0, 2)).toEqual([['A', undefined, undefined], ['A', 'page-2', undefined]])
    expect(s.streams).toHaveLength(0)
    await vi.advanceTimersByTimeAsync(4000)
    expect(read).toHaveBeenCalledTimes(2)
    await s.state.loadLogs()
    expect(read).toHaveBeenLastCalledWith('A', undefined, 'after-201')
  })

  it('大日志在五页后暂停，定时刷新不越过游标，继续与回看始终受窗口限制', async () => {
    const read = vi.fn<BrowserApi['getTaskLogs']>(async (_id, cursor) => {
      const offset = Number(cursor ?? '0')
      const end = Math.min(offset + 200, 1_201)
      const items = Array.from({ length: end - offset }, (_, index) => ({
        ...log(`合成记录 ${offset + index + 1}`), sourceSeq: offset + index + 1,
      }))
      return { items, nextCursor: end < 1_201 ? String(end) : undefined, lastReliableCursor: `after-${end}`, integrity: 'COMPLETE' }
    })
    const s = setup({ getTaskLogs: read })
    await settle()
    expect(read).toHaveBeenCalledTimes(5)
    expect(s.state.historyPaused.value).toBe(true)
    expect(s.state.logs.value).toHaveLength(1_000)
    await vi.advanceTimersByTimeAsync(4_000)
    expect(read).toHaveBeenCalledTimes(5)
    expect(s.streams).toHaveLength(0)
    await s.state.loadLogs(false, true)
    expect(read.mock.calls[5]).toEqual(['A', '1000', undefined])
    expect(s.state.historyPaused.value).toBe(false)
    expect(s.state.logs.value).toHaveLength(1_000)
    expect(s.state.windowTruncated.value).toBe(true)
    expect(s.state.logs.value[0]?.sourceSeq).toBe(202)
    expect(s.streams).toHaveLength(1)
    await s.state.restartHistory()
    expect(s.streams[0]?.close).toHaveBeenCalledOnce()
    expect(s.state.logs.value[0]?.sourceSeq).toBe(1)
    expect(s.state.historyPaused.value).toBe(true)
    expect(s.state.windowTruncated.value).toBe(false)
  })

  it('实时日志的长正文滚动淘汰旧记录并更新错误定位', async () => {
    const s = setup()
    await settle()
    const message = 'x'.repeat(240 * 1024)
    for (let sourceSeq = 2; sourceSeq <= 27; sourceSeq++) {
      s.streams[0]!.record({ ...log(sourceSeq === 2 ? `[ERROR] ${message}` : message), sourceSeq }, `cursor-${sourceSeq}`)
    }
    await vi.advanceTimersByTimeAsync(50)
    expect(s.state.logs.value[0]?.sourceSeq).toBe(7)
    expect(s.state.logs.value.at(-1)?.sourceSeq).toBe(27)
    expect(s.state.firstLogErrorIndex.value).toBe(-1)
    expect(s.state.lastLogError.value?.sourceSeq).toBe(2)
    expect(s.state.windowTruncated.value).toBe(true)
  })

  it('后页失败保留页游标，补齐前不开流，重试不跳到增量也不重复记录', async () => {
    const read = vi.fn<BrowserApi['getTaskLogs']>()
      .mockResolvedValueOnce({ items: [log('首条')], nextCursor: 'page-2', lastReliableCursor: 'after-1', integrity: 'COMPLETE' })
      .mockRejectedValueOnce(new Error('合成后页不可用'))
      .mockResolvedValueOnce({ items: [log('首条'), { ...log('末条'), sourceSeq: 2 }], lastReliableCursor: 'after-2', integrity: 'COMPLETE' })
    const s = setup({ getTaskLogs: read }); await settle()
    expect(s.state.logs.value).toHaveLength(1)
    expect(s.state.logFailure.value).not.toBe('')
    expect(s.streams).toHaveLength(0)
    await s.state.loadLogs()
    expect(read).toHaveBeenLastCalledWith('A', 'page-2', undefined)
    expect(s.state.logs.value.map(item => item.message)).toEqual(['首条', '末条'])
    expect(s.streams).toHaveLength(1)
    expect(s.state.logFailure.value).toBe('')
  })

  it.each(['失权', '过期', '卸载', 'A→B→A'] as const)('分页期间%s使旧页、游标、后续读取和流失效', async mode => {
    const held = deferred<TaskLogPage>()
    const read = vi.fn<BrowserApi['getTaskLogs']>()
      .mockResolvedValueOnce({ items: [log('旧首条')], nextCursor: 'old-next', lastReliableCursor: 'old-after', integrity: 'COMPLETE' })
      .mockReturnValueOnce(held.promise)
      .mockImplementation(async id => logPage(`current-${id}`))
    const s = setup({ getTaskLogs: read }); await settle()
    if (mode === '卸载') s.scope.stop()
    if (mode === 'A→B→A') { s.id.value = 'B'; await settle(); s.id.value = 'A'; await settle() }
    if (mode === '失权') held.reject({ status: 403 })
    else held.resolve(mode === '过期' ? { items: [], integrity: 'EXPIRED' } : { items: [log('旧末条')], nextCursor: 'stale-next', lastReliableCursor: 'stale-after', integrity: 'COMPLETE' })
    await settle()
    expect(read.mock.calls.some(call => call[1] === 'stale-next')).toBe(false)
    expect(s.state.logs.value.some(item => item.message === '旧末条')).toBe(false)
    if (mode === '失权' || mode === '过期') { expect(s.state.logs.value).toEqual([]); expect(s.state.logCursor.value).toBeUndefined(); expect(s.streams).toHaveLength(0) }
    if (mode === 'A→B→A') expect(s.state.logCursor.value).toBe('cursor-current-A')
  })

  it('手动刷新加入唯一在途链并反馈完成，任务切换隔离旧刷新结果', async () => {
    const s = setup(); await settle()
    const held = deferred<TaskExecution>()
    vi.mocked(s.api.getTaskExecution).mockImplementationOnce(() => held.promise)
    const first = s.state.refresh(true), second = s.state.refresh(true)
    expect(first).toBe(second); expect(s.state.refreshing.value).toBe(true); expect(s.state.refreshDone.value).toBe(false)
    held.resolve(execution('A')); await first
    expect(s.state.refreshing.value).toBe(false); expect(s.state.refreshDone.value).toBe(true)
    const late = deferred<TaskExecution>(); vi.mocked(s.api.getTaskExecution).mockImplementationOnce(() => late.promise)
    const pending = s.state.refresh(true); await settle(); s.id.value = 'B'; await settle()
    late.resolve(execution('old-A')); await pending
    expect(s.state.execution.value?.executionId).toBe('B'); expect(s.state.refreshDone.value).toBe(false)
  })
  it('旧任务写事务的结束不能释放新任务的暂停，只有当前句柄可刷新', async () => {
    const s = setup(); await settle()
    const finishA = s.state.beginMutation()
    s.id.value = 'B'; await settle()
    const finishB = s.state.beginMutation()
    const before = vi.mocked(s.api.getTaskExecution).mock.calls.length
    finishA(true); await vi.advanceTimersByTimeAsync(2500); await settle()
    expect(s.api.getTaskExecution).toHaveBeenCalledTimes(before)
    finishB(true); await settle(); expect(s.api.getTaskExecution).toHaveBeenCalledTimes(before + 1)
  })
  it('同一实例 A → B 立即清空事实、游标、输入和反馈，只接纳 B', async () => {
    const s = setup()
    await settle()
    s.state.actions.updateTemplateName('A 的输入')
    s.state.actions.notice.value = 'A 的反馈'
    s.id.value = 'B'
    expect(s.state.overview.value).toBeNull()
    expect(s.state.snapshot.value).toBeNull()
    expect(s.state.commandEvidence.value).toBeNull()
    expect(s.state.logs.value).toEqual([])
    expect(s.state.logCursor.value).toBeUndefined()
    expect(s.state.actions.templateName.value).toBe('')
    expect(s.state.actions.notice.value).toBe('')
    expect(s.signals[0]!.aborted).toBe(true)
    expect(s.streams[0]!.close).toHaveBeenCalledOnce()
    await settle()
    expect(s.state.overview.value?.id).toBe('B')
    expect(s.state.snapshot.value?.dataSourceId).toBe('B')
    expect(s.state.commandEvidence.value?.command).toBe('B')
    expect(s.state.logs.value.map(l => l.message)).toEqual(['B'])
    expect(s.api.getTaskLogs).toHaveBeenLastCalledWith('B', undefined, undefined)
  })

  it('A 概览迟到成功不得覆盖 B，也不得开始 A 的后续读取或轮询', async () => {
    const late = deferred<TaskOverview>()
    const s = setup({ getTaskOverview: vi.fn(id => id === 'A' ? late.promise : Promise.resolve(overview(id))) })
    s.id.value = 'B'
    await settle()
    late.resolve(overview('A'))
    await settle()
    expect(s.state.overview.value?.id).toBe('B')
    expect(s.api.getTaskSnapshot).toHaveBeenCalledExactlyOnceWith('B')
    expect(vi.getTimerCount()).toBe(1)
  })

  it.each(['execution', 'snapshot', 'command', 'logs'] as const)('A 的 %s 迟到结果、错误与 finally 均不影响 B', async kind => {
    const late = deferred<never>()
    const key = { execution: 'getTaskExecution', snapshot: 'getTaskSnapshot', command: 'getTaskCommandEvidence', logs: 'getTaskLogs' }[kind] as keyof BrowserApi
    const defaults = { execution, snapshot, command, logs: logPage }
    const s = setup({ [key]: vi.fn((id: string) => id === 'A' ? late.promise : Promise.resolve(defaults[kind](id))) })
    await settle()
    s.id.value = 'B'
    await settle()
    late.reject(new Error('合成迟到错误'))
    await settle()
    expect(s.state.overview.value?.id).toBe('B')
    expect([s.state.failure.value, s.state.executionFailure.value, s.state.snapshotFailure.value, s.state.commandFailure.value, s.state.logFailure.value]).toEqual(['', '', '', '', ''])
    expect(s.state.loading.value).toBe(false)
    expect(vi.getTimerCount()).toBe(1)
  })

  it('A 执行、快照和命令迟到不能覆盖 B 或启动旧任务日志', async () => {
    const e = deferred<TaskExecution>()
    const sn = deferred<TaskSnapshot>()
    const c = deferred<TaskCommandEvidence>()
    const s = setup({
      getTaskExecution: vi.fn(id => id === 'A' ? e.promise : Promise.resolve(execution(id))),
      getTaskSnapshot: vi.fn(id => id === 'A' ? sn.promise : Promise.resolve(snapshot(id))),
      getTaskCommandEvidence: vi.fn(id => id === 'A' ? c.promise : Promise.resolve(command(id))),
    })
    await settle()
    s.id.value = 'B'
    await settle()
    e.resolve(execution('A', 'FAILED'))
    sn.resolve(snapshot('A'))
    c.resolve(command('A'))
    await settle()
    expect(s.state.execution.value?.executionId).toBe('B')
    expect(s.state.snapshot.value?.dataSourceId).toBe('B')
    expect(s.state.commandEvidence.value?.command).toBe('B')
    expect(s.state.logs.value.map(l => l.message)).toEqual(['B'])
    expect(s.api.getTaskLogs).toHaveBeenCalledExactlyOnceWith('B', undefined, undefined)
    expect(s.state.logCursor.value).toBe('cursor-B')
    expect(s.streams.map(stream => stream.id)).toEqual(['B'])
  })

  it('A → B → A 不接纳第一次 A 的请求，即使 ID 相同', async () => {
    const late = deferred<TaskOverview>()
    let first = true
    const s = setup({ getTaskOverview: vi.fn(id => {
      if (first) { first = false; return late.promise }
      return Promise.resolve(overview(id))
    }) })
    s.id.value = 'B'
    s.id.value = 'A'
    await settle()
    late.resolve({ ...overview('A'), nodeId: 'stale-node' })
    await settle()
    expect(s.state.overview.value?.nodeId).toBe('node-A')
    expect(s.signals.filter(signal => signal.aborted)).toHaveLength(2)
  })

  it('概览失败结束 loading，重试可读取并只创建一个轮询链', async () => {
    const s = setup({ getTaskOverview: vi.fn().mockRejectedValueOnce(new Error('合成失败')).mockResolvedValue(overview('A')) })
    await settle()
    expect(s.state.loading.value).toBe(false)
    expect(s.state.failure.value).not.toBe('')
    expect(vi.getTimerCount()).toBe(0)
    await s.state.refresh()
    expect(s.state.failure.value).toBe('')
    expect(s.state.overview.value?.id).toBe('A')
    expect(vi.getTimerCount()).toBe(1)
  })

  it('重复刷新和单项重试复用在途请求；手动刷新不叠加轮询或流', async () => {
    const late = deferred<TaskExecution>()
    const s = setup({ getTaskExecution: vi.fn(() => late.promise) })
    await settle()
    void s.state.refresh()
    void s.state.refresh()
    void s.state.loadExecution()
    expect(s.api.getTaskExecution).toHaveBeenCalledTimes(1)
    late.resolve(execution('A'))
    await settle()
    await s.state.refresh()
    await s.state.refresh()
    expect(vi.getTimerCount()).toBe(1)
    expect(s.streams).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(2000)
    expect(s.api.getTaskExecution).toHaveBeenCalledTimes(4)
    expect(s.api.getTaskSnapshot).toHaveBeenCalledTimes(1)
    expect(s.streams).toHaveLength(1)
    expect(vi.getTimerCount()).toBe(1)
  })

  it('卸载中止 HTTP，释放轮询与流，迟到结果不得再写状态', async () => {
    const late = deferred<TaskExecution>()
    const s = setup()
    await settle()
    const before = s.state.execution.value
    s.api.getTaskExecution = vi.fn(() => late.promise)
    void s.state.refresh()
    await settle()
    s.scope.stop()
    expect(s.signals[0]!.aborted).toBe(true)
    expect(s.streams[0]!.close).toHaveBeenCalledOnce()
    expect(vi.getTimerCount()).toBe(0)
    late.resolve(execution('stale'))
    s.streams[0]!.record(log('stale log'))
    s.streams[0]!.disconnect()
    await settle()
    expect(s.state.execution.value).toEqual(before)
    expect(s.state.logs.value.map(l => l.message)).toEqual(['A'])
    expect(vi.getTimerCount()).toBe(0)
  })
})

describe('任务日志的会话与连接代隔离', () => {
  it('实时连通后降低日志补查频率，初连、断开、手动刷新和终态及时补读', async () => {
    const s = setup()
    await settle()
    await vi.advanceTimersByTimeAsync(2000)
    expect(s.api.getTaskLogs).toHaveBeenCalledTimes(2)

    s.streams[0]!.connect()
    await vi.advanceTimersByTimeAsync(28_000)
    expect(s.api.getTaskExecution).toHaveBeenCalledTimes(16)
    expect(s.api.getTaskLogs).toHaveBeenCalledTimes(2)
    await vi.advanceTimersByTimeAsync(2000)
    expect(s.api.getTaskLogs).toHaveBeenCalledTimes(3)

    await s.state.refresh(true)
    await settle()
    expect(s.api.getTaskLogs).toHaveBeenCalledTimes(4)
    s.streams[0]!.record(log('实时记录'), 'cursor-live')
    s.streams[0]!.disconnect()
    await vi.advanceTimersByTimeAsync(2000)
    expect(s.api.getTaskLogs).toHaveBeenCalledTimes(5)
    expect(s.api.getTaskLogs).toHaveBeenLastCalledWith('A', undefined, 'cursor-live')

    s.streams[1]!.connect()
    s.api.getTaskExecution = vi.fn(async () => execution('A', 'SUCCEEDED'))
    await vi.advanceTimersByTimeAsync(2000)
    expect(s.api.getTaskLogs).toHaveBeenCalledTimes(6)
    expect(s.streams[1]!.close).toHaveBeenCalledOnce()
  })

  it('实时突发先保留可靠位置，批量显示时去重并保留错误和缺口证据', async () => {
    const s = setup()
    await settle()
    const stream = s.streams[0]!
    for (const message of ['后续', '[ERROR] 合成首条错误', '[ERROR] 合成末条错误', '[ERROR] System exit 1']) {
      stream.record(log(message), 'burst')
      stream.record(log(message), 'burst')
    }
    stream.record({ ...log('合成缺口'), integrityCode: 'INCOMPLETE' }, 'burst-end')
    expect(s.state.logCursor.value).toBe('burst-end')
    expect(s.state.logs.value).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(100)
    expect(s.state.logs.value.map(item => item.message)).toEqual(['A', '后续', '[ERROR] 合成首条错误', '[ERROR] 合成末条错误', '[ERROR] System exit 1', '合成缺口'])
    expect(s.state.firstLogErrorIndex.value).toBe(2)
    expect(s.state.lastLogError.value?.message).toBe('[ERROR] 合成末条错误')
    expect(s.state.logGap.value).toBe(true)
  })

  it('A 迟到事件与断开回调不能进入或关闭 B 的流', async () => {
    const s = setup()
    await settle()
    const old = s.streams[0]!
    old.record(log('合成旧批次'), 'cursor-buffered-A')
    s.id.value = 'B'
    await settle()
    old.record(log('late-A'), 'cursor-late-A')
    old.disconnect()
    await vi.advanceTimersByTimeAsync(100)
    expect(s.state.logs.value.map(l => l.message)).toEqual(['B'])
    expect(s.state.logCursor.value).toBe('cursor-B')
    expect(s.streams[1]!.close).not.toHaveBeenCalled()
    expect(s.state.logStreamStatus.value).toBe('connected')
  })

  it('断开后可靠游标重连，旧连接事件不能污染同任务新流，重复日志去重', async () => {
    const s = setup()
    await settle()
    const old = s.streams[0]!
    old.record(log('live-A'), 'cursor-live-A')
    old.disconnect()
    old.record(log('late-disconnected'))
    expect(s.state.logStreamStatus.value).toBe('interrupted')
    await s.state.refresh()
    await settle()
    expect(s.api.getTaskLogs).toHaveBeenLastCalledWith('A', undefined, 'cursor-live-A')
    old.record(log('late-replaced'))
    s.streams[1]!.record(log('live-A'), 'cursor-live-A')
    await vi.advanceTimersByTimeAsync(100)
    expect(s.state.logs.value.map(l => l.message)).toEqual(['A', 'live-A'])
    expect(s.streams).toHaveLength(2)
  })

  it('流已推进可靠游标时，迟到的 HTTP 快照及后页均不得回退游标', async () => {
    const s = setup()
    await settle()
    const late = deferred<TaskLogPage>()
    s.api.getTaskLogs = vi.fn<BrowserApi['getTaskLogs']>()
      .mockReturnValueOnce(late.promise)
      .mockResolvedValueOnce({ ...logPage('old-http-2'), lastReliableCursor: 'old-cursor-2' })
    const reading = s.state.loadLogs()
    await settle()
    s.streams[0]!.record(log('new-live'), 'new-cursor')
    late.resolve({ ...logPage('old-http'), lastReliableCursor: 'old-cursor', nextCursor: 'old-page-2' })
    await reading
    expect(s.state.logCursor.value).toBe('new-cursor')
    expect(s.state.logs.value.map(item => item.message)).toEqual(['A', 'new-live', 'old-http', 'old-http-2'])
  })

  it('补页中任务转为终态，补完原快照后再读取最新持久化尾部', async () => {
    const held = deferred<TaskLogPage>()
    const read = vi.fn<BrowserApi['getTaskLogs']>()
      .mockResolvedValueOnce({ ...logPage('首批'), nextCursor: 'snapshot-2' })
      .mockReturnValueOnce(held.promise)
      .mockResolvedValueOnce(logPage('终态尾部'))
    const s = setup({ getTaskLogs: read })
    await settle()
    s.api.getTaskExecution = vi.fn(async () => execution('A', 'SUCCEEDED'))
    await s.state.refresh()
    expect(read).toHaveBeenCalledTimes(2)
    expect(s.state.loading.value).toBe(false)
    held.resolve(logPage('原快照末条'))
    await settle()
    expect(read).toHaveBeenLastCalledWith('A', undefined, 'cursor-原快照末条')
    expect(s.state.logs.value.map(item => item.message)).toEqual(['首批', '原快照末条', '终态尾部'])
    expect(s.streams).toHaveLength(0)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('终态关闭实时流，迟到事件拒绝，后续轮询不再建流', async () => {
    const s = setup()
    await settle()
    s.api.getTaskExecution = vi.fn(async () => execution('A', 'SUCCEEDED'))
    await s.state.refresh()
    expect(s.streams[0]!.close).toHaveBeenCalledOnce()
    s.streams[0]!.record(log('after-terminal'))
    await s.state.refresh()
    expect(s.state.logs.value.map(l => l.message)).toEqual(['A'])
    expect(s.state.logStreamStatus.value).toBe('idle')
    expect(s.streams).toHaveLength(1)
  })
})

describe('任务派生与模板操作', () => {
  it.each(['成功', '失败'] as const)('A → B → A 后旧操作%s及收尾不影响当前会话的写入', async outcome => {
    const old = deferred<Awaited<ReturnType<BrowserApi['rebuildTaskDraft']>>>()
    const current = deferred<Awaited<ReturnType<BrowserApi['rebuildTaskDraft']>>>()
    const rebuildTaskDraft = vi.fn<BrowserApi['rebuildTaskDraft']>()
      .mockReturnValueOnce(old.promise)
      .mockReturnValueOnce(current.promise)
    const s = setup({ rebuildTaskDraft }, false)
    const { actions } = s.state
    await settle()
    const row = actionTask('A', 'FAILED', ['REBUILD_FROM_CONFIG', 'RERUN_FROM_SCRATCH'])
    actions.request(row, 'REBUILD_FROM_CONFIG')
    const first = actions.confirm()
    s.id.value = 'B'
    await settle()
    s.id.value = 'A'
    await settle()
    actions.request(row, 'RERUN_FROM_SCRATCH')
    const second = actions.confirm()
    expect(rebuildTaskDraft.mock.calls).toEqual([['A', 'REBUILD_FROM_CONFIG'], ['A', 'RERUN_FROM_SCRATCH']])

    if (outcome === '成功') old.resolve({ draftId: 'old-draft', sourceTaskId: 'A', derivation: 'REBUILD_FROM_CONFIG' })
    else old.reject(new Error('合成旧会话失败'))
    await first
    expect(actions.busyTaskId.value).toBe('A')
    expect(actions.confirmation.value?.kind).toBe('RERUN_FROM_SCRATCH')
    expect(actions.failure.value).toBe('')
    expect(actions.notice.value).toBe('')
    expect(s.router.push).not.toHaveBeenCalled()
    const reads = vi.mocked(s.api.getTaskExecution).mock.calls.length
    await vi.advanceTimersByTimeAsync(2_000)
    expect(s.api.getTaskExecution).toHaveBeenCalledTimes(reads)

    current.resolve({ draftId: 'current-draft', sourceTaskId: 'A', derivation: 'RERUN_FROM_SCRATCH' })
    await second
    expect(s.router.push).toHaveBeenCalledExactlyOnceWith({ path: '/exports/new', query: { draft: 'current-draft', step: '5' } })
    expect(actions.busyTaskId.value).toBe('')
  })

  it.each([
    { state: 'RUNNING', hasCheckpoint: false, availableActions: [], primary: undefined },
    { state: 'FAILED', hasCheckpoint: false, availableActions: ['REBUILD_FROM_CONFIG'], primary: 'REBUILD_FROM_CONFIG' },
    { state: 'FAILED', hasCheckpoint: true, availableActions: ['REBUILD_FROM_CONFIG', 'CHECKPOINT_RESUME'], primary: 'CHECKPOINT_RESUME' },
    { state: 'SUCCEEDED', hasCheckpoint: true, availableActions: ['SAVE_TEMPLATE'], primary: 'SAVE_TEMPLATE' },
    { state: 'FAILED', hasCheckpoint: true, availableActions: [], primary: undefined },
  ] as const)('检查点入口遵循行资格：$state，检查点事实=$hasCheckpoint，主操作=$primary', async ({ state, hasCheckpoint, availableActions, primary }) => {
    const row = actionTask('A', state, availableActions)
    // 概览提供服务端行资格；执行事实分开读取，详情不能用它补造权限。
    const resultSummary = { result: 'FAILED' as const, fileCount: 0, totalBytes: 0, files: [], checkpointPresent: true, observedAt: time }
    const s = setup({
      getTaskOverview: vi.fn(async () => ({ ...overview('A'), presentation: row })),
      getTaskExecution: vi.fn(async () => ({ ...execution('A', state), resultSummary: hasCheckpoint ? resultSummary : undefined })),
    }, false)
    await settle()
    const { actions } = s.state
    const presentation = s.state.overview.value!.presentation!
    expect(s.state.execution.value?.resultSummary?.checkpointPresent).toBe(hasCheckpoint ? true : undefined)
    expect(taskDetailPrimary(presentation)).toBe(primary)
    actions.request(presentation, 'CHECKPOINT_RESUME')
    expect(actions.confirmation.value?.kind).toBe(primary === 'CHECKPOINT_RESUME' ? 'CHECKPOINT_RESUME' : undefined)
    expect(s.api.resumeTaskFromCheckpoint).not.toHaveBeenCalled()
  })
  it.each(['REBUILD_FROM_CONFIG', 'RERUN_FROM_SCRATCH'] as const)('%s 保留草稿来源及目标步骤，方法入口防重', async kind => {
    const late = deferred<Awaited<ReturnType<BrowserApi['rebuildTaskDraft']>>>()
    const s = setup({ rebuildTaskDraft: vi.fn(() => late.promise) })
    await settle()
    const { actions } = s.state
    const row = actionTask('A', 'FAILED', [kind])
    actions.request(row, kind)
    const operation = actions.confirm()
    actions.request(row, kind)
    await actions.confirm()
    expect(s.api.rebuildTaskDraft).toHaveBeenCalledExactlyOnceWith('A', kind)
    late.resolve({ draftId: 'derived-draft', sourceTaskId: 'A', derivation: kind })
    await operation
    expect(s.router.push).toHaveBeenCalledExactlyOnceWith({ path: '/exports/new', query: { draft: 'derived-draft', step: kind === 'RERUN_FROM_SCRATCH' ? '5' : '1' } })
    expect(actions.busyTaskId.value).toBe('')
  })

  it('检查点继续保留新任务导航，模板保存裁剪输入且清空已完成输入', async () => {
    const s = setup()
    await settle()
    const { actions } = s.state
    actions.request(actionTask('A', 'FAILED', ['CHECKPOINT_RESUME']), 'CHECKPOINT_RESUME')
    await actions.confirm()
    expect(s.api.resumeTaskFromCheckpoint).toHaveBeenCalledExactlyOnceWith('A')
    expect(s.router.push).toHaveBeenLastCalledWith('/tasks/resume-A')
    actions.request(actionTask('A', 'SUCCEEDED', ['SAVE_TEMPLATE']), 'SAVE_TEMPLATE')
    actions.updateTemplateName('  合成模板  ')
    await actions.confirm()
    expect(s.api.saveTaskTemplate).toHaveBeenCalledExactlyOnceWith('A', '合成模板', expect.any(String))
    expect(actions.templateName.value).toBe('')
    expect(actions.notice.value).toBe('模板「合成模板」已保存。')
  })

  it.each(['REBUILD_FROM_CONFIG', 'CHECKPOINT_RESUME', 'SAVE_TEMPLATE'] as const)('%s 在路由变化后完成不得跳转、提示或清空 B 输入', async kind => {
    const draft = deferred<Awaited<ReturnType<BrowserApi['rebuildTaskDraft']>>>()
    const resume = deferred<Awaited<ReturnType<BrowserApi['resumeTaskFromCheckpoint']>>>()
    const template = deferred<string>()
    const s = setup({
      rebuildTaskDraft: vi.fn(() => draft.promise),
      resumeTaskFromCheckpoint: vi.fn(() => resume.promise),
      saveTaskTemplate: vi.fn(() => template.promise),
    })
    await settle()
    const { actions } = s.state
    actions.request(actionTask('A', kind === 'SAVE_TEMPLATE' ? 'SUCCEEDED' : 'FAILED', [kind]), kind)
    if (kind === 'SAVE_TEMPLATE') actions.updateTemplateName('A 输入')
    const pending = actions.confirm()
    expect(actions.busyTaskId.value).toBe('A')
    s.id.value = 'B'
    await settle()
    actions.request(actionTask('B', 'SUCCEEDED', ['SAVE_TEMPLATE']), 'SAVE_TEMPLATE')
    actions.updateTemplateName('B 输入')
    draft.resolve({ draftId: 'late-draft', sourceTaskId: 'A', derivation: 'REBUILD_FROM_CONFIG' })
    resume.resolve({ id: 'late-resume', parentTaskId: 'A', derivationKind: 'CHECKPOINT_RESUME' })
    template.resolve('synthetic-template')
    await pending
    expect(s.router.push).not.toHaveBeenCalled()
    expect(actions.templateName.value).toBe('B 输入')
    expect(actions.confirmation.value?.task.id).toBe('B')
    expect(actions.notice.value).toBe('')
    expect(actions.failure.value).toBe('')
    s.scope.stop()
  })

  it('过期写操作的 catch/finally 不覆盖 B 的在途操作；卸载后写成功不导航', async () => {
    const a = deferred<Awaited<ReturnType<BrowserApi['rebuildTaskDraft']>>>()
    const b = deferred<Awaited<ReturnType<BrowserApi['rebuildTaskDraft']>>>()
    const s = setup({ rebuildTaskDraft: vi.fn(id => id === 'A' ? a.promise : b.promise) })
    await settle()
    const { actions } = s.state
    actions.request(actionTask('A', 'FAILED', ['REBUILD_FROM_CONFIG']), 'REBUILD_FROM_CONFIG')
    const first = actions.confirm()
    s.id.value = 'B'
    await settle()
    actions.request(actionTask('B', 'FAILED', ['RERUN_FROM_SCRATCH']), 'RERUN_FROM_SCRATCH')
    const second = actions.confirm()
    a.reject(new Error('合成旧操作失败'))
    await first
    expect(actions.busyTaskId.value).toBe('B')
    expect(actions.confirmation.value?.kind).toBe('RERUN_FROM_SCRATCH')
    expect(actions.failure.value).toBe('')
    expect(actions.notice.value).toBe('')
    s.scope.stop()
    b.resolve({ draftId: 'late', sourceTaskId: 'B', derivation: 'RERUN_FROM_SCRATCH' })
    await second
    expect(s.router.push).not.toHaveBeenCalled()
  })
})
