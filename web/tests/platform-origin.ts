export function platformTestOrigin() {
  const address = process.env.PLAYWRIGHT_TEST_BASE_URL
  if (!address) throw new Error('缺少隔离浏览器服务地址')
  const url = new URL(address)
  if (url.protocol !== 'http:' || url.hostname !== '127.0.0.1' || !url.port || url.origin !== address) {
    throw new Error('隔离浏览器服务必须使用动态 IPv4 回环地址')
  }
  return url.origin
}
