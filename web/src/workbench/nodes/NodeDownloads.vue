<script setup lang="ts">
import { DownloadOutlined, DownOutlined } from '@ant-design/icons-vue'
import { Button as AButton, Dropdown as ADropdown, Menu as AMenu, MenuItem as AMenuItem, MenuItemGroup as AMenuItemGroup, Tooltip as ATooltip } from 'ant-design-vue'
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { listNodeInstallers } from '@/api/nodeInstallers'
import { nodePlatformLabel } from './executionNodePresentation'
import { nodeAgentPackageURL, nodePlatformHelp } from './nodePlatformRules'

const packages = [
  { platform: 'WINDOWS_AMD64', open: 'windows-x64-jdk.zip', oracle: 'windows-x64.zip' },
  { platform: 'LINUX_AMD64', open: 'linux-x64.tar.gz', oracle: 'linux-x64.tar.gz' },
  { platform: 'LINUX_ARM64', open: 'linux-aarch64.tar.gz', oracle: 'linux-aarch64.tar.gz' },
] as const
// 版本只描述下载文件，不替代节点环境检查。
const javaEditions = [
  { key: 'open', label: 'OpenJDK 8 · Corretto 8.514.01.1', prefix: 'amazon-corretto-8.514.01.1-' },
  { key: 'oracle', label: 'Oracle JDK 8u511', prefix: 'jdk-8u511-' },
] as const
const toolVersion = '4.3.5-RELEASE'
const toolFile = `ob-loader-dumper-${toolVersion}.zip`
const available = ref(new Set<string>())
const missing = ref('正在检查')
const controller = new AbortController()
onMounted(async () => {
  try {
    available.value = await listNodeInstallers(controller.signal)
    missing.value = '未提供'
  } catch {
    missing.value = '清单读取失败，请刷新'
  }
})
onBeforeUnmount(() => controller.abort())
const toolURL = computed(() => available.value.has(toolFile) ? `/downloads/${toolFile}` : undefined)
const javaGroups = computed(() => javaEditions.map(edition => ({
  ...edition,
  items: packages.map(pkg => {
    const file = edition.prefix + pkg[edition.key]
    return { file, label: nodePlatformLabel(pkg.platform), url: available.value.has(file) ? `/downloads/${file}` : undefined }
  }),
})))
</script>

<template>
  <div class="node-downloads" role="group" aria-label="节点软件下载">
    <ATooltip :title="`OB Loader/Dumper ${toolVersion} · x86 · ZIP${toolURL ? '' : ' · ' + missing}`" :trigger="['hover', 'focus']">
      <AButton type="primary" :href="toolURL" :download="toolURL ? toolFile : undefined" :disabled="!toolURL" :aria-label="`下载 OB Loader/Dumper ${toolVersion}，x86 版`">
        <template #icon><DownloadOutlined aria-hidden="true" /></template>下载 OB Loader/Dumper
      </AButton>
    </ATooltip>
    <ADropdown :trigger="['hover', 'click']" placement="bottomRight">
      <AButton type="primary" aria-haspopup="menu">
        <template #icon><DownloadOutlined aria-hidden="true" /></template>下载 Java 8 <DownOutlined aria-hidden="true" />
      </AButton>
      <template #overlay>
        <AMenu aria-label="选择 Java 发行版与平台">
          <AMenuItemGroup v-for="group in javaGroups" :key="group.key" :title="group.label">
            <AMenuItem v-for="item in group.items" :key="item.file" :disabled="!item.url">
              <a v-if="item.url" :href="item.url" :download="item.file">{{ item.label }}</a>
              <span v-else>{{ item.label }} · {{ missing }}</span>
            </AMenuItem>
          </AMenuItemGroup>
        </AMenu>
      </template>
    </ADropdown>
    <ADropdown :trigger="['hover', 'click']" placement="bottomRight">
      <AButton type="primary" aria-haspopup="menu">
        <template #icon><DownloadOutlined aria-hidden="true" /></template>下载 Agent <DownOutlined aria-hidden="true" />
      </AButton>
      <template #overlay>
        <AMenu aria-label="选择 Agent 平台">
          <AMenuItem v-for="{ platform } in packages" :key="platform">
            <a :href="nodeAgentPackageURL(platform)" :title="nodePlatformHelp(platform).agentInstallHint" download>{{ nodePlatformLabel(platform) }}</a>
          </AMenuItem>
        </AMenu>
      </template>
    </ADropdown>
  </div>
</template>

<style scoped>
.node-downloads { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: var(--ob-foundation-space-2); margin-inline-start: auto; }
@media (max-width: 640px) {
  .node-downloads { width: 100%; display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .node-downloads > :first-child { grid-column: 1 / -1; }
  .node-downloads :deep(.ant-btn) { padding-inline: var(--ob-foundation-space-1); }
}
</style>
