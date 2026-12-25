import { describe, expect, it } from 'vitest'
import { credentialRotationAdvice, taskDetailPrimary } from './taskDetailRules'

describe('凭据轮换后的等待任务', () => {
  const waiting = { state: 'WAITING_SCHEDULE', waitingReasonCode: 'CREDENTIAL_ROTATED' } as const
  it('按已有资格优先新建，不要求先取消原任务', () => {
    expect(taskDetailPrimary({ ...waiting, availableActions: ['CANCEL', 'REBUILD_FROM_CONFIG'] })).toBe('REBUILD_FROM_CONFIG')
    expect(taskDetailPrimary({ ...waiting, availableActions: ['REBUILD_FROM_CONFIG'] })).toBe('REBUILD_FROM_CONFIG')
    expect(credentialRotationAdvice(['REBUILD_FROM_CONFIG'])).not.toContain('取消')
    expect(taskDetailPrimary({ ...waiting, availableActions: ['CANCEL'] })).toBe('CANCEL')
  })
  it('只读和资格未载入时不提示无权操作', () => {
    expect(taskDetailPrimary({ ...waiting, availableActions: ['COPY_COMMAND'] })).toBeUndefined()
    expect(credentialRotationAdvice(['COPY_COMMAND'])).not.toMatch(/取消|基于原配置新建/)
    expect(credentialRotationAdvice()).toContain('联系')
  })
  it('可恢复的普通等待仍按原规则操作', () => {
    expect(taskDetailPrimary({ state: 'WAITING_SCHEDULE', waitingReasonCode: 'WRITE_CONFLICT', availableActions: ['CANCEL'] })).toBe('CANCEL')
  })
})
