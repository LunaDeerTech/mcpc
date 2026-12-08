<script setup lang="ts">
defineProps<{
  modelValue: string;
  label: string;
  options: Array<{ value: string; label: string; disabled?: boolean }>;
  disabled?: boolean;
  inline?: boolean;
  placeholder?: string;
}>();
defineEmits<{ "update:modelValue": [value: string] }>();
</script>
<template>
  <label class="field" :class="{ 'inline-field': inline }"
    ><span :class="inline ? 'sr-only' : 'field-label'">{{ label }}</span
    ><select
      :value="modelValue"
      :disabled="disabled || !options.length"
      @change="
        $emit('update:modelValue', ($event.target as HTMLSelectElement).value)
      "
    >
      <option v-if="!options.length" value="">
        {{ placeholder || "没有可用选项" }}
      </option>
      <option
        v-for="option in options"
        :key="option.value"
        :value="option.value"
        :disabled="option.disabled"
      >
        {{ option.label }}
      </option>
    </select></label
  >
</template>

<style scoped>
.inline-field {
  max-width: 100%;
}

select {
  text-overflow: ellipsis;
}
</style>
