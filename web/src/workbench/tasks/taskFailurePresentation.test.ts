import { describe, expect, it } from 'vitest'

import { taskFailureSummary } from './taskFailurePresentation'

describe('任务失败摘要', () => {
  it('只有任务失败时才展示日志读取能力已核对的具体错误', () => {
    const error = { sourceSeq: 1, kind: 'LOG', message: '  [ERROR] 合成错误  ', integrityCode: 'COMPLETE', receivedAt: '2026-07-31T01:00:00Z' }
    expect(taskFailureSummary('FAILED', error)).toBe('[ERROR] 合成错误')
    expect(taskFailureSummary('RUNNING', error)).toBeUndefined()
  })

  it('没有工具错误日志时保留失败事实但不猜测原因', () => {
    expect(taskFailureSummary('FAILED', undefined)).toContain('暂未收到')
  })
})
