<script setup lang="ts">
import { ArrowRight, LockKeyhole, Eye, EyeOff } from "lucide-vue-next";
import { ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { APIError, login } from "../api";
import BrandMark from "../components/BrandMark.vue";
const password = ref(""),
  visible = ref(false),
  loading = ref(false),
  error = ref("");
const route = useRoute(),
  router = useRouter();
async function submit() {
  if (!password.value || loading.value) return;
  loading.value = true;
  error.value = "";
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
    error.value =
      cause instanceof APIError && cause.status === 401
        ? "密码不正确，请重试。"
        : cause instanceof APIError && cause.status === 429
          ? "尝试次数过多，请稍后再试。"
          : "无法连接 Terra，请检查网络后重试。";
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
              :aria-invalid="Boolean(error)"
              aria-describedby="login-error"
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
        </div>
        <p id="login-error" class="access-status form-error" role="alert">
          {{ error }}
        </p>
        <button class="button primary large" :disabled="loading || !password">
          <span v-if="loading" class="spinner" />{{
            loading ? "正在验证…" : "进入管理台"
          }}<ArrowRight v-if="!loading" :size="18" />
        </button>
      </form>
      <p class="login-footnote">使用 Terra 管理员密码登录</p>
    </section>
  </main>
</template>
