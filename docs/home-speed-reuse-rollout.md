# 家里云复用 ip_list 下载速度

- 家里云继续只测 TLS/延迟、真实 HTTP 204 和同地区出口，不执行 4 MiB 下载。家里云把现任和同轮一个合格备选通过现有私网结果套接字交给中心；不新增公开监听，不传节点密钥。
- 中心仅允许指定的独立探针领取精确的候选对，保留中心快照、地区、黑名单、时限和用量检查。广州云必须另起下载专用进程，现有 ICMP 探针不改。下载采用原有 AB/BA（每任务四次 4 MiB），一个探针每日最多两个任务，总量上限 32 MiB，速率限制触发原有冷却。
- 为每组配置已核对的 probe ID、中心节点哈希和家里云模板指纹；VLESS gRPC 已记录 UDP packet-encoding 的已知差异，不影响本方案的 TCP HTTPS 下载。新鲜期限为六小时。非家庭线路的结果注明 external_reference，仅在本地真 204 次数一致、延迟相近时作为第二判断，至少快 50% 且达到 1 MiB/s 才能重排。任一条件不满足不改原排序；不放松 Bowel 的实际验活和失败回退。

## 单批上线顺序

1. 先完成 Go、Rust、Python 和隔离数据库验收。保留中心原运行版本、环境文件和家里云脚本哈希、不运行迁移。先以下载开关关闭部署中心；验证现有健康、DNS/发布文件与只读接口响应不变，未授权请求拒绝，授权空源正常。
2. 家里云只更新测量脚本、辅助脚本和现有结果 socket 的实例定义，保持 peer 约束；新增的测速接口凭据通过受限运行配置提供。只 reload systemd 配置，不重启 Bowel 或手工换路由。只读查验套接字返回的两地址均为当前主备且通过最新一轮本地检查。
3. 为广州下载专用 collector 配置独立的受限探针身份及 ens5；部署单次或常驻的 download-reference-only，不替换其 ICMP 进程。中心通过 HOME_SELECTOR_REFERENCE_PROBE_ID 与 HOME_SELECTOR_SPEED_MAPPING 成组绑定，最后开启 PREFERRED_DOWNLOAD_COMPARE；保持 PREFERRED_DOWNLOAD_UNICOM_CENTRAL 关闭。
4. 至少取得一组真实 AB/BA 完整样本，查只读 feed 中 carrier、配对、模板、样本时间及四次大小，等待自然一轮回读 central_speed_carrier，并核对零本地下载和 Bowel 生效或保留。只有数据实际用于排序，才记为联调完成。未获得证据、健康异常或被限制，先停广州 collector、关闭比较开关，随后按备份回退；不改 DNS、订阅和 Bowel 验活策略。
