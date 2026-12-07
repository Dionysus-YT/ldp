<script setup lang="ts">
import { computed, ref } from 'vue'
import { useExportObjectViewport } from '../useExportObjectViewport'
import type { ExportObjectsStepModel } from '../exportStepModels'
import { Form as AForm, FormItem as AFormItem, RadioGroup as ARadioGroup, RadioButton as ARadioButton, Select as ASelect, SelectOption as ASelectOption, SelectOptGroup as ASelectOptGroup, Button as AButton, Alert as AAlert, Radio as ARadio, Input as AInput, Modal as AModal, Checkbox as ACheckbox, Empty as AEmpty, List as AList, ListItem as AListItem } from 'ant-design-vue'
import { CaretDownOutlined, CaretRightOutlined, DeleteOutlined, SearchOutlined } from '@ant-design/icons-vue'
import SqlQueryEditor from '@/workbench/export/components/SqlQueryEditor.vue'
import ExportAdvancedSettings from '@/components/WizardAdvancedSettings.vue'
import ExportOptionHint from '@/workbench/export/components/ExportOptionHint.vue'
import { nodePlatformLabel } from '@/workbench/nodes/executionNodePresentation'

const props = defineProps<{ model: ExportObjectsStepModel }>()
const { validation, scope, nodeBinding, databases, resultSet, candidates, selected, filters } = props.model
const candidatePane = ref<HTMLElement>()
const selectedPane = ref<HTMLElement>()
const selectedNames = computed(() => new Set(selected.objectNames))
const candidateViewport = useExportObjectViewport(candidatePane, () => [candidates.visibleCandidateObjectNames, scope.objectType, candidates.candidateGroupExpanded, candidates.catalogFailure, candidates.catalogLoading])
const selectedViewport = useExportObjectViewport(selectedPane, () => [selected.visibleSelectedGroups, Object.values(selected.selectedGroupExpanded)])
const candidateWindow = computed(() => candidateViewport.range('candidate', candidates.visibleCandidateObjectNames.length, 28))
function selectedWindow(type: string, count: number) { return selectedViewport.range(type, count, 40) }
</script>

<template>
  <section class="form-section">
    <div class="export-field-group">
      <h3>导出内容</h3>
      <AForm layout="vertical" class="export-content-form">
        <AFormItem required>
          <ARadioGroup v-model:value="scope.exportMode" class="export-content-options" button-style="solid" role="radiogroup" aria-label="导出内容"><ARadioButton value="DDL_AND_DATA">导出结构和数据</ARadioButton><ARadioButton value="DATA_ONLY">仅导出数据</ARadioButton><ARadioButton value="DDL_ONLY">仅导出结构</ARadioButton><ARadioButton value="QUERY_RESULT">按结果集导出</ARadioButton></ARadioGroup>
        </AFormItem>
      </AForm>
    </div>
    <div class="export-field-group">
      <h3>{{ scope.scopeKind === 'QUERY_RESULT' ? '数据库与结果集' : '数据库与导出范围' }}</h3>
      <AForm layout="vertical" class="export-field-body">
        <div class="export-database-grid">
          <AFormItem :html-for="validation.fieldPrefix + '-catalog-node'" required :help="nodeBinding.nodeLoadFailure || undefined">
            <template #label>执行节点</template>
            <div class="export-node-select"><ASelect :id="validation.fieldPrefix + '-catalog-node'" :value="nodeBinding.selectedNodeID || undefined" aria-label="执行节点" :loading="nodeBinding.loadingNodes" :disabled="nodeBinding.derivedDraftBindingLocked" placeholder="请选择执行节点" @change="nodeBinding.selectedNodeID = String($event ?? '')" @dropdown-visible-change="nodeBinding.onNodeDropdownVisibleChange"><ASelectOption v-for="node in nodeBinding.nodes" :key="node.id" :value="node.id">{{ node.displayName }} · {{ nodePlatformLabel(node.platform) }}</ASelectOption></ASelect><AButton :loading="nodeBinding.loadingNodes" @click="nodeBinding.loadNodeCandidates">刷新</AButton></div>
            <p v-if="!nodeBinding.loadingNodes && !nodeBinding.nodeLoadFailure && !nodeBinding.nodes.length" class="section-hint">当前授权范围内没有可用执行节点。</p>
          </AFormItem>
          <AFormItem :html-for="validation.fieldPrefix + '-database'" required :validate-status="validation.attemptedStep === 2 && !databases.database.trim() ? 'error' : undefined" :help="validation.attemptedStep === 2 && !databases.database.trim() ? '请选择数据库。' : undefined">
            <template #label>数据库</template>
            <div class="export-database-select">
              <ASelect :id="validation.fieldPrefix + '-database'" :value="databases.database || undefined" :open="databases.databaseDropdownOpen" aria-label="数据库 / Schema" show-search :filter-option="false" :loading="databases.databaseCatalogLoading" placeholder="请选择数据库" @click="databases.onDatabaseDropdownVisibleChange(true)" @search="databases.scheduleDatabaseCatalog" @change="databases.selectDatabaseOption" @dropdown-visible-change="databases.onDatabaseDropdownVisibleChange">
                <ASelectOption v-if="!nodeBinding.selectedNodeID" value="__choose_node__" disabled>请先选择执行节点</ASelectOption>
                <ASelectOptGroup v-if="databases.databaseOptions.length" :label="nodeBinding.selectedSource?.displayName ?? '当前数据源'">
                  <ASelectOption v-for="name in databases.databaseOptions" :key="name" :value="name" :label="name">{{ name }}</ASelectOption>
                </ASelectOptGroup>
                <ASelectOption v-if="databases.databaseCatalogLoading" value="__loading__" disabled>正在读取数据库目录…</ASelectOption>
                <ASelectOption v-else-if="databases.databaseCatalogFailure" value="__unavailable__" disabled>目录暂不可用，可重试或手动输入</ASelectOption>
                <ASelectOption v-else-if="nodeBinding.selectedNodeID && databases.databaseCatalogLoaded && !databases.databaseOptions.length" value="__empty__" disabled>没有匹配的数据库 / Schema</ASelectOption>
                <ASelectOption value="__manual__" label="手动输入其他数据库 / Schema">手动输入其他数据库</ASelectOption>
              </ASelect>
              <AButton aria-label="展开数据库列表" @click="databases.onDatabaseDropdownVisibleChange(!databases.databaseDropdownOpen)"><template #icon><CaretDownOutlined aria-hidden="true" /></template></AButton>
              <AButton type="link" class="export-database-manual" @click="databases.manualDatabaseInput = databases.database; databases.manualDatabaseError = ''; databases.manualDatabaseOpen = true">手动输入数据库</AButton>
            </div>
          </AFormItem>
        </div>
        <AAlert v-if="databases.databaseCatalogFailure" type="warning" show-icon :message="databases.databaseCatalogFailure"><template #action><AButton type="link" :disabled="!nodeBinding.selectedNodeID" @click="databases.loadDatabaseCatalog">重试</AButton></template></AAlert>
        <p v-else-if="databases.databaseCatalogTruncated" class="section-hint" role="status">仅显示前 100 个匹配数据库；输入关键字继续筛选。</p>
        <p v-else-if="!nodeBinding.selectedNodeID" class="section-hint">选择执行节点后加载数据库目录；已登记的默认数据库仍可直接选择。</p>
        <AFormItem v-if="scope.contentKind && scope.scopeKind !== 'QUERY_RESULT'" required>
          <template #label>导出范围</template><ARadioGroup v-model:value="scope.scopeKind" role="radiogroup" aria-label="导出范围"><ARadio value="SPECIFIED">部分导出</ARadio><ARadio value="ALL">整库导出</ARadio></ARadioGroup>
        </AFormItem>
      </AForm>
    </div>
    <div v-if="scope.scopeKind === 'QUERY_RESULT'" class="export-field-group">
      <h3>导出结果集</h3>
      <AForm layout="vertical" class="export-field-body">
        <AFormItem required extra="仅支持单条 SELECT。">
          <template #label>查询 SQL</template>
          <SqlQueryEditor v-model="resultSet.querySql" :language="nodeBinding.selectedSource?.compatibilityMode === 'MYSQL' ? 'mysql' : 'sql'" />
        </AFormItem>
        <AFormItem required extra="默认 1000 条。">
          <template #label>查询结果条数限制</template>
          <AInput v-model:value="resultSet.queryResultLimit" aria-label="查询结果条数限制" inputmode="numeric" :maxlength="10" class="export-result-limit" />
        </AFormItem>
        <AAlert v-if="resultSet.objectInputMessage && databases.database.trim()" type="warning" show-icon :message="resultSet.objectInputMessage" />
      </AForm>
    </div>
    <AModal :open="databases.manualDatabaseOpen" title="手动输入数据库 / Schema" ok-text="使用此名称" cancel-text="取消" @ok="databases.confirmManualDatabase" @cancel="databases.manualDatabaseOpen = false">
      <AInput v-model:value="databases.manualDatabaseInput" aria-label="手动输入数据库 / Schema" autocomplete="off" :maxlength="256" @press-enter="databases.confirmManualDatabase" />
      <AAlert v-if="databases.manualDatabaseError" type="error" show-icon :message="databases.manualDatabaseError" />
      <p class="section-hint">目录不可用时可填写明确名称，最终访问权限由预检查确认。</p>
    </AModal>
    <AAlert v-if="!scope.contentKind" type="info" show-icon message="请选择导出内容" description="选择导出结构、数据或结果集后，继续配置导出范围。" />
    <AAlert v-else-if="scope.scopeKind === 'SPECIFIED' && !databases.database.trim()" type="info" show-icon message="选择数据库后显示导出对象" description="先从数据库下拉框选择，或手动输入数据库 / Schema。" />
    <div v-else-if="scope.scopeKind === 'SPECIFIED'" class="export-field-group export-object-group">
      <div class="export-group-heading"><h3>导出对象</h3><span class="export-object-count" role="status">{{ databases.database }} · 已选 {{ selected.enteredObjectCount }} 项</span></div>
      <AAlert v-if="scope.contentKind === 'DATA_ONLY' && selected.allSelectedObjects.length > selected.enteredObjectCount" type="info" show-icon message="已选的非表对象暂不参与仅数据导出；切回包含结构的模式后会恢复显示。" />
      <div class="export-object-workspace">
        <section class="export-object-pane" aria-label="选择导出对象">
          <div class="export-object-pane-heading"><h4>选择对象({{ candidates.candidateTotalCount }})</h4></div>
          <div class="export-object-search"><AInput v-model:value="candidates.candidateObjectKeyword" aria-label="搜索候选对象" placeholder="搜索关键字" :maxlength="100" allow-clear @press-enter="candidates.loadCatalog()" /><AButton :loading="candidates.catalogLoading" :disabled="candidates.catalogLoading || !nodeBinding.selectedNodeID || !databases.database.trim() || candidates.catalogKeywordTooLong" aria-label="搜索或刷新对象" @click="candidates.loadCatalog()"><template #icon><SearchOutlined aria-hidden="true" /></template></AButton></div>
          <div ref="candidatePane" class="export-object-scroll" tabindex="0" role="region" aria-label="候选对象滚动区">
            <AAlert v-if="candidates.catalogKeywordTooLong" type="warning" show-icon message="名称关键字最多 100 字节。" />
            <AAlert v-if="candidates.catalogFailure" type="error" show-icon :message="candidates.catalogFailure" />
            <p v-if="candidates.catalogLoading" class="section-hint" role="status">正在通过执行节点读取对象元数据…</p>
            <div class="export-object-tree" aria-label="候选对象分类">
              <template v-for="category in candidates.visibleObjectCategories" :key="category.type">
                <div class="export-object-tree-category" :class="{ 'is-active': category.type === scope.objectType }">
                  <AButton type="text" class="export-object-expand" :aria-label="`${category.type === scope.objectType && candidates.candidateGroupExpanded ? '收起' : '展开'}${category.label}分类`" @click="candidates.chooseObjectCategory(category.type)"><template #icon><CaretDownOutlined v-if="category.type === scope.objectType && candidates.candidateGroupExpanded" aria-hidden="true" /><CaretRightOutlined v-else aria-hidden="true" /></template></AButton>
                  <ACheckbox :checked="candidates.selectableCategoryNames(category.type).length > 0 && candidates.categorySelectedCount(category.type) === candidates.selectableCategoryNames(category.type).length" :indeterminate="candidates.categorySelectedCount(category.type) > 0 && candidates.categorySelectedCount(category.type) < candidates.selectableCategoryNames(category.type).length" :disabled="candidates.selectableCategoryNames(category.type).length === 0" :aria-label="category.type === scope.objectType ? `选择全部可见${category.label}` : `选择全部${category.label}`" @change="candidates.toggleCategorySelection(category.type)" />
                  <span v-if="category.glyph" class="export-object-kind-icon export-object-kind-glyph" aria-hidden="true">{{ category.glyph }}</span><component :is="category.icon" v-else class="export-object-kind-icon" aria-hidden="true" />
                  <AButton type="link" class="export-object-category-name" @click="candidates.chooseObjectCategory(category.type)">{{ category.label }}（{{ candidates.catalogCount(category.type) }}）</AButton>
                  <span v-if="category.type !== 'TABLE'" class="export-object-kind-note">仅结构</span>
                </div>
                <template v-if="category.type === scope.objectType && candidates.candidateGroupExpanded">
                  <AEmpty v-if="candidates.candidateObjectNames.length === 0 && !candidates.catalogLoading" class="export-object-tree-empty" :description="candidates.catalogFailure ? '自动读取失败，请重试' : candidates.catalogLoaded ? '当前条件没有匹配对象' : '选择执行节点后加载对象'" />
                  <AEmpty v-else-if="candidates.visibleCandidateObjectNames.length === 0" class="export-object-tree-empty" description="没有匹配的候选对象" />
                  <div v-else data-export-object-window="candidate" :class="{ 'export-object-window': candidates.visibleCandidateObjectNames.length > 100 }" style="--export-object-row-height: 28px">
                    <div :style="{ height: candidateWindow.before + 'px' }" aria-hidden="true" />
                    <AList v-if="candidateWindow.start < candidateWindow.end" size="small" class="export-object-tree-children" :data-source="candidates.visibleCandidateObjectNames.slice(candidateWindow.start, candidateWindow.end)" aria-label="候选对象列表">
                      <template #renderItem="{ item }"><AListItem><ACheckbox :checked="selectedNames.has(item)" :title="item" @change="candidates.toggleCandidate(item)"><span v-if="category.glyph" class="export-object-kind-icon export-object-kind-glyph" aria-hidden="true">{{ category.glyph }}</span><component :is="category.icon" v-else class="export-object-kind-icon" aria-hidden="true" />{{ item }}</ACheckbox></AListItem></template>
                    </AList>
                    <div :style="{ height: candidateWindow.after + 'px' }" aria-hidden="true" />
                  </div>
                </template>
              </template>
            </div>
          </div>
        </section>
        <section class="export-object-pane export-object-selected" aria-label="已选导出对象">
          <div class="export-object-pane-heading"><h4>已选 {{ selected.enteredObjectCount }} 项</h4><AButton type="link" :disabled="selected.enteredObjectCount === 0" @click="selected.clearObjectNameRows">清空</AButton></div>
          <AInput v-model:value="selected.selectedObjectKeyword" aria-label="搜索已选对象" placeholder="搜索关键字" allow-clear :disabled="selected.enteredObjectCount === 0"><template #suffix><SearchOutlined aria-hidden="true" /></template></AInput>
          <div ref="selectedPane" class="export-object-scroll" tabindex="0" role="region" aria-label="已选对象滚动区">
            <AEmpty v-if="selected.enteredObjectCount === 0" description="尚未选择对象" />
            <AEmpty v-else-if="selected.visibleSelectedGroups.length === 0" description="没有匹配的已选对象" />
            <template v-else>
              <template v-for="group in selected.visibleSelectedGroups" :key="group.type">
                <div class="export-object-tree-category export-object-selected-category"><AButton type="text" class="export-object-expand" :aria-label="`${selected.selectedGroupExpanded[group.type] ? '收起' : '展开'}已选${group.label}`" @click="selected.selectedGroupExpanded[group.type] = !selected.selectedGroupExpanded[group.type]"><template #icon><CaretDownOutlined v-if="selected.selectedGroupExpanded[group.type]" aria-hidden="true" /><CaretRightOutlined v-else aria-hidden="true" /></template></AButton><span v-if="group.glyph" class="export-object-kind-icon export-object-kind-glyph" aria-hidden="true">{{ group.glyph }}</span><component :is="group.icon" v-else class="export-object-kind-icon" aria-hidden="true" /><span>{{ group.label }}（{{ group.rows.length }}）</span><AButton type="text" class="export-object-delete" :aria-label="`清空已选${group.label}`" @click="selected.clearObjectCategory(group.type)"><template #icon><DeleteOutlined aria-hidden="true" /></template></AButton></div>
                <div v-if="selected.selectedGroupExpanded[group.type]" :data-export-object-window="group.type" :class="{ 'export-object-window': group.rows.length > 100 }" style="--export-object-row-height: 40px">
                  <div :style="{ height: selectedWindow(group.type, group.rows.length).before + 'px' }" aria-hidden="true" />
                  <AList v-if="selectedWindow(group.type, group.rows.length).start < selectedWindow(group.type, group.rows.length).end" size="small" class="export-object-tree-children" :data-source="group.rows.slice(selectedWindow(group.type, group.rows.length).start, selectedWindow(group.type, group.rows.length).end)" :aria-label="`已选${group.label}列表`">
                    <template #renderItem="{ item }"><AListItem><span v-if="group.glyph" class="export-object-kind-icon export-object-kind-glyph" aria-hidden="true">{{ group.glyph }}</span><component :is="group.icon" v-else class="export-object-kind-icon" aria-hidden="true" /><span :title="item.name">{{ item.name }}</span><AButton type="text" class="export-object-delete" :aria-label="`移除已选对象 ${item.name}`" @click="selected.removeObjectNameRow(item.index, group.type)"><template #icon><DeleteOutlined aria-hidden="true" /></template></AButton></AListItem></template>
                  </AList>
                  <div :style="{ height: selectedWindow(group.type, group.rows.length).after + 'px' }" aria-hidden="true" />
                </div>
              </template>
            </template>
          </div>
        </section>
      </div>
    </div>
    <ExportAdvancedSettings v-if="scope.contentKind && scope.scopeKind !== 'QUERY_RESULT'" class="export-advanced" title="DDL、对象与数据筛选" :configured-count="filters.objectAdvancedCount">
      <AForm layout="vertical" class="export-advanced-form">
        <template v-if="scope.contentKind !== 'DATA_ONLY'">
          <h3>DDL 与对象处理</h3>
          <AFormItem :html-for="validation.fieldPrefix + '-sequence-policy'" :extra="filters.sequencePolicySupported ? '保留当前值承接导出时的序列值；使用初始值会改变导入后的起始值。' : '仅整库或包含序列定义的对象范围可配置。'">
            <template #label><span class="export-field-label">序列策略<ExportOptionHint label="序列策略" parameter="--sequence-policy" description="preserve 保留导出时的当前序列值；restart 使用序列原始定义的起始值。只随序列定义导出活动，不修改源序列。" /></span></template><ASelect :id="validation.fieldPrefix + '-sequence-policy'" v-model:value="filters.sequencePolicy" aria-label="序列策略" :disabled="!filters.sequencePolicySupported"><ASelectOption value="">继承工具默认（preserve）</ASelectOption><ASelectOption value="PRESERVE">保留当前值（preserve）</ASelectOption><ASelectOption value="RESTART">使用初始值（restart）</ASelectOption></ASelect>
          </AFormItem>
        </template>
        <h3 v-if="filters.dataOptionsActive || filters.excludeTablesSupported">对象排除与数据筛选</h3>
        <AFormItem v-if="filters.excludeTablesSupported" extra="多个表名以逗号分隔。">
          <template #label><span class="export-field-label">排除表（可选）<ExportOptionHint label="排除表" parameter="--exclude-table" description="排除指定表，多个表名以逗号分隔；仅在当前对象范围支持时生效。" /></span></template><AInput v-model:value.trim="filters.excludeTablesText" aria-label="排除表" autocomplete="off" placeholder="例如 tmp_a,tmp_b" />
        </AFormItem>
        <template v-if="filters.dataOptionsActive">
          <p class="section-hint">以下筛选仅在包含数据时生效；服务端将复核参数互斥和对象资格。</p>
          <h3>列与类型筛选</h3>
          <AFormItem extra="多个列名以逗号分隔。">
            <template #label><span class="export-field-label">包含列<ExportOptionHint label="包含列" parameter="--include-column-names" description="只导出指定列，多个列名以逗号分隔；与排除列互斥。" /></span></template><AInput v-model:value.trim="filters.includeColumnNames" aria-label="包含列" :disabled="Boolean(filters.excludeColumnNames)" placeholder="例如 col_a,col_b" />
          </AFormItem>
          <AFormItem extra="多个列名以逗号分隔。">
            <template #label><span class="export-field-label">排除列<ExportOptionHint label="排除列" parameter="--exclude-column-names" description="不导出指定列，多个列名以逗号分隔；与包含列互斥。" /></span></template><AInput v-model:value.trim="filters.excludeColumnNames" aria-label="排除列" :disabled="Boolean(filters.includeColumnNames)" placeholder="例如 col_c" />
          </AFormItem>
          <AFormItem>
            <template #label><span class="export-field-label">排除数据类型<ExportOptionHint label="排除数据类型" parameter="--exclude-data-types" description="不导出指定类型的列，多个类型名以逗号分隔；仅包含数据时生效。" /></span></template><AInput v-model:value.trim="filters.excludeDataTypes" aria-label="排除数据类型" placeholder="例如 BLOB,TEXT" />
          </AFormItem>
          <h3>数据筛选</h3>
          <AFormItem :extra="filters.whereSupported ? '仅指定表范围可用，与自定义查询互斥。' : '仅指定表范围可用；整库及包含其他类型的对象范围不适用。'">
            <template #label><span class="export-field-label">条件筛选<ExportOptionHint label="条件筛选" parameter="--where" description="按 WHERE 条件筛选指定表的数据；不填写 WHERE 关键字，与结果集查询互斥。" /></span></template><AInput v-model:value.trim="filters.where" aria-label="条件筛选" :disabled="!filters.whereSupported || Boolean(resultSet.querySql)" placeholder="例如 id &gt; 100" />
          </AFormItem>
          <AFormItem :extra="filters.partitionSupported ? '仅指定表范围可用，多个分区以逗号分隔；与自定义查询互斥。' : '仅指定表范围可用；整库及包含其他类型的对象范围不适用。'">
            <template #label><span class="export-field-label">分区筛选<ExportOptionHint label="分区筛选" parameter="--partition" description="仅导出指定表的所选分区，多个分区以逗号分隔；与结果集查询互斥。" /></span></template><AInput v-model:value.trim="filters.partition" aria-label="分区筛选" :disabled="!filters.partitionSupported || Boolean(resultSet.querySql)" placeholder="例如 p0,p2" />
          </AFormItem>
          <AAlert v-if="resultSet.querySql" type="info" show-icon message="历史草稿包含自定义查询" description="原查询继续保留；转到结果集入口后只导出查询数据，并清除不适用的筛选。"><template #action><AButton type="link" @click="resultSet.migrateLegacyQuery">转到结果集编辑</AButton></template></AAlert>
        </template>
      </AForm>
    </ExportAdvancedSettings>
  </section>
</template>
