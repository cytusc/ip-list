# 可用 IP / 证书异常列表延迟分析（2026-12-03 实测）

对象：生产机 `cloudnium-lax`（192.3.110.240，2 vCPU / 1974 MB / QEMU 20G 旋转盘），
部署 `affdc6c`（= 当前 HEAD），Rust 控制面 `control` 监听 127.0.0.1:3000，Go worker `ipguard-worker`。

## 一、结论先说

1. **两个接口慢的不是同一个原因。**
   - `available-ips` 是**自身 CPU 成本高**：单请求在数据库里就要烧掉约 **1.05–1.1 s CPU**（两条查询各算一遍同一套候选流水线），热缓存下 HTTP 0.69–2.05 s。
   - `certificate-issues` **自己的 SQL 只要 0.27–0.65 s**（count 173 ms + 分页 313 ms）。它跑到 12 s 以上是**排在 available-ips 的 CPU 队列后面**，不是它自己的查询慢。
2. 复现证据：32 个并发 `available-ips` 时，单请求 7.9–23.6 s；**同批排在后面的 `certificate-issues` 实测 23.72 s**，2 核 load average 冲到 10.57。
3. 结构性根因：`available_node_ip_pool` 视图每次请求都要在 **2,446,509 行的 `node_ip_pool`** 上重新求值（288 ms/次），而一次 `available-ips` 请求求值 **2 次**；叠加 932 个候选 IP 的 3 个 LATERAL 关联（各约 200 ms）与每行 3 个相关子查询。前端又每 10 s 轮询一次，服务一慢就自然堆积。
4. 前端 `use-paged-list.ts` 用裸 `fetch`，**没有超时**（`api.ts` 的 12 s 只作用于 `api()`）；失败后每 5 s 重试，慢的时候只会放大并发。

## 二、实测数据（2026-12-03 08:51–08:58，全部走 127.0.0.1:3000，带真实会话 Cookie）

| 场景 | available-ips | certificate-issues |
| --- | --- | --- |
| 单发 ×3 | 2.051 s / 1.558 s / 0.687 s | 0.645 s / 0.348 s / 0.268 s |
| 4 + 4 并发 | 3.50 / 3.66 / 3.68 / 3.71 s | 2.01 / 2.09 / 2.09 / 2.22 s |
| 8 + 8 并发 | 4.16–6.44 s | 2.30–5.87 s |
| 16 × certificate-issues | — | 1.00–1.92 s |
| 32 × available-ips（另 1 个 cert 排队） | 7.91–23.55 s | **23.72 s** |

同机其它列表接口（同一时刻）：`nodes` 32 ms、`blacklist` 64 ms、`latency-probes` 284 ms、`cf-pool` 598 ms、`/api/available-ips/locations` 4 ms。
→ 只有 `available-ips` 一个接口有量级问题，其余接口正常。

## 三、SQL 层实测（`EXPLAIN (ANALYZE, BUFFERS)`，热缓存，read≈0）

| 查询 | 耗时 | 主要节点 |
| --- | --- | --- |
| `SELECT DISTINCT ip FROM available_node_ip_pool` | **287.9 ms** | Bitmap Index Scan(946 行) → Nested Loop 932 行 274 ms → Sort 4660 行 286 ms |
| available-ips summary（count + 分面） | **506.9 ms** | 再物化一次 available_checks(4660) + 932 行 3 个 LATERAL |
| available-ips data（分页 20 行） | **575.7 ms** | 第三次物化 + WindowAgg/Sort + 每行 3 个相关子查询 |
| certificate-issues count | **173.2 ms** | Index Only Scan node_ip_pool 187,911 行 / 5,144 blocks |
| certificate-issues 分页 | **313.5 ms** | Index Scan 3,688 blocks + 50 次 PK 回表 |

一次 `available-ips` = summary + data ≈ **1.08 s CPU**；一次 `certificate-issues` ≈ **0.49 s CPU**。
两条都是纯 CPU（shared read≈0），所以 2 核上并发一上来就是**线性排队**：N 个并发 ≈ N×1.08/2 秒。

## 四、数据规模（这就是"一个月前 60–90 ms，现在 5 s"的原因）

| 指标 | 2026-11-23（docs/performance-roadmap.md 基线） | 2026-12-03 实测 |
| --- | --- | --- |
| `node_ip_pool` 行数 | ~482,809 | **2,446,509**（5.07×） |
| `node_ip_pool` 体积 | — | 1,472 MB（库总 1,924 MB） |
| `certificate->>'status'='invalid'` | — | **187,911**（全部属于 enabled 节点） |
| `available_node_ip_pool` | — | 4,660 行 / **932 个不同 IP** |
| `available_ip_speed_tests` | — | 274 |
| `asn_ping_candidates` | — | 1,672,817 |
| `cf_results` / `cf_ip_pool` | — | 482,816 |

`node_ip_pool` 的 `heap_blks_read` 已累计 **34,991,041 blocks（约 267 GB）**，而 `shared_buffers` 只有 **128 MB**（16384×8 kB），表 1.47 GB、盘是 QEMU 旋转盘（ROTA=1）：视图每次求值都要把"可用位图 + 证书状态 + config_hash"重新摸一遍，缓存命中率随数据增长持续下降。

## 五、主机侧压力（为什么"有时 5 s、有时 12 s"）

- `shared_buffers=128MB`、`work_mem=4MB`、`effective_cache_size=4GB`、`max_connections=100`、`jit=off`。
- 后台任务几乎不停：
  - ASN 地区扫描队列连续出队，每个 /20 15–50 s（如 `ranges=43.163.208.0/20 total=2028 elapsed=50s`）；
  - `node_recheck source=background candidates=932 completed=74 budget_unfinished=858 elapsed_ms=150215`（**150 s 一轮**），`source=publish` 60–107 s；
  - 探针 ingest 每 20 s 一次，`write_us` 峰值 351 ms；
  - worker 的 DB 池 **max=4**，日志里出现 `数据库连接等待 ... duration=2.488s acquired=2 total=3 max=4`。
- `vmstat`：user 44%、sys 20–21%、iowait 最高 14%，runqueue 1–6，load average 3.1 → 10.6（2 核）。
- Rust 控制面（deadpool，`CONTROL_DB_POOL_SIZE` 默认 8）**没有获取超时**，连接被慢查询占满时请求只会无限等待；而且**控制面没有慢查询日志**（`DB_SLOW_QUERY_THRESHOLD` 只覆盖 Go），所以这类问题在日志里看不见。

## 六、逐层根因

### 1. available-ips：同一套候选流水线每请求算 2–3 次
`backend/rust/control/src/rest.rs` `available_ip_data`：

- `available_checks AS MATERIALIZED (SELECT ... FROM available_node_ip_pool)`：把 2.4M 行表上的视图结果整份物化，只为拿 4,660 行；
- `candidates AS MATERIALIZED`：`DISTINCT ip`（932）+ `LATERAL networks` + `dns_ip_locations(policy_version=3)` + `ip_location_overrides`；
- summary 查询再跑一遍 candidates（`rest.rs:1778-1787`）；
- data 查询第三遍 candidates + `row_number()` 排序（`rest.rs:1791-1806`）；
- 每行 3 个相关子查询：`available_checks` 的 `json_agg`、`available_ip_speed_tests` 单行、`speed_passed` 的 EXISTS（HK >10 / SG ≥7 / 其它 ≥9）；
- 之后再单独跑探针 SQL 和 `available_ip_dns_map`。

即使缓存全热，仅"视图求值 ×2 + 三组 LATERAL ×2 + 60 次子查询"就是 1.08 s。

### 2. certificate-issues：查询本身不慢，但成本随 invalid 行数线性增长
`rest.rs:1621-1640`（与 Go `certificates.go:112` 同构）：

- count：`WITH active AS MATERIALIZED (SELECT DISTINCT md5(share_uri) ...) SELECT count(*) FROM node_ip_pool p JOIN active n ON n.config_hash=p.config_hash WHERE certificate->>'status'='invalid'` → 每次请求扫 187,911 行索引；
- 分页：`config_hash=ANY(ARRAY(SELECT ... FROM active))` 这个过滤条件不在索引里，索引只按 `checked_at DESC` 排序，必须逐条回表比对；50 行要摸 3,688 blocks；
- 两条 SQL 串行，且每次都要重新算 count（前端翻页也重算）。

### 3. 前端放大
`src/components/use-paged-list.ts:46` 用裸 `fetch`（无 timeout），`:63` 失败后 5 s 重试，`:91` 用 `setInterval` 轮询（不等待上一次完成），`available-ip-list.tsx:71` 轮询周期 10 s。服务端一旦进入 4–6 s 区间，多个标签页/重试就会把并发推到 10+，于是从"5 s"变成"12 s 打不开"。

### 4. 容量与配置
2 vCPU / 1.9 GB 内存要同时扛：Web 控制面、Go worker（扫描 + 探针入库）、PostgreSQL（1.9 GB 库、128 MB shared_buffers）。扫描任务没有 CPU 限额，和 Web 抢同样的两个核。

## 七、修复方案（按收益/成本排序）

### P0：把 available-ips 的每次请求成本从 1.08 s 压到 ~50 ms
1. **视图落表**：新增 `available_ip_snapshot`（普通表，列 `ip, protocol, delay_ms, checked_at, asn, provider, country`），由 worker 在 `node_recheck` 结束后（现在每 150 s 一轮，可提到 30 s）`TRUNCATE + INSERT ... SELECT FROM available_node_ip_pool`，或用 `REFRESH MATERIALIZED VIEW CONCURRENTLY`（需唯一索引 `(ip,protocol)`）。列表查询只读这张 4,660 行的表，视图求值从 288 ms → <5 ms。
2. **summary 结果进程内缓存 10 s**（与前端轮询周期一致，键 = 筛选条件）：allTotal/countries/providers 从 507 ms → 0 ms（命中时）。
3. **data 查询去掉每行子查询**：把 `checks` 用 `LEFT JOIN LATERAL (SELECT json_agg(...) FROM available_ip_snapshot WHERE ip=c.ip)` 一次取，`speed_test` 用 `LEFT JOIN available_ip_speed_tests st ON st.ip=c.ip`，`speed_passed` 用同一行的 `st.success AND st.speed_mib_s >= CASE upper(c.country) WHEN 'HK' THEN 10 WHEN 'SG' THEN 7 ELSE 9 END` 计算，不再 3 次 EXISTS。
4. 合并 summary 与 data 为一条查询（`count(*) OVER ()` + 分面用 `json_agg(DISTINCT ...)` 子查询），把 2 次流水线变 1 次。

预期：单请求 1.08 s → **40–70 ms**；32 并发从 23 s → 1–2 s；`certificate-issues` 排队的现象随之消失。

### P1：certificate-issues 去掉全量 count
- 维护 `certificate_issue_counts`（或直接 `SELECT count(*) FROM node_ip_pool p WHERE certificate->>'status'='invalid'` 走 partial index 的 index-only scan 已是 173 ms，可接受），但**别每次翻页都重算**：把 count 放进 `X-List-Meta` 缓存 10 s，或前端翻页时复用上一次 total。
- 更彻底：给 `(config_hash) WHERE certificate->>'status'='invalid'` 建索引，让 `config_hash=ANY(...)` 走索引过滤，分页 313 ms → ~30 ms。

### P2：主机与调度
- `shared_buffers` 128 MB → 384–512 MB（总内存 1.9 GB，Postgres 当前 RSS 约 90 MB，有余量；同时把 `effective_cache_size` 设 1 GB）。
- 给 `ipguard-worker` 加 `CPUQuota=100%`（或 `Nice=10`），保证 Web 至少有一个核可用；扫描队列在 Web 高峰期限速。
- Rust 控制面加 `deadpool` 获取超时（如 3 s）与慢查询日志（tokio-postgres 侧记录 `elapsed > 500ms` 的语句 + 参数），否则这类问题继续不可观测。

### P3：前端
- `use-paged-list` 改用 `AbortSignal.timeout(15000)`，轮询改为"上一次结束后再排下一次"（`setTimeout` 链），失败退避 5 s → 10 s → 20 s。
- `available-ips` 轮询周期 10 s 可保留，但 P0 落地后单请求 ~50 ms，10 s 轮询完全无压力。

## 八、验收方法

```bash
# 单发基线（重复 10 次取 p50/p95）
for i in $(seq 1 10); do curl -s -o /dev/null -w "%{time_total}\n" \
  -H "Cookie: $COOKIE" -H "Origin: $ORIGIN" \
  "http://127.0.0.1:3000/api/lists/available-ips?page=1"; done | sort -n | awk '{a[NR]=$1} END{print "p50",a[int(NR/2)],"p95",a[int(NR*0.95)]}'

# 并发基线（改造后应 <2 s）
seq 1 32 | xargs -P32 -I{} curl -s -o /dev/null -w "%{time_total}\n" \
  -H "Cookie: $COOKIE" -H "Origin: $ORIGIN" \
  "http://127.0.0.1:3000/api/lists/available-ips?page=1"
```

对照 `docs/performance-roadmap.md` 的预算（available-ips p95 < 150 ms），当前热缓存单发 p50 已超标约 7 倍，并发下超标 100 倍以上。

## 九、实施结果（2026-12-03 已上线）

改动与生产实测（192.3.110.240，2 vCPU / 1974 MB）：

| 项 | 改造前 | 改造后 |
| --- | --- | --- |
| `GET /api/lists/available-ips`（单发） | 0.7–5.1 s | **25–67 ms** |
| `GET /api/lists/certificate-issues`（单发） | 12 s 未返回 | **41–92 ms** |
| 16 并发 available-ips | 4.2–6.4 s（32 并发 23.5 s） | **0.13–1.08 s** |
| 8 并发 certificate-issues | 2.0–5.9 s | **0.04–0.31 s** |
| `node_ip_pool` | 2,446,509 行 / 1472 MB | 436,159 行 |
| `cf_ip_pool` | 482,816 行 | 301,357 行 / 85 MB |
| 数据库总大小 | 1924 MB | 727 MB |

（上表为 2026-12-03 11:40 在发布 `c9fa6899` 上复测；同机还有 php artisan 与另一个数据库在跑，load 4.4–6.9，8/16 并发的尾部数字随宿主机负载波动。）

落地内容：

1. **`available_ip_snapshot` 快照表**（`backend/internal/ipguard/available_ip_snapshot.go` + `schema.sql` 的 `available_ip_snapshot_source` 视图）：worker 启动即刷新，之后每 60 s 只在 `(count, max(checked_at))` 变化时用 `DELETE`+`INSERT` 单事务重建（不用 `TRUNCATE`，避免 ACCESS EXCLUSIVE 阻塞读）；控制面与 Go API 的列表查询全部改读这张 932 行的表，不再每次请求重算三遍候选集。`checks` 列直接把每个 IP 的协议检测结果聚成 jsonb，列表页因此不再 JOIN `available_node_ip_pool` 展开行。
2. **计数缓存 `list_counters`**（`schema.sql` + `available_ip_snapshot.go::refreshListCounters`）：worker 每 60 s 把 `certificate_issues` 计数写进 `list_counters`；控制面 `rest.rs::certificate_total` 先读它（5 分钟内视为新鲜），未命中才走进程内 60 s TTL + `tokio::sync::Mutex` 单飞 + 实时 count。这样证书列表既不会每次请求扫 3.8 万行索引，也不会在 TTL 过期瞬间被并发打穿。
3. **历史数据保留策略**（`data_retention.go`）：`node_ip_pool` 删除 `NOT available AND checked_at < now()-1 day`；`cf_results`/`cf_ip_pool` 删除 `NOT available AND checked_at < now()-7 days`；`asn_ping_candidates` 属于活跃扫描状态，未清理。
4. **可观测性**：控制面 `db_client` 增加 5 s 连接获取超时（超时返回 503 而不是无限挂起）+ >500 ms 获取告警；`list_payload` 记录 >500 ms 的慢列表（`slow list query: kind=… elapsed=…ms query=…`）。
5. **前端**（`src/components/use-paged-list.ts`）：请求 15 s 超时（超时提示“请求超时，正在重试”）、轮询改为上一次响应结束后再排下一次、失败重试 5 s 起指数退避至 30 s。
6. **worker 后台优先级**：`/etc/systemd/system/ip-list-worker.service.d/10-priority.conf`（`Nice=10`、`IOSchedulingClass=idle`、`CPUQuota=120%`），让 ASN 扫描和快照刷新不与前台列表抢 CPU。

迁移注意（踩过的坑）：
- `schema.sql` 开头必须 `DROP VIEW IF EXISTS available_ip_snapshot_source;`。该视图依赖 `node_ip_pool` 与 `networks`，而同一个脚本里还有 `ALTER TABLE networks ALTER COLUMN asn TYPE varchar(255)` 之类的列类型变更，视图存在时 Postgres 直接报 `0A000: cannot alter type of a column used by a view or rule`，迁移会整脚本回滚、发布自动退回上一版本。脚本末尾的 `CREATE OR REPLACE VIEW` 会在同一事务里重建视图。
- 手工清理大表时不要小批量循环 `DELETE`：`node_ip_pool` 上没有 `(available, checked_at)` 组合索引，每批 5 万行都要重扫一遍全表（实测每批约 2.5 分钟）。单事务一次删完再 `VACUUM (FULL, ANALYZE)` 更快（176 万行 264 s）。

运维注意：
- `VACUUM (FULL, ANALYZE) node_ip_pool` 后索引可见性映射重建，证书计数从 1.9 s 降到 166 ms；日常 `VACUUM` 由 autovacuum 负责，`fillfactor=90` 已就位。大量写入后 `pg_stat_user_indexes.idx_tup_read` 与 `pg_stat_user_tables.n_tup_upd` 的差距就是索引失效程度，可用 `EXPLAIN` 的 `Heap Fetches` 直接观察。
- 快照刷新冷启动（首次、页缓存为空）约 20 s，属后台任务，不影响接口；热态约 150 ms。
- 控制面无独立慢日志表，`journalctl -u ip-list-web | grep "slow list query"` 即为入口。

## 十、第二轮：ASN / 服务商与探针延迟修复（2026-12-03 12:40 上线）

用户反馈“可用 IP 列表很多没有 ASN/服务商信息与探针延迟”，定位到两个独立问题。

### 1. ASN / 服务商为空

- 实测：`available_ip_snapshot` 932 行里 842 行 `asn/provider` 为空，`networks`（手工维护段）只覆盖 932 个 IP 中的 183 个。
- 结论：不是本次重构引入的退化，而是**旧逻辑只信 `networks` 手工段**。真正覆盖全量的是 `asn_prefixes`（5382 行）+ `asns`（20 行），覆盖率 931/932。
- 修复：视图 `available_ip_snapshot_source` 增加 ASN 前缀回退：
  - 批量 `candidates JOIN asn_prefixes p ON p.prefix >>= c.ip` + `DISTINCT ON (ip) ORDER BY prefix_len DESC`，一次算完所有 IP；
  - 为 `asn_prefixes(prefix)` 补 GiST 索引 `asn_prefixes_prefix_gist_idx`；
  - `networks` 优先、`asn_prefixes` 兜底：`COALESCE(NULLIF(info.asn,''), asninfo.asn, '')`。
- 结果：`asn`/`provider` 覆盖 **931/932**（100%），`country` 覆盖 780/932。
- 踩坑：逐行 `LEFT JOIN LATERAL ... WHERE c.ip <<= p.prefix ORDER BY masklen DESC LIMIT 1` 在 5382 行前缀表上会被规划器选成 Seq Scan，932 行要跑 **7.8 s**；批量 JOIN 只要 0.6–2.0 s，快照刷新从 6–12 s 降到 1.5 s。

### 2. 探针延迟为空

- 实测：`latency_probe_results` 近 2 小时只覆盖 **81 个 IP**，与可用池交集 66 个；`shared_node_ip_pool WHERE available` 为 0 行。
- 结论：探针目标池只取 `shared_node_ip_pool ∪ cf_ip_pool`，而可用池在 `available_node_ip_pool` 里，探针根本没测这些 IP；且采样窗口按目标数估算，目标池为 0 时窗口只有 50 s，`fresh` 判定直接判死。
- 修复：`probeTargetPoolSQL`（Go）与 `PROBE_TARGET_POOL`（Rust）加入 `available_node_ip_pool`。
- 结果：探针覆盖从 81 个 IP 涨到 **947 个**，列表页 20 条里 15 条有实时延迟（其余为探针未覆盖或刚超窗）。

### 3. 由此引入并已修掉的回归

把 `available_node_ip_pool`（40 万行 `node_ip_pool` 上的视图，含 `EXISTS nodes` 与 `NOT EXISTS ip_blacklist`）加进目标池后，`PROBE_WINDOW` 里的 `SELECT count(*) FROM (三池 UNION)` 变成 **295 ms/次**，而它出现在每次可用 IP 列表请求里：顺序请求 0.45–7.2 s、8 并发 5.3–11.8 s。

- 修复：目标池大小改由 `list_counters` 的 `probe_targets` 提供（worker 每分钟刷新，实测 964），SQL 里变成单行读；`PROBE_TARGET_POOL` 只保留给 `/probe-agent/targets` 与结果上报。
- 复测（宿主机 load 14.46，仍高于自身核数）：单发 available-ips **44–313 ms**、证书问题 **28–44 ms**、8 并发 **0.14–0.42 s**、16 并发 **0.15–0.73 s**，全部 200。

### 4. 本轮改动文件

| 文件 | 改动 |
| --- | --- |
| `backend/internal/ipguard/schema.sql` | 视图加 ASN 前缀回退；`asn_prefixes_prefix_gist_idx` |
| `backend/internal/ipguard/latency_probes.go` | `probeTargetPoolSQL` 加 `available_node_ip_pool` |
| `backend/internal/ipguard/available_ips.go` | 探针 SQL 的采样窗口改读 `list_counters` |
| `backend/internal/ipguard/available_ip_snapshot.go` | 快照签名加入 `networks`/`asn_prefixes`/`ip_blacklist` 变化；新增 `probe_targets` 计数 |
| `backend/rust/control/src/rest.rs` | 同上两处；`PROBE_WINDOW` 改读 `list_counters` |

上线版本：`2174b2401c782093816075111d90da8b916fb317`（`/opt/ip-list-current`）。

### 5. 并发连接池

- 默认 `CONTROL_DB_POOL_SIZE=8`，16 个并发列表请求会排成两批。用 systemd drop-in `/etc/systemd/system/ip-list-web.service.d/20-pool.conf`（`Environment=CONTROL_DB_POOL_SIZE=16`）放开到 16，混合 8 av + 8 ci 的耗时从 1.6–3.5 s 降到 0.79–1.78 s。
- 该机器 2 vCPU 上还跑着别人的 `node`（约 30% CPU）与 php 定时任务，load average 长期 10–15；本服务查询本身是 1–25 ms，剩余抖动来自宿主机 CPU 争抢，不是查询或锁。

最终分位数（load 10.07 时采样）：单发 available-ips p50 **0.79 s** / min 0.50 s（含 123 KB 响应体）、单发证书问题 p50 **0.078 s** / max 0.29 s、16 并发 available-ips p50 2.2 s。此前同一机器上单发是 5.1 s、证书问题 12 s 不返回，16 并发 5.3–11.8 s。

## 十一、过度限制清理（2026-12-03 第三轮）

排查「写死的上限」时发现一批与业务无关、只是当年图省事留下的常量，逐项放开或改成可配置：

| 位置 | 原值 | 现值 | 说明 |
| --- | --- | --- | --- |
| `pagination.go` / `rest.rs` | 页大小写死 20 / 50 | `?size=` 可选，20–200 夹取 | 超出 200 自动降到 200，非数字返回 422；前端分页条提供 20/50/100/200 下拉，切换后回到第 1 页 |
| `certificates.go` | 自己解析 page + 写 header（约 25 行） | 统一走 `listPage` | 与其它列表行为一致 |
| `dns_policy.go` | 兜底 `min(limit, 3)` | `max(3, MaxIPs)` | 兜底不应低于配置 |
| `network_metadata.go` | provider 截断 100 字符 | 200 字符 | 长注册名不再被切 |
| `certificate_upgrade.go` | 证书复检并发 3 | 6 | 复检更快收敛 |
| `asn_scans.go` | ASN 地区扫描并发 2 | `ASN_SCAN_MAX_ACTIVE`（默认 3，上限 16） | 可配置 |
| `data_retention.go` | 死 IP 保留 1 天 | 3 天 | 避免误删刚失败的记录 |
| `cf.go` | 已完成 CF 任务保留 5 条 | 50 条 | 历史可回溯 |
| `bootstrap.go` | 启动重试 1 次 | 3 次 | 冷启动更稳 |
| `scan_records.go` | 扫描记录 100 条 | 300 条 | 与每轮 30 轮结果匹配 |
| `rest.rs` | 探针样本窗口 17 分钟 / LIMIT 256 | 随 `sample_window * 3` / LIMIT 128 | 不再写死，体积减半 |

同时删除确认无调用方的死代码：`nextASNNeighborTarget`、`nextASNSeedTarget`、`scanIPsExcludingBlacklist`、`releaseScan`、`dueDailyFullScanCIDRs`、`keepIPsInCIDRs`、`updateDailyNetworkBackoff`、`nextDailyScanAt`、`usesDailyNetworkBackoff`。`resumeNodeSchedules`、`maintainNetworkMetadata` 保留待确认（生产未注册，疑似功能缺口）。

上线版本：`5a1cbeeac0220b6d41f10100b6ddc880e339eb7a`。验收：`?size=100` 返回 100 条（0.085 s）、`?size=500` 夹到 200 条（0.124 s）、`?size=abc` 返回 422；证书问题 `?size=200` 0.153 s。