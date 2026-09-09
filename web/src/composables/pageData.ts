import {
  ref,
  shallowRef,
  watch,
  onMounted,
  onBeforeUnmount,
  type WatchSource,
} from "vue";
import { APIError } from "../api";
export function usePageData<T>(loader: () => Promise<T>, source?: WatchSource) {
  const data = shallowRef<T | null>(null),
    loading = ref(false),
    error = ref(""),
    updated = ref("");
  let generation = 0;
  async function refresh(reset = false) {
    const current = ++generation;
    if (reset) {
      data.value = null;
      updated.value = "";
    }
    loading.value = true;
    error.value = "";
    try {
      const result = await loader();
      if (current === generation) {
        data.value = result;
        updated.value = new Date().toISOString();
      }
    } catch (cause) {
      if (current === generation)
        error.value =
          cause instanceof APIError && cause.status === 404
            ? "资源不存在，可能已被移除。"
            : "数据加载失败，请检查连接后重试。";
    } finally {
      if (current === generation) loading.value = false;
    }
  }
  if (source) watch(source, () => refresh(true), { immediate: true });
  else onMounted(() => refresh());
  onBeforeUnmount(() => generation++);
  return { data, loading, error, updated, refresh };
}
