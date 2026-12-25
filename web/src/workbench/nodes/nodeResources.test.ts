import { describe, expect, it } from 'vitest'
import { executionQuotaSegments, nodeDiskUsage, resourceCapacity, resourceCapacityLabel, resourcePercentage, resourceUsageColor } from './nodeResourcePresentation'

describe('节点资源与额度的可信展示', () => {
  it('缺失、负值和非有限百分比保持未知，真实零值保持零', () => {
    for (const value of [undefined, -1, 101, NaN, Infinity]) expect(resourcePercentage(value)).toBeUndefined()
    expect(resourcePercentage(0)).toBe(0); expect(resourcePercentage(100)).toBe(100)
  })
  it('50% 进入黄色，80% 进入红色，未知和非法采样保持中性', () => {
    for (const value of [0, 49.99]) expect(resourceUsageColor(value)).toBe('var(--ob-color-primary-hover)')
    for (const value of [50, 79.99]) expect(resourceUsageColor(value)).toBe('color-mix(in srgb, var(--ob-foundation-warning-border) 70%, var(--ob-color-warning))')
    for (const value of [80, 100]) expect(resourceUsageColor(value)).toBe('var(--ob-color-danger)')
    for (const value of [undefined, -1, 101, NaN, Infinity]) expect(resourceUsageColor(value)).toBe('var(--ob-color-border)')
  })
  it('磁盘展示目录所在磁盘的最高使用率，不累加重复容量或丢弃异常目录', () => {
    const root = { root: '/E:/synthetic', totalBytes: 100, availableBytes: 25 }
    expect(nodeDiskUsage([root, { ...root, availableBytes: 10 }])).toEqual({ percent: 90, totalBytes: 100, usedBytes: 90 })
    expect(nodeDiskUsage([root, { ...root, totalBytes: 1000, availableBytes: 50 }])).toEqual({ percent: 95, totalBytes: 1000, usedBytes: 950 })
    expect(nodeDiskUsage([{ ...root, availableBytes: 100 }])).toEqual({ percent: 0, totalBytes: 100, usedBytes: 0 })
    for (const roots of [undefined, [], [{ ...root, totalBytes: 0 }], [{ ...root, availableBytes: -1 }], [root, { ...root, availableBytes: 101 }]]) expect(nodeDiskUsage(roots)).toBeUndefined()
  })
  it('已用与总量来自同一容量事实，耗尽和空闲零值保留，未知不反推容量', () => {
    const gib = 2 ** 30
    expect(resourceCapacityLabel(resourceCapacity(16 * gib, 4 * gib))).toBe('12.0 GiB / 16.0 GiB')
    expect(resourceCapacityLabel(resourceCapacity(16 * gib, 0))).toBe('16.0 GiB / 16.0 GiB')
    expect(resourceCapacityLabel(resourceCapacity(16 * gib, 16 * gib))).toBe('0.0 GiB / 16.0 GiB')
    expect(resourceCapacityLabel(resourceCapacity(100, 25))).toBe('75 B / 100 B')
    for (const [total, available] of [[undefined, 0], [100, undefined], [0, 0], [100, -1], [100, 101], [100, 0.5], [Infinity, 0], [Number.MAX_SAFE_INTEGER + 1, 0]]) {
      expect(resourceCapacity(total, available)).toBeUndefined()
      expect(resourceCapacityLabel(resourceCapacity(total, available))).toBeUndefined()
    }
  })
  it('预留与已用分段占用相加，不从固定容量或主机内存百分比推算', () => {
    const segments = executionQuotaSegments({ totalGiB: 20, reservedGiB: 5, usedGiB: 10 })!
    expect(segments.map(item => item.percent)).toEqual([50, 25, 25])
    expect(executionQuotaSegments({ totalGiB: 20, reservedGiB: 0, usedGiB: 0 })!.map(item => item.percent)).toEqual([0, 0, 100])
    for (const quota of [undefined, { totalGiB: 0, reservedGiB: 0, usedGiB: 0 }, { totalGiB: 20, reservedGiB: -1, usedGiB: 0 }, { totalGiB: 20, reservedGiB: 10, usedGiB: 11 }, { totalGiB: Infinity, reservedGiB: 0, usedGiB: 0 }]) expect(executionQuotaSegments(quota)).toBeUndefined()
  })
})
