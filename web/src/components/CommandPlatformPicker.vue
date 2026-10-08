<script setup lang="ts">
const props = defineProps<{ modelValue: "unix" | "windows"; name: string }>();
const emit = defineEmits<{
  "update:modelValue": [value: "unix" | "windows"];
}>();
const platforms = [
  { value: "unix", label: "macOS / Linux" },
  { value: "windows", label: "Windows（PowerShell）" },
] as const;

function move(event: KeyboardEvent, index: number) {
  let next: number;
  switch (event.key) {
    case "ArrowLeft":
      next = (index + platforms.length - 1) % platforms.length;
      break;
    case "ArrowRight":
      next = (index + 1) % platforms.length;
      break;
    case "Home":
      next = 0;
      break;
    case "End":
      next = platforms.length - 1;
      break;
    default:
      return;
  }
  event.preventDefault();
  emit("update:modelValue", platforms[next].value);
  const tabs = (
    event.currentTarget as HTMLElement
  ).parentElement?.querySelectorAll<HTMLButtonElement>('[role="tab"]');
  tabs?.[next].focus();
}
</script>

<template>
  <div class="command-platform-picker">
    <span class="platform-label">目标系统</span>
    <div class="platform-options" role="tablist" aria-label="目标系统">
      <button
        v-for="(platform, index) in platforms"
        :id="`${props.name}-${platform.value}-tab`"
        :key="platform.value"
        type="button"
        role="tab"
        :value="platform.value"
        :aria-selected="modelValue === platform.value"
        :aria-controls="`${props.name}-${platform.value}-panel`"
        :tabindex="modelValue === platform.value ? 0 : -1"
        @click="$emit('update:modelValue', platform.value)"
        @keydown="move($event, index)"
      >
        {{ platform.label }}
      </button>
    </div>
    <div
      v-for="platform in platforms"
      :id="`${props.name}-${platform.value}-panel`"
      :key="platform.value"
      role="tabpanel"
      :aria-labelledby="`${props.name}-${platform.value}-tab`"
      :hidden="modelValue !== platform.value"
      tabindex="0"
      class="stack command-platform-panel"
    >
      <slot v-if="modelValue === platform.value" />
    </div>
  </div>
</template>

<style scoped>
.command-platform-picker {
  min-width: 0;
}
.platform-label {
  display: block;
  margin-bottom: 8px;
  font-size: 12px;
  font-weight: 600;
  color: #344054;
}
.platform-options {
  display: flex;
  gap: 4px;
  border-bottom: 1px solid var(--border);
}
button {
  flex: 1;
  min-width: 0;
  min-height: 44px;
  padding: 10px 12px;
  margin-bottom: -1px;
  border: 0;
  border-bottom: 2px solid transparent;
  border-radius: 6px 6px 0 0;
  background: transparent;
  color: var(--muted);
}
button:hover {
  background: var(--primary-soft);
}
button[aria-selected="true"] {
  border-bottom-color: var(--primary);
  background: var(--primary-soft);
  color: var(--primary);
  font-weight: 600;
}
.command-platform-panel {
  margin-top: 16px;
}
.command-platform-panel[hidden] {
  display: none;
}
</style>
