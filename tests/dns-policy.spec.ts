import { expect, test } from "@playwright/test";
import type { DNSStatus } from "../src/lib/dns";

test("DNS 策略区分普通节点与网站，并随服务商展示对应兜底规则", async ({ page }) => {
  const status: DNSStatus = {
    config: {
      domain: "example.invalid", provider: "huawei", enabled: false,
      website_enabled: true, website_url: "https://site.example.invalid/",
      interval_seconds: 300, ttl: 120, max_ips: 5, window_minutes: 5,
      min_success_percent: 90, probe_id: "", protocol: "",
    },
    credentials_ready: false, running: false, requested: "",
    next_run_at: "", report: {}, history: [],
  };
  const writes: string[] = [];
  await page.route("**/api/**", async route => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    if (request.method() !== "GET") {
      writes.push(path);
      return route.abort();
    }
    if (path === "/api/auth/me") return route.fulfill({ json: { id: "1", username: "tester" } });
    if (path === "/api/dns") return route.fulfill({ json: status });
    if (path.startsWith("/api/lists/")) return route.fulfill({ json: { items: [], total: 0, page: 1, pageSize: 50 } });
    return route.abort();
  });

  await page.goto("/dns/");
  await page.getByRole("tab", { name: "策略设置" }).click();
  const policy = page.getByRole("tabpanel", { name: /策略设置/ });
  await expect(policy).toContainText("新加坡至少 3 MiB/s，其他地区至少 5 MiB/s");
  await expect(policy).toContainText("不使用普通节点的下载速度门槛");
  await expect(policy).toContainText("已有运营商记录没有合格 T2 时，优先用同地区合格 T1");
  await expect(policy).toContainText("香港按 Gomami → DMIT → 腾讯 → ISIF → 阿里 → 其他");
  await expect(policy).toContainText("日本、新加坡按 xTom → 腾讯 → Gomami → DMIT → ISIF → 阿里 → 其他");
  await expect(policy).toContainText("每条线路最多发布 5 个不同 IPv4");
  await expect(policy).toContainText("需要移除旧地址则保留整组");
  await expect(policy.getByRole("spinbutton", { name: "每个托管 A 记录每条线路最多 IP 数" })).toHaveAttribute("max", "5");

  await policy.getByRole("combobox", { name: "DNS 服务商" }).click();
  await page.getByRole("option", { name: "Cloudflare DNS" }).click();
  await expect(policy).toContainText("只更新默认线路");
  await expect(policy).not.toContainText("已有运营商记录没有合格 T2");
  await expect(policy).toContainText("没有合格替代 IP 时保留原解析");
  expect(writes).toEqual([]);
});
