export function developmentSettings(settings, mode) {
  const address = mode === 'agent' ? settings.controlPlaneUrl : settings.publicUrl
  if (address !== 'http://127.0.0.1:18443') {
    throw new Error('开发配置须使用固定回环地址')
  }
  if (mode === 'agent' && settings.stateDirectory !== 'data/agent-security') {
    throw new Error('开发 Agent 身份目录不匹配')
  }
}
