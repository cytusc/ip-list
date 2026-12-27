# IP Guard

基于 **Next.js + shadcn/ui、Go、PostgreSQL、Redis** 的 IP 过滤配置管理系统。

支持管理员登录、节点管理、ASN 管理与地区拆分。连通性测试和 CF 优选的新检测仅使用 ASN 中已勾选地区的 IPv4 网段。

使用官方 sing-box 进行代理连通性与下载测速；XHTTP 继续走 Xray。尚未实现规则下发或流量过滤，节点启用状态不表示在线状态。

测量只替换实际拨号 IP，保留原节点的 TLS SNI、WS/HTTPUpgrade Host、路径和 gRPC service name。代理测速使用独立、经认证的回环 SOCKS，不改系统代理。

## 筛选可用 IP

1. 在节点页选择「导入 VLESS 节点」，每行一条链接，支持 HTTPUpgrade、XHTTP、gRPC、WS 和 TCP。
2. 配置要测试的 IPv4 网段。
3. 打开「连通性测试」，选择节点和网段，开始测试。系统逐个替换节点服务器地址为网段 IP，保留端口、UUID、SNI、Host 和传输参数。
4. 通过代理内核访问检测网址。云端默认探测固定 HTTPS 目标并要求 HTTP 204；自定义连通性网址保留任意收到 HTTP 响应即视为可达。连接失败或超时记为失败。

项目仅处理 IPv4 目标。配置、黑名单、扫描、Ping 候选池、节点连通性测试和延迟探针均只接受原生 IPv4 地址。DNS 同步只管理 A 记录，保留其他类型的远端记录和历史数据。

后台 Ping 最多同时扫描 60 批，每批最多 4096 个 IPv4 地址，批内最多 64 个 Ping 并发。响应地址记录到 PostgreSQL 的 `asn_ping_candidates`，仅作辅助观测。节点连通性测试覆盖所选 ASN 地区范围内未拉黑的全部 IPv4，不要求 Ping 响应或等待 Ping 批次完成；并发固定为 300，单 IP 默认超时 5 秒。节点测通后批量写入 `node_ip_pool`，可用 IP 列表随即显示结果。节点测试失败只记入任务历史。

支持停止和刷新恢复节点测试，扫描轮次没有总时限，任务快照保存在 Redis 中 24 小时。Ping 每 7 天轮转，中断批次 3 分钟后可重新领取。升级时运行 `npm run db:init` 更新可用列表视图。

检测任务只解析和校验一次节点链接，各 IP 使用独立代理实例。工作协程按实际 IP 数量限制，结果采用有界缓冲和预分配内存。Redis 每秒检查停止请求并续租；进度变化时保存快照，无变化时每 10 秒更新心跳，结束时保存最终结果。

已有安装更新后执行 `npm run db:init`，保留已有配置并创建可用 IP 结果表。

## 可用 IP 列表

连通性测试仅使用已启用的 VLESS / Trojan gRPC 样本，所有协议共用一个 IP 池。在「可用 IP」仍可按已配置的协议筛选，并为所有已启用节点生成链接，新增其他协议节点无需重新扫描。检测延迟来自最近一次成功检测的样本节点。支持 IP / ASN / 服务商搜索、协议筛选、分页和复制，页面每 10 秒刷新。

可用 IP 列表、数量、筛选及链接生成不依赖 DNS 开关或同步历史。普通地区 DNS 直接读取可用 IP 列表快照，复用列表 P95 平均延迟和已有下载测速结果，按列表地区及数量上限生成解析计划，不再从另一张连通性证据表筛选候选或按协议二次准入。网站回源复用跨地区探针对应业务 URL 的近期真实 HTTPS 结果。

每轮结束后将 gRPC / IP 的最新状态保存到 PostgreSQL；复测失败时该 IP 对所有协议失效，未检测地址保留原状态。停止时只保存已完成结果。修改、停用或删除样本节点后，缺少当前有效样本配置的结果会失效，需要使用其他 gRPC 样本重新检测；生成链接时使用当前启用节点的配置，保留认证、端口、SNI、Host 和传输参数。

列表通过 IPPure 基础信息接口异步查询当前页 IP 的归属地，展示国家或地区、国旗及省市信息。成功结果在 Redis 缓存 24 小时，失败缓存 1 分钟；查询失败显示「未知归属地」，不影响列表和节点链接。

## 域名解析（华为云 / Cloudflare）

支持将可用 IPv4 按 ISO 国家或地区代码发布到所选 DNS 服务商的公网 DNS A 记录，例如 `hk.9929.kdns.fr`、`jp.9929.kdns.fr`、`sg.9929.kdns.fr`；首次发现新地区会自动新增记录。默认使用 Cloudflare 托管的 `9929.kdns.fr`，也可以切换为华为云 DNS。

1. 在「域名解析」选择 DNS 服务商。Cloudflare 域必须已在该账号下处于 active 状态；华为云域必须已在华为云公网 DNS 托管。同步域名可以是具体的 zone（如 `9929.kdns.fr`），也可以是 zone 下的命名空间（如 `dns.example.com`），Cloudflare provider 会向上查找最近的 active zone。
2. Cloudflare：在 Go worker 与 Rust 控制面共用的环境变量中配置 `CLOUDFLARE_API_TOKEN`（权限 `Zone:Read` + `DNS:Edit`），或同时配置 `CLOUDFLARE_EMAIL` 和 `CLOUDFLARE_API_KEY`（Global API Key）。华为云：配置 `HUAWEICLOUD_SDK_AK`、`HUAWEICLOUD_SDK_SK`，IAM 用户需要域名查询、记录查询/创建/修改/删除权限；区域默认 `cn-north-4`，可用 `HUAWEICLOUD_DNS_REGION` 修改，`HUAWEICLOUD_PROJECT_ID` 可选。密钥不会发送给浏览器。
3. 升级后执行 `npm run db:init` 创建 DNS 配置和历史表，重新构建并重启 `ip-list-worker` 与 `ip-list-web`。
4. 打开「域名解析」，默认域名 `9929.kdns.fr`、Cloudflare provider、TTL 300 秒、每个托管 A 记录每条线路最多 5 个不同 IPv4。保存后点击「预览」检查，再「立即同步」或开启「定时同步」。定时同步默认关闭。

默认每 300 秒同步一次。普通地区子域名按可用 IP 列表地区归组，延迟使用列表同口径的 P95 平均延迟：最近 16 分钟所有启用探针的成功采样，按延迟升序保留前 95%（向上取整）后求平均。每地区以最低 P95 平均延迟为基准，亚洲和大洋洲允许加 10ms，其他地区加 20ms；下载测速须最近一次成功，新加坡 ≥3 MiB/s，其他地区 ≥5 MiB/s，失败时不使用历史成功速度准入。测速优先使用 Cloudflare 下载源，主源不足时使用 DataPacket 备用源并保留较快结果。缺少 P95 或测速结果时暂不新增，无健康替代 IP 时保留原解析。每个托管 A 记录/线路有 1 个合格候选即可发布，上限是 min(max_ips, 5)，不是必须凑齐的数量。少于上限时本轮合格 IP 优先写入；未确认失效的旧 IP 只填剩余容量，超出上限时按确定性顺序只保留能容纳的部分，明确失效的旧 IP 在有健康替代时移除。没有可安全变更的地址或无法保留原设置时保留原解析。仅在已通过原有准入的候选中优选：香港记录按 Gomami、DMIT、腾讯、ISIF、阿里、其他；日本和新加坡记录按 xTom、腾讯、Gomami、DMIT、ISIF、阿里、其他。同级按原延迟与 IP 规则。跨区兜底不改变原来源池，按目的记录的偏好挑选；其他地区（包括借用香港、日本的兜底）仍按原延迟顺序。优先级选择地址集合，不保证递归 DNS 回答的排列。列表已有地区时直接复用，只有列表缺少地区时才读取已有地区缓存。同步只读取已有检测结果，不等待探针在线，也不重复执行测速或节点连通性检测；不再叠加后台全协议复查门槛，仍排除已有连通性结果失效、证书无效或被屏蔽的 IP。

`url` 子域名复用至少两个地区探针对业务 URL 的持续 HTTPS 验证，先确认可访问，再按 HTTPS 延迟筛选，每条线路最多发布五个稳定 IP，按原延迟决定三地名额，再在同地区选服务商，不要求下载测速。更换业务 URL 后需要积累该 URL 的新样本，不能借用其他 URL 的检测结果。具体准入与退出规则见「网站优选解析」。所有子域名没有合格替代 IP 时均保留已有解析。只有 1 个合格 IP 也可发布。旧地址保护时未确认失效的成员只在剩余容量内保留，明确失效（黑名单、本用途证书失败或带健康对照的持续 HTTPS 失败）且有健康替代时移除。

连通性扫描保留原节点 SNI/Host 和认证信息，以候选 IP 进行真实代理 URL 测试及证书验证。该结果代表扫描节点配置可用。独立后台健康检测仍保留，但不阻塞 DNS 同步。同步单轮预算为一分钟，只批量读取列表地区与已有定位缓存，不在同步期间请求外部定位服务。独立后台优先补齐 URL 候选，再按最早查询时间分批补齐列表中地区缺失的候选，每批最多 64 个、8 个并发；成功缓存 24 小时，失败或无多数一致结果五分钟后重试。未知地区不新增解析，已有解析继续保留；云端 API 失败会记录错误，后续同步重新核对。

每次入口复查只更新 `ip_health_recovery` 中的最新状态与连续恢复轮次，不再保留逐次检查副本，重启不会清空隔离记录。只覆盖已导入的受支持加速节点，不检测 Hy2、TUIC、Reality 或直连 TCP，也不覆盖尚不能导入的 SS-WS。

华为云与 Cloudflare 模式只接管各国家/地区缩写的全网默认 A 记录（包括已有的 `us.9929.kdns.fr`），保留其他线路及其他子域名，Cloudflare 额外保留 apex、`cdn.` 这类非国家子域不动。短暂丢包或采样不足的 IP 不会新增，已在解析中的待确认 IP 暂时保留；同一记录没有健康替代 IP 时保留原解析，等待恢复或人工核查。同名多条权重记录、CNAME 冲突或云端非正常状态会显示原因并跳过。停止定时同步保留已有解析。

任务在后台运行，页面展示云端/计划 IP、筛选原因、已提交操作及最近 10 次任务，数据库保留最近 100 次。同步前重新核对目标记录，发现期间发生的人工修改会跳过并等待下一轮；云端接口不支持条件更新，仍应避免同时手动修改同一记录。写入成功后需要等待云端处理及 DNS 缓存过期。预览不修改云端 DNS。



## 本机延迟探针

常驻探针按配置间隔在本机执行 ICMP 或 TCP 检测，每轮原子落盘，每 60 秒合并上报，每批最多 5000 条，保留逐条采样时间。上传失败每 15 秒重试，重启后先恢复积压，服务端只接收 24 小时内的数据。首次启动需要联网鉴权，之后与网站检测共用任务刷新，网络故障期间最多沿用 15 分钟的内存任务，收到 4xx 任务响应即停止沿用。心跳、网站 HTTPS 和有租约的 URLTest 独立运行，`-once` 仍立即上报。

URLTest 结果提交遇到超时、EOF 或 HTTP 5xx 时，在三分钟租约剩余时间足够的情况下，间隔 1 秒、2 秒最多补传两次。补传复用内存中的原批号和样本，不重新领取或测速。HTTP 4xx 停止补传。进程重启后未提交的 URLTest 结果不保留。

打开「延迟探针」创建探针，填写显示名称（例如「在线服务器」）、检测间隔、单 IP 超时、并发数和可选的出口网卡。部署密钥在服务器使用 AES-256-GCM 加密保存，刷新或重新登录后仍可直接复制原部署命令。只有手动重新生成密钥才会使旧密钥失效。探针在「可用 IP」页显示各探针最近的 ICMP 延迟，点击名称查看最近 1 到 24 小时的历史曲线。最近 2 小时保留原始采样，较早历史按 15 分钟汇总并保留 24 小时。DNS 延迟与连续失败判断始终使用原始采样，汇总保留真实采样数、成功数、成功延迟总和及最低/最高延迟；图表据此加权统计，包含汇总数据时不提供无法精确还原的 P95 和相邻抖动。后台每分钟分批压缩与清理，包括停用探针的数据；每批汇总与删除在同一事务中完成，迟到上报追加到相应汇总。

已配置探针以列表展示，点击「编辑」配置系统和密钥，再在列表点击「一键部署」复制命令到被测电脑运行。直接下载预编译二进制，无需 Go、Node 或项目源码；也可在编辑弹窗直接下载 x64 / ARM64 程序。部署系统也会保存。旧版探针首次鉴权成功后自动补存原密钥，或在编辑中填写原密钥并保存，无需重新生成。

- macOS：安装到 `~/Library/Application Support/ip-list-probe`，通过 LaunchAgent 在登录后自动运行，日志位于该目录 `probe.log`。
- Linux：使用 sudo 安装到 `/opt/ip-list-probe`，注册 systemd 服务 `ip-list-probe`。需要 curl、系统 ping 和 systemd；日志 `journalctl -u ip-list-probe -f`。
- Windows：PowerShell 下载到 `%LOCALAPPDATA%\ip-list-probe`，使用当前用户的计划任务在登录后运行。
  若当前用户无权注册计划任务，可在确认没有其他启动项后，把 `scripts/latency-probe/watch-user.ps1` 放到探针安装目录，使用当前用户的启动文件夹快捷方式运行 `powershell.exe -NoProfile -File "<安装目录>\watch-user.ps1"`。该脚本在登录后守护单个实例，退出 60 秒后重启，日志在 `supervisor.log` 和 `probe-live.log`。切回计划任务前，删除此快捷方式，按日志中的 PID 先停止守护进程再停止探针。
  优选 URLTest 还需要 sing-box。可设置 `SING_BOX_BIN` 指向程序，或将其放入 `PATH`。使用上述守护脚本时，也可将可信的 `sing-box.exe` 放在探针安装目录。`-check` 只验证连接、鉴权和测量环境，恢复后还应检查服务端收到的实际配对数与 HTTP 204 建档结果。

每台电脑安装一个探针，重复安装会更新该电脑的配置。配置文件只允许当前用户读取（Linux 为 root），密钥不放在后台进程参数或下载链接中。安装前会校验站点连接、密钥、系统 ping 和物理出口网卡，失败时保留原安装。手动运行支持 `-server`、`-token`、`-tls-pin` 或 `-config config.json`；`-check` 检查连接、鉴权和物理出口后退出。

服务器需配置固定的 `PROBE_CREDENTIAL_KEY`（用 `openssl rand -base64 32` 生成），与数据库分开保管并备份。更换或丢失此配置会使已保存的部署密钥无法解密；请勿随服务重启重新生成。升级后执行 `npm run db:init` 添加密文及系统配置列。

站点发布时先运行 `npm run probe:build`（服务器需要 Go），生成六个平台的静态二进制到 `bin/latency-probe`，再构建并重启 Web。下载入口 `/probe-downloads/` 只提供固定白名单中的公共安装文件，不包含探针密钥。自签证书站点在 Web 服务环境配置 `PROBE_TLS_PIN` 为 TLS 证书公钥的 SHA-256 base64 指纹，部署命令、下载和探针请求都会校验此公钥；证书公钥变更后需重新部署探针。公有 CA 证书可不设置，使用系统证书校验。

探针仅测量 IPv4：macOS/Linux 使用系统 `ping`，Windows 使用官方 ICMP API `IcmpSendEcho2Ex`，测量电脑到目标 IP 的往返时间，不经过 HTTP/SOCKS 代理。探针会绑定物理网卡（macOS `ping -b`，Linux `ping -I`，Windows ICMP API 指定该网卡源地址）。网卡留空时自动选择唯一已连接且有 IPv4 的非隧道网卡；多个候选、无可用网卡或指定虚拟隧道时停止本轮检测并记录错误，不回退到默认路由。macOS 例如 `en0`，Linux 例如 `eth0`；Windows 的源地址绑定不能保证绕过所有第三方 VPN/TUN，请关闭 TUN 或为检测目标配置直连规则。日志会输出实际选择的网卡、源地址和检测方式。Windows 本机 API、网卡或资源错误会记录具体错误并跳过上报，不记为目标 IP 不可达；真实超时或远端不可达仍会上报失败。探针需要能访问站点 HTTPS 地址；ICMP 超时可能是目标或网络屏蔽了 ICMP，不代表代理连接一定不可用。服务端使用 SHA-256 哈希验证 Bearer 密钥，并加密保存可恢复的部署密钥；只有已登录管理员可读取部署配置，列表及探针接口不返回密钥；上报只接受当前可用且未列入黑名单的 IPv4。数据库升级需执行 `npm run db:init`，再重启 `ip-list-worker`。

### VLESS gRPC 和 VMess WS 优选 IP

#### 在线自动测速

在 worker 的 `/etc/ip-list.env` 中按 `.env.example` 设置 `URLTEST_NODES`，用大写国家代码映射已购节点的 TLS SNI，必须包含 `HK`。模板取自 `node_proxy_samples` 中启用的 VLESS gRPC TLS 样本。确认 `PING_TIER_SECONDARY_PROBE_ID` 为本机电信（必填），`PING_TIER_PRIMARY_PROBE_ID` 为家里云联通（可选；留空即单探针模式，仅维护电信线路）。非空时两个 ID 必须不同。仅使用可信探针，配置的探针都会通过 HTTPS 收到含凭据的完整节点链接。配置缺失时停止派发，查询返回 503。

在仅供 worker 读取的环境文件中设置 `URLTEST_VMESS_NODES`，用大写国家代码映射完整 `vmess://` 分享链接，必须包含 `HK`。使用 WS + TLS 模板，保留 Host、SNI 和路径。文件权限设为 `0600`。模板应使用固定地址和名称，避免入口轮换导致历史测量失效。两个协议独立派单、上报和排名。VMess 三轮至少两轮有效，按绝对差值取中间一对，两轮时取较大差值。

升级前备份数据库并停旧 worker，再用新版本运行 `ipguard-worker -init` 并启动新 worker。迁移会删除 `latency_probe_rollups.id` 及对应的自增序列和主键索引，保留原有五列唯一约束和汇总数据。旧版历史压缩依赖该列，回退旧二进制前须恢复该列。两条线路都要升级到 `npm run probe:build` 生成的 Go 探针，使用 HTTPS 地址并以常驻模式运行。新版探针每批最多 4 个任务并发执行，租约 3 分钟。旧探针每批最多 16 个任务，不生成新档案。

新版探针用 `quality=pool` 每批领取最多 4 个服务器确认在线的公网 IPv4，按地区匹配协议模板，排除黑名单，优先为已发布入口补档。上报时再次检查入口、模板和批次。实际连接使用入口 IP，保留模板的 Host、SNI 和协议参数。显式 `quality=entry` 仍可通过 `URLTEST_QUALITY_ENTRY` 指定单个入口。

同一探针对某个 IP 已有通过 HTTP 204 验证的质量档案后，常规 ICMP 列表跳过该 IP。其他线路、协议或节点配置缺少有效档案时，仍分别领取配对任务。已验证档案长期保留，仅手动复评时再次测量同一配置的延迟。TCP、网站 HTTPS 和独立下载任务保持各自用途。

旧探针的普通任务沿用三轮逻辑，同一探针、协议、地区、IP 和配置下，普通成功结果 20 小时后刷新，失败 6 小时后重试。3 分钟租约过期后仍复用未到刷新时间的结果。旧上报仍接收，但只有数字延迟不能证明 HTTP 204，也不参与新排名。两种模式均排除黑名单、已退出可用池和模板不匹配的结果。

入口质量按探针、协议、IP、节点配置哈希分别建档。每次采五轮，Ping 失败时跳过该轮 URLTest。新版在线探针通过该代理请求 `https://www.google.com/generate_204`，不跟随跳转，只接受实际响应 204。至少三组有效配对即保存，分别对 Ping、URLTest、每轮绝对差取中位数和最近秩 P95（三至五个有效值时为最大值）；成功率的分母始终为五轮。下载独立进行，每份档案最多三次，每次最多 32 MiB，取成功下载的中位数，全部失败时网速为空。网速仅作质量展示，不改变 DNS 门槛和优选排序。

探针在两种协议均无待领取的建档任务时，通知独立协程通过 `quality=pool&speed=only` 领取下载任务，建档循环不等待下载完成。已建档、下载成功数为零、无新版下载诊断且未请求复评时，两个探针和两种协议串行领取，每条档案只自动领取一次。补测只更新网速和下载成功数，保留配对、延迟及原采样时间。领取后中断也不会自动重试。

下载优先使用 Cloudflare，失败后 DataPacket 只使用本轮剩余字节额度。探针进程按源处理 HTTP 429，按 Retry-After 冷却，缺省为 5 分钟。`last_quality_attempt.attempts` 记录来源、HTTP 状态、读取字节及错误类别，补测时间为 `speed_reported_at`。

两张测速结果表的 `last_quality_attempt` 记录最近一次建档回报时间、配对数、下载成功数及失败轮数。`probe` 表示本机或初始化错误，`no_reply` 表示 Ping 未成功，`urltest` 表示 Ping 成功后 URLTest 失败。旧探针的 `failures` 为空。零配对且明确无本机错误时，距领取满 6 小时后再试，其他未达标任务仍等 30 分钟。先升级服务端，再升级探针。

用 `psql -f scripts/urltest-leases.sql` 按协议、地区和探针统计池内租约。`active` 为有效租约，`expired_reusable` 为普通结果仍在复用期，`expired_unreported` 和 `expired_stale` 分别表示过期未回报和旧结果已过刷新期。实际可领取量还受节点配置、黑名单和档案约束。

优选接口的 `quality[IP][telecom|unicom]` 用 `online` 表示服务器确认的共用入口连通性，`server_checked_at` 为通过检查的时间。只有 15 分钟内通过当前完整样本集检查并满足恢复条件的入口才可入选。离线或检查过期时退出排名，恢复后复用原档案。该状态不保证各运营商实时可达。

服务器每 3 分钟安排一轮节点复查，网站 HTTPS 检查保持独立的 5 分钟周期。轻量预检每轮最多 120 个 IP、12 个并发、25 秒，按订阅在用、当前配置已通过 HTTP 204、下载达标和其余入口分组，目标间隔依次为 3、6、45 和 120 分钟。实际间隔受预算和排队影响。`node_screen` 记录单样本预检数量，只影响调度。`node_recheck` 记录完整复查，优先在用入口和已通过检查、需要连续恢复的候选，同时保留 DNS 地区优先和全池轮转。预检结果只存在于 worker 内存中，不能更新健康时间或发布资格。

档案的 `measured_at` 保留实际采样时间。为兼容已有客户端，当前模板的档案继续返回 `fresh=true`，不再因时间失效。排名仍要求 `http_204_verified`，由 `route_quality.http_204_at` 与采样时间核对。默认排序分数越低越好，计算方式为 URLTest P95 + 绝对差 P95 + Ping P95 / 4 + 每轮失败 100 ms。

需要手动复评时，数据库管理员按 `probe_id`、`protocol`、`ip`、`node_hash` 定位单条 `route_quality` 记录，将 `recheck_requested` 设为 `true`。配对不足时保留旧档案和复评请求。配对达标即更新延迟并清除标记，保留已有有效网速。

请求 `GET /api/available-ips/preferred` 获取全部已配置地区，或用 `?country=GB` 查询单个地区。每个地区和协议分别返回 `telecom` 和 `unicom` 两个数组，每个数组最多一个 IPv4。同分时取 IP 字符串字典序最小者。两家可选中相同或不同的 IP。未配置的地区返回 `countries.HK` 和 `fallback=true`。没有有效候选的运营商返回空数组。查询只读，不触发现场测速或 DNS 更新。

默认 `protocol=vless`，查询 VMess 可用 `?protocol=vmess&country=HK`。响应中的 `protocol` 标明结果来源。网页登录会话仍可使用。脚本可通过 HTTPS 携带独立的 `Authorization: Bearer <token>` 请求头，仅授权此 GET 接口。用 `openssl rand -hex 32` 生成随机密钥，在 `/etc/ip-list.env` 设置 `PREFERRED_IP_TOKEN` 并重启 `ip-list-web`。更换令牌或清空后重启即可轮换或撤销。未设置、少于 32 个字符或含空格及非可见 ASCII 字符时禁用令牌鉴权。显式提供无效令牌返回 401，即使同时存在有效会话。不要将密钥放入 URL。

```sh
curl -fsS -H "Authorization: Bearer $PREFERRED_IP_TOKEN" "$APP_ORIGIN/api/available-ips/preferred?country=HK"
```

#### 可用入口归档

在应用数据库中以表所有者执行 `psql -X -v ON_ERROR_STOP=1 -f scripts/archive-entries.sql`。脚本按执行时的可用 IPv4 快照更新 `entry_inventory`，跳过黑名单和无检查时间的入口，离开可用列表时记录 `inactive_at`，恢复后清空该标记。无地区模板的入口也有基础档案。`first_seen_at` 为首次归档时间。

`entry_observations` 保留两张普通测速表中已有回报的成功和失败样本，按入口、地区、探针、协议、模板、测量时间去重。统计时限定当前模板、活跃入口及所需时间窗口。按小时执行只能保存执行时仍可见的结果，间隔内被覆盖的测量无法回溯。脚本不派发探测，不写入 `route_quality`，不改变在线优选。历史样本不会自动清理。

#### 五地区优选订阅定时更新

`scripts/sync_preferred.py` 只处理香港、英国、新加坡、日本、美国五个名称以「优选」结尾的指定本地订阅。出站写入前，使用 `?check_ip=地址&check_ip=地址` 对本地排名、家里云候选和旧入口定向核验中心黑名单（每批最多 64 个）。排名或家里云缺失时，仅保留已确认不在黑名单的旧入口；黑名单核验本身不可用时不发布未经核验的变更。被拒线路没有替补时，有同协议的可用模板则在新内容中省略该线路，否则暂缓该区，不表示撤下上游旧入口。其他地区照常处理。脚本默认预演，传 `--apply` 才会写入并回读。

将 `scripts/sync_preferred.py` 和 `scripts/read_preferred_local.py` 安装到 `/usr/local/lib/ip-list-preferred/`，目录和文件由 root 管理。将 `scripts/systemd/ip-list-preferred.service` 与 `scripts/systemd/ip-list-preferred.timer` 安装到 `/etc/systemd/system/`。在权限为 `0600` 的 `/etc/ip-list-preferred.env` 中设置 `SUB_STORE_API` 和与本机网关一致的 `PREFERRED_IP_TOKEN`。同机模式也需要该只读令牌做回退及写前安全核验，不向动态用户传递 worker 内部凭据。

与生产服务同机时可安装 `scripts/systemd/ip-list-preferred-local.conf` 到 `/etc/systemd/system/ip-list-preferred.service.d/`。预读取进程只把排名结果交给动态用户，任务结束后清除排名文件。更新这些脚本与单元后，先关闭定时写入做预演，确认黑名单只读接口可用后，再恢复原有定时计划。

同步将已回读的地区及尚未确认的地区原子记入 `/run/ip-list-preferred-nodes.json`（root:ipguard，0640）。例如 A 已回读成功、B 写入不确定，A 仍可见，B 标为未完成核验；不会把上次全量快照冒充本次结果。该记录反映订阅配置，不代表客户端实时流量。

#### 家里云额外候选（默认关闭）

只有运营者明确授权测量的网段才能填入服务端 `HOME_SELECTOR_CIDRS`（IPv4 CIDR，逗号或空格分隔）。不能把整家服务商的 ASN 当作授权。配置独立的 `HOME_SELECTOR_TOKEN` 后，`GET /api/home-selector/candidates` 仅返回近 24 小时可用池内、地区匹配且不在黑名单的入口，每区最多 2 个，不返回节点凭据。

家里云可在权限 `0600` 的 `/etc/ip-selector-candidates.env` 设置 `IP_SELECTOR_CANDIDATE_URL=https://<控制站点>/api/home-selector/candidates` 与对应的 `IP_SELECTOR_CANDIDATE_TOKEN`。两项都未配置时，不发起额外请求；候选响应过期或拉取失败时，不引入额外 IP。候选使用本机现有模板并保留严格 TLS，只在独立测量中通过真实 HTTP 204 和出口地区检查后才可选入联通配置，不进入普通离线备用池。

#### 手动复核

在实际使用节点的网络上运行。`node.txt` 放一条 VLESS gRPC 或 VMess WS TLS 分享链接，`ips.txt` 每行放一个候选 IPv4。

```sh
go -C backend run ./cmd/latency-probe select-urltest -node-file ../node.txt -ip-file ../ips.txt -country HK
```

每个 IP 在同一物理网卡上配对测三轮 ICMP Ping 和 HTTP 204 URLTest。三轮共用该 IP 的代理实例，允许复用 gRPC 连接。手动命令使用 `http://cp.cloudflare.com/generate_204`，与在线 HTTPS 采样的数字不能直接混算，也不当作冷连接样本。连接地址替换为候选 IP，TLS SNI 和 gRPC 服务名沿用分享链接。存在多个物理网卡时用 `-interface` 指定出口。

电信和联通分别运行，每批用 `-country` 标记地区。跳过失败的样本，按有效配对的绝对差值取中间一组（两组时取较大差值）。VMess 默认至少需要两组有效配对。命令行输出该线路的候选明细，按 URLTest 延迟排序，供手动复核。

CSV 包含代表配对的两个延迟、差值和有效配对数。加 `-all` 可查看所有测得有效配对的 IP 及其差值。

## 每日维护

数据库每日维护使用 `scripts/daily-maintenance.sh` 和 `scripts/systemd/ip-list-daily-maintenance.*`。将脚本安装到 `/usr/local/sbin/ip-list-daily-maintenance`（0755），单元安装到 `/etc/systemd/system/`，执行 `systemctl daemon-reload && systemctl enable --now ip-list-daily-maintenance.timer`。服务以 postgres 用户连接本机 ipguard 数据库，需要 PostgreSQL contrib 中的 pgstattuple 扩展。

每天北京时间 05:00 清理超过 24 小时的已结束或中断扫描记录、超过 24 小时的探针采样及汇总，DNS 同步日志保留最近 20 次，然后执行 VACUUM/ANALYZE。当前 IP 池、配置和活跃扫描保留。大表本体超过 64 MB 且空闲比例达到 50% 时，逐表检查空间后执行 VACUUM FULL，不生成数据库备份。获取表锁超过 2 秒则失败退出，单条语句最多 120 秒。停机错过维护时间后会补执行，日志可通过 `journalctl -u ip-list-daily-maintenance` 查看。

旧网段管理、定时扫描和手动巡检已下线。发布会停用 `ip-list-daily-scan.timer`，不删除旧网段、现有 IP 池、检测记录或 DNS 配置。

连通性测试和 CF 优选仍可手动选择 ASN 网段做单次全量或增量检测。增量模式跳过已检测地址（含失败结果）；需要复测时选择全量。API 请求使用 `cidrs` 而非 `network_ids`。

## ASN 管理

「ASN 管理」添加 ASN 号（例如 `AS906`）后自动调用 RIPEstat：`as-overview` 获取持有者与宣告状态，`whois` 读取登记机构和注册日期，`announced-prefixes` 获取宣告前缀并只保留 IPv4。随后按 MaxMind GeoLite 的网段归属把前缀拆分为地区卡片；同一 `/12` 的归属数据缓存 7 天，重复同步不必重新请求。

详情页显示 ASN 概况、IPv4 前缀数、地址总数和地区数量，并按地区卡片列出对应的 IPv4 网段和城市，可复制单个网段、单个地区或全部网段。添加是同步完成的：首次同步通常需要几秒，前缀较多的 ASN 可能十几秒；失败会保留 ASN 记录并显示原因，可稍后点击同步重试。

地区来自 MaxMind 的网段级归属，仅保留 IPv4；一个网段可能跨多个国家或城市，卡片展示覆盖地址最多的地区，不代表单个 IP 的精确归属。地址总数按去重后的容量统计，父子网段重叠不会重复计数。升级后执行 `npm run db:init` 创建 `asns`、`asn_prefixes`、`asn_region_scan_chunks`、`asn_region_scan_state` 和 `ip_block_locations` 表，并重新构建 `control` 与前端。

在 ASN 的「地区配置」中勾选国家/地区后，后台只从对应的 IPv4 前缀生成分片，每批最多 4096 个地址。连通性测试优先覆盖未扫描分片，仍排除手工黑名单；完整覆盖的分片 7 天后可复测。只有未跳过任何待测地址且探测全部结束才记录覆盖进度，中断不算完成。取消勾选影响尚未开始的批次，正在执行的批次可手动停止。CF 不参与后台轮转，仍从同一份 ASN 网段手动选择。

ASN 节点批次独立排队，优先补齐未完成全量验证的分片，包括历史被 Ping 筛选跳过的分片；已完成分片每 7 天复测。Ping 完成时间和响应数量不限制节点扫描。

## 本地启动

需要 Node.js 22+、Go 1.26+、Rust 1.90+（MSVC toolchain）、Docker Compose；也可以直接使用已有 PostgreSQL 17+ 和 Redis 7+。

```sh
cp .env.example .env
# 编辑 .env：设置 ADMIN_PASSWORD（至少 12 个字符），并生成 CONTROL_INTERNAL_TOKEN
# openssl rand -hex 32
docker compose up -d --wait
npm ci
npm run db:init
```

常驻进程只有两个：Rust 控制面（静态页面、登录会话、全部 `/api`）和 Go worker（代理内核扫描/维护、环回内部接口）。开发时分别在三个终端启动：

```sh
npm run worker:dev   # 127.0.0.1:8082；启动前先 npm run db:init
npm run control:build && CONTROL_ADDR=127.0.0.1:8088 WEB_DIR=out WORKER_URL=http://127.0.0.1:8082 ./backend/rust/target/release/control
npm run dev          # Next.js 3000，/api 重写到 Rust 8088
```

也可以直接 `npm run build && npm start`：`start` 通过 `scripts/run-control.mjs` 启动 Rust 控制面并托管 `out/`，不再需要 Node 进程。访问 http://localhost:3000，使用 `.env` 的 `ADMIN_USERNAME` 和 `ADMIN_PASSWORD` 登录。

Go worker 与 Rust 控制面都会读取根目录 `.env`；Next.js 自动读取该文件。生产环境由 systemd `EnvironmentFile` 注入，已有变量优先，不会被 `.env` 覆盖。初始化后可从 `.env` 移除 `ADMIN_PASSWORD`，除非需要再次执行初始化。`CONTROL_INTERNAL_TOKEN` 必须由 Rust 与 Go worker 共享，不能暴露给浏览器。

## 结构和所用库

更完整的进程拓扑、A/B/C 边界和验证命令见 [Rust 混编改造说明](docs/architecture-rust.md)。

- `src/app`：Next.js 静态导出页面；浏览器直接访问 `/api`，由 Rust 控制面提供。
- `src/components/ui`：shadcn/ui 原生组件，交互基于 Radix UI。
- `backend/cmd/worker`：Go 数据面 worker，独占 sing-box/Xray 扫描、证书复查、健康复查、测速、DNS 同步与维护协程；额外提供环回内部接口。
- `backend/internal/ipguard`：Go 业务实现、`engine_jobs` 队列与 schema；`ipguard-worker -init` 负责数据库初始化。
- `backend/rust/control`：Rust 控制面，负责静态页面、bcrypt 登录、Redis 会话、原生 CRUD/聚合/DNS/扫描/探针接口以及内部断言。
- `backend/rust/latency-probe`：Rust 延迟探针（ICMP/TCP、物理网卡绑定、TLS pin）。

可用 IP 页和 DNS 同步共用双探针分级。`PING_TIER_PRIMARY_PROBE_ID`（家里云联通，可留空）和 `PING_TIER_SECONDARY_PROBE_ID`（本机电信，必填）绑定两台不同的 ICMP 探针，控制端和 worker 使用同一配置；留空主探针 ID 时只使用电信探针，`scripts/sync_preferred.py` 也只输出电信条目并移除旧联通条目。两条线路的最新有效样本均达到 IP 所在地区的延迟阈值时进入 T1。资格按 IP 和探针对保存。入选后，单线可达、延迟超标、探针离线或样本过期均保留 T1。只有两条线路的最新有效样本均明确失败才退出，重新入选仍需双线达标。未入选的 IP 可在达标的运营商线路进入 T2。DNS 发布另需通过节点或网站的健康检查。

先升级控制端和 worker，再更新探针。发布包中的 Go 探针按轮分批上报，失败批次保留在配置文件目录（无配置文件时为用户缓存目录），重启后继续补传。原始样本超过 24 小时不再写入。

华为云线路解析：策略选择 `huawei`，托管域名填 `cdn.951106.xyz`，生成 `hk.cdn.951106.xyz` 等国家/地区子域名，网站优选生成 `url.cdn.951106.xyz`。默认线路从 T1 中最多选 5 个 IP，默认、电信、联通三条线路均尊重更低的每组设置；T2 仅在达标的联通（主探针）或电信（次探针）线路发布，不新增移动线路，不跨国家为 T2 补位。URL 仍需通过原有真实 HTTPS 准入，华为云不再使用缺少 T1 时放宽到单侧任意延迟的旧 URL 回退。同步分别核对每条线路的快照、状态及 CNAME 冲突，无健康替代时保留原解析。默认线路不是实时故障转移：已有电信/联通记录不会因 IP 不通自动改答默认记录。`credentials.csv` 中的 `Access Key Id`、`Secret Access Key` 分别对应 worker 环境变量 `HUAWEICLOUD_SDK_AK`、`HUAWEICLOUD_SDK_SK`；密钥不写入策略和代码。Cloudflare 仍仅管理默认线路。
- `src/app/api` 已移除；`/api` 由 Rust 控制面负责，手工测速转发到 Go worker。
- deadpool-postgres：Rust 控制面复用 PostgreSQL 连接池（`CONTROL_DB_POOL_SIZE`，默认 8），避免每个请求新建连接。
- pgx：Go worker 的 PostgreSQL 连接池和参数化查询。
- go-redis：Redis 连接；Rust 使用 Redis 保存 `ipguard:session:*` 会话，24 小时有效。
- bcrypt：Rust 控制面校验密码；Go 初始化仍负责创建管理员。
- sing-box：Go worker 负责解析已支持的分享链接与生成内核配置，实际执行交给官方内核；XHTTP 交给 Xray。

Rust 控制面默认 `127.0.0.1:8088`（生产 drop-in 设为 3000），Go worker 默认 `127.0.0.1:8082`。Go 只信任带 `X-Internal-Auth` 的内部请求，浏览器 Cookie 由 Rust 管理。修改 `APP_ORIGIN` 时需要与前端访问来源一致。生产环境设置 `APP_ENV=production`、正确的 `APP_ORIGIN`，并通过 HTTPS 访问前端；Go worker 保持仅内网可访问。

## API

| 方法         | 路径             | 用途                     |
| ------------ | ---------------- | ------------------------ |
| POST         | `/auth/login`    | 用户名、密码登录         |
| POST         | `/auth/logout`   | 退出登录                 |
| GET          | `/auth/me`       | 当前管理员               |
| GET / POST   | `/nodes`         | 节点列表 / 新增          |
| PUT / DELETE | `/nodes/{id}`    | 编辑 / 删除节点          |
| GET          | `/lists/asn-scan-ranges` | 已勾选地区的扫描网段 |
| GET / POST   | `/asns`          | ASN 列表 / 新增（新增后自动同步） |
| GET / PUT / DELETE | `/asns/{id}` | ASN 概况与地区统计 / 编辑 / 删除 |
| GET          | `/lists/asn-prefixes?id=...&page=1` | ASN 的 IPv4 网段，每页最多 50 条 |
| POST         | `/asns/{id}/sync` | 重新获取 ASN 概况与 IPv4 网段 |
| PUT          | `/asns/{id}/config` | 保存该 ASN 参与自动化测试的地区 |
| POST         | `/nodes/import` | 批量导入 VLESS 链接 |
| POST         | `/scans` | 开始批量测试（ASN 地区 `cidrs`） |
| GET          | `/scans/latest` | 最近一次任务 |
| GET          | `/scans/{id}` | 进度与结果 |
| POST         | `/scans/{id}/cancel` | 停止测试 |
| GET          | `/scan-records` | 按轮次的检测记录列表与进行中的任务 |
| GET          | `/scan-records/{id}?page=1&filter=all` | 单轮检测信息 `record` 与分页结果 `items`，可按 `success`、`failed` 筛选 |
| GET          | `/available-ips` | 按 IP 汇总已测通协议、延迟及对应节点 |
| GET / POST   | `/latency-probes` | 查看 / 创建本机延迟探针 |
| PUT / DELETE | `/latency-probes/{id}` | 修改 / 删除探针 |
| POST         | `/latency-probes/{id}/token` | 轮换探针密钥 |
| GET          | `/latency-probes/{id}/history?ip=...&hours=24` | 查看单 IP 的探针延迟历史 |
| POST         | `/probe-agent/heartbeat` | 独立心跳（Bearer 密钥，每 20 秒；90 秒无连接判定离线） |
| GET / POST   | `/probe-agent/targets`、`/probe-agent/results` | 探针获取目标并上报结果（Bearer 密钥） |
| POST         | `/probe-agent/urltest/claim`、`/probe-agent/urltest/results` | 指定探针领取配对任务及回传结果（Bearer 密钥） |
| GET          | `/available-ips/preferred` | 按国家和线路返回优选 IP，支持 `country` 参数 |
| GET          | `/health`        | PostgreSQL、Redis 连通性 |

除登录和健康检查外均需登录；写请求需要 `Origin` 与 `APP_ORIGIN` 一致。错误返回 `error`，校验错误另有 `fields`。尚未定义重叠网段的规则优先级，将在实现流量过滤时处理。

## 检查

```sh
npm run lint
npm run typecheck
npm run build
npm test
go -C backend vet ./...
npm run control:build
node scripts/rust-build.mjs clippy -p control --release -- -D warnings
node scripts/rust-build.mjs test -p control --release
npm run probe:rust
# 对比逐 IP 解析与任务复用配置的 CPU / 内存开销，不包含网络延迟
go -C backend test -run '^$' -bench BenchmarkProbeSetup -benchmem
```

真实 PostgreSQL / Redis 集成测试（数据库名必须以 `_test` 结尾）：

```sh
TEST_DATABASE_URL=postgresql://ipfilter:ipfilter_local@localhost:5432/ipguard_test \
TEST_REDIS_URL=redis://localhost:6379/15 npm test
```

浏览器端到端测试（先启动 Rust 控制面与 Go worker，使用当前 `.env` 的管理员账号；`API_URL` 默认指向 `http://127.0.0.1:3000/api`）：

```sh
npx playwright install chromium
npm run test:e2e
```

测试覆盖登录失败和限流、会话退出、节点/网段增删改、IPv4 边界与无效地址拒绝、重复网段、独立网段与节点删除和移动端导航。另覆盖真实本地 VLESS HTTPUpgrade、XHTTP、gRPC 传输、替换 IP、延迟返回、HTTP 非 2xx 连通、批量导入、任务互斥、取消和超时。浏览器测试包含导入、测试、刷新恢复和停止，会创建临时配置并清理。

## 生产构建

推送 `main` 后自动在 GitHub 构建完整 Linux x64 发布包并部署，服务器无需再次编译。发布包包含 Next.js 静态导出（`out/`）、Rust 控制面、Go worker 和各平台探针下载程序，不再包含 Node 运行时或 Go 控制面。部署不备份数据库。配置、迁移及应用回滚方式见 [CI/CD 部署说明](docs/cicd.md)。

手动从源码构建（在 Linux x64 上交叉/本机构建 Rust 后）：

```sh
npm run worker:build
npm run build
cargo build --manifest-path backend/rust/Cargo.toml -p control --release
# 使用进程管理器分别运行 worker、control 两个进程
./bin/ipguard-worker
./backend/rust/target/release/control
```

`ip-list-worker` 与 `ip-list-web`（Rust 控制面）两个 systemd 单元都必须读取同一个 `/etc/ip-list.env`，并共享 `CONTROL_INTERNAL_TOKEN`。`ip-list-web` 的 `ExecStart` 指向 `bin/control`，`WEB_DIR=/opt/ip-list-current`。如果旧环境文件还有 `API_URL=http://127.0.0.1:8081`，改为 `http://127.0.0.1:3000/api` 或删除。

## 参考项目

- [ShellCrash](https://github.com/juewuy/ShellCrash/blob/master/scripts/menus/8_tools.sh)：经代理访问目标并测量耗时。
- [zashboard](https://github.com/Zephyruso/zashboard/blob/main/src/api/clash.ts)：mihomo delay 测试；参考其 `src/assembly/proxies/latency.ts` 的有限并发和进度反馈。
- [sing-box](https://github.com/SagerNet/sing-box)：作为外部测量内核使用，不内嵌在 Go 程序。

### CF 优选

在「CF 优选」配置多个 HTTPS 检测域名（例如 `https://sub.bycn.de/`）。通过列表顶部「网段与检测配置」统一选择检测域名、已启用网段、超时与并发数，执行检测，结果汇入所有域名共用的 IP 池；新增域名直接复用现有 IP，无需重新检测，删除域名也不会删除共用 IP。

域名列表按表格展示可用 IP、上轮可用率、最后检测时间、添加时间，并提供「查看 IP」入口；添加域名在弹窗中完成。统一检测任务只有一个，进度单独放在「检测进度」页（`/cf/progress`），展示状态、进度、统计、配置摘要、本轮共用 IP 池与停止操作，启动检测后自动跳转到该页。域名详情页（`/cf/[id]`）只展示该域名自己的数据：可用 IP、上轮与累计可用率、检测轮次、最近 12 轮记录，以及该域名实际返回 2xx/3xx 的 IP 列表；共用池中由其他域名测出的 IP 不计入该域名列表。

该功能与代理节点检测独立，不需要 VLESS 节点模板；手工选择 ASN 已勾选地区的网段，重叠地址自动去重，支持停止和刷新恢复进度。任务不设总运行时限，持续到全部地址检测完成或手动停止；单个 IP 按配置的请求超时执行。

进度页展示的任务按以下顺序确定：先取最近一次启动的检测；若它所属的域名已被删除，则回退到最近一次已完成检测（Redis 列表 `ipfilter:cf:done` 保留最近 5 条），仍无可用任务时显示空态。运行中的任务超过 50 秒没有心跳会标记为中断，避免服务重启后一直停在「检测中」。

检测使用 Go 标准库直接连接候选 IP，保留网址原始 Host、TLS SNI 和证书校验，不使用环境 HTTP 代理。HTTP 2xx / 3xx 计为可用，不跟随跳转；403、5xx、证书错误或超时均不计为可用。仅检测可用性，不额外判断 Cloudflare 响应头，不测量延迟或带宽。

每轮结束后，同一批结果写入三处：共用 IP 池（`cf_ip_pool`）、该域名的独立结果（`cf_results`）与轮次统计（`cf_target_rounds`），并更新 `cf_targets.last_checked_at`。因此域名详情既能列出「该域名返回的 IP」，也能按轮次给出可用率；旧数据没有轮次记录时，可用率回退为按域名结果计算。PostgreSQL 保留每个地址/IP 的最新检测结果；复测失败会移除可用记录，未检测或停止时尚未完成的 IP 保留旧结果。Redis 保存 24 小时的任务进度，服务中断需重新开始检测。升级后运行 `npm run db:init` 创建 `cf_targets`、`cf_results`、`cf_target_rounds` 表并回填 `last_checked_at`，再重启 `ip-list-worker`。

网段的 ASN 和服务商留空时会在保存时自动获取（RIPEstat 路由 ASN 与所属机构，Redis 缓存 24 小时），也可手动填写。查询失败不影响保存，并提示重试；修改 CIDR 会清除旧归属并重新查询。私有网段不查询，多 ASN 会完整展示；查询结果无法覆盖整个网段时不自动填充。服务启动时及每 30 分钟自动补全缺失的 ASN / 服务商，保留手动填写内容。升级需运行 `npm run db:init` 扩大 ASN 字段容量。归属信息会展示在代理可用 IP 和 CF 地址详情中；重叠网段优先采用有信息的最具体网段。可用 IP 列表可生成所有已启用协议节点的分享链接，保留认证、SNI 和传输参数，仅替换连接 IP。

相邻网段按各自 CIDR 独立保存，检测时只做重叠去重，不会把两个 `/23` 自动并成一个 `/22`；需要合并时先确认 SQL 里网段、协议池禁用行与历史记录三处都改到位，否则禁用状态会按 `(network_id, cidr)` 失配而失效。

升级运行后端 `-init` 会将旧网段迁移为独立配置，移除节点关联和访问策略；相同 CIDR 合并，保留备注和补充信息，任一副本启用则保留启用状态。若原任务选择了合并删除的网段，需重新选择。

本机启用 Clash 等 TUN 代理时，代理节点扫描可能经过已有代理，不能据此保证本地直连可用。可设置 `PROBE_INTERFACE=en0`（替换为实际物理网卡名）并重启 `ip-list-worker`，绑定 sing-box 出口和直连证书探测的物理网卡指定检测出口；再重新扫描以更新旧结果。该配置不改变 CF 检测出口。

普通扫描默认 `PROBE_KERNEL=sing-box`；可用 `SING_BOX_BIN` 指定已安装的官方二进制，默认先查 PATH，再尝试 `/usr/local/bin/sing-box`。XHTTP 必须配置 `XRAY_BIN`（默认 `/usr/local/bin/xray`）；仅普通代理连通性扫描可显式设 `PROBE_KERNEL=xray`，云端下载与优选质量仍使用 sing-box。CF 继续直连。原 `PROBE_KERNEL=mihomo` 不再支持，发布前必须核对配置和可执行文件；旧版回滚使用原版本与配套配置。家里云 Bowel 的集成脚本不在本次改动范围。

## 入口证书校验

节点连通性测试通过实际代理请求完成，TLS 由代理内核使用节点原始 SNI 验证，不额外执行证书预检。

`/certificate-issues` 页面（同名受保护 GET API）显示证书异常的 IP、协议、SNI、实际证书和失败原因。相同 SNI 下存在未解决证书异常的 IP 不进入可用列表、节点生成或延迟探针目标。普通连接超时不作为证书错误；已有证书错误保留到重新校验成功。不同 SNI 的结果独立处理，手动黑名单保持独立。

升级后，历史未检查证书的可用结果暂不进入可用池，服务启动后会在后台对历史可用结果补做证书和代理请求检测；也可重新执行连通性检测。多次校验只能降低间歇性错误漏检概率，无法保证入口今后永远不变化。

### 网站优选解析

DNS 配置的 `website_enabled` 启用后，所选 DNS 服务商维护 `url.<托管域名>`。网站候选合并可用 IP 列表、已有网站解析和与 `website_url` 完全匹配且在 CF 共享池及该目标扫描中均可用的 IPv4。请先为业务 URL 完成 CF 扫描，才能在节点快照为空时独立补充候选。新增来源仅供网站使用，仍需通过黑名单、地区、跨地区 HTTPS 和运营商线路筛选。没有健康替代时保留原解析，并在 DNS 报告和同步日志中告警。

请重新执行一键部署升级延迟探针，并在探针配置中填写实际所在地区（同地区使用相同名称），至少需要两个不同地区。探针每轮至少间隔 30 秒，固定连接 IP 并保留业务 Host/SNI，验证证书及 HTTP 200–399 响应，不跟随重定向。对 `https://status.icu.im/` 首页，新版探针要求 HTTP 200 且正文前 64 KiB 包含 `<title>利姆萨·罗敏萨</title>`。更换站点标题时需同步更新控制端的预期文本。旧探针不校验正文。

DNS 同步复用近期 HTTPS 样本。样本有效期按目标数量、探针并发（最多 32）、每目标两次四秒检测及一秒复测间隔计算，并预留 30 秒，至少 90 秒；探针仍按独立心跳判断是否在线。仅在线的探针（当前有新鲜样本）参与判定：这些探针均满足配置观察窗口的成功率、样本跨度至少一分钟且覆盖至少两个地区后，才按各探针中最慢的 HTTPS 延迟及地区基准筛选，每条线路最多发布 `min(max_ips, 5)` 个不同 IP；离线或没有新鲜样本的启用探针不阻止准入，也不计入通过数。证书错误立即停止准入；其他失败间隔一秒复测一次，有同探针近期健康目标作为对照且连续失败至少五分钟后淘汰，并作为已发布地址的明确失效依据。探针离线、检测中断或结果过期记为未知，暂停新增；暂无健康替代 IP 时保留原 DNS，并在报告中提示人工核查。原始 HTTPS 结果保留两小时。已有国家子域名仍使用代理池。

CNAME 只提供目标 IP，网站自身的 Host、HTTPS 证书与回源配置仍需由相应服务支持。

国家域名的默认 A 记录仅发布当前可用且满足现有节点可用性、延迟和下载测速要求的 T1 IP。优先使用本地区。本地区无合格 IP 时，已有国家域名临时使用香港 T1 兜底，美洲（含美国）使用日本 T1。新加坡仍可由香港池创建兜底记录。指定池也无合格 T1 时保留现有解析，不新增或回退到 T2。`url.` 网站记录必须通过真实网站 HTTPS 跨地区验证，优先发布 T1 IP。没有合格 T1 时，按本机电信的近期成功延迟优选，电信无可用候选才使用家里云联通延迟。离线、过期或失败的 Ping 结果不能用于回退。每条线路最多发布五个 IP，没有合格替代 IP 或探针查询不可用时保留现有解析。

网站解析仍会按配置的业务 HTTPS 地址校验证书和 HTTP 状态；同一记录有健康替代 IP 时移除待确认旧 IP，没有健康替代或检测器整体异常时才暂留旧解析，暂留不代表已验证可用。通知仍仅在云端实际 IP 变更成功后发送。

节点后台健康检测可使用 `node_test_samples` 中独立维护的测试链接；有启用的专用样本时，只使用这些样本校验候选 IP，不混入业务节点。未配置专用样本时沿用已启用的业务 TLS 样本。专用凭据不进入业务节点列表及分享链接，样本变化会重新开始后台健康恢复观察，但不阻塞节点 DNS 同步。每轮优先复查最久未检测的 IP，避免检测预算耗尽使后面的地址长期得不到检测机会。
