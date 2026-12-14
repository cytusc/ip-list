import { expect, test } from "@playwright/test";

test.beforeEach(async ({ page }) => {
  await page.route("**/api/auth/me", route => route.fulfill({ json: { username: "admin" } }));
});

function list(items: unknown[]) {
  return { items, total: items.length, page: 1, pageSize: 50 };
}

test("可用地址在桌面完整展示，窄屏滚动保留 IP 列", async ({ page }, testInfo) => {
  const ip = "203.123.123.123";
  const checked_at = new Date().toISOString();
  const item = {
    ip, asn: "AS3258", provider: "XTOM-JAPAN xTom Japan Corporation", probe_tier: "unreachable",
    node_dns_status: "synced", url_dns_status: "not_synced", checks: [{ checked_at }],
    speed_test: { success: false, speed_mib_s: 5.92, checked_at, last_success_at: checked_at },
    probe_delays: ["浙江杭州阿里云", "家里云（联通）", "Aliyun Guangzhou", "当前电脑（电信）"].map((name, i) =>
      ({ name, probe_id: String(i), online: true, fresh: true, checked_at, success: true, delay_ms: 75 })),
  };
  await page.route("**/api/lists/available-ips?*", route => route.fulfill({ json: list([
    item, { ...item, ip: "2001:db8:1234:5678:abcd:ef01:1234:5678", probe_tier: "t2" },
  ]) }));
  await page.route("**/api/available-ips/locations?*", route => route.fulfill({
    json: [{ ip, location: { country: "JP", city: "Tokyo" } }],
  }));
  await page.setViewportSize({ width: 1560, height: 900 });
  await page.goto("/available-ips/");
  await expect(page.getByText("Tokyo").first()).toBeVisible();
  const table = page.locator('[data-slot="table-container"]').last();
  const copy = page.getByRole("button", { name: `复制 ${ip}`, exact: true });
  expect((await copy.boundingBox())!.height).toBeLessThan(25);
  await expect(table.locator("[data-quality]").first()).toBeVisible();
  expect(await table.evaluate(el => el.scrollWidth <= el.clientWidth)).toBeTruthy();
  await table.screenshot({ path: testInfo.outputPath("table.png") });
  await page.setViewportSize({ width: 390, height: 844 });
  await table.scrollIntoViewIfNeeded();
  const left = (await copy.boundingBox())!.x;
  await table.evaluate(el => { el.scrollLeft = el.scrollWidth; });
  await expect(page.getByRole("button", { name: `生成 ${ip} 节点` })).toBeInViewport();
  expect((await copy.boundingBox())!.x).toBeCloseTo(left, 0);
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBeTruthy();
});

test("DNS 网站证据区分三地、全部、零值与旧报告", async ({ page }) => {
  const zero = { total: 0, healthy: 0, insufficient: 0, certificate_only: 0,
    sustained_only: 0, certificate_and_sustained: 0, blacklisted: 0 };
  const report = { domain: "example.org", mode: "preview", website_probe_summary: {
    all: { ...zero, total: 6, healthy: 3, certificate_and_sustained: 2, blacklisted: 1 }, hk_jp_sg: zero,
  } };
  await page.route("**/api/dns?*", route => route.fulfill({ json: {
    config: { domain: report.domain, provider: "huawei", website_enabled: true }, report,
  } }));
  await page.route("**/api/lists/dns-records?*", route => route.fulfill({ json: list([]) }));
  await page.route("**/api/lists/dns-history?*", route => route.fulfill({ json: list([
    { id: 2, report }, { id: 1, report: { domain: "old.example.org", interrupted: true } },
  ]) }));
  await page.goto("/dns/");
  const summary = page.getByRole("region", { name: "网站 HTTPS 检测" });
  await expect(summary.getByRole("row").nth(1).getByRole("cell")).toHaveText(["全部地区","6","3","0","0","0","2","1"]);
  await expect(summary.getByRole("row").nth(2).getByRole("cell")).toHaveText(["香港、日本、新加坡","0","0","0","0","0","0","0"]);
  await page.getByRole("tab", { name: /任务历史/ }).click();
  await expect(page.getByText("已中断")).toBeVisible();
  await page.getByText("查看网站检测统计").click();
  await expect(summary).toBeVisible();
});

test("节点检测资格和本页探针状态", async ({ page }) => {
  const node = { name: "样本", address: "example.org", port: 443, enabled: true,
    share_uri: "vless://secret@example.org:443?type=grpc" };
  await page.route("**/api/lists/nodes?*", route => route.fulfill({ json: list([
    { ...node, id: "1" }, { ...node, id: "2", enabled: false },
  ]) }));
  await page.route("**/api/probe-config", route => route.fulfill({ json: {} }));
  await page.route("**/api/lists/latency-probes?*", route => route.fulfill({ json: list([
    { id: "1", name: "香港", region: "HK", enabled: true, online: true, sample_window_seconds: 120 },
    { id: "2", name: "日本", region: "JP", enabled: false, online: true, sample_window_seconds: 90 },
  ]) }));
  await page.goto("/nodes/");
  await expect(page.getByText(/可作检测节点/)).toHaveCount(1);
  await expect(page.getByRole("table")).not.toContainText("secret");
  const nav = page.getByRole("navigation", { name: "主导航", exact: true });
  await expect(nav.getByRole("link", { name: "质量档案" })).toBeVisible();
  await nav.getByRole("link", { name: "延迟探针" }).click();
  await expect(page.getByText("在线地区 1")).toBeVisible();
  await expect(page.getByText("已停用 1")).toBeVisible();
  await expect(page.getByRole("cell", { name: "120 秒" })).toBeVisible();
});

test("证书隔离只查询手动黑名单，不预填新增操作", async ({ page }) => {
  const ip = "192.0.2.11";
  const writes: string[] = [];
  page.on("request", request => {
    if (new URL(request.url()).pathname.startsWith("/api/") && !["GET", "HEAD"].includes(request.method())) writes.push(request.url());
  });
  await page.route("**/api/lists/certificate-issues?*", route => route.fulfill({ json: list([
    { ip, node_id: "1", node_name: "香港", protocol: "grpc", certificate: { server_name: "example.org", attempts: 3 } },
  ]) }));
  await page.route("**/api/lists/blacklist?*", route => route.fulfill({ json: list([]) }));
  await page.goto("/certificate-issues/");
  await expect(page.getByText("SNI · example.org")).toBeVisible();
  await page.getByRole("button", { name: /证书详情/ }).click();
  await page.getByRole("link", { name: "查询手动黑名单" }).click();
  await expect(page.getByLabel("搜索黑名单 IP")).toHaveValue(ip);
  await expect(page.locator("textarea")).toHaveValue("");
  await expect(page.getByText("没有匹配的 IP")).toBeVisible();
  expect(writes).toEqual([]);
});

test("连通性和 CF 表单从 ASN 已选地区加载网段", async ({ page }) => {
  const cidr = "192.0.2.0/26";
  await page.route("**/api/cf/scan", route => route.fulfill({ json: {} }));
  await page.route("**/api/lists/scan-records?*", route => route.fulfill({ json: list([]) }));
  await page.route("**/api/lists/nodes?*", route => route.fulfill({ json: list([]) }));
  await page.route("**/api/lists/cf-targets?*", route => route.fulfill({ json: list([
    { id: "cf1", name: "测试域名", url: "https://example.org", created_at: "2026-01-01T00:00:00Z" },
  ]) }));
  await page.route("**/api/lists/asn-scan-ranges?*", route => route.fulfill({ json: list([
    { id: cidr, cidr, name: "HK · AS64500", asn: "AS64500", provider: "Example", enabled: true },
  ]) }));
  for (const [path, name] of [["/probes/", "新建检测"], ["/cf/", "网段与检测配置"]]) {
    await page.goto(path);
    if (path === "/cf/") await expect(page.getByRole("table").getByText("测试域名")).toBeVisible();
    await page.getByRole("button", { name }).click();
    await page.getByRole("button", { name: "选择检测网段" }).click();
    const range = page.getByRole("option").filter({ hasText: cidr });
    await range.click();
    await expect(range).toContainText("已勾选");
  }
});
