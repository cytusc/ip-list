import { expect, test } from "@playwright/test";

test("独立优选、档案、协议隔离及回查可用池", async ({ page }) => {
  const ip = "192.0.2.25";
  const errors: string[] = [];
  page.on("pageerror", error => errors.push(error.message));
  await page.route("**/api/auth/me", route => route.fulfill({ json: { username: "admin" } }));
  await page.route("**/api/lists/available-ips?*", route => route.fulfill({
    json: { items: [], page: 1, pageSize: 50, total: 0 },
  }));
  let failed = false;
  await page.route("**/api/available-ips/preferred?*", route => {
    if (failed) return route.fulfill({ status: 503, json: { error: "读取失败" } });
    const protocol = new URL(route.request().url()).searchParams.get("protocol");
    return route.fulfill({ json: protocol === "vmess" ? {
      protocol, countries: { JP: { telecom: [], unicom: ["192.0.2.55"] } }, quality: {},
    } : {
      protocol, countries: { HK: { telecom: [ip], unicom: [ip] } },
      quality: { [ip]: { telecom: {
        paired: 4, downloads: 0, speed_mib_s: null, online: true, recheck_requested: false,
        measured_at: "2026-12-14T00:00:00Z", ping_p50_ms: 10, ping_p95_ms: 12,
        urltest_p50_ms: 22, urltest_p95_ms: 27, gap_p50_ms: 12, gap_p95_ms: 16,
      } } },
    } });
  });
  await page.goto("/available-ips/");
  const click = (name: string) => page.getByRole("main").getByRole(name === "刷新结果" ? "button" : "link", { name, exact: true }).click();
  await click("运营商优选");
  await expect(page.getByText(ip, { exact: true })).toHaveCount(2);
  await expect(page.getByText("普通配对", { exact: true })).toBeVisible();
  await expect(page.getByText("五轮档案", { exact: true })).toBeVisible();
  await click("五轮档案");
  await expect(page.getByLabel("搜索档案 IP")).toHaveValue(ip);
  await expect(page.getByRole("article")).toContainText("配对 4/5 · 下载 0/3 · 暂无有效网速");
  await expect(page.getByRole("row").filter({ hasText: "绝对差值" })).toContainText("16.00");
  await page.setViewportSize({ width: 390, height: 844 });
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  await click("VMess · WebSocket");
  await expect(page.getByText(/当前协议暂无正式档案/)).toBeVisible();
  await click("查看运营商优选");
  await expect(page).toHaveURL(/\/preferred\/?\?protocol=vmess$/);
  await page.reload();
  await expect(page.getByText("暂无有效候选")).toBeVisible();
  await expect(page.getByText(ip, { exact: true })).toHaveCount(0);
  failed = true;
  await click("刷新结果");
  await expect(page.getByRole("alert").filter({ hasText: "读取失败" })).toBeVisible();
  await click("在可用池搜索 192.0.2.55");
  await expect(page.getByLabel("搜索 IP、节点、ASN 或服务商")).toHaveValue("192.0.2.55");
  expect(errors).toEqual([]);
});
