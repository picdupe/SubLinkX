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

function queueSave(value: string, preferredError?: string) {
  saveQueue = saveQueue
    .catch(() => undefined)
    .then(() => updateUpstreamProxy(value))
    .then(() => true)
    .catch((error: unknown) => {
      const status = error && typeof error === "object"
        ? (error as { response?: { status?: number } }).response?.status
        : undefined;
      const message = preferredError || proxyTestError(errorMessage(error), status);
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
    const detail = error as { response?: { status?: number; data?: { msg?: string } }; message?: string };
    if (detail.response?.status === 407) return "upstream proxy authentication failed";
    return detail.response?.data?.msg || detail.message || "";
  }
  return "";
}

function isProxyAuthenticationFailure(message?: string): boolean {
  return message?.includes("upstream proxy authentication failed") === true;
}

function proxyTestError(message?: string, status?: number): string {
  if (isProxyAuthenticationFailure(message)) {
    return t("settings.proxyAuthenticationFailed");
  }
  if (status === 401) return t("errors.unauthorized");
  if (status === 403) return t("settings.proxyForbidden");
  if (status === 404) return t("settings.proxyEndpointMissing");
  if (status === 429) return t("settings.proxyRateLimited");
  const value = message?.trim() || "";
  if (/invalid proxy URL|proxy URL must use HTTP/i.test(value)) return t("settings.proxyInvalid");
  if (status === 400) return t("settings.proxyBadRequest");
  if (status === 409 || /proxy settings changed during the test/i.test(value)) return t("settings.proxySettingsChanged");
  if (/save proxy settings failed/i.test(value)) return t("settings.proxySaveFailed");
  if (/apply proxy settings failed/i.test(value)) return t("settings.proxyApplyFailed");
  if (status === 408) return t("settings.proxyConnectionTimeout");
  if (status === 502 || status === 503 || status === 504) return t("settings.proxyServerUnavailable", { status });
  if (status !== undefined && status >= 400 && status < 500) return t("settings.proxyRequestRejected", { status });
  if (status !== undefined && status >= 500) return t("settings.proxyServerError", { status });
  if (/context deadline exceeded|i\/o timeout|timed out|timeout/i.test(value)) return t("settings.proxyConnectionTimeout");
  const lookup = value.match(/lookup\s+([^:\s]+):\s+no such host/i);
  if (lookup) return t("settings.proxyDNSFailed", { host: lookup[1] });
  if (/proxy host DNS lookup returned no addresses/i.test(value)) return t("settings.proxyDNSNoAddresses");
  if (/no such host|name resolution|DNS lookup failed/i.test(value)) return t("settings.proxyDNSFailedGeneric");
  if (/connection refused|actively refused|refused it/i.test(value)) return t("settings.proxyConnectionRefused");
  if (/network is unreachable|no route to host/i.test(value)) return t("settings.proxyNetworkUnreachable");
  if (/connection reset|forcibly closed|broken pipe/i.test(value)) return t("settings.proxyConnectionReset");
  const squidDiagnostic = value.match(/upstream proxy CONNECT returned HTTP\s+(\d{3}):\s*([A-Z][A-Z0-9_]+)/i);
  if (squidDiagnostic) {
    const diagnosticMessages: Record<string, string> = {
      ERR_DNS_FAIL: "settings.proxySquidDNSFailed",
      ERR_CACHE_ACCESS_DENIED: "settings.proxySquidAccessDenied",
      ERR_FORWARDING_DENIED: "settings.proxySquidAccessDenied",
      ERR_CONNECT_FAIL: "settings.proxySquidConnectFailed",
      ERR_SECURE_CONNECT_FAIL: "settings.proxySquidTLSFailed",
      ERR_READ_ERROR: "settings.proxySquidReadFailed",
      ERR_CANNOT_FORWARD: "settings.proxySquidForwardFailed",
      ERR_INVALID_REQ: "settings.proxySquidInvalidRequest",
    };
    const messageKey = diagnosticMessages[squidDiagnostic[2].toUpperCase()];
    if (messageKey) return t(messageKey, { status: squidDiagnostic[1] });
    return t("settings.proxyConnectDiagnostic", { status: squidDiagnostic[1], diagnostic: squidDiagnostic[2] });
  }
  const connectStatus = value.match(/(?:CONNECT returned HTTP|response)\s*(\d{3})/i);
  if (connectStatus) return t("settings.proxyConnectStatus", { status: connectStatus[1] });
  if (/CONNECT did not return a response|upstream proxy CONNECT failed/i.test(value)) return t("settings.proxyConnectFailed");
  if (/\bTLS\b|certificate/i.test(value)) return t("settings.proxyTLSFailed");
  const socksStatus = value.match(/SOCKS5.*status\s+(\d+)/i)?.[1];
  if (socksStatus) return t("settings.proxySocksFailed", { status: socksStatus });
  if (/SOCKS5 proxy supports TCP connections only/i.test(value)) return t("settings.proxySocksTCPOnly");
  if (/SOCKS5 credentials exceed protocol limits/i.test(value)) return t("settings.proxySocksCredentialsTooLong");
  if (/SOCKS5 proxy authentication negotiation failed|SOCKS5 authentication response failed/i.test(value)) return t("settings.proxySocksAuthNegotiationFailed");
  if (/SOCKS5 target is not a valid IP address/i.test(value)) return t("settings.proxyInvalidIP");
  if (/SOCKS5 proxy returned an invalid address/i.test(value)) return t("settings.proxySocksInvalidAddress");
  if (/proxy tunnel established but the test request failed/i.test(value)) return t("settings.proxyTargetRequestFailed");
  if (/read proxy test target response failed/i.test(value)) return t("settings.proxyTargetReadFailed");
  if (/unexpected EOF|\bEOF\b|use of closed network connection|connection closed/i.test(value)) return t("settings.proxyConnectionClosed");
  if (/invalid IP response|invalid IP address/i.test(value)) return t("settings.proxyInvalidIP");
  if (/create test request failed|unexpected proxy test destination/i.test(value)) return t("settings.proxyTestInternalError");
  if (!value || /network error|request failed|failed to fetch/i.test(value)) return t("settings.proxyNetworkFailed");
  // Never surface raw English backend or browser errors from this settings flow.
  return t("settings.proxyUnknownError");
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
      parsed.username = encodeURIComponent(proxyUsername);
      parsed.password = encodeURIComponent(proxyPassword);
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
  let authenticationFailed = false;
  try {
    let lastMessage = "";
    const timeoutSeconds = values.length > 1 ? 8 : proxyTestTimeoutSeconds;
    for (const value of values) {
      const saved = await queueSave(value, authenticationFailed ? t("settings.proxyAuthenticationFailed") : undefined);
      if (!saved) return;
      const response = await testUpstreamProxy(value, timeoutSeconds);
      if (!response.success) {
        authenticationFailed ||= isProxyAuthenticationFailure(response.message);
        lastMessage = proxyTestError(response.message);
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
      message: `${authenticationFailed ? t("settings.proxyAuthenticationFailed") : lastMessage || t("settings.proxyTestFailed")} ${t("settings.proxyPreviousRetained")}`,
      duration: 8000,
      showClose: true,
    });
  } catch (error: unknown) {
    ElMessage.error({
      message: `${authenticationFailed ? t("settings.proxyAuthenticationFailed") : proxyTestError(errorMessage(error), error && typeof error === "object" ? (error as { response?: { status?: number } }).response?.status : undefined)} ${t("settings.proxyPreviousRetained")}`,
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
