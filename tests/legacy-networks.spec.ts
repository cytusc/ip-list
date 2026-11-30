import { test, expect } from "@playwright/test";

test("旧网段管理和恢复入口已下线", async ({ request }) => {
  const apiURL = process.env.API_URL || "http://127.0.0.1:3000/api";
  const headers = { Origin: process.env.APP_ORIGIN || "http://localhost:3000" };
  const login = await request.post(`${apiURL}/auth/login`, {
    headers,
    data: {
      username: process.env.ADMIN_USERNAME || "admin",
      password: process.env.ADMIN_PASSWORD,
    },
  });
  expect(login.ok()).toBeTruthy();
  const id = "00000000-0000-4000-8000-000000000001";
  for (const [method, path] of [
    ["GET", "/networks"],
    ["GET", "/lists/networks"],
    ["POST", "/networks"],
    ["POST", `/networks/${id}/recheck`],
    ["DELETE", `/protocol-networks/${id}?protocol=grpc`],
  ]) {
    const response = await request.fetch(`${apiURL}${path}`, { method, headers });
    expect(response.status()).toBe(410);
  }
});
