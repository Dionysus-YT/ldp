import { useDraftSession } from '../../task-builder/sessions'
import { computed, onScopeDispose, ref, watch, type Ref } from 'vue'
import type { NormalImportApi, NormalImportConfig, NormalImportDraft } from '@/api/normalImport'
import type { NormalImportForm } from './normalImportForm'
import { hydrateNormalImport, normalImportConfigSignature } from './normalImportDraftInput'

// 草稿能力独占读取、保存与修订；迟到保存只更新本会话元数据，不覆盖继续编辑的表单。
export function useNormalImportDraft(deps: {
  api: NormalImportApi; form: NormalImportForm; input: Readonly<Ref<NormalImportConfig>>
  bindRoute(id: string): Promise<unknown>
  canWrite?(): boolean
}) {
  const currentDraft = ref<NormalImportDraft | null>(null)
  const session = useDraftSession()
  const { loadingDraft, savingDraft, bindingDraftRoute, draftFailure, draftLoadFailure, operationNotice } = session

  const formSignature = computed(() => JSON.stringify(deps.form))
  const savedSignature = ref(formSignature.value)
  const draftDirty = computed(() => savedSignature.value !== formSignature.value)
  const draftNeedsRebind = ref(false)
  const rerunLocked = computed(() => currentDraft.value?.sourceDerivation === 'RERUN_FROM_SCRATCH')
  let formVersion = 0, bindingVersion = 0
  watch(formSignature, () => { formVersion++; operationNotice.value = '' }, { flush: 'sync' })

  function resetDraft() {
    session.reset(); currentDraft.value = null; loadingDraft.value = false; savingDraft.value = false
    bindingVersion++; draftNeedsRebind.value = false
    draftFailure.value = ''; draftLoadFailure.value = ''; bindingDraftRoute.value = false; operationNotice.value = ''; savedSignature.value = formSignature.value
  }
  function invalidateDraftBinding() { if (currentDraft.value) { bindingVersion++; draftNeedsRebind.value = true } }
  async function loadDraft(id: string) {
    if (session.disposed) return
    const request = session.beginRead(), version = formVersion
    loadingDraft.value = true; draftFailure.value = ''; draftLoadFailure.value = ''; currentDraft.value = null
    try {
      const draft = await deps.api.getNormalImportDraft(id)
      if (!session.current(request)) return
      if (draft.id !== id) throw new Error('草稿读取绑定无效')
      if (version !== formVersion) { draftFailure.value = draftLoadFailure.value = '读取期间配置已变化，请重新打开草稿。'; return }
      hydrateNormalImport(deps.form, draft.config)
      currentDraft.value = draft; savedSignature.value = formSignature.value
    } catch {
      if (session.current(request)) draftFailure.value = draftLoadFailure.value = '无法读取普通导入草稿。请检查权限或重新打开。'
    } finally { if (session.current(request)) loadingDraft.value = false }
  }
  async function saveDraft(): Promise<NormalImportDraft | null> {
    if (session.disposed || loadingDraft.value || savingDraft.value || deps.canWrite?.() === false || !deps.input.value.dataSourceId) return null
    if (rerunLocked.value && currentDraft.value && normalImportConfigSignature(currentDraft.value.config) !== normalImportConfigSignature(deps.input.value)) {
      draftFailure.value = '从头重新执行保留原配置；如需修改，请从来源任务选择“基于原配置新建”。'
      return null
    }
    const request = session.generation, version = formVersion, binding = bindingVersion, signature = formSignature.value
    const input: NormalImportConfig = JSON.parse(JSON.stringify(deps.input.value)), previous = currentDraft.value
    savingDraft.value = true; draftFailure.value = ''; operationNotice.value = ''
    try {
      const draft = previous ? await deps.api.updateNormalImportDraft(previous, input) : await deps.api.createNormalImportDraft(input)
      if (!session.current(request)) return null
      if (normalImportConfigSignature(draft.config) !== normalImportConfigSignature(input)) throw new Error('草稿活动配置绑定无效')
      if (previous && (draft.id !== previous.id || draft.revision <= previous.revision || draft.sourceTaskId !== previous.sourceTaskId || draft.sourceDerivation !== previous.sourceDerivation)) throw new Error('草稿修订或来源绑定无效')
      currentDraft.value = draft
      savedSignature.value = signature
      draftNeedsRebind.value = binding !== bindingVersion
      if (!previous) {
        bindingDraftRoute.value = true
        try { await deps.bindRoute(draft.id) }
        finally { if (session.current(request)) bindingDraftRoute.value = false }
      }
      if (!session.current(request) || version !== formVersion || binding !== bindingVersion) return null
      operationNotice.value = '普通导入草稿已保存'
      return draft
    } catch {
      if (session.current(request)) draftFailure.value = '草稿保存失败或修订已变化，请重新读取后重试。'
      return null
    } finally { if (session.current(request)) savingDraft.value = false }
  }
  async function ensureSaved() {
    if (session.disposed || loadingDraft.value || savingDraft.value) return null
    return currentDraft.value && !draftDirty.value && !draftNeedsRebind.value ? currentDraft.value : saveDraft()
  }
  onScopeDispose(() => { resetDraft() })
  return { currentDraft, loadingDraft, savingDraft, bindingDraftRoute, draftDirty, draftNeedsRebind, rerunLocked, draftFailure, draftLoadFailure, operationNotice, formSignature, loadDraft, saveDraft, resetDraft, ensureSaved, invalidateDraftBinding }
}
export type NormalImportDraftState = ReturnType<typeof useNormalImportDraft>
