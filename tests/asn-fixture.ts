import { execFileSync } from "node:child_process";
import { test } from "@playwright/test";

export function selectedASNFixture(cidr: "127.0.0.0/26" | "192.0.2.0/26") {
  const dsn = process.env.TEST_DATABASE_URL;
  test.skip(!dsn, "需要连接到同一个隔离测试数据库的控制面，以及本地 psql");
  if (!dsn || !new URL(dsn).pathname.endsWith("_test")) {
    throw new Error("TEST_DATABASE_URL must use a database ending with _test");
  }
  const run = (sql: string) => execFileSync("psql", ["-XqAt", "-v", "ON_ERROR_STOP=1", dsn, "-c", sql], { encoding: "utf8" }).trim();
  const number = 4200000000 + (Date.now() % 90000000);
  run(`WITH fixture AS (
    INSERT INTO asns(asn_number,region_countries) VALUES(${number},ARRAY['JP']) RETURNING id
  ), prefix AS (
    INSERT INTO asn_prefixes(asn_id,prefix,country) SELECT id,'${cidr}','JP' FROM fixture
  ) INSERT INTO asn_region_scan_chunks(asn_id,cidr,country,last_scan_at)
     SELECT id,'${cidr}','JP',now() FROM fixture`);
  return () => run(`DELETE FROM asns WHERE asn_number=${number}`);
}
