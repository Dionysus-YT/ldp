<script setup lang="ts">
import { CheckCircleOutlined, ReloadOutlined } from '@ant-design/icons-vue'
import { Alert as AAlert, Badge as ABadge, Button as AButton, Spin as ASpin, Tabs as ATabs, TabPane as ATabPane } from 'ant-design-vue'
import { computed, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { useOperationMessage } from '@/composables/useOperationMessage'
import { navigateAntTabs } from '@/composables/antTabKeyboard'
import { useNodeDetail } from '@/workbench/nodes/useNodeDetail'
import NodeEnvironmentConfiguration from '@/workbench/nodes/NodeEnvironmentConfiguration.vue'
import NodeRuntimeOverview from '@/workbench/nodes/NodeRuntimeOverview.vue'
import {
  nodeCanRequestEnvironmentCheck, nodeCategoryStates, nodeCapacitySummary, nodePlatformLabel, nodeTimeLabel, nodeUnavailableReasonLabel,
} from '@/workbench/nodes/executionNodePresentation'

const route = useRoute()
const nodeID = computed(() => typeof route.params.id === 'string' ? route.params.id : '')
const { node, loading, refreshing, refreshCompleted, lastLoadedAt, failure, actionFailure, actionNotice, actionBusy, primaryAction, loadNode, performPrimaryAction, requestEnvironmentCheck } = useNodeDetail(nodeID)
const { MessageContext } = useOperationMessage(actionNotice)
const activeTab = ref('overview')
const states = computed(() => node.value ? nodeCategoryStates(node.value) : [])
const environmentChecking = computed(() => states.value.some(state => state.key === 'environment' && state.status === 'processing'))
const inspectionAuthorizationRequired = computed(() => node.value?.unavailableReasons.includes('ENVIRONMENT_CHECK_AUTHORIZATION_REQUIRED') === true)
const canRecheck = computed(() => node.value && primaryAction.value !== 'environment-check' && nodeCanRequestEnvironmentCheck(node.value))
// Tab 只属于当前详情工作面；对象或授权失效时回到概览，不恢复旧节点的配置区。
watch(node, value => { if (!value) activeTab.value = 'overview' }, { flush: 'sync' })
</script>

<template>
  <MessageContext />
  <div class="orch-ui node-detail">
    <header class="node-detail-header">
      <div>
        <div class="node-detail-title"><h1>{{ node?.displayName || '执行节点详情' }}</h1><span v-if="node">{{ nodePlatformLabel(node.platform) }}</span></div>
      </div>
      <div class="node-detail-actions" role="group" aria-label="节点操作">
        <RouterLink v-slot="{ href, navigate }" to="/nodes" custom><AButton :href="href" @click="navigate">返回执行节点</AButton></RouterLink>
        <AButton :disabled="loading || refreshing || actionBusy" :loading="refreshing" aria-label="刷新节点详情" @click="loadNode(true)"><template #icon><CheckCircleOutlined v-if="refreshCompleted" aria-hidden="true" /><ReloadOutlined v-else aria-hidden="true" /></template><span role="status" aria-live="polite">{{ refreshing ? '刷新中' : refreshCompleted ? '已刷新' : '刷新' }}</span></AButton>
        <RouterLink v-if="node" v-slot="{ href, navigate }" :to="`/nodes/${node.id}/edit`" custom><AButton :href="href" @click="navigate">编辑节点</AButton></RouterLink>
        <AButton v-if="canRecheck" :loading="actionBusy" @click="requestEnvironmentCheck">重新检查环境</AButton>
        <AButton v-if="primaryAction" type="primary" :loading="actionBusy" @click="performPrimaryAction">{{ primaryAction === 'enable' ? '启用节点' : inspectionAuthorizationRequired ? '授权并检查环境' : '检查节点环境' }}</AButton>
        <AButton v-else-if="environmentChecking" disabled>环境检查中</AButton>
      </div>
    </header>

    <div v-if="loading" class="node-loading" role="status">正在加载执行节点…</div>
    <AAlert v-else-if="failure && !node" type="error" message="无法打开执行节点" :description="failure" show-icon><template #action><AButton @click="loadNode()">重试</AButton></template></AAlert>
    <template v-else-if="node">
      <AAlert v-if="failure" class="node-feedback" type="error" message="刷新未完成" :description="`${failure} 当前仍展示上一次读取的事实。`" show-icon />
      <AAlert v-if="actionFailure" class="node-feedback" type="error" message="操作未完成" :description="actionFailure" show-icon />

      <AAlert v-if="!node.toolHome" class="node-feedback" type="info" message="已接入，等待配置" description="请点击「编辑节点」填写工具目录、Java 路径和任务数据目录。保存后，Agent 才会开始心跳和环境检查。" show-icon />
      <section class="node-facts" aria-label="节点运行状态">
        <div v-for="state in states" :key="state.key" :data-state-category="state.key">
          <span>{{ state.key === 'management' ? '管理状态' : state.key === 'agent' ? 'Agent 状态' : state.label }}</span>
          <ABadge :status="state.status" :text="state.text" />
          <small v-if="state.key === 'agent'">最近心跳：{{ nodeTimeLabel(node.lastHeartbeatAt) }}</small>
          <small v-if="state.key === 'capacity'">槽位快照：{{ nodeCapacitySummary(node) }}</small>
        </div>
      </section>

      <p v-if="node.acceptsNewTasks" class="node-eligibility"><ABadge status="success" text="当前可接收新任务" /><span>具体任务仍需核验数据源、路径、对象和参数。</span></p>
      <AAlert v-else class="node-feedback node-eligibility-alert" type="warning" message="当前不可接收新任务" show-icon>
        <template #description>
          <p class="node-blocked-first">{{ nodeUnavailableReasonLabel(node.unavailableReasons[0] ?? '', node) }}</p>
          <ul v-if="node.unavailableReasons.length > 1" class="node-blocked-reasons"><li v-for="reason in node.unavailableReasons.slice(1)" :key="reason">{{ nodeUnavailableReasonLabel(reason, node) }}</li></ul>
        </template>
      </AAlert>
      <AAlert v-if="primaryAction === 'environment-check' || environmentChecking" class="node-feedback" type="info" message="环境检查期间暂停接收新任务" description="固定本机检查包含 Java / 工具版本查询，重启后自动复验。检查保留当前启用或禁用状态；已启用节点通过后恢复接收新任务，禁用节点仍需手动启用。具体任务仍需独立预检查。" show-icon />

      <section class="orch-management node-detail-workspace" aria-label="节点详情工作面">
        <ASpin :spinning="refreshing">
          <ATabs v-model:active-key="activeTab" class="orch-sheet orch-sheet-padded" :destroy-inactive-tab-pane="true" aria-label="节点详情内容" @keydown="navigateAntTabs">
            <ATabPane key="overview" tab="运行概览"><NodeRuntimeOverview :node="node" /></ATabPane>
            <ATabPane key="configuration" tab="环境与配置"><NodeEnvironmentConfiguration :node="node" /></ATabPane>
          </ATabs>
        </ASpin>
        <footer v-if="lastLoadedAt" class="node-detail-freshness">最新刷新：{{ lastLoadedAt }}</footer>
      </section>
    </template>
  </div>
</template>

<style scoped>
.node-detail { min-width: 0; }
.node-detail-header { display: flex; align-items: flex-end; justify-content: space-between; flex-wrap: wrap; gap: var(--ob-foundation-space-4); margin-bottom: var(--ob-foundation-space-4); }
.node-detail-header > div:first-child { flex: 1 1 320px; min-width: 0; }
.node-detail-title { display: flex; align-items: baseline; flex-wrap: wrap; gap: var(--ob-foundation-space-3); }
.node-detail-title > span { color: var(--ob-color-secondary); font-size: var(--ob-component-field-label-size); }
.node-detail-header h1 { margin: 0; color: var(--ob-color-text); font-size: var(--ob-product-typography-title-size); line-height: 32px; overflow-wrap: anywhere; }
.node-detail-actions, .node-copy-actions { display: flex; flex-wrap: wrap; align-items: center; gap: var(--ob-foundation-space-2); }
.node-detail-actions { margin-left: auto; justify-content: flex-end; }
.node-loading { padding: var(--ob-foundation-space-8); color: var(--ob-color-secondary); text-align: center; }
.node-feedback { margin-bottom: var(--ob-foundation-space-4); }
.node-eligibility { display: flex; align-items: baseline; flex-wrap: wrap; gap: var(--ob-foundation-space-3); margin: var(--ob-foundation-space-3) 0; }
.node-eligibility > span { color: var(--ob-color-secondary); font-size: var(--ob-component-field-helper-size); }
.node-eligibility-alert { margin-top: var(--ob-foundation-space-3); }
.node-blocked-first { margin: 0; }
.node-blocked-reasons { margin-top: var(--ob-foundation-space-2); margin-bottom: 0; padding-left: var(--ob-foundation-space-4); }
.node-facts { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 1px; border: 1px solid var(--ob-color-border); background: var(--ob-color-border); }
.node-facts > div { min-width: 0; padding: var(--ob-foundation-space-4); background: var(--ob-color-surface); }
.node-facts > div > span { display: block; margin-bottom: var(--ob-foundation-space-2); color: var(--ob-color-secondary); font-size: var(--ob-component-field-helper-size); }
.node-facts small { display: block; margin-top: var(--ob-foundation-space-1); color: var(--ob-color-secondary); font-size: var(--ob-component-field-helper-size); overflow-wrap: anywhere; }
.node-detail-workspace { margin-top: var(--ob-foundation-space-4); }
.node-detail-freshness { padding: var(--ob-foundation-space-3) var(--ob-foundation-space-6); border-top: 1px solid var(--ob-color-border); color: var(--ob-color-secondary); font-size: var(--ob-component-field-helper-size); text-align: right; }
@media (max-width: 1080px) { .node-facts { grid-template-columns: repeat(2, minmax(0, 1fr)); } }
@media (max-width: 480px) { .node-facts { grid-template-columns: 1fr; } }
</style>
