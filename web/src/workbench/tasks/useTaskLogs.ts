import { onScopeDispose, ref, shallowReactive, shallowRef, watch, type Ref } from 'vue'
import { taskDetailErrorMessage, type TaskExecution, type TaskLog } from '@/api/browser'
import { isTaskAuthorizationError, type TaskDetailSession } from './taskDetailSession'
import { createTaskLogStreamLifecycle } from './taskLogStreamLifecycle'
import { taskLogIsError } from './taskDetailRules'
import { isActiveTaskState } from './taskStatePresentation'

const streamBatchDelayMs = 50
const streamBatchSize = 200
const streamRecheckIntervalMs = 30_000
const maxWindowRecords = 1_000
const maxPagesPerRead = 5
const maxWindowTextUnits = 5 * 1024 * 1024

// 日志、可靠游标与单条实时流只由此能力持有；HTTP 补读与流事件均绑定当前任务会话。
export function useTaskLogs(session: Readonly<Ref<TaskDetailSession | null>>, execution: Readonly<Ref<TaskExecution | null>>, visible: Readonly<Ref<boolean>>, onRestricted: () => void) {
  const logEntries = shallowRef(shallowReactive<TaskLog[]>([]))
  const logs: Readonly<Ref<readonly TaskLog[]>> = logEntries
  const known = new Set<string>()
  const firstLogErrorIndex = ref(-1)
  const lastLogError = shallowRef<TaskLog>()
  const logGap = ref(false)
  const logCursor = ref<string>()
  const logFailure = ref('')
  const logsLoading = ref(false)
  const logsLoaded = ref(false)
  const logsExpired = ref(false)
  const historyPaused = ref(false)
  const windowTruncated = ref(false)
  const logStreamStatus = ref<'idle' | 'connected' | 'interrupted'>('idle')
  const lifecycle = createTaskLogStreamLifecycle()
  let streamBuffer: TaskLog[] = []
  let streamTimer: ReturnType<typeof setTimeout> | undefined
  let pending: { binding: TaskDetailSession; promise: Promise<void> } | undefined
  // 固定快照尚有后页时先补齐该快照；失败保留页游标，不能用增量跳过未读记录。
  let nextPageCursor: string | undefined
  let streamAdvancedSnapshot = false
  let streamRecheckAt = 0
  let readTerminalTail = false
  let windowTextUnits = 0
  let disposed = false
  const accepts = (binding: TaskDetailSession) => !disposed && binding.active() && session.value === binding
  const canRead = () => visible.value && (typeof document === 'undefined' || document.visibilityState !== 'hidden')

  watch(session, () => {
    lifecycle.close()
    pending = undefined
    clearRecords()
    logFailure.value = ''
    logsLoading.value = logsLoaded.value = false
    logsExpired.value = false
    logStreamStatus.value = 'idle'
  }, { flush: 'sync' })
  watch(visible, active => { if (!active) stopLogStream() }, { flush: 'sync' })
  watch(() => execution.value?.state, (state, previous) => {
    if (state !== 'STARTING' && state !== 'RUNNING') stopLogStream()
    // 状态核对独立于日志，旧快照补完后还须取一次终态时已持久化的尾部。
    if (isActiveTaskState(previous) && (state === 'SUCCEEDED' || state === 'FAILED' || state === 'CANCELLED' || state === 'TIMED_OUT')) {
      readTerminalTail = Boolean(pending || nextPageCursor)
    }
  }, { flush: 'sync' })
  onScopeDispose(() => { disposed = true; lifecycle.close(); discardStreamBuffer() })

  function loadLogs(periodic = false, continueHistory = false): Promise<void> {
    const binding = session.value
    if (!binding || !accepts(binding) || !canRead()) return Promise.resolve()
    if (pending?.binding === binding) return pending.promise
    if (historyPaused.value && !continueHistory) return Promise.resolve()
    // 已确认连通的 SSE 负责新日志，低频补查兜底。初连、断流、续页、失败及手动补读照常进行。
    if (periodic && lifecycle.active() && !nextPageCursor && !logFailure.value && Date.now() < streamRecheckAt) return Promise.resolve()
    const promise = Promise.resolve().then(async () => {
      try {
        if (!accepts(binding) || !canRead()) return
        const visited = new Set<string>()
        let pages = 0
        historyPaused.value = false
        do {
          const pageCursor = nextPageCursor, reliableCursor = logCursor.value
          if (!pageCursor) {
            streamAdvancedSnapshot = false
            readTerminalTail = false
            visited.clear()
          }
          if (pageCursor && visited.has(pageCursor)) throw new Error('日志分页游标未推进。')
          if (pageCursor) visited.add(pageCursor)
          const page = await binding.api.getTaskLogs(binding.id, pageCursor, pageCursor ? undefined : reliableCursor)
          if (!accepts(binding)) return
          logsLoaded.value = true
          if (page.integrity === 'EXPIRED') {
            lifecycle.close()
            clearRecords()
            logsExpired.value = true
            logFailure.value = ''
            logStreamStatus.value = 'idle'
            return
          }
          logsExpired.value = false
          // 先落下已经收到的流记录，再合并并行的 REST 页，重叠记录只追加一次。
          flushStreamBuffer()
          appendLogs(page.items)
          // 同一快照的后页与重试都不能回退期间由实时流推进的不透明游标。
          if (!streamAdvancedSnapshot) logCursor.value = page.lastReliableCursor ?? logCursor.value
          nextPageCursor = page.nextCursor
          logFailure.value = ''
          if (streamRecheckAt) streamRecheckAt = Date.now() + streamRecheckIntervalMs
          if (nextPageCursor && visited.has(nextPageCursor)) throw new Error('日志分页游标未推进。')
          // 每轮只读取有限页。保留原快照游标，等用户继续，定时刷新不得悄悄补完整段历史。
          if (++pages >= maxPagesPerRead && nextPageCursor) {
            historyPaused.value = true
            break
          }
        } while ((nextPageCursor || readTerminalTail) && accepts(binding) && canRead())
      } catch (error) {
        if (accepts(binding)) { if (isTaskAuthorizationError(error)) onRestricted(); else logFailure.value = taskDetailErrorMessage(error, '日志暂时不可读取。') }
        return
      } finally {
        if (pending?.binding === binding) {
          pending = undefined
          if (accepts(binding)) logsLoading.value = false
        }
      }
      if (accepts(binding)) ensureLogStream()
    })
    pending = { binding, promise }
    logsLoading.value = true
    return promise
  }

  function ensureLogStream() {
    const binding = session.value
    if (!binding || !accepts(binding) || !canRead() || !logsLoaded.value || pending || nextPageCursor || logsExpired.value || lifecycle.active()) return
    if (execution.value?.state !== 'STARTING' && execution.value?.state !== 'RUNNING') return
    try {
      const opened = lifecycle.open((onDisconnected, isCurrent) => binding.api.streamTaskLogs(binding.id, logCursor.value, (record, cursor) => {
        if (!accepts(binding) || !isCurrent()) return
        streamRecheckAt = Date.now() + streamRecheckIntervalMs
        streamBuffer.push(record)
        if (cursor && cursor !== logCursor.value) {
          logCursor.value = cursor
          streamAdvancedSnapshot = true
        }
        if (streamBuffer.length >= streamBatchSize) flushStreamBuffer()
        else streamTimer ??= setTimeout(() => {
          if (accepts(binding) && isCurrent()) flushStreamBuffer()
        }, streamBatchDelayMs)
        logStreamStatus.value = 'connected'
      }, onDisconnected, () => {
        if (accepts(binding) && isCurrent()) streamRecheckAt = Date.now() + streamRecheckIntervalMs
      }), () => {
        if (accepts(binding)) {
          streamRecheckAt = 0
          flushStreamBuffer()
          logStreamStatus.value = 'interrupted'
        }
      })
      if (accepts(binding)) logStreamStatus.value = opened ? 'connected' : 'interrupted'
    } catch {
      if (accepts(binding)) logStreamStatus.value = 'interrupted'
    }
  }

  // 保留已接受的顺序，按新记录更新索引与摘要。旧日志不再重复扫描或复制。
  function appendLogs(records: readonly TaskLog[]) {
    const appended: TaskLog[] = []
    let firstError = firstLogErrorIndex.value, lastError = lastLogError.value, gap = logGap.value
    for (const record of records) {
      const key = keyOf(record)
      if (known.has(key)) continue
      known.add(key)
      if (taskLogIsError(record)) {
        if (firstError < 0) firstError = logs.value.length + appended.length
        lastError = record
      }
      gap ||= record.integrityCode !== 'COMPLETE'
      appended.push(record)
      windowTextUnits += record.message.length
    }
    if (appended.length) {
      logEntries.value.push(...appended)
      let remove = 0
      while (logEntries.value.length - remove > maxWindowRecords || windowTextUnits > maxWindowTextUnits) {
        windowTextUnits -= logEntries.value[remove++]!.message.length
      }
      if (remove > 0) {
        for (const record of logEntries.value.splice(0, remove)) known.delete(keyOf(record))
        windowTruncated.value = true
        firstError = firstError >= remove ? firstError - remove : logEntries.value.findIndex(taskLogIsError)
      }
      firstLogErrorIndex.value = firstError
      lastLogError.value = lastError
      logGap.value = gap
    }
  }
  function keyOf(record: TaskLog) { return `${record.sourceSeq}|${record.receivedAt}|${record.kind}|${record.message}` }

  function discardStreamBuffer() {
    clearTimeout(streamTimer)
    streamTimer = undefined
    streamBuffer = []
  }
  function flushStreamBuffer() {
    const batch = streamBuffer
    discardStreamBuffer()
    if (batch.length) appendLogs(batch)
  }
  function clearRecords() {
    discardStreamBuffer()
    known.clear()
    logEntries.value = shallowReactive([])
    logCursor.value = nextPageCursor = undefined
    streamAdvancedSnapshot = readTerminalTail = false
    streamRecheckAt = 0
    firstLogErrorIndex.value = -1
    lastLogError.value = undefined
    logGap.value = false
    windowTextUnits = 0
    historyPaused.value = windowTruncated.value = false
  }
  function stopLogStream() {
    lifecycle.close()
    streamRecheckAt = 0
    if (session.value && accepts(session.value)) flushStreamBuffer()
    else discardStreamBuffer()
    logStreamStatus.value = 'idle'
  }
  function restartHistory() {
    if (pending || !canRead() || logsExpired.value) return
    stopLogStream()
    clearRecords()
    logsLoaded.value = false
    return loadLogs()
  }

  return { logs, firstLogErrorIndex, lastLogError, logGap, logCursor, logFailure, logsLoading, logsLoaded, logsExpired, logStreamStatus, historyPaused, windowTruncated, loadLogs, restartHistory, stopLogStream }
}
