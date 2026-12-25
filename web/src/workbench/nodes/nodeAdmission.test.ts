import { describe, expect, it } from 'vitest'
import { nodeAgentPackageURL, nodePlatformHelp } from './nodePlatformRules'

describe('接入安装包', () => {
  it.each([
    ['WINDOWS_AMD64', 'windows-x86_64', '启动.cmd'],
    ['LINUX_AMD64', 'linux-x86_64', 'start.sh'],
    ['LINUX_ARM64', 'linux-aarch64', 'start.sh'],
  ] as const)('%s 使用固定平台地址，不包含身份信息', (platform, file, launcher) => {
    expect(nodeAgentPackageURL(platform)).toBe(`/ldp_agent-${file}.zip`)
    expect(nodePlatformHelp(platform).agentInstallHint).toContain(launcher)
  })
})
