# ip_list Rust 迁移：可用 IP 读路径、快照和探针

## 本轮改动

- Rust 控制面：DNS 筛选根据最近同步报告计算默认状态和少量已同步 IP，直接在 PostgreSQL 匹配。旧代码把全部候选送到 Rust，回传长 CSV，导致 PostgreSQL 对每个 IP 重复搜索整个字符串。新代码同时保留节点、网站两个筛选维度、报告失败和未匹配域名规则、原有分页与四探针隐藏策略。
- 快照维护：Rust 可接管可用 IP 快照及两个计数器。Go、Rust 复用相同快照 SQL 和事务级 advisory lock。Rust 在同一事务刷新，失败时不推进状态；每分钟检查，最多每五分钟强制校准。默认仍由 Go 所有。将同一 `AVAILABLE_IP_SNAPSHOT_OWNER=rust` 配到两个进程才是完整切换；回退改回 `go`。这不是并行启动两个全功能 worker 的许可。
- Rust 线路探针：Windows ICMP 使用原生 API，保留接口约束；本机未成功测出的错误不冒充远端无响应。验证半小时任务领取、5001 条分包、故障重传的批次 ID 和去重契约。Go 安装器不变。

## 实测边界

同一 Windows 机器、独立 PostgreSQL 17.12、回环连接。DNS 基准是 **过滤阶段**，相同候选，查询必须返回完全相同的匹配数量；预热一轮，交替先后测五轮，报告中位数。旧基线的 CSV 预先生成，不含旧流程那次候选查询和转换，因此没有把那些开销算入加速比。

| 场景 | 原实现 | 新实现 | 说明 |
|---|---:|---:|---|
| 5,000 个候选，DNS 默认状态筛选 | 446.656 ms | 2.755 ms | 162.16×，筛选阶段 |
| 20,000 个候选，DNS 默认状态筛选 | 7,203.152 ms | 6.805 ms | 1,058.45×，筛选阶段 |
| Windows 128 次回环 ICMP、并发 8 | Rust 旧版调用 `ping.exe` 5,600.696 ms | Rust Win32 12.311 ms | 454.93×，去进程启动开销 |
| 同样的 Windows 回环 ICMP | 当前 Go Win32 11.098 ms | Rust Win32 12.311 ms | 不是 Rust 胜过 Go |

复跑 DNS 基准（隔离库名称须以 `_test` 结尾，只支持 127.0.0.1）：

```sh
node scripts/rust-build.mjs test -p control --locked rest::available_ip_dns::tests::dns_filter_stage_benchmark -- --ignored --nocapture
```

Rust 探针的同机复跑见 `backend/rust/latency-probe/README.md`。

## 尚未迁移的主要边界

1. Rust 探针仍要补齐 HTTPS 网站健康、优选 URLTest、下载参考和可升级安装包，再与现有 Go 探针对照；不能先切安装器。
2. Go worker 仍拥有 sing-box/Xray 调度、下载、ASN 和数据库维护。下一步拆纯测量：固定同一批候选，分别量化排队、核心进程启动、连通性、下载与落库。线路等待不随语言变化。
3. 迁移任务队列时需验收单写者、恢复、取消、租约和重试。当前 Go 启动时会处理历史 `running` 作业，不能直接让两个引擎并跑。
4. DNS 变更保留在最后，先用同一批输入离线比对记录计划和无候选时的保护；不凭测速结果自动切生产。

本轮未运行生产、未测试真实运营商线路，因此这两项局部加速不代表整页接口、全项目或生产端到端加速 1,000 倍。
