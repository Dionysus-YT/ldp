import { localError } from './browserResponse'

interface BrowserWriteContext {
  csrfToken(): string | undefined
  idempotencyKey(): string
}

export interface BrowserWriteOptions {
  readonly revision?: number
  readonly method?: string
  // 缺省不发送幂等键。提供空对象时生成新键，重试则传回原键。
  readonly idempotency?: { readonly key?: string }
}

export function writeRequest(options: BrowserWriteContext, body: unknown, { revision, method = 'POST', idempotency }: BrowserWriteOptions = {}): RequestInit {
  const csrfToken = options.csrfToken()
  if (!csrfToken) {
    throw localError('CSRF_TOKEN_UNAVAILABLE', '当前环境未提供浏览器 CSRF 令牌，已拒绝写操作。')
  }
  const headers: Record<string, string> = {
    'Content-Type': 'application/json',
    'X-CSRF-Token': csrfToken,
  }
  if (revision !== undefined) {
    headers['If-Match'] = `"rev-${revision}"`
  }
  if (idempotency) {
    headers['Idempotency-Key'] = idempotency.key ?? options.idempotencyKey()
  }
  return { method, headers, body: JSON.stringify(body) }
}
