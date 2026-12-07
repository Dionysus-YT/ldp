<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute } from 'vue-router'
import {
  ContainerFilled,
  DatabaseFilled,
  FileTextFilled,
  HddFilled,
  HomeFilled,
  ProfileFilled,
  ThunderboltFilled,
} from '@ant-design/icons-vue'
import ProductHeader from './ProductHeader.vue'
import ProductSystemNavigation from './ProductSystemNavigation.vue'
import { ExportTaskFilled, ImportTaskFilled } from './TaskTransferIcons'
import { provideLogoutGuard } from '@/composables/useLogoutGuard'
import { Button, Modal, Tooltip } from 'ant-design-vue'

const route = useRoute()
provideLogoutGuard()
const helpOpen = ref(false)
const navigationOpen = ref(false)
const navigationElement = ref<HTMLElement>()
const navigationToggle = ref<{ focus: () => void }>()
const collapsedNavigation = ref(false)
function updateNavigationMode() { collapsedNavigation.value = window.matchMedia('(min-width: 481px) and (max-width: 1280px)').matches }
onMounted(() => { updateNavigationMode(); window.addEventListener('resize', updateNavigationMode) })
onBeforeUnmount(() => window.removeEventListener('resize', updateNavigationMode))
// 折叠导航在打开后将焦点移至当前位置，关闭后返回触发按钮，避免键盘用户跳过菜单。
watch(navigationOpen, async (open) => {
  await nextTick()
  if (open) {
    // 当前子项被收起时聚焦所属父级，避免把焦点交给不可见链接。
    const candidates = ['[aria-current="page"]', '.nav-section-current', 'a'].map(selector => navigationElement.value?.querySelector<HTMLElement>(selector))
    candidates.find(element => element?.getClientRects().length)?.focus()
  }
  else navigationToggle.value?.focus()
})
// 页面切换后关闭窄屏导航；草稿离开保护仍交由现有路由守卫处理。
watch(() => route.fullPath, () => { navigationOpen.value = false })

const navGroups = [
  { label: '运行概览', items: [{ label: '首页', to: '/', icon: HomeFilled }] },
  { label: '任务配置', items: [{ label: '数据源管理', to: '/data-sources', icon: DatabaseFilled }, { label: '导出任务', to: '/exports/new', icon: ExportTaskFilled }, { label: '普通导入', to: '/imports/normal/new', icon: ImportTaskFilled }, { label: '旁路导入', to: '/imports/direct/new', icon: ThunderboltFilled }, { label: '模板中心', to: '/templates', icon: ProfileFilled }] },
  { label: '运行与支持', items: [{ label: '任务中心', to: '/tasks', icon: ContainerFilled }, { label: '执行节点', to: '/nodes', icon: HddFilled }, { label: '日志中心', to: '/logs', icon: FileTextFilled }] },
]

const wideContent = computed(() => route.meta.contentWidth === 'wide')
const activeNavigation = computed(() => navGroups.flatMap((group) => group.items)
  .filter((item) => route.path === item.to || (item.to !== '/' && route.path.startsWith(`${item.to}/`)))
  .sort((a, b) => b.to.length - a.to.length)[0]?.to)
</script>

<template>
  <div class="product-layout enterprise-shell" :class="{ 'navigation-open': navigationOpen }">
    <a class="enterprise-skip" href="#main-workspace">跳至工作区</a>
    <ProductHeader ref="navigationToggle" :navigation-open="navigationOpen" @toggle-navigation="navigationOpen = !navigationOpen" @help="helpOpen = true" />
    <Button v-if="navigationOpen" class="navigation-scrim" aria-label="关闭导航" @click="navigationOpen = false" />
    <aside id="product-navigation" ref="navigationElement" class="side-nav" aria-label="主导航" @keydown.esc="navigationOpen = false">
      <nav>
        <section v-for="group in navGroups" :key="group.label" class="nav-group">
          <p><span>{{ group.label }}</span></p>
          <Tooltip v-for="item in group.items" :key="item.to" :title="collapsedNavigation ? item.label : undefined" placement="right">
            <RouterLink :to="item.to" class="nav-item" :aria-label="item.label" :aria-current="activeNavigation === item.to ? 'page' : undefined" :class="{ active: activeNavigation === item.to }">
              <component :is="item.icon" class="product-icon nav-icon" aria-hidden="true" /><span class="nav-label">{{ item.label }}</span>
            </RouterLink>
          </Tooltip>
        </section>
        <ProductSystemNavigation :collapsed="collapsedNavigation" />
      </nav>
    </aside>
    <div class="page-frame">
      <main id="main-workspace" class="page-content" :class="{ 'page-content-wide': wideContent }" tabindex="-1"><slot /></main>
    </div>
    <Modal :open="helpOpen" title="LDP" :footer="null" @cancel="helpOpen = false"><p>OB Loader / Dumper 4.3.5 的轻量可视化编排平台。</p><p>从数据源开始配置任务，在预检查后核对脱敏命令；执行状态与失败原因在任务中心查看。</p><p>数据源保存与连接测试相互独立，页面不会直接连接数据库。</p><Button @click="helpOpen = false">关闭</Button></Modal>
  </div>
</template>
