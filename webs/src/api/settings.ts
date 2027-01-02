import request from "@/utils/request";

type UpstreamProxySettings = { url: string; candidate: string };
type UpstreamProxyTestResult = { success: boolean; ip?: string; elapsed_ms: number; message?: string };
type APIResult<T> = { code: string; data: T; msg: string };

export function getUpstreamProxy(): Promise<UpstreamProxySettings> {
	return request<APIResult<UpstreamProxySettings>>({ url: "/api/v1/admin/settings/upstream-proxy", method: "get" })
		.then((response) => (response as unknown as APIResult<UpstreamProxySettings>).data);
}

export function updateUpstreamProxy(url: string) {
  return request({ url: "/api/v1/admin/settings/upstream-proxy", method: "put", suppressErrorToast: true, data: { url } });
}

export function testUpstreamProxy(url: string, timeoutSeconds: number): Promise<UpstreamProxyTestResult> {
	return request<APIResult<UpstreamProxyTestResult>>({
		url: "/api/v1/admin/settings/upstream-proxy/test",
		method: "post",
	suppressErrorToast: true,
		data: { url, timeout_seconds: timeoutSeconds },
	}).then((response) => (response as unknown as APIResult<UpstreamProxyTestResult>).data);
}
