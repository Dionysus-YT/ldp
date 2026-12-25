import { requestUUID } from '@/platform/httpBrowser'
import { computed, ref } from 'vue'

interface SubmissionBinding {
  draft: { id: string; revision: number; configFingerprint: string }
  precheckId: string
}

interface Receipt {
  id: string
  draftId: string
  draftRevision: number
  configFingerprint: string
  submittedTaskId?: string
}

type Outcome = { kind: 'accepted'; id: string } | { kind: 'stale' | 'rejected' | 'unknown' }

function status(error: unknown) {
  return error && typeof error === 'object' && 'status' in error ? Number(error.status) : 0
}

// 一次调用只发一次提交。核对只读原证明，未知结果由向导保留原键重试。
export async function submitWithReceipt(
  intent: SubmissionBinding,
  active: () => boolean,
  send: () => Promise<string>,
  lookup: (id: string) => Promise<Receipt>,
  policy: 'draft' | 'direct',
): Promise<Outcome> {
  if (!active()) return { kind: 'stale' }
  const { precheckId, draft: { id, revision, configFingerprint } } = intent
  try {
    const task = await send()
    return active() ? { kind: 'accepted', id: task } : { kind: 'stale' }
  } catch (error) {
    if (!active()) return { kind: 'stale' }
    const code = status(error)
    // 明确拒绝不能由其他提交留下的任务覆盖。
    if ([400, 401, 403, 409, 412, 422].includes(code) || (policy === 'draft' && code === 404)) return { kind: 'rejected' }
    try {
      const receipt = await lookup(precheckId)
      if (!active()) return { kind: 'stale' }
      if (receipt.id === precheckId && receipt.draftId === id && receipt.draftRevision === revision
        && receipt.configFingerprint === configFingerprint && receipt.submittedTaskId) {
        return { kind: 'accepted', id: receipt.submittedTaskId }
      }
    } catch (readError) {
      if (!active()) return { kind: 'stale' }
      // 旁路以原提交错误判定明确拒绝，查询失败不能撤销未决写入。
      if (policy === 'draft' && [401, 403, 404].includes(status(readError))) return { kind: 'rejected' }
    }
    return { kind: 'unknown' }
  }
}

// 每次确认冻结一份提交意图。结果未知时复用同一份配置、证明、名称与键。
export function useSubmissionSession<T extends SubmissionBinding>(policy: 'draft' | 'direct') {
  const submitting = ref(false), submissionUncertain = ref(false), submittedTaskID = ref('')
  const submissionLocked = computed(() => submitting.value || submissionUncertain.value || !!submittedTaskID.value)
  let intent: (T & { key: string }) | undefined

  function reset(id = '') {
    intent = undefined
    submitting.value = submissionUncertain.value = false
    submittedTaskID.value = id
  }

  async function submit(
    candidate: T,
    current: () => boolean,
    send: (value: T & { key: string }) => Promise<string>,
    lookup: (id: string, key: string) => Promise<Receipt>,
    accepted: (id: string) => Promise<void>,
  ): Promise<Outcome['kind'] | 'unavailable'> {
    if (submitting.value || submittedTaskID.value || !current()) return 'stale'
    try {
      intent ??= { ...candidate, draft: JSON.parse(JSON.stringify(candidate.draft)), key: requestUUID() }
    } catch { return 'unavailable' }
    const frozen = intent
    const active = () => current() && intent === frozen
    submitting.value = true
    try {
      const result = await submitWithReceipt(frozen, active, () => send(frozen), id => lookup(id, frozen.key), policy)
      if (!active() || result.kind === 'stale') return 'stale'
      submissionUncertain.value = result.kind === 'unknown'
      if (result.kind === 'accepted') {
        submittedTaskID.value = result.id
        await accepted(result.id)
      } else if (result.kind === 'rejected') {
        reset()
      }
      return result.kind
    } finally {
      if (intent === frozen) submitting.value = false
    }
  }
  return { submitting, submissionUncertain, submittedTaskID, submissionLocked, get intent() { return intent }, submit, reset }
}
