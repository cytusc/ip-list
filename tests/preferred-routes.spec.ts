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
  const row = page.getByRole("row").filter({ hasText: ip });
  await expect(row.getByRole("cell")).toHaveText([ip, "电信", "未知", "未知", "—", "未知", "在线", "HK", "10.00 / 12.00", "22.00 / 27.00", "12.00 / 16.00", "4/5", "0/3", "—", /2026/]);
  await page.setViewportSize({ width: 390, height: 844 });
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  await click("VMess · WebSocket");
  await expect(page.getByText(/当前协议暂无正式档案/)).toBeInViewport();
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

test("质量档案按线路分页，跨页搜索和修改每页条数回到首页", async ({ page }) => {
  const profile = {
    paired: 5, downloads: 3, speed_mib_s: 6, online: true, recheck_requested: false,
    measured_at: "2026-12-14T00:00:00Z", ping_p50_ms: 10, ping_p95_ms: 12,
    urltest_p50_ms: 22, urltest_p95_ms: 27, gap_p50_ms: 12, gap_p95_ms: 16,
  };
  const quality = Object.fromEntries(Array.from({ length: 11 }, (_, i) => [
    `192.0.2.${i + 1}`, { telecom: profile, unicom: i === 10 ? {
      ...profile, online: false, recheck_requested: true, speed_mib_s: null, downloads: 0, ping_p95_ms: 40,
    } : profile },
  ]));
  await page.route("**/api/auth/me", route => route.fulfill({ json: { username: "admin" } }));
  const countries = { JP: { telecom: [], unicom: ["192.0.2.11"] } };
  const published = { verified_at: profile.measured_at, nodes: { SG: { telecom: "192.0.2.99", unicom: "192.0.2.8" } } };
  const dmit = { provider: "DMIT - DMIT Cloud Services", asn: "AS906", country: "US" };
  const ip_info = {
    "192.0.2.99": dmit, "192.0.2.11": dmit,
    "192.0.2.8": { provider: "GOMAMI - GoMami Networks", asn: "AS36002", country: "HK" },
  };
  await page.route("**/api/available-ips/preferred?*published=1", route => route.fulfill({ json: { protocol: "vless", countries, quality, published, ip_info } }));
  await page.goto("/quality/?protocol=vless");
  const rows = page.getByRole("table", { name: "质量档案" }).locator("tbody tr");
  await expect(rows).toHaveCount(20);
  await expect(page.getByText(/11 个 IP · 22 条线路/)).toBeVisible();
  await page.getByRole("button", { name: "下一页" }).click();
  await expect(rows).toHaveCount(2);
  await expect(rows.first()).toContainText("192.0.2.11");
  const search = page.getByLabel("搜索档案 IP");
  await search.fill("192.0.2.8");
  await expect(rows).toHaveCount(2);
  await expect(rows.last()).toContainText("联通");
  await search.fill("192.0.2.99");
  await expect(page.getByText("没有匹配的档案")).toBeVisible();
  await expect(rows).toHaveCount(0);
  await search.clear();
  await expect(rows).toHaveCount(20);
  await page.getByRole("button", { name: "下一页" }).click();
  await page.getByLabel("每页条数").selectOption("50");
  await expect(rows).toHaveCount(22);
  await expect(page.getByRole("button", { name: "下一页" })).toBeDisabled();
  await page.getByLabel("每页条数").selectOption("20");
  await page.getByRole("button", { name: "下一页" }).click();
  const ping = page.getByRole("button", { name: "按Ping P95排序" });
  await ping.click();
  await expect(rows).toHaveCount(20);
  await ping.click();
  await expect(rows.first()).toContainText("192.0.2.11");
  await expect(rows.first()).toContainText("待复测");
  await page.getByLabel("每页条数").selectOption("50");
  const speed = page.getByRole("button", { name: /按网速中位数/ });
  for (const direction of ["descending", "ascending"]) {
    await speed.click();
    await expect(page.getByRole("columnheader").filter({ has: speed })).toHaveAttribute("aria-sort", direction);
    await expect(rows.last()).toContainText("待复测");
  }
  await search.fill("日本");
  await expect(rows).toHaveCount(1);
  await search.fill("jp");
  await expect(rows).toHaveCount(1);
  await search.clear();
  for (const [label, option, count] of [
    ["运营商", "联通", 11], ["状态", "待复测", 1], ["测速情况", "无下载样本", 1], ["入选地区", "未入选", 0],
  ] as const) {
    await page.getByLabel(label + "筛选").click();
    await page.getByRole("option", { name: option, exact: true }).click();
    await expect(rows).toHaveCount(count);
  }
  await page.getByRole("button", { name: "重置", exact: true }).click();
  await expect(rows).toHaveCount(22);
  await expect(rows.first()).toContainText("192.0.2.1");
  await page.getByText(/2 个 IP 用于 2 个代理节点/).click();
  await expect(page.locator("details li").filter({ hasText: "192.0.2.99" })).toContainText("暂无档案");
  await expect(page.locator("details li").filter({ hasText: "192.0.2.99" })).toContainText(dmit.provider);
  for (const keyword of ["dmit", "as906", "美国"]) {
    await search.fill(keyword);
    await expect(rows).toHaveCount(2);
    await expect(rows.first()).toContainText("192.0.2.11");
  }
  await search.fill("gomami");
  await expect(rows).toHaveCount(2);
  await search.clear();
  await page.getByLabel("服务商筛选").click();
  await page.getByRole("option", { name: /GOMAMI/ }).click();
  await expect(rows).toHaveCount(2);
  await page.getByLabel("代理节点筛选").click();
  await page.getByRole("option", { name: "已使用", exact: true }).click();
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText("192.0.2.8联通新加坡");
});
