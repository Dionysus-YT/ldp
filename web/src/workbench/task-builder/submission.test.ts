import { expect, it, vi } from 'vitest'
import { submitWithReceipt, useSubmissionSession } from './submission'

const intent = { precheckId: 'p', draft: { id: 'd', revision: 1, configFingerprint: 'f' } }
const proof = { id: 'p', draftId: 'd', draftRevision: 1, configFingerprint: 'f', submittedTaskId: 't' }
const live = () => true
const lost = async (): Promise<never> => { throw new Error('timeout') }

it.each(['draft', 'direct'] as const)('丢失响应仅回读原证明 %s', async policy => {
  const send = vi.fn(lost)
  const lookup = vi.fn(async () => proof)
  expect(await submitWithReceipt(intent, live, send, lookup, policy)).toEqual({ kind: 'accepted', id: 't' })
  expect(send).toHaveBeenCalledTimes(1)
  expect(lookup).toHaveBeenCalledWith('p')
})

it.each([{ id: 'q' }, { draftId: 'b' }, { draftRevision: 2 }, { configFingerprint: 'g' }, { submittedTaskId: '' }])('拒绝不匹配的回执 %o', async patch => {
  expect((await submitWithReceipt(intent, live, lost, async () => ({ ...proof, ...patch }), 'draft')).kind).toBe('unknown')
})

it('核对期间切换草稿时丢弃迟到结果', async () => {
  let active = true
  expect((await submitWithReceipt(intent, () => active, lost, async () => {
    active = false
    return proof
  }, 'direct')).kind).toBe('stale')
})

it('旁路回读失败不能撤销未决写入', async () => {
  const denied = async () => Promise.reject({ status: 403 })
  expect((await submitWithReceipt(intent, live, lost, denied, 'draft')).kind).toBe('rejected')
  expect((await submitWithReceipt(intent, live, lost, denied, 'direct')).kind).toBe('unknown')
  expect((await submitWithReceipt(intent, live, denied, lost, 'direct')).kind).toBe('rejected')
})

it.each(['draft', 'direct'] as const)('明确拒绝不接受已有回执 %s', async policy => {
  for (const status of [400, 401, 403, 409, 412, 422]) {
    const lookup = vi.fn(async () => proof)
    expect((await submitWithReceipt(intent, live, async () => { throw { status } }, lookup, policy)).kind).toBe('rejected')
    expect(lookup).not.toHaveBeenCalled()
  }
})

it.each(['draft', 'direct'] as const)('未知结果复用原键与原始配置，导航期间禁止再次提交 %s', async policy => {
  const session = useSubmissionSession<typeof intent>(policy)
  const source = { ...intent, draft: { ...intent.draft } }
  const lookup = vi.fn(async () => ({ ...proof, submittedTaskId: undefined }))
  const accepted = vi.fn(async () => {
    expect(session.submitting.value).toBe(true)
    expect(session.submittedTaskID.value).toBe('original')
  })
  expect(await session.submit(source, live, lost, lookup, accepted)).toBe('unknown')
  const key = session.intent?.key
  expect(key).toBeTruthy()
  expect(lookup).toHaveBeenCalledWith('p', key)
  source.draft.configFingerprint = 'changed'
  const send = vi.fn(async () => 'original')
  expect(await session.submit(source, live, send, lookup, accepted)).toBe('accepted')
  expect(send).toHaveBeenCalledWith({ ...intent, key })
  expect(await session.submit(source, live, send, lookup, accepted)).toBe('stale')
  expect(send).toHaveBeenCalledTimes(1)
  expect(accepted).toHaveBeenCalledTimes(1)
  session.reset()
  expect(session.intent).toBeUndefined()
  expect(session.submissionLocked.value).toBe(false)
})
