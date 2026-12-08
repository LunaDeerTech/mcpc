<script setup lang="ts">
import { ArrowRight, LockKeyhole, Eye, EyeOff } from "lucide-vue-next";
import { computed, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { APIError, login } from "../api";
import BrandMark from "../components/BrandMark.vue";
const password = ref(""),
  visible = ref(false),
  loading = ref(false),
  failureStatus = ref<number | null>(null);
const error = computed(() => {
  if (failureStatus.value === null) return "";
  if (failureStatus.value === 401) return "密码不正确，请重试。";
  if (failureStatus.value === 429) return "尝试次数过多，请稍后再试。";
  return "无法连接 Terra，请检查网络后重试。";
});
const route = useRoute(),
  router = useRouter();
async function submit() {
  if (!password.value || loading.value) return;
  loading.value = true;
  failureStatus.value = null;
  try {
    await login(password.value);
    const next =
      typeof route.query.next === "string" &&
      route.query.next.startsWith("/") &&
      !route.query.next.startsWith("//")
        ? route.query.next
        : "/";
    await router.replace(next);
  } catch (cause) {
    failureStatus.value = cause instanceof APIError ? cause.status : 0;
  } finally {
    loading.value = false;
  }
}
</script>
<template>
  <main class="public-page">
    <div class="public-brand"><BrandMark /></div>
    <section class="access-panel login-panel">
      <div class="access-icon"><LockKeyhole :size="23" /></div>
      <h1>欢迎回到 Terra</h1>
      <form class="access-form" @submit.prevent="submit">
        <div class="field">
          <label for="password">管理员密码</label>
          <div class="password-field">
            <input
              id="password"
              v-model="password"
              :type="visible ? 'text' : 'password'"
              autocomplete="current-password"
              placeholder="输入密码"
              :disabled="loading"
              :aria-invalid="failureStatus === 401 || undefined"
              :aria-describedby="error ? 'login-error' : undefined"
              @input="failureStatus = null"
              autofocus
            /><button
              class="icon-button"
              type="button"
              :disabled="loading"
              :aria-label="visible ? '隐藏密码' : '显示密码'"
              :aria-pressed="visible"
              @click="visible = !visible"
            >
              <EyeOff v-if="visible" :size="18" /><Eye v-else :size="18" />
            </button>
          </div>
          <p v-if="error" id="login-error" class="form-error" role="alert">
            {{ error }}
          </p>
        </div>
        <button class="button primary large" :disabled="loading || !password">
          <span v-if="loading" class="spinner" />{{
            loading ? "正在验证…" : "进入管理台"
          }}<ArrowRight v-if="!loading" :size="18" />
        </button>
      </form>
    </section>
  </main>
</template>
