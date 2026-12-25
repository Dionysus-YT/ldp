<script setup lang="ts">
import { Alert as AAlert, Button as AButton, Input as AInput, Popconfirm as APopconfirm, Skeleton as ASkeleton } from 'ant-design-vue'
import { onMounted, onScopeDispose, ref } from 'vue'
import EmptyState from '@/components/EmptyState.vue'
import { executionNodeErrorMessage, type AgentAdmission } from '@/api/browser'
import { nodePlatformLabel } from './executionNodePresentation'
import type { NodeSession } from './nodeSession'

const props = defineProps<{ session: NodeSession }>()
const emit = defineEmits<{ approved: [id: string]; denied: []; count: [value: number | undefined] }>()
const initialLoading = ref(true)
const pending = ref<AgentAdmission[]>([])
const names = ref<Record<string, string>>({})
const busy = ref('')
const failure = ref('')
const readFailure = ref('')
let timer: ReturnType<typeof setTimeout> | undefined
let version = 0
function reset() {
  version++
  clearTimeout(timer)
  names.value = {}
  pending.value = []
  failure.value = readFailure.value = busy.value = ''
}
onScopeDispose(reset)
onMounted(refresh)
async function refresh() {
  clearTimeout(timer)
  const current = ++version
  const active = props.session.capture()
  try {
    const items = await props.session.api.listAdmissions()
    if (!active() || current !== version) return
    names.value = Object.fromEntries(items.map(item => [item.id, names.value[item.id] ?? item.hostname]))
    initialLoading.value = false
    pending.value = items
    emit('count', items.length)
    readFailure.value = ''
  } catch (error) {
    if (!active() || current !== version) return
    if ([401, 403].includes((error as { status?: number }).status ?? 0)) { reset(); emit('denied'); return }
    initialLoading.value = false
    emit('count', undefined)
    readFailure.value = '待接入申请刷新失败，稍后自动重试。'
    pending.value = []
  } finally {
    if (active() && current === version) timer = setTimeout(refresh, 5000)
  }
}
async function decide(item: AgentAdmission, approve: boolean) {
  if (busy.value || !props.session.active()) return
  clearTimeout(timer)
  const current = ++version
  const active = props.session.capture()
  busy.value = item.id
  failure.value = ''
  try {
    if (approve) {
      const id = await props.session.api.approveAdmission(item.id, names.value[item.id]!.trim(), item.platform)
      if (active() && current === version) emit('approved', id)
    } else await props.session.api.rejectAdmission(item.id)
  } catch (error) {
    if (!active() || current !== version) return
    if ([401, 403].includes((error as { status?: number }).status ?? 0)) { reset(); emit('denied'); return }
    failure.value = executionNodeErrorMessage(error, '操作未完成，请刷新后重试。')
  } finally {
    if (active() && current === version) { busy.value = ''; void refresh() }
  }
}
</script>

<template>
  <section class="admissions" aria-label="接入执行节点">
    <ASkeleton v-if="initialLoading" active :paragraph="{ rows: 2 }" aria-label="正在加载待接入申请" />
    <EmptyState v-else-if="!pending.length && !failure && !readFailure" class="orch-empty-region" title="暂无待接入申请" description="在目标机器启动 Agent 后，申请会自动出现在这里。" />
    <AAlert v-if="failure || readFailure" :message="failure || readFailure" type="error" show-icon />
    <header v-if="pending.length" class="admission-heading">
      <span>请核对终端识别码。接入后允许检查 Java 和工具版本，节点默认禁用。</span>
    </header>
    <div v-for="item in pending" :key="item.id" class="admission-row">
      <div class="admission-machine">
        <strong>{{ item.hostname }}</strong>
        <span>{{ item.sourceIp }} · {{ nodePlatformLabel(item.platform) }}</span>
      </div>
      <div class="admission-code">识别码 <code>{{ item.code }}</code></div>
      <label class="admission-name">节点名称
        <AInput v-model:value="names[item.id]" :aria-label="`${item.hostname} 节点名称`" :maxlength="200" :disabled="!!busy" />
      </label>
      <div class="admission-actions">
        <AButton type="primary" :disabled="!!busy || !names[item.id]?.trim()" @click="decide(item, true)">确认接入</AButton>
        <APopconfirm title="拒绝后，此机器身份将无法再次申请。确定拒绝？" ok-text="拒绝" :ok-button-props="{ danger: true }" cancel-text="取消" @confirm="decide(item, false)">
          <AButton type="primary" danger :disabled="!!busy">拒绝</AButton>
        </APopconfirm>
      </div>
    </div>
  </section>
</template>

<style scoped>
.admissions { container-type: inline-size; padding: var(--ob-foundation-space-4) var(--ob-foundation-space-6); }
.admission-actions, .admission-name { display: flex; align-items: center; gap: var(--ob-foundation-space-2); }
.admission-heading > span, .admission-machine span { color: var(--ob-color-secondary); font-size: var(--ob-component-table-metadata-size); }
.admission-row { display: grid; grid-template-columns: minmax(0, 1fr) auto minmax(200px, 0.85fr) auto; align-items: center; gap: var(--ob-foundation-space-4); padding-top: var(--ob-foundation-space-3); }
.admission-row + .admission-row { margin-top: var(--ob-foundation-space-3); border-top: 1px solid var(--ob-color-border); }
.admission-machine { display: grid; overflow-wrap: anywhere; }
.admission-code, .admission-name { color: var(--ob-color-secondary); white-space: nowrap; }
.admission-code code { padding: var(--ob-foundation-space-1) var(--ob-foundation-space-2); border-radius: var(--ob-component-control-radius); background: var(--ob-color-primary-soft); color: var(--ob-color-primary-active); font-family: var(--ob-foundation-font-mono); font-weight: 600; }
.admission-name input { min-width: 0; }
.admission-actions { justify-content: flex-end; }
.admissions :deep(.ant-alert) + .admission-heading { margin-top: var(--ob-foundation-space-3); }
@container (max-width: 800px) {
  .admission-row { grid-template-columns: minmax(0, 1fr) auto; }
  .admission-code { justify-self: end; }
}
@container (max-width: 460px) {
  .admission-row { grid-template-columns: minmax(0, 1fr); gap: var(--ob-foundation-space-3); }
  .admission-code { justify-self: start; }
  .admission-actions { justify-content: flex-start; }
}
@container (max-width: 600px) { .admissions { padding: var(--ob-foundation-space-3); } }
</style>
