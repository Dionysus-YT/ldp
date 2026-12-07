export interface ApiError {
  readonly status: number
  readonly code: string
  readonly message: string
  readonly retryable: boolean
  readonly conflict: boolean
  readonly fieldErrors: readonly ApiFieldError[]
}

export interface ApiFieldError {
  readonly field: string
  readonly code: string
  readonly message?: string
}

export function localError(code: string, message: string, retryable = false): ApiError {
  return { status: 0, code, message, retryable, conflict: false, fieldErrors: [] }
}

export function asRecord(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    throw localError('RESPONSE_INVALID', '控制面返回了无效响应。')
  }
  return value as Record<string, unknown>
}

export function listOf(value: Record<string, unknown>, key: string): unknown[] {
  const list = value[key]
  if (!Array.isArray(list)) {
    throw localError('RESPONSE_INVALID', '控制面返回了无效集合。')
  }
  return list
}

export function requiredObject(value: Record<string, unknown>, key: string): Record<string, unknown> {
  return asRecord(value[key])
}

export function requiredString(value: Record<string, unknown>, key: string): string {
  const item = value[key]
  if (typeof item !== 'string' || !item.trim()) {
    throw localError('RESPONSE_INVALID', '控制面返回了缺失字段。')
  }
  return item
}

export function requiredStringAllowEmpty(value: Record<string, unknown>, key: string): string {
  const item = value[key]
  if (typeof item !== 'string') {
    throw localError('RESPONSE_INVALID', '控制面返回了缺失字段。')
  }
  return item
}

export function optionalString(value: Record<string, unknown>, key: string): string | undefined {
  const item = value[key]
  return typeof item === 'string' && item.trim() ? item : undefined
}

export function nullableString(value: Record<string, unknown>, key: string): string | null {
  const item = value[key]
  if (item === undefined || item === null) return null
  if (typeof item !== 'string' || !item.trim()) {
    throw localError('RESPONSE_INVALID', '控制面返回了无效文本字段。')
  }
  return item
}

export function requiredNumber(value: Record<string, unknown>, key: string): number {
  const item = value[key]
  if (typeof item !== 'number' || !Number.isFinite(item)) {
    throw localError('RESPONSE_INVALID', '控制面返回了无效数值。')
  }
  return item
}

export function requiredBoolean(value: Record<string, unknown>, key: string): boolean {
  const item = value[key]
  if (typeof item !== 'boolean') {
    throw localError('RESPONSE_INVALID', `控制面返回的 ${key} 无效。`)
  }
  return item
}

export function optionalPositiveInteger(value: Record<string, unknown>, key: string): number | undefined {
  const item = value[key]
  if (item === undefined || item === null) return undefined
  if (typeof item !== 'number' || !Number.isSafeInteger(item) || item <= 0) {
    throw localError('RESPONSE_INVALID', '控制面返回了无效版本号。')
  }
  return item
}

export function requiredNonNegativeInteger(value: Record<string, unknown>, key: string): number {
  const item = requiredNumber(value, key)
  if (!Number.isInteger(item) || item < 0) {
    throw localError('RESPONSE_INVALID', '控制面返回了无效节点容量。')
  }
  return item
}

export function optionalPercentage(value: Record<string, unknown>, key: string): number | undefined {
  const item = value[key]
  if (item === undefined || item === null) return undefined
  if (typeof item !== 'number' || !Number.isFinite(item) || item < 0 || item > 100) {
    throw localError('RESPONSE_INVALID', '控制面返回了无效节点资源快照。')
  }
  return item
}

export function requiredStringList(value: Record<string, unknown>, key: string): readonly string[] {
  const item = value[key]
  if (!Array.isArray(item) || item.some((entry) => typeof entry !== 'string' || !entry.trim())) {
    throw localError('RESPONSE_INVALID', '控制面返回了无效字符串列表。')
  }
  return item as string[]
}

export function optionalNumber(value: Record<string, unknown>, field: string): number | undefined {
  const raw = value[field]
  if (raw === undefined || raw === null) return undefined
  if (typeof raw !== 'number' || !Number.isSafeInteger(raw)) throw localError('RESPONSE_INVALID', `控制面返回了无效字段：${field}。`)
  return raw
}

export const unsafeCommandPattern = /(?:--password|(?:^|\s)-p)(?:\s+|=)(?!["']?\*{3,}["']?(?:\s|$))\S+|\bpassword\s*[:=]\s*\S+/i
