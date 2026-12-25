import { onScopeDispose, ref } from 'vue'

// 请求代次独立于草稿标识，切换回原草稿时也不能接受先前的响应。
export function useDraftSession() {
  const loadingDraft = ref(false), savingDraft = ref(false), bindingDraftRoute = ref(false)
  const draftFailure = ref(''), draftLoadFailure = ref(''), operationNotice = ref('')
  let generation = 0, disposed = false
  function reset() {
    generation++
    loadingDraft.value = savingDraft.value = bindingDraftRoute.value = false
    draftFailure.value = draftLoadFailure.value = operationNotice.value = ''
  }
  onScopeDispose(() => { disposed = true; reset() })
  return {
    loadingDraft, savingDraft, bindingDraftRoute, draftFailure, draftLoadFailure, operationNotice,
    get disposed() { return disposed },
    get generation() { return generation },
    reset,
    beginRead() { reset(); loadingDraft.value = true; return generation },
    current(request: number) { return !disposed && request === generation },
  }
}

// 每个向导至多有一个轮询等待。取消时同时唤醒调用者，迟到响应不能恢复旧轮询。
export function usePrecheckSession() {
  let timer: ReturnType<typeof setTimeout> | undefined
  let wake: (() => void) | undefined
  let generation = 0, disposed = false
  function cancel() {
    generation++
    clearTimeout(timer)
    timer = undefined
    wake?.()
    wake = undefined
  }
  function current(request: number) { return !disposed && request === generation }
  function schedule(request: number, delay: number, callback: () => void) {
    if (!current(request)) return
    clearTimeout(timer)
    wake?.()
    wake = undefined
    timer = setTimeout(() => {
      timer = undefined
      if (current(request)) callback()
    }, delay)
  }
  function wait(request: number, delay: number) {
    if (!current(request)) return Promise.resolve()
    return new Promise<void>(resolve => {
      schedule(request, delay, () => { wake = undefined; resolve() })
      wake = resolve
    })
  }
  onScopeDispose(() => { disposed = true; cancel() })
  return {
    current, cancel, schedule, wait,
    begin() { cancel(); return generation },
    get generation() { return generation },
    get pending() { return timer !== undefined },
  }
}
