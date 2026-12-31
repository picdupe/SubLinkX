<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref } from "vue";
import { useI18n } from "vue-i18n";
import { getUpstreamProxy, testUpstreamProxy, updateUpstreamProxy } from "@/api/settings";

const { t } = useI18n();
const proxyAddress = ref("");
const username = ref("");
const password = ref("");
const loading = ref(false);
const testing = ref(false);
const proxyTestDebounceMs = 3000;
const proxyTestTimeoutSeconds = 30;
let saveTimer: ReturnType<typeof setTimeout> | undefined;
let saveQueue: Promise<boolean> = Promise.resolve(true);

onMounted(async () => {
  loading.value = true;
  try {
    const response = await getUpstreamProxy();
    const savedURL = response.candidate || response.url || "";
    if (savedURL) {
      try {
        const parsed = new URL(savedURL);
        proxyAddress.value = `${parsed.protocol}//${parsed.host}`;
        username.value = decodeURIComponent(parsed.username);
        password.value = decodeURIComponent(parsed.password);
      } catch {
        proxyAddress.value = savedURL;
      }
    }
  } finally {
    loading.value = false;
  }
});

onBeforeUnmount(() => {
  if (saveTimer) clearTimeout(saveTimer);
});

function queueSave(value: string) {
  saveQueue = saveQueue
    .catch(() => undefined)
    .then(() => updateUpstreamProxy(value))
    .then(() => true)
    .catch((error: unknown) => {
      const message = errorMessage(error);
      ElMessage.error({
        message: `${message || t("errors.system")} ${t("settings.proxyPreviousRetained")}`,
        duration: 6000,
        showClose: true,
      });
      return false;
    });
  return saveQueue;
}

function errorMessage(error: unknown): string {
  if (typeof error === "string") return error;
  if (error && typeof error === "object") {
    const detail = error as { response?: { data?: { msg?: string } }; message?: string };
    return detail.response?.data?.msg || detail.message || "";
  }
  return "";
}

function currentProxyURLs(): string[] | undefined {
  const address = proxyAddress.value.trim();
  const proxyUsername = username.value.trim();
  const proxyPassword = password.value;
  if (!address) return [];
  if (Boolean(proxyUsername) !== Boolean(proxyPassword)) return undefined;
  try {
    const hasScheme = /^[a-z][a-z\d+.-]*:\/\//i.test(address);
    if ((proxyUsername || proxyPassword) && !hasScheme) return undefined;
    const addresses = hasScheme ? [address] : [
      `https://${address}`,
      `socks5://${address}`,
      `socks5h://${address}`,
	      `http://${address}`,
    ];
    const urls = addresses.map((candidate) => {
      const parsed = new URL(candidate);
      const isSocks5 = parsed.protocol.startsWith("socks5");
      if (!["http:", "https:", "socks5:", "socks5h:"].includes(parsed.protocol)) throw new Error("unsupported proxy protocol");
      if (!parsed.hostname || (parsed.pathname !== "/" && !(isSocks5 && parsed.pathname === "")) || parsed.search || parsed.hash || parsed.username || parsed.password) throw new Error("invalid proxy URL");
      if (isSocks5 && !parsed.port) throw new Error("SOCKS5 proxy URL must include a port");
      parsed.username = proxyUsername;
      parsed.password = proxyPassword;
      return parsed.toString();
    });
    return urls;
  } catch {
    return undefined;
  }
}

function proxyCredentialsComplete(): boolean {
  return Boolean(username.value.trim()) === Boolean(password.value);
}

function scheduleSave() {
  if (saveTimer) clearTimeout(saveTimer);
  saveTimer = setTimeout(() => {
    saveTimer = undefined;
    // Wait until both credential fields are complete, then show any validation in the top toast.
    if (proxyAddress.value.trim() && proxyCredentialsComplete()) void runTest();
  }, proxyTestDebounceMs);
}

function saveOnBlur() {
  if (saveTimer) clearTimeout(saveTimer);
  saveTimer = undefined;
  const value = currentProxyURLs();
  if (value?.length === 0) queueSave("");
  else if (proxyAddress.value.trim()) scheduleSave();
}

function onProxyInput() {
  scheduleSave();
}

async function runTest() {
  if (testing.value) return;
  const address = proxyAddress.value.trim();
  const hasScheme = /^[a-z][a-z\d+.-]*:\/\//i.test(address);
  if ((username.value.trim() || password.value) && !hasScheme) {
    ElMessage.error({ message: t("settings.proxySchemeRequired"), duration: 6000, showClose: true });
    return;
  }
  const values = currentProxyURLs();
  if (!values?.length) {
    ElMessage.error({ message: t("settings.proxyInvalid"), duration: 5000, showClose: true });
    return;
  }
  if (saveTimer) clearTimeout(saveTimer);
  saveTimer = undefined;
  testing.value = true;
  try {
    let lastMessage = "";
    const timeoutSeconds = values.length > 1 ? 8 : proxyTestTimeoutSeconds;
    for (const value of values) {
      const saved = await queueSave(value);
      if (!saved) return;
      const response = await testUpstreamProxy(value, timeoutSeconds);
      if (!response.success) {
        lastMessage = response.message || t("settings.proxyTestFailed");
        continue;
      }
      ElMessage.success({
        message: t("settings.proxyTestSuccess", {
          protocol: new URL(value).protocol.replace(":", "").toUpperCase(),
          ip: response.ip || "-",
          elapsed: response.elapsed_ms,
        }),
        duration: 5000,
        showClose: true,
      });
      return;
    }
    ElMessage.error({
      message: `${lastMessage || t("settings.proxyTestFailed")} ${t("settings.proxyPreviousRetained")}`,
      duration: 8000,
      showClose: true,
    });
  } catch (error: unknown) {
    ElMessage.error({
      message: `${errorMessage(error) || t("settings.proxyTestFailed")} ${t("settings.proxyPreviousRetained")}`,
      duration: 8000,
      showClose: true,
    });
  } finally {
    testing.value = false;
  }
}
</script>

<template>
  <section class="proxy-settings">
    <el-input
      v-model="proxyAddress"
      :placeholder="$t('settings.proxyAddress')"
      clearable
      :disabled="loading || testing"
      @input="onProxyInput"
      @blur="saveOnBlur"
    />
    <el-input
      v-model="username"
      :placeholder="$t('settings.proxyUsername')"
      clearable
      :disabled="loading || testing"
      @input="onProxyInput"
      @blur="saveOnBlur"
    />
    <el-input
      v-model="password"
      type="password"
      show-password
      :placeholder="$t('settings.proxyPassword')"
      clearable
      :disabled="loading || testing"
      @input="onProxyInput"
      @blur="saveOnBlur"
    />
  </section>
</template>

<style lang="scss" scoped>
.proxy-settings {
  display: grid;
  gap: 10px;
}

</style>
