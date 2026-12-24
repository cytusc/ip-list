# sing-box 云端测速和运营商 Ping

## 分工

- 云端：由 sing-box 连接候选 IP，保留节点原有 SNI、WS Host/路径或 gRPC service name。先对固定 HTTPS 地址发两次 GET，成功标准为 HTTP 204，不跟随跳转；复用同一个客户端，保留较小的成功耗时。然后在同一代理内执行有字节和时间上限的下载。沿用可用 IP 下载表，并记录测量内核、真延迟和测量时间。节点扫描跨任务合计至多 12 个内核进程，另保留原下载队列的 4 个 worker 上限。
- 电信、联通：只保留各自的 ICMP Ping 和原有上报。已绑定的两个探针须设为 ICMP、间隔 1800 秒。两边领取同样的云端筛选池，独立计时和上报。云端合格条件：IP 仍在可用快照、未拉黑、近 6 小时最新一次 sing-box 下载成功，且严格超过 5,000,000 B/s。存储仍用 MiB/s，不能把 5 MB/s 当成 5 MiB/s。旧内核测速不作为放行依据。
- 真延迟、ICMP Ping、下载速度是三项指标。真延迟受代理握手和测试站影响，只比较同一协议、同一节点、同一 IP、同一目标以及同一网络的样本，不用云端延迟替代运营商延迟，不用云端下载速度代表家宽下载速度。
- 可用 IP 下载档案沿用既有的 HK2-gRPC 测速模板；它代表这个云端测试路径，不意味着同一 IP 的所有协议或地区均有同样的速度。既有按模板匹配的广州 AB/BA 下载参考仍单独保存；须在实际执行下载的参考 agent 上也配置 sing-box。

## 启用和回退

1. 按现有发布流程应用增加 `measurement_engine` 和 `real_latency_ms` 的两列并升级新代码；不改原始 Ping 历史。云端安装并核验可执行文件，建议使用本轮检查过的 sing-box 1.14.9。
2. 云端 worker 和广州专用参考 agent 配置 `PROBE_KERNEL=sing-box`、`SING_BOX_BIN`。启动后先核对新记录、成功率和有效候选数，保持电信/联通探针开关关闭直至候选已填充。一般节点扫描的 XHTTP 仍明确走现有 Xray 适配（sing-box 1.14.9 无 XHTTP），需保留 Xray；CF 直连检测和现有 DNS 设置不改。
3. 核对两个 ISP 注册 ID、接口和 1800 秒间隔后，在 control 和 worker 设置 `PROBE_CLOUD_SPEED_ONLY=1`。确认各自经过至少两轮 30 分钟上报，仅对可用高速 IP 执行 Ping，不再领取 URLTest 或 AB/BA 下载任务。现有 DNS 依赖的轻量站点 HTTPS 健康检查不属于 IP 测速，保留以避免 DNS 证据失效。这个开关不改变家里云 Bowel 独立选路任务。停用家里云联通探针后，`PROBE_CLOUD_SPEED_ONLY=1` 只作用于主探针 ID；本机电信探针保持完整的延迟与 URLTest/下载任务，不受 1800 秒云速专用池限制。
4. 若候选池为空或速度样本过期，不让探针自动扫整个池。先关 `PROBE_CLOUD_SPEED_ONLY`，恢复探针之前的频率。若确实要恢复 Mihomo 内核，必须回退到仍包含 Mihomo 的上一版 worker 和相关测速探针，并还原其配置；新版不接受 `PROBE_KERNEL=mihomo`。保留测速记录和新增列。

## 内核边界

新版 Go worker 和探针不再嵌入或调用 Mihomo。默认用 sing-box，普通节点连通性扫描可以明确选用 Xray，XHTTP 也保留 Xray；云端下载及代理组延迟仍用 sing-box。未移除的 Mihomo 文本只用于识别虚拟网卡、兼容已有配置/订阅与独立的家里云 Bowel 接口，不能拿这些字符串判断 worker 是否仍链接 Mihomo。

真延迟参考：[v2rayN 源码](https://github.com/2dust/v2rayN/blob/master/v2rayN/ServiceLib/Handler/ConnectionHandler.cs#L75-L95)、[Mihomo v1.19.33 URLTest](https://github.com/MetaCubeX/mihomo/blob/v1.19.33/adapter/adapter.go#L191-L259)。

## gRPC 403 的诊断与复核

- sing-box 自身报告的 gRPC 传输 403 记为 `grpc_transport_forbidden`；测速目标直接返回非 204 则记为 `target_http_status`。传输 403 是「未能判定」，既不是 IP 已失效，也不是一次新成功。普通 IP 扫描保留这条诊断，但不覆盖既有可用证据、不把网段标为失效。云端下载档仍保存最近测速失败及原因，保留上次成功速度与时间，这次失败不满足运营商的高速资格。
- HTTP 204 首次请求与实际复用连接的耗时分别保存在 `first_http_ms` 和 `reused_http_ms`；没有成功或没有复用就不产生该字段的数值。原 `real_latency_ms` 仍按既有规则取两次有效测量的较小值，不改排名或 >5 MB/s 的门槛。
- 需要手动复核指定的 VLESS gRPC TLS 节点时，可从探针所在机器运行以下命令。只发送两次轻量 204 请求，不做下载；操作员显式选择 Xray，不按错误自动切换内核。节点内容通过 stdin 或本地文件读取，不放在命令参数或回显中。

```sh
XRAY_BIN=/path/to/xray latency-probe diagnose-urltest \
  -node-file /private/node.txt -ip 192.0.2.1 -core xray -target google
```

指定 `-core sing-box` 可用同样的入口、网卡和目标做对照；默认目标为 gstatic，指定 `-interface` 可绑定物理出口。JSON 包含实际内核、目标、两项延迟或失败阶段。复核结果不上报、不写速度档，不能用 Xray 结果满足 sing-box 高速候选资格。服务器安装、数据库增量字段和探针发版均需单独走发布流程。


对于 VLESS gRPC TLS，单个空的 `authority=` 当作未设置；拒绝非空值和重复参数。
默认测速只接受空模式或 `mode=gun`。显式选择 Xray 诊断时另支持 `mode=multi`，
不自动切换内核，也不把 multi 重试成 gun。CLI 以 JSON 返回配置失败类型：
`unsupported_core_transport` 表示所选内核不支持该模式，`invalid_node_config`
表示链接无效，`invalid_interface` 表示 Xray 网卡参数不可用。配置失败不产生延迟值；
传输层 403 另行记录，不把 IP 标为失效，也不作为新的测速成功结果。

## 本机 Xray 订阅初筛

`latency-probe screen-subscription -file - -interface <有线网卡名>` 从标准输入读 URI
订阅正文（逐行 URI 或整份 Base64），也可用 `-file <私有文件路径>`。请勿把订阅 URL、
令牌或节点链接放在命令参数里。通过 `XRAY_BIN` 指定本机 Xray 可执行文件。
本命令只测订阅内的原始地址，支持本订阅使用的 VMess WS TLS、VLESS gRPC TLS、
基础 Hysteria2 和 Shadowsocks 2022 AES-GCM；未实现的传输选项不会被当成可用配置。

所有节点使用同一个 gstatic HTTP 204 目标。输出按输入顺序编号，区分首请求及真正复用
连接后的延迟；未通过只是该次初筛结果。默认并行 3 个（可设 1 至 4），每节点最多 12 秒。
不输出地址、名称、连接凭据或订阅令牌；不测速下载、不做自动淘汰，也不改云端
sing-box 流程、定时任务、速度档、DNS 或运营商候选。
