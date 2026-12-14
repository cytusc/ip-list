"use client";
/* eslint-disable @next/next/no-location-assign-relative-destination */
import { api, ApiError } from "@/lib/api";
import type { ActionResult, LatencyProbe } from "@/lib/types";

function failure(error: unknown): Extract<ActionResult, { ok: false }> {
  if (error instanceof ApiError)
    return { ok: false, error: error.message, fields: error.fields };
  console.error("请求失败", error);
  return { ok: false, error: "请求失败，请稍后重试" };
}
export async function login(input: unknown): Promise<ActionResult> {
  try {
    await api("/auth/login", {
      method: "POST",
      body: JSON.stringify(input),
    });
  } catch (error) {
    return failure(error);
  }
  window.location.assign("/nodes/");
  return { ok: true };
}
export async function submitLogin(
  _previous: ActionResult | null,
  formData: FormData,
): Promise<ActionResult> {
  return login({
    username: formData.get("username"),
    password: formData.get("password"),
  });
}
export async function logout(): Promise<ActionResult> {
  try {
    await api("/auth/logout", { method: "POST" });
  } catch (error) {
    if (!(error instanceof ApiError && error.status === 401))
      return failure(error);
  }
  window.location.assign("/login/");
  return { ok: true };
}
export async function saveNode(
  id: string | null,
  input: unknown,
): Promise<ActionResult> {
  try {
    const { data } = await api<{ warning?: string }>(
      `/nodes${id ? `/${encodeURIComponent(id)}` : ""}`,
      {
        method: id ? "PUT" : "POST",
        body: JSON.stringify(input),
      },
    );
    return { ok: true, warning: data.warning };
  } catch (error) {
    return failure(error);
  }
}
export async function deleteNode(id: string): Promise<ActionResult> {
  try {
    await api(`/nodes/${encodeURIComponent(id)}`, { method: "DELETE" });
    return { ok: true };
  } catch (error) {
    return failure(error);
  }
}

type ASNSaveResult =
  | { ok: true; id?: string; warning?: string }
  | { ok: false; error: string; fields?: Record<string, string> };

export async function saveASN(
  id: string | null,
  input: { asn?: string; name: string; description: string },
): Promise<ASNSaveResult> {
  try {
    const { data } = await api<{ id?: string; warning?: string }>(
      `/asns${id ? `/${encodeURIComponent(id)}` : ""}`,
      {
        method: id ? "PUT" : "POST",
        body: JSON.stringify(input),
        timeoutMs: 90000,
      },
    );
    return { ok: true, id: data.id, warning: data.warning };
  } catch (error) {
    return failure(error) as ASNSaveResult;
  }
}

export async function syncASN(id: string): Promise<ASNSaveResult> {
  try {
    const { data } = await api<{ warning?: string }>(
      `/asns/${encodeURIComponent(id)}/sync`,
      { method: "POST", body: "{}", timeoutMs: 90000 },
    );
    return { ok: true, warning: data.warning };
  } catch (error) {
    return failure(error) as ASNSaveResult;
  }
}

export async function deleteASN(id: string): Promise<ActionResult> {
  try {
    await api(`/asns/${encodeURIComponent(id)}`, { method: "DELETE" });
    return { ok: true };
  } catch (error) {
    return failure(error);
  }
}

export async function importNodes(links: string): Promise<ActionResult> {
  try {
    await api("/nodes/import", {
      method: "POST",
      body: JSON.stringify({ links }),
    });
    return { ok: true };
  } catch (error) {
    return failure(error);
  }
}
export async function addBlacklist(ips: string[]): Promise<
  | { ok: true; added: number; skipped: number }
  | { ok: false; error: string }
> {
  try {
    const { data } = await api<{ added: number; skipped: number }>("/blacklist", {
      method: "POST",
      body: JSON.stringify({ ips }),
    });
    return { ok: true, ...data };
  } catch (error) {
    return { ok: false, error: error instanceof ApiError ? error.fields?.ip || error.message : "添加失败，请重试" };
  }
}
export async function removeBlacklist(ip: string): Promise<ActionResult> {
  try {
    await api("/blacklist", { method: "DELETE", body: JSON.stringify({ ip }) });
    return { ok: true };
  } catch (error) {
    return failure(error);
  }
}
export async function saveASNConfig(
  id: string,
  countries: string[],
): Promise<{ ok: true; countries: string[] } | { ok: false; error: string }> {
  try {
    const { data } = await api<{ id: string; countries: string[] }>(
      `/asns/${encodeURIComponent(id)}/config`,
      { method: "PUT", body: JSON.stringify({ countries }) },
    );
    return { ok: true, countries: data.countries ?? countries };
  } catch (error) {
    return {
      ok: false,
      error: error instanceof ApiError ? error.message : "地区配置保存失败，请重试",
    };
  }
}

export async function startScan(
  input: unknown,
): Promise<
  | { ok: true; job: import("@/lib/types").ScanJob }
  | { ok: false; error: string }
> {
  try {
    const { data } = await api<import("@/lib/types").ScanJob>("/scans", {
      method: "POST",
      body: JSON.stringify(input),
    });
    return { ok: true, job: data };
  } catch (error) {
    return {
      ok: false,
      error: error instanceof ApiError ? error.message : "任务启动失败，请重试",
    };
  }
}
export async function createLatencyProbe(input: {
  region: string;
  name: string;
  interval_seconds: number;
  timeout_ms: number;
  concurrency: number;
  interface_name: string;
  mode: "icmp" | "tcp";
  tcp_port: number;
}): Promise<
  | { ok: true; probe: LatencyProbe; token: string }
  | { ok: false; error: string }
> {
  try {
    const { data } = await api<{ probe: LatencyProbe; token: string }>(
      "/latency-probes",
      { method: "POST", body: JSON.stringify(input) },
    );
    return { ok: true, ...data };
  } catch (error) {
    return failure(error);
  }
}
export async function updateLatencyProbe(
  id: string,
  input: {
    region: string;
    name: string;
    interval_seconds: number;
    timeout_ms: number;
    concurrency: number;
    interface_name: string;
  mode: "icmp" | "tcp";
  tcp_port: number;
    enabled: boolean;
  },
): Promise<ActionResult> {
  try {
    await api(`/latency-probes/${encodeURIComponent(id)}`, {
      method: "PUT",
      body: JSON.stringify(input),
    });
    return { ok: true };
  } catch (error) {
    return failure(error);
  }
}
export async function deleteLatencyProbe(id: string): Promise<ActionResult> {
  try {
    await api(`/latency-probes/${encodeURIComponent(id)}`, { method: "DELETE" });
    return { ok: true };
  } catch (error) {
    return failure(error);
  }
}
export async function getProbeDeployment(id: string): Promise<
  { ok: true; token: string; platform: string } | { ok: false; error: string }
> {
  try {
    const { data } = await api<{ token: string; platform: string }>(`/latency-probes/${encodeURIComponent(id)}/deployment`);
    return { ok: true, ...data };
  } catch (error) { return failure(error); }
}
export async function saveProbeDeployment(id: string, token: string, platform: string): Promise<ActionResult> {
  try {
    await api(`/latency-probes/${encodeURIComponent(id)}/deployment`, {
      method: "PUT", body: JSON.stringify({ token, platform }),
    });
    return { ok: true };
  } catch (error) { return failure(error); }
}
export async function rotateLatencyProbeToken(
  id: string,
): Promise<{ ok: true; token: string } | { ok: false; error: string }> {
  try {
    const { data } = await api<{ token: string }>(
      `/latency-probes/${encodeURIComponent(id)}/token`,
      { method: "POST", body: "{}" },
    );
    return { ok: true, token: data.token };
  } catch (error) {
    return failure(error);
  }
}
export async function cancelScan(id: string): Promise<ActionResult> {
  try {
    await api(`/scans/${encodeURIComponent(id)}/cancel`, { method: "POST" });
    return { ok: true };
  } catch (error) {
    return failure(error);
  }
}

export async function createCFTarget(input: { name: string; url: string }) {
  try {
    const { data } = await api<{ id: string }>("/cf-targets", {
      method: "POST",
      body: JSON.stringify(input),
    });
    return { ok: true as const, id: data.id };
  } catch (error) {
    return failure(error);
  }
}
export async function deleteCFTarget(id: string): Promise<ActionResult> {
  try {
    await api(`/cf-targets/${encodeURIComponent(id)}`, { method: "DELETE" });
    return { ok: true };
  } catch (error) {
    return failure(error);
  }
}
export async function startCFScan(
  id: string,
  input: { cidrs: string[]; timeout_ms: number; concurrency: number; incremental?: boolean },
) {
  try {
    const { data } = await api<import("@/lib/types").ScanJob>(
      `/cf-targets/${encodeURIComponent(id)}/scans`,
      { method: "POST", body: JSON.stringify(input) },
    );
    return { ok: true as const, job: data };
  } catch (error) {
    return failure(error);
  }
}

export async function generateIPLinks(ip: string) {
  try {
    const { data } = await api<import("@/lib/types").GeneratedLink[]>(
      `/available-ips/links?ip=${encodeURIComponent(ip)}`,
    );
    return { ok: true as const, links: data };
  } catch (error) {
    return failure(error);
  }
}
