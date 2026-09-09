<script setup lang="ts">
defineProps<{
  modelValue: boolean;
  label: string;
  description?: string;
  danger?: boolean;
  disabled?: boolean;
}>();
defineEmits<{ "update:modelValue": [value: boolean] }>();
</script>
<template>
  <button
    class="toggle-row"
    :class="{ danger, on: modelValue }"
    type="button"
    role="switch"
    :aria-label="label"
    :aria-checked="modelValue"
    :disabled="disabled"
    @click="$emit('update:modelValue', !modelValue)"
  >
    <span
      ><strong>{{ label }}</strong
      ><small>{{ description }}</small></span
    ><span class="toggle-track" :class="{ on: modelValue }"
      ><span class="toggle-thumb"
    /></span>
  </button>
</template>
