// 只读取控制面提供的安装包文件名，不接受服务端返回的下载地址。
export async function listNodeInstallers(signal: AbortSignal): Promise<Set<string>> {
  const response = await fetch('/downloads/index.json', { credentials: 'same-origin', cache: 'no-store', redirect: 'error', signal })
  if (!response.ok) throw new Error('未取得安装包清单')
  const names: unknown = await response.json()
  if (!Array.isArray(names) || !names.every(name => typeof name === 'string')) throw new Error('安装包清单无效')
  return new Set(names)
}
