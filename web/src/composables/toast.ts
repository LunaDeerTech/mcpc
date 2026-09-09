import { ref } from "vue";

export type ToastTone = "success" | "danger" | "info";
export interface ToastItem {
  id: number;
  message: string;
  tone: ToastTone;
}

const items = ref<ToastItem[]>([]);
let nextID = 1;

export function useToast() {
  function show(message: string, tone: ToastTone = "info") {
    const id = nextID++;
    items.value.push({ id, message, tone });
    items.value = items.value.slice(-3);
    window.setTimeout(() => dismiss(id), 3800);
  }
  function dismiss(id: number) {
    items.value = items.value.filter((item) => item.id !== id);
  }
  return { items, show, dismiss };
}
