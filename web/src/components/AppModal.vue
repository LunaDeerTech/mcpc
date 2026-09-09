<script setup lang="ts">
import { ref, watch, nextTick, onBeforeUnmount } from "vue";
import { X } from "lucide-vue-next";
const props = withDefaults(
  defineProps<{
    open: boolean;
    title: string;
    wide?: boolean;
    busy?: boolean;
  }>(),
  { wide: false, busy: false },
);
const emit = defineEmits<{ close: [] }>();
const dialog = ref<HTMLDialogElement>();
let previous: HTMLElement | null = null;
function close() {
  if (!props.busy) emit("close");
}
function lock() {
  document.documentElement.classList.toggle(
    "modal-open",
    Boolean(document.querySelector("dialog[open]")),
  );
}
watch(
  () => props.open,
  async (open) => {
    await nextTick();
    if (open) {
      previous = document.activeElement as HTMLElement;
      dialog.value?.showModal();
      lock();
      await nextTick();
      (
        dialog.value?.querySelector<HTMLElement>(
          "[autofocus], input:not([disabled]), select:not([disabled]), [data-initial-focus]",
        ) || dialog.value
      )?.focus();
    } else {
      dialog.value?.close();
      lock();
      if (previous?.isConnected) previous.focus();
    }
  },
  { immediate: true },
);
function trap(e: KeyboardEvent) {
  if (e.key !== "Tab" || !dialog.value) return;
  const nodes = Array.from(
    dialog.value.querySelectorAll<HTMLElement>(
      'button:not([disabled]),input:not([disabled]),select:not([disabled]),textarea:not([disabled]),a[href],summary,[tabindex="0"]',
    ),
  ).filter((el) => el.getClientRects().length);
  const first = nodes[0],
    last = nodes[nodes.length - 1];
  if (!first) {
    e.preventDefault();
    return;
  }
  if (
    e.shiftKey &&
    (document.activeElement === first ||
      document.activeElement === dialog.value)
  ) {
    e.preventDefault();
    last.focus();
  } else if (
    !e.shiftKey &&
    (document.activeElement === last || document.activeElement === dialog.value)
  ) {
    e.preventDefault();
    first.focus();
  }
}
onBeforeUnmount(() => {
  dialog.value?.close();
  lock();
});
</script>
<template>
  <Teleport to="body"
    ><dialog
      ref="dialog"
      class="modal-dialog"
      :class="{ wide }"
      :aria-label="title"
      aria-modal="true"
      tabindex="-1"
      @cancel.prevent="close"
      @keydown="trap"
      @click="
        (e) => {
          if (e.target === dialog) {
            const r = dialog!.getBoundingClientRect();
            if (
              e.clientX < r.left ||
              e.clientX > r.right ||
              e.clientY < r.top ||
              e.clientY > r.bottom
            )
              close();
          }
        }
      "
    >
      <header class="modal-header">
        <h2>{{ title }}</h2>
        <button
          class="icon-button"
          :disabled="busy"
          type="button"
          aria-label="关闭"
          @click="close"
        >
          <X :size="19" />
        </button>
      </header>
      <div class="modal-body"><slot /></div>
      <footer v-if="$slots.footer" class="modal-footer">
        <slot name="footer" />
      </footer></dialog
  ></Teleport>
</template>
