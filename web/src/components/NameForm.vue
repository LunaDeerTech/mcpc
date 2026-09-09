<script setup lang="ts">
defineProps<{
  id: string;
  modelValue: string;
  label: string;
  placeholder?: string;
  maxlength: number;
  busy?: boolean;
  error?: string;
}>();
defineEmits<{ "update:modelValue": [value: string]; submit: [] }>();
</script>
<template>
  <form :id="id" class="modal-form" @submit.prevent="$emit('submit')">
    <div class="field">
      <label :for="`${id}-input`">{{ label }}</label
      ><input
        :id="`${id}-input`"
        :value="modelValue"
        :maxlength="maxlength"
        :placeholder="placeholder"
        :disabled="busy"
        :aria-invalid="Boolean(error)"
        :aria-describedby="error ? `${id}-error` : undefined"
        autofocus
        @input="
          $emit('update:modelValue', ($event.target as HTMLInputElement).value)
        "
      />
      <p v-if="error" :id="`${id}-error`" class="form-error" role="alert">
        {{ error }}
      </p>
      <slot />
    </div>
  </form>
</template>
