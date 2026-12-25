import { effectScope } from 'vue'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { useDraftSession, usePrecheckSession } from './sessions'

describe('任务向导会话', () => {
  afterEach(() => { vi.useRealTimers() })

  it('切回同一草稿后拒绝第一次读取和卸载后的迟到响应', () => {
    const scope = effectScope()
    const draft = scope.run(useDraftSession)!
    const first = draft.beginRead()
    draft.draftFailure.value = '旧错误'
    draft.bindingDraftRoute.value = true
    draft.beginRead()
    const latest = draft.beginRead()
    expect(draft.current(first)).toBe(false)
    expect(draft.current(latest)).toBe(true)
    expect(draft.bindingDraftRoute.value).toBe(false)
    expect(draft.draftFailure.value).toBe('')
    scope.stop()
    expect(draft.current(latest)).toBe(false)
  })

  it('开始下一轮时唤醒旧等待，旧结果不能恢复计时器', async () => {
    vi.useFakeTimers()
    const scope = effectScope()
    const session = scope.run(usePrecheckSession)!
    const first = session.begin()
    const waiting = session.wait(first, 1000)
    const next = session.begin()
    await waiting
    const poll = vi.fn()
    session.schedule(first, 10, poll)
    expect(session.pending).toBe(false)
    session.schedule(next, 10, poll)
    vi.advanceTimersByTime(10)
    expect(poll).toHaveBeenCalledTimes(1)
    const last = session.wait(next, 500)
    scope.stop()
    await last
    expect(session.current(next)).toBe(false)
    expect(vi.getTimerCount()).toBe(0)
  })
})
