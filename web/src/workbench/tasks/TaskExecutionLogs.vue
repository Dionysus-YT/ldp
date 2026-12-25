<script setup lang="ts">
import { Alert as AAlert, Badge as ABadge, Button as AButton, Empty as AEmpty, Input as AInput, Pagination as APagination, Select as ASelect, Skeleton as ASkeleton } from 'ant-design-vue'
import { computed, nextTick, ref, shallowReactive, shallowRef, watch } from 'vue'
import type { TaskLog } from '@/api/browser'
import { taskLogIsError, taskLogSource } from './taskDetailRules'
import { taskDateTimeText } from './taskStatePresentation'

const props = defineProps<{
  records: readonly TaskLog[]
  active: boolean
  loaded: boolean
  loading: boolean
  expired: boolean
  failure: string
  gap: boolean
  firstErrorIndex: number
  historyPaused: boolean
  windowTruncated: boolean
  streamStatus: 'idle' | 'connected' | 'interrupted'
}>()
const emit = defineEmits<{ refresh: []; continueHistory: []; restartHistory: [] }>()

const pageSize = 100
const keyword = ref('')
const source = ref<string>()
const paused = ref(false)
const pinnedPage = ref(1)
const surface = ref<HTMLElement>()
const sourceOptions = ['STDOUT', 'STDERR', 'TOOL_FILE', 'AGENT_EVENT'].map(value => ({ value, label: taskLogSource(value) }))
const search = computed(() => keyword.value.toLocaleLowerCase())
const hasFilter = computed(() => Boolean(search.value || source.value))
const matched = shallowRef(shallowReactive<TaskLog[]>([]))
const rows = computed(() => hasFilter.value ? matched.value : props.records)
const pageCount = computed(() => Math.max(1, Math.ceil(rows.value.length / pageSize)))
const page = computed(() => paused.value ? Math.min(pinnedPage.value, pageCount.value) : pageCount.value)
const offset = computed(() => (page.value - 1) * pageSize)
const visibleRows = computed(() => rows.value.slice(offset.value, offset.value + pageSize))
let waitingForError = false

// 条件变化时重新匹配已读日志，持续追加时只检查新增记录。切页仅挂载当前页，保留原始多行正文。
watch([() => props.records, () => props.records[0], () => props.records.length, search, source], ([records, first, count, query, kind], [previous, previousFirst, previousCount = 0, previousQuery, previousKind]) => {
  const reset = records !== previous || (previousCount > 0 && first !== previousFirst) || query !== previousQuery || kind !== previousKind || count < previousCount
  const added: TaskLog[] = []
  if (query || kind) {
    for (let index = reset ? 0 : previousCount; index < count; index++) {
      const record = records[index]!
      if ((!kind || record.kind === kind) && (!query || record.message.toLocaleLowerCase().includes(query))) added.push(record)
    }
  }
  if (reset) matched.value = shallowReactive(added)
  else if (added.length) matched.value.push(...added)
}, { immediate: true })

function scrollTo(bottom: boolean) {
  if (props.active && surface.value) surface.value.scrollTop = bottom ? surface.value.scrollHeight : 0
}

function pin(pageNumber: number) {
  pinnedPage.value = pageNumber
  paused.value = true
}

function selectPage(pageNumber: number) {
  waitingForError = false
  pin(pageNumber)
  void nextTick(() => scrollTo(false))
}

function toggleFollow() {
  waitingForError = false
  if (paused.value) paused.value = false
  else pin(page.value)
}

function latest() {
  waitingForError = false
  pinnedPage.value = pageCount.value
  void nextTick(() => scrollTo(true))
}

async function focusFirstError() {
  waitingForError = false
  keyword.value = ''
  source.value = undefined
  const records = props.records
  const index = props.firstErrorIndex
  pin(index < 0 ? 1 : Math.floor(index / pageSize) + 1)
  await nextTick()
  if (!props.active || props.records !== records || !surface.value) return
  // 错误可能在待补读的后页。仅在用户仍聚焦日志区时完成这一次定位。
  const row = surface.value.querySelector<HTMLElement>('[data-log-error="true"]')
  if (row) {
    row.focus({ preventScroll: true })
    row.scrollIntoView({ block: 'nearest' })
  } else {
    surface.value.focus()
    if (index < 0 && props.firstErrorIndex >= 0) void focusFirstError()
    else waitingForError = index < 0 && !props.failure && (props.loading || !props.loaded)
  }
}

watch([search, source], () => selectPage(1), { flush: 'sync' })
watch(() => props.records, () => {
  waitingForError = false
  keyword.value = ''
  source.value = undefined
  pinnedPage.value = 1
  paused.value = false
})
watch(() => props.active, active => { if (!active) waitingForError = false })
watch(() => props.firstErrorIndex, index => {
  if (!waitingForError || index < 0) return
  waitingForError = false
  if (props.active && document.activeElement === surface.value) void focusFirstError()
})
watch(() => props.loading, loading => { if (!loading) waitingForError = false }, { flush: 'post' })
watch([() => rows.value.length, () => props.active, paused], () => {
  if (!paused.value) scrollTo(true)
}, { flush: 'post' })

defineExpose({ focusFirstError })
</script>

<template>
  <div class="task-log-toolbar">
    <AInput v-model:value="keyword" allow-clear placeholder="过滤已加载日志" aria-label="日志关键字" class="task-log-keyword" />
    <ASelect v-model:value="source" :options="sourceOptions" allow-clear placeholder="全部来源" aria-label="日志来源" class="task-log-source" />
    <AButton :disabled="firstErrorIndex < 0" @click="focusFirstError">跳转首条错误</AButton>
    <AButton :aria-pressed="paused" :disabled="expired" @click="toggleFollow">{{ paused ? '恢复自动滚动' : '暂停自动滚动' }}</AButton>
    <AButton :disabled="!rows.length" @click="latest">跳到最新</AButton>
    <AButton :loading="loading" :disabled="loading" :aria-busy="loading" @click="historyPaused ? emit('continueHistory') : emit('refresh')">{{ historyPaused ? '继续读取日志' : '刷新日志' }}</AButton>
    <AButton v-if="windowTruncated" :disabled="loading" @click="emit('restartHistory')">从头读取日志</AButton>
    <ABadge :status="streamStatus === 'connected' ? 'processing' : streamStatus === 'interrupted' ? 'warning' : 'default'" :text="streamStatus === 'connected' ? '实时连接已连接' : streamStatus === 'interrupted' ? '实时连接中断' : '实时连接未开启'" />
  </div>
  <AAlert v-if="expired" type="info" message="日志已过保留期" description="普通执行日志已清理；任务快照、结果和操作记录仍可查看。" show-icon />
  <AAlert v-else-if="failure" type="error" message="无法读取执行日志" :description="failure" show-icon />
  <AAlert v-if="gap && !expired" type="warning" message="日志完整性需要核对" description="部分记录存在缺口或完整性未知；已加载内容保留，不能视为完整执行证据。" show-icon />
  <template v-if="!expired">
    <div ref="surface" class="task-log-list task-evidence" role="region" tabindex="0" aria-label="已脱敏执行日志">
      <ASkeleton v-if="!loaded && !failure" active :paragraph="{ rows: 4 }" role="status" aria-label="正在读取执行日志" />
      <AEmpty v-else-if="!visibleRows.length && !failure" :image="AEmpty.PRESENTED_IMAGE_SIMPLE" :description="records.length ? '没有符合条件的已加载日志' : '尚未收到日志'" />
      <div v-for="(record, index) in visibleRows" :key="offset + index" v-memo="[record]" class="task-log-record" :data-log-error="taskLogIsError(record)" tabindex="-1">
        <time>{{ taskDateTimeText(record.receivedAt) }}</time>
        <span>{{ taskLogSource(record.kind) }}</span>
        <code><strong v-if="taskLogIsError(record)" class="task-log-error">错误 · </strong>{{ record.message }}</code>
      </div>
    </div>
    <footer v-if="loaded" class="orch-table-footer task-log-footer">
      <span class="orch-context-label">
        已加载 {{ records.length }} 条<span v-if="hasFilter"> · 匹配 {{ rows.length }} 条</span><span v-if="loading"> · 正在补读…</span><span v-else-if="historyPaused"> · 还有未读取的日志</span><span v-if="windowTruncated"> · 较早记录可从头读取</span>
      </span>
      <nav v-if="pageCount > 1" aria-label="执行日志分页">
        <APagination :current="page" :total="rows.length" :page-size="pageSize" :show-size-changer="false" size="small" @change="selectPage" />
      </nav>
    </footer>
  </template>
</template>

<style scoped>
.task-log-toolbar { display: flex; align-items: center; flex-wrap: wrap; gap: var(--ob-foundation-space-2); margin-bottom: var(--ob-foundation-space-4); }
.task-log-keyword { width: 220px; }
.task-log-source { width: 150px; }
.task-log-list { max-height: min(560px, 60vh); margin-top: var(--ob-foundation-space-3); }
.task-log-record { display: grid; grid-template-columns: 170px 90px minmax(0, 1fr); gap: var(--ob-foundation-space-3); padding-block: var(--ob-foundation-space-1); font-size: var(--ob-component-table-metadata-size); }
.task-log-record code { white-space: pre-wrap; overflow-wrap: anywhere; }
.task-log-error { color: var(--ob-color-danger); }
.task-log-footer { flex-wrap: wrap; gap: var(--ob-foundation-space-2); }
.task-log-footer nav { margin-inline-start: auto; }
@media (max-width: 620px) {
  .task-log-record { grid-template-columns: 1fr; gap: var(--ob-foundation-space-1); }
  .task-log-keyword { width: 100%; }
}
</style>
