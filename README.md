# IP Guard

基于 **Next.js + shadcn/ui、Go、PostgreSQL、Redis** 的 IP 过滤配置管理系统。

目前实现管理员登录/退出、节点增删改查、网段增删改查、ASN 管理与地区拆分、搜索和状态筛选。网段支持 IPv4/IPv6 CIDR、启停、ASN 和服务商信息。网段独立维护，节点测试和 CF 检测复用同一网段池；ASN 管理可保存每个 ASN 参与后台自动化测试的地区，测试从这些地区的前缀中取 IP。

已接入 mihomo v1.19.33 内核，用于批量筛选可用于代理节点的 IP。尚未实现规则下发或流量过滤，节点启用状态不表示在线状态。

Mihomo gRPC 探测使用 `ip-list/1.0` User-Agent：2026-11-17 实测内核默认的 `grpc-go/1.36.0` 被 Cloudflare L7 DDoS 规则误拦截为 403，表现为 `unexpected response version`。此设置覆盖扫描、后台复查及测速，不修改分享链接；外部 gRPC 客户端若遇到同样拦截，需自行设置兼容的 User-Agent。Xray 检测路径不受此设置影响。

## 筛选可用 IP

1. 在节点页选择「导入 VLESS 节点」，每行一条链接，支持 HTTPUpgrade、XHTTP、gRPC、WS 和 TCP。
2. 配置要测试的 IPv4/IPv6 网段。
3. 打开「连通性测试」，选择节点和网段，开始测试。系统逐个替换节点服务器地址为网段 IP，保留端口、UUID、SNI、Host 和传输参数。
4. 通过 mihomo 代理访问检测网址并返回延迟即视为可用，不额外限制 HTTP 状态码；可按延迟查看结果并复制可用 IP。连接失败或超时记为失败。

默认并发 64、单 IP 超时 5 秒；单次最多 4096 个去重 IP，覆盖所选网段全部地址，不做抽样。支持停止和刷新恢复，扫描轮次没有总时限，结果保存在 Redis 中 24 小时。新建检测和自动检测会将历史默认并发 5 升级为 64，其他自定义并发保持不变，网段复测也使用并发 64。这里测量连通延迟，不测下载带宽。

检测任务只解析和校验一次节点链接，各 IP 使用独立代理实例。工作协程按实际 IP 数量限制，结果采用有界缓冲和预分配内存。Redis 每秒检查停止请求并续租；进度变化时保存快照，无变化时每 10 秒更新心跳，结束时保存最终结果。

已有安装更新后执行 `npm run db:init`，保留已有配置并创建可用 IP 结果表。

## 可用 IP 列表

连通性测试仅使用已启用的 VLESS / Trojan gRPC 样本，所有协议共用一个 IP 池。在「可用 IP」仍可按已配置的协议筛选，并为所有已启用节点生成链接，新增其他协议节点无需重新扫描。检测延迟来自最近一次成功检测的样本节点。支持 IP / ASN / 服务商搜索、协议筛选、分页和复制，页面每 10 秒刷新。

可用 IP 列表、数量、筛选及链接生成直接读取当前节点可用池，要求证书、完整代理检测和恢复观察结果有效，不依赖 DNS 开关或同步历史。DNS 从同一可用池选择节点 IP，再按探针成功率、地区延迟及数量上限生成解析计划；网站回源继续使用独立的 HTTPS 检测池。延迟探针仍检测完整节点池，以便未入选 IP 后续恢复参与优选。

每轮结束后将 gRPC / IP 的最新状态保存到 PostgreSQL；复测失败时该 IP 对所有协议失效，未检测地址保留原状态。停止时只保存已完成结果。修改、停用或删除样本节点后，缺少当前有效样本配置的结果会失效，需要使用其他 gRPC 样本重新检测；生成链接时使用当前启用节点的配置，保留认证、端口、SNI、Host 和传输参数。

列表通过 IPPure 基础信息接口异步查询当前页 IP 的归属地，展示国家或地区、国旗及省市信息。成功结果在 Redis 缓存 24 小时，失败缓存 1 分钟；查询失败显示「未知归属地」，不影响列表和节点链接。

## 域名解析（华为云 / Cloudflare）

支持将可用 IP 按 ISO 国家或地区代码发布到所选 DNS 服务商的公网 DNS，例如 `hk.9929.kdns.fr`、`jp.9929.kdns.fr`、`sg.9929.kdns.fr`；首次发现新地区会自动新增记录，IPv4 使用 A，IPv6 使用 AAAA。默认使用 Cloudflare 托管的 `9929.kdns.fr`，也可以切换为华为云 DNS。

1. 在「域名解析」选择 DNS 服务商。Cloudflare 域必须已在该账号下处于 active 状态；华为云域必须已在华为云公网 DNS 托管。同步域名可以是具体的 zone（如 `9929.kdns.fr`），也可以是 zone 下的命名空间（如 `dns.example.com`），Cloudflare provider 会向上查找最近的 active zone。
2. Cloudflare：在 Go worker 与 Rust 控制面共用的环境变量中配置 `CLOUDFLARE_API_TOKEN`（权限 `Zone:Read` + `DNS:Edit`），或同时配置 `CLOUDFLARE_EMAIL` 和 `CLOUDFLARE_API_KEY`（Global API Key）。华为云：配置 `HUAWEICLOUD_SDK_AK`、`HUAWEICLOUD_SDK_SK`，IAM 用户需要域名查询、记录查询/创建/修改/删除权限；区域默认 `cn-north-4`，可用 `HUAWEICLOUD_DNS_REGION` 修改，`HUAWEICLOUD_PROJECT_ID` 可选。密钥不会发送给浏览器。
3. 升级后执行 `npm run db:init` 创建 DNS 配置和历史表，重新构建并重启 `ip-list-worker` 与 `ip-list-web`。
4. 打开「域名解析」，默认域名 `9929.kdns.fr`、Cloudflare provider、TTL 300 秒、每组最多 10 个 IP。选择协议池和探针，保存后点击「预览」检查，再「立即同步」或开启「定时同步」。定时同步默认关闭。

默认每 300 秒检查当前可用池中通过证书检查且未屏蔽的 IP。节点 DNS 还要求最近一次测速成功且下载速度不低于 5 MiB/s，所有地区统一使用该门槛。探针必须在线且有新鲜采样；观察窗口内成功率必须达到门槛（默认 90%，旧配置的 0 自动迁移为 90%）；失败、负延迟及无效延迟样本均计入失败，不能通过 P95 去峰忽略。成功率不达标会暂停入选；连续失败满 5 分钟则判为不可用。两种判断均需同一探针的健康对照。探针报告目标失败时，还须有同一探针近期成功检测其他目标作佐证，避免探针自身出口故障造成误删；探针离线或整体失联时保留已有解析。延迟按每个 IP 的成功样本计算：取 P95 并排除其上的峰值，再对其余样本求平均；每个 IP 池内，各国家或地区独立以本地区最快 IP 的去峰平均延迟为基准，亚太地区阈值为本地区基准 +10 ms，其他地区为本地区基准 +20 ms。例如香港最低 38 ms，则香港选取 ≤48 ms；美国最低 140 ms，则美国选取 ≤160 ms。符合条件的 IP 按地区同步，默认每组最多 10 个；超出上限时优先选择平均延迟较低的 IP。也可以固定使用指定探针。

可用节点池在启动时及每 5 分钟复查；只有最近 15 分钟通过全部已启用加速 TLS 样本检测并完成恢复观察的 IP 才进入可用列表、链接生成和延迟探针目标。增删、启停或修改加速样本会立即使旧证明失效，等待重新验证；原始扫描结果保留用于重试。网站 CF 回源池独立检测，也每 5 分钟后台复查实际业务 HTTPS。节点与网站入口均需连续通过 3 轮，每轮间隔至少 5 分钟、覆盖至少 10 分钟；不确定结果会中断恢复计数，间隔超过 15 分钟重新观察。初次升级期间暂停新增、保留未确认故障的已有解析。已确认故障的 IP 在恢复完成前持续隔离；入口复查持续待确认至少 30 分钟且存在健康对照时也会隔离，检测系统整体异常时保留已有解析。

节点池在每次 DNS 预览和同步时还会重新检测实际代理连接：固定使用 Mihomo（不受扫描的 `PROBE_KERNEL` 影响），按已导入并启用的 VLESS / Trojan TLS WS、gRPC、XHTTP、HTTPUpgrade 样本逐一保留原始 SNI/Host，每次验证三次 TLS 握手后通过该节点请求 HTTPS 检测地址，每轮需连续两次通过，再满足跨轮恢复观察才允许新增。证书不匹配直接判为失败；普通连接连续两次失败时，须有同一加速样本的其他 IP 连续通过作为对照，才确认该 IP 失败。部分成功、没有健康对照、缺少样本或复查超时均暂停新增；未确认故障且未达到待确认期限时保留已有解析。复查最多并发 8 个、每次 8 秒，总计最多 60 秒，不覆盖探针的延迟排序和地区归属规则。节点仍使用 `gb.9929.kdns.fr` 等优选域名，由 DNS 更新 IP。要保障 EUGame，请将实际使用的加速节点添加并启用为检测样本；HK2 的成功不能单独证明 EUGame 可用。复查从 Go worker 的网络出口发起，仍需用客户端所在网络的探针观察线路质量，不能保证其他运营商的 TLS 路由或下载速度。

每次入口复查只更新 `ip_health_recovery` 中的最新状态与连续恢复轮次，不再保留逐次检查副本，重启不会清空隔离记录。只覆盖已导入的受支持加速节点，不检测 Hy2、TUIC、Reality 或直连 TCP，也不覆盖尚不能导入的 SS-WS。

华为云模式接管各国家/地区缩写的全网默认 A / AAAA 记录（包括已有 `hk.9929.kdns.fr`），保留其他线路及其他子域名。Cloudflare 模式只接管已由本策略写入并记录在 `dns_managed_records` 的同名记录；zone 内已有的 `us.`、`cdn.` 等记录不会自动改动，除非手动将其纳入接管。短暂丢包或采样不足的 IP 不会新增，已在解析中的待确认 IP 暂时保留；确认失败的 IP 仍会被移除。探针整体不可用或归属地无法完整确定时，本轮保留原解析。已接管的记录没有剩余合格或待确认 IP 时会删除；尚未接管且没有合格 IP 的记录保持原样。若本轮计划会删除最后全部解析，则保留现有记录并告警，等待探针/线路恢复或人工核查，避免整批误删。同名多条权重记录、CNAME 冲突或云端非正常状态会显示原因并跳过。停止定时同步保留已有解析。

任务在后台运行，页面展示云端/计划 IP、筛选原因、已提交操作及最近 10 次任务，数据库保留最近 100 次。同步前重新核对目标记录，发现期间发生的人工修改会跳过并等待下一轮；云端接口不支持条件更新，仍应避免同时手动修改同一记录。写入成功后需要等待云端处理及 DNS 缓存过期。预览不修改云端 DNS。


夜间全量队列保留未完成的扫描。无产出网段按 1、3、5、7、15 天逐步退避，产出恢复后回到每天扫描；仅在整段完成时更新退避，新增网段的增量扫描不受影响。CF 默认最多保留 30 个待扫描网段（`daily-scan.py --cf-limit`），按最久未完成扫描的顺序轮换，同等条件下优先有 CF 可用记录的网段；已有积压超过配额时保留续跑，不再新增。发布时自动校验夜间脚本、转为 LF 换行并原子替换安装，失败时保留旧脚本。

## 本机延迟探针

打开「延迟探针」创建探针，填写显示名称（例如「在线服务器」）、检测间隔、单 IP 超时、并发数和可选的出口网卡。部署密钥在服务器使用 AES-256-GCM 加密保存，刷新或重新登录后仍可直接复制原部署命令。只有手动重新生成密钥才会使旧密钥失效。探针在「可用 IP」页显示各探针最近的 ICMP 延迟，点击名称查看最近 1 到 24 小时的历史曲线。最近 2 小时保留原始采样，较早历史按 15 分钟汇总并保留 24 小时。DNS 延迟与连续失败判断始终使用原始采样，汇总保留真实采样数、成功数、成功延迟总和及最低/最高延迟；图表据此加权统计，包含汇总数据时不提供无法精确还原的 P95 和相邻抖动。后台每分钟分批压缩与清理，包括停用探针的数据；每批汇总与删除在同一事务中完成，迟到上报追加到相应汇总。

已配置探针以列表展示，点击「编辑」配置系统和密钥，再在列表点击「一键部署」复制命令到被测电脑运行。直接下载预编译二进制，无需 Go、Node 或项目源码；也可在编辑弹窗直接下载 x64 / ARM64 程序。部署系统也会保存。旧版探针首次鉴权成功后自动补存原密钥，或在编辑中填写原密钥并保存，无需重新生成。

- macOS：安装到 `~/Library/Application Support/ip-list-probe`，通过 LaunchAgent 在登录后自动运行，日志位于该目录 `probe.log`。
- Linux：使用 sudo 安装到 `/opt/ip-list-probe`，注册 systemd 服务 `ip-list-probe`。需要 curl、系统 ping 和 systemd；日志 `journalctl -u ip-list-probe -f`。
- Windows：PowerShell 下载到 `%LOCALAPPDATA%\ip-list-probe`，使用当前用户的计划任务在登录后运行。

每台电脑安装一个探针，重复安装会更新该电脑的配置。配置文件只允许当前用户读取（Linux 为 root），密钥不放在后台进程参数或下载链接中。安装前会校验站点连接、密钥、系统 ping 和物理出口网卡，失败时保留原安装。手动运行支持 `-server`、`-token`、`-tls-pin` 或 `-config config.json`；`-check` 检查连接、鉴权和物理出口后退出。

服务器需配置固定的 `PROBE_CREDENTIAL_KEY`（用 `openssl rand -base64 32` 生成），与数据库分开保管并备份。更换或丢失此配置会使已保存的部署密钥无法解密；请勿随服务重启重新生成。升级后执行 `npm run db:init` 添加密文及系统配置列。

站点发布时先运行 `npm run probe:build`（服务器需要 Go），生成六个平台的静态二进制到 `bin/latency-probe`，再构建并重启 Web。下载入口 `/probe-downloads/` 只提供固定白名单中的公共安装文件，不包含探针密钥。自签证书站点在 Web 服务环境配置 `PROBE_TLS_PIN` 为 TLS 证书公钥的 SHA-256 base64 指纹，部署命令、下载和探针请求都会校验此公钥；证书公钥变更后需重新部署探针。公有 CA 证书可不设置，使用系统证书校验。

探针在 macOS/Linux 使用系统 `ping`，Windows 使用官方 ICMP API（IPv4 `IcmpSendEcho2Ex` / IPv6 `Icmp6SendEcho2`），测量电脑到目标 IP 的往返时间，不经过 HTTP/SOCKS 代理。探针会绑定物理网卡（macOS `ping -b`，Linux `ping -I`，Windows ICMP API 指定该网卡源地址）。网卡留空时自动选择唯一已连接且有 IP 的非隧道网卡；多个候选、无可用网卡或指定虚拟隧道时停止本轮检测并记录错误，不回退到默认路由。macOS 例如 `en0`，Linux 例如 `eth0`；Windows 的源地址绑定不能保证绕过所有第三方 VPN/TUN，请关闭 TUN 或为检测目标配置直连规则。日志会输出实际选择的网卡、源地址和检测方式。Windows 本机 API、网卡或资源错误会记录具体错误并跳过上报，不记为目标 IP 不可达；真实超时或远端不可达仍会上报失败。探针需要能访问站点 HTTPS 地址；ICMP 超时可能是目标或网络屏蔽了 ICMP，不代表代理连接一定不可用。服务端使用 SHA-256 哈希验证 Bearer 密钥，并加密保存可恢复的部署密钥；只有已登录管理员可读取部署配置，列表及探针接口不返回密钥；上报只接受当前可用且未列入黑名单的 IP。数据库升级需执行 `npm run db:init`，再重启 `ip-list-worker`。

## 自动增量检测

新增已启用网段、修改 CIDR 或重新启用网段后，保存操作会自动为 gRPC 共用池和 CF 共用池加入增量检测队列，无需再选择网段或点击开始。没有有效已启用 gRPC 节点的代理池、没有检测域名的 CF 池不创建任务。

后台每 5 秒处理队列，空闲池自动开始；同池已有检测时排队，自动巡检在轮次间处理队列。队列持久化在 PostgreSQL，服务重启后继续处理。自动检测使用最近的检测参数，原样本不可用时改用其他已启用 gRPC 节点；没有历史配置时使用默认参数。节点的大网段会按每批最多 4096 个未检测 IP 自动分批完成。

系统从 PostgreSQL 的最新 IP 结果中排除已检测地址（包括成功和失败），仅检测新增或上次中断后未完成的 IP；重叠网段不重复检测，已有结果保留。所有节点协议共用 gRPC 的已检测地址，CF 按所有域名共用的池判断。仅修改名称、ASN 或备注不会重复触发；删除网段会移除待处理队列。手动停止自动任务会取消该网段在对应池的剩余自动检测。

「连通性测试」和「CF 优选」仍可手动选择「增量检测」或「全量检测」。修改检测域名、节点配置或需要复测失败地址时，请选择全量检测。自动检测记录与 CF 进度页会标明增量范围。正在进行的检测不会因为删除或停用网段而立即停止，可在检测页面手动停止。

升级后执行 `npm run db:init` 创建 `network_auto_scans` 队列表，再重启 `ip-list-worker`。API：`POST /scans` 和 `POST /cf-targets/{id}/scans` 支持 `incremental: true`；省略或设为 `false` 保持原有全量行为。手动节点增量请求的 `interval_minutes` 必须为 0。

## 自动巡检

数据库每日维护使用 `scripts/daily-maintenance.sh` 和 `scripts/systemd/ip-list-daily-maintenance.*`。将脚本安装到 `/usr/local/sbin/ip-list-daily-maintenance`（0755），单元安装到 `/etc/systemd/system/`，执行 `systemctl daemon-reload && systemctl enable --now ip-list-daily-maintenance.timer`。服务以 postgres 用户连接本机 ipguard 数据库，需要 PostgreSQL contrib 中的 pgstattuple 扩展。

每天北京时间 05:00 清理超过 24 小时的已结束或中断扫描记录、超过 24 小时的探针采样及汇总，DNS 同步日志保留最近 20 次，然后执行 VACUUM/ANALYZE。当前 IP 池、配置和活跃扫描保留。大表本体超过 64 MB 且空闲比例达到 50% 时，先备份数据库，再执行 VACUUM FULL 回收磁盘；相关查询可能短暂等待，获取表锁超过 2 秒则失败退出，单条语句最多 120 秒。备份存放在 `/var/lib/postgresql/ip-list-maintenance`，成功重整后保留最近 3 份。停机错过维护时间后会补执行，日志可通过 `journalctl -u ip-list-daily-maintenance` 查看。

服务器夜间全量检测使用 `scripts/daily-scan.py` 和 `scripts/systemd/ip-list-daily-scan.*`。将脚本安装到 `/usr/local/sbin/ip-list-daily-scan`（0755），单元安装到 `/etc/systemd/system/`，执行 `systemctl daemon-reload && systemctl enable --now ip-list-daily-scan.timer`。需要 Python 3.9+、`psql` 和 `/etc/ip-list.env` 中的 API、管理员及数据库配置。

定时器每天北京时间 02:00 将全部启用网段加入 gRPC 共用池与 CF 共用池的持久化全量队列，不受接口分页和节点单次 4096 IP 上限影响。后台按批执行，同池已有任务时等待；服务重启后继续。以最近一次凌晨 2 点为结果截止时间，旧检测结果保留并重新检测，重叠网段复用该时间之后的结果。已有未完成全量队列保留原截止时间，避免每天重置进度；停机错过时间后会补触发。`--check` 验证真实入队事务后回滚，`--nodes-only` 只补跑节点检测。

在「连通性测试」选择 gRPC 样本节点与网段，可进行增量检测、单次全量检测或自动巡检。所有节点协议共用一个检测任务，避免重复扫描；CF 检测独立运行。没有 gRPC 节点时，需先导入并启用。

页面按**检测记录**展示：每轮检测保存为一条记录，列出节点与协议池、轮次与范围、开始时间、可用 / 已测、可用率、耗时与状态；点开记录可查看该轮逐 IP 的结果、延迟与首次可用 / 恢复 / 失效变化，并可复制可用 IP。正在运行的一轮在列表中实时更新进度，巡检等待下一轮时顶部横幅显示下轮时间。记录保留最近 7 天，逐 IP 明细只为每池最近 30 轮保留，更早的记录仅保留汇总。

- 首轮扫描全部所选网段，日常轮次只复测可用 IP；第 13、25…轮重新全量扫描。全量频率为 1 时每轮扫描全部地址。
- 只有整段完整扫描且全部失败时，才在 gRPC 共用池中自动禁用网段。取消、中断或仅复测可用 IP 不触发整段禁用；CF 不受影响。
- 页面展示当前池禁用的空网段，可点击「恢复扫描」。后台后续轮次重新读取网段状态；修改 CIDR 后旧禁用状态失效。
- 升级初始化时，会一次性检查历史池：整段地址均有检测结果且无可用 IP 的，补齐对应协议池的禁用记录。手动恢复后再次初始化不会重新应用历史禁用；网段列表可查看并筛选「协议池已禁用」。
- 每池每轮结束后等待指定间隔，不重叠执行、不补跑积压轮次。所有节点协议共用 gRPC 任务锁，CF 可独立巡检。
- 巡检配置和进度快照持久化到 PostgreSQL，离开页面继续运行，服务重启后自动恢复。原样本已删除或停用时，恢复过程选用其他已启用 gRPC 节点。显式停止会关闭该池的自动恢复。
- 页面显示轮次、范围、下轮时间及首次可用 / 恢复 / 失效变化。所有网段被禁用后等待恢复，仍可停止巡检。

`POST /scans` 的 `interval_minutes` 为 0 时单次检测，否则范围 1–1440；`full_every` 范围 1–288。请求可使用 `network_ids`（最多 64 个网段），或直接传入 ASN 地区测试的 `cidrs`（最多 1024 个 IPv4 CIDR，仅支持单次检测）。ASN 地区的 `cidrs` 请求会进入持久队列并立即返回 `queued`，可连续提交多个；worker 取得对应协议的执行租约后自动开始。`GET /scans/latest?protocol=grpc` 获取对应池的最新任务，`GET /scan-records` 返回按轮次倒序的检测记录与仍在进行（或等待下一轮）的任务，`GET /scan-records/{id}` 返回单轮记录及该轮结果。`DELETE /protocol-networks/{id}?protocol=grpc` 恢复该池中的网段。升级后运行 `npm run db:init` 并重启 API：迁移会将历史 gRPC 结果按 IP 合并为最新状态，将自动队列收敛为一个 gRPC 队列，保留最近的 gRPC 巡检并停用其他协议巡检。历史检测记录保留，旧的非 gRPC 结果不再作为可用性依据。

## ASN 管理

「ASN 管理」添加 ASN 号（例如 `AS906`）后自动调用 RIPEstat：`as-overview` 获取持有者与宣告状态，`whois` 读取登记机构和注册日期，`announced-prefixes` 获取宣告前缀并只保留 IPv4。随后按 MaxMind GeoLite 的网段归属把前缀拆分为地区卡片；同一 `/12` 的归属数据缓存 7 天，重复同步不必重新请求。

详情页显示 ASN 概况、IPv4 前缀数、地址总数和地区数量，并按地区卡片列出对应的 IPv4 网段和城市，可复制单个网段、单个地区或全部网段。添加是同步完成的：首次同步通常需要几秒，前缀较多的 ASN 可能十几秒；失败会保留 ASN 记录并显示原因，可稍后点击同步重试。

地区来自 MaxMind 的网段级归属，仅保留 IPv4；一个网段可能跨多个国家或城市，卡片展示覆盖地址最多的地区，不代表单个 IP 的精确归属。地址总数按去重后的容量统计，父子网段重叠不会重复计数。升级后执行 `npm run db:init` 创建 `asns`、`asn_prefixes`、`asn_region_scan_chunks`、`asn_region_scan_state` 和 `ip_block_locations` 表，并重新构建 `control` 与前端。

列表和详情提供「地区配置」入口：勾选该 ASN 要参与后台自动化测试的国家/地区，保存到 `asns.region_countries`。弹窗只负责保存地区选择，不选择节点或检测参数，也不会启动、排队或修改任何检测任务；重新打开会恢复已保存的地区，清空后保存可移除该 ASN 的地区配置。后台测试从已保存地区的前缀中取 IP，不写入 `networks` 表。后台每 15 秒检查一次，最多同时保留 2 个 ASN 扫描任务；只从 `asn_prefixes` 中 `country` 属于该配置的前缀生成批次；自动测试优先扫描 `node_ip_pool` 中已有可用 IP 对应的 /24 响应前缀，再扫描同 /16 的相邻 /24，每批 256 个 IPv4 地址，24 小时后复测；同一 /24 被多个 ASN 引用时只扫一次，已扫结果用于刷新所有相关目标；不再按 3,195 个 /20 分片做全量盲扫，未覆盖区域留给后续探索。新出现的可用 IP 会在下一轮自动加入种子集合，任务进入现有持久化扫描队列，服务重启后继续。每个批次先对本批 IPv4 做一次 ICMP ping 预筛（1 秒超时、最多 64 并发），只把完整 /24 的 256 个地址全部 ping 无响应的段写入 `dead_prefixes` 段级黑名单（7 天后复测），后续批次通过 `activeDeadPrefixes` 跳过，不再进入代理探测。部分响应的 /24 仍会对全部地址做 gRPC 探测，包括没有回复 ICMP 的单个地址，避免把屏蔽 ICMP 但代理可用的 IP 漏掉。只有完整覆盖的 /24 才会标记，部分地址被黑名单排除或分片不完整时不标记。整批的完整 /24 都无响应时同样跳过本批代理探测。地区或前缀变化时重建分片，已扫描分片保留时间；大 ASN 的全地区覆盖需要较长时间。左侧导航已由 ASN 管理取代「网段配置」；`/networks` 保留为兼容入口，供 CF 和手工网段维护使用。

检测完成后，如果某个 `/24` 的 256 个地址在本轮全部失败，且本轮其他地址至少有一个成功，系统会将该 `/24` 写入 `dead_prefixes` 并暂时跳过，避免在明显不可用的段上重复消耗检测时间。ASN 批次例外：完整 `/24` 的 256 个地址在 ping 预筛中全部无响应时，即使整批都没有响应也会直接标记，不再进入代理探测；部分响应的 `/24` 不会因为其中单个地址未回 ping 而被跳过，仍会做 gRPC 探测。失效块默认 7 天后自动复测；复测出现成功地址会立即恢复，仍然全失败则继续延期。部分检测、被黑名单排除的地址不足 256 个，或普通连通性整轮没有任何成功地址时不会标记，以免把节点整体故障误判为网段失效。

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

常驻进程只有两个：Rust 控制面（静态页面、登录会话、全部 `/api`）和 Go worker（mihomo 扫描/维护、环回内部接口）。开发时分别在三个终端启动：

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
- `backend/cmd/worker`：Go 数据面 worker，独占 mihomo 扫描、证书复查、健康复查、测速、DNS 同步与维护协程；额外提供环回内部接口。
- `backend/internal/ipguard`：Go 业务实现、`engine_jobs` 队列与 schema；`ipguard-worker -init` 负责数据库初始化。
- `backend/rust/control`：Rust 控制面，负责静态页面、bcrypt 登录、Redis 会话、原生 CRUD/聚合/DNS/扫描/探针接口以及内部断言。
- `backend/rust/latency-probe`：Rust 延迟探针（ICMP/TCP、物理网卡绑定、TLS pin）。
- `src/app/api` 已移除；所有 `/api` 路径由 Rust 控制面实现，只有测速/网段复检转发到 Go worker。
- deadpool-postgres：Rust 控制面复用 PostgreSQL 连接池（`CONTROL_DB_POOL_SIZE`，默认 8），避免每个请求新建连接。
- pgx：Go worker 的 PostgreSQL 连接池和参数化查询。
- go-redis：Redis 连接；Rust 使用 Redis 保存 `ipguard:session:*` 会话，24 小时有效。
- bcrypt：Rust 控制面校验密码；Go 初始化仍负责创建管理员。
- mihomo：Go worker 使用现成的链接转换、代理传输和 URLTest；HTTPUpgrade 做兼容映射，不自行实现协议。

Rust 控制面默认 `127.0.0.1:8088`（生产 drop-in 设为 3000），Go worker 默认 `127.0.0.1:8082`。Go 只信任带 `X-Internal-Auth` 的内部请求，浏览器 Cookie 由 Rust 管理。修改 `APP_ORIGIN` 时需要与前端访问来源一致。生产环境设置 `APP_ENV=production`、正确的 `APP_ORIGIN`，并通过 HTTPS 访问前端；Go worker 保持仅内网可访问。

## API

| 方法         | 路径             | 用途                     |
| ------------ | ---------------- | ------------------------ |
| POST         | `/auth/login`    | 用户名、密码登录         |
| POST         | `/auth/logout`   | 退出登录                 |
| GET          | `/auth/me`       | 当前管理员               |
| GET / POST   | `/nodes`         | 节点列表 / 新增          |
| PUT / DELETE | `/nodes/{id}`    | 编辑 / 删除节点          |
| GET / POST   | `/networks`      | 网段列表 / 新增          |
| PUT / DELETE | `/networks/{id}` | 编辑 / 删除网段          |
| GET / POST   | `/asns`          | ASN 列表 / 新增（新增后自动同步） |
| GET / PUT / DELETE | `/asns/{id}` | ASN 详情 / 编辑 / 删除   |
| POST         | `/asns/{id}/sync` | 重新获取 ASN 概况与 IPv4 网段 |
| PUT          | `/asns/{id}/config` | 保存该 ASN 参与自动化测试的地区 |
| POST         | `/nodes/import` | 批量导入 VLESS 链接 |
| POST         | `/scans` | 开始批量测试（`network_ids` 或 ASN 地区 `cidrs`） |
| GET          | `/scans/latest` | 最近一次任务 |
| GET          | `/scans/{id}` | 进度与结果 |
| POST         | `/scans/{id}/cancel` | 停止测试 |
| GET          | `/scan-records` | 按轮次的检测记录列表与进行中的任务 |
| GET          | `/scan-records/{id}` | 单轮检测记录及该轮结果 |
| GET          | `/available-ips` | 按 IP 汇总已测通协议、延迟及对应节点 |
| GET / POST   | `/latency-probes` | 查看 / 创建本机延迟探针 |
| PUT / DELETE | `/latency-probes/{id}` | 修改 / 删除探针 |
| POST         | `/latency-probes/{id}/token` | 轮换探针密钥 |
| GET          | `/latency-probes/{id}/history?ip=...&hours=24` | 查看单 IP 的探针延迟历史 |
| POST         | `/probe-agent/heartbeat` | 独立心跳（Bearer 密钥，每 20 秒；90 秒无连接判定离线） |
| GET / POST   | `/probe-agent/targets`、`/probe-agent/results` | 探针获取目标并上报结果（Bearer 密钥） |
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

测试覆盖登录失败和限流、会话退出、节点/网段增删改、IPv4/IPv6 边界、重复网段、独立网段与节点删除和移动端导航。另覆盖真实本地 VLESS HTTPUpgrade、XHTTP、gRPC 传输、替换 IP、延迟返回、HTTP 非 2xx 连通、批量导入、任务互斥、取消和超时。浏览器测试包含导入、测试、刷新恢复和停止，会创建临时配置并清理。

## 生产构建

已配置 GitHub Actions：推送 `main` 后自动在 GitHub 构建完整 Linux x64 发布包并部署，服务器无需再次编译。发布包包含 Next.js 静态导出（`out/`）、Rust 控制面、Go worker 和各平台探针下载程序，不再包含 Node 运行时或 Go 控制面。配置、数据库备份及恢复方式见 [CI/CD 部署说明](docs/cicd.md)。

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
- [mihomo v1.19.33](https://github.com/MetaCubeX/mihomo/tree/v1.19.33)：内嵌 Go 内核，采用其 GPL-3.0 许可。

### CF 优选

在「CF 优选」配置多个 HTTPS 检测域名（例如 `https://sub.bycn.de/`）。通过列表顶部「网段与检测配置」统一选择检测域名、已启用网段、超时与并发数，执行检测，结果汇入所有域名共用的 IP 池；新增域名直接复用现有 IP，无需重新检测，删除域名也不会删除共用 IP。

域名列表按表格展示可用 IP、上轮可用率、最后检测时间、添加时间，并提供「查看 IP」入口；添加域名在弹窗中完成。统一检测任务只有一个，进度单独放在「检测进度」页（`/cf/progress`），展示状态、进度、统计、配置摘要、本轮共用 IP 池与停止操作，启动检测后自动跳转到该页。域名详情页（`/cf/[id]`）只展示该域名自己的数据：可用 IP、上轮与累计可用率、检测轮次、最近 12 轮记录，以及该域名实际返回 2xx/3xx 的 IP 列表；共用池中由其他域名测出的 IP 不计入该域名列表。

该功能与代理节点检测独立，不需要 VLESS 节点模板；复用网段配置，不受 4096 IP 数量限制，重叠网段自动去重，按需生成待测地址，最多 32 并发，支持停止和刷新恢复进度。任务不设总运行时限，持续到全部地址检测完成或手动停止；单个 IP 仍按配置的请求超时执行。升级时执行 `npm run db:init`，原有各域名的结果按 IP 合并，采用最新检测状态。

进度页展示的任务按以下顺序确定：先取最近一次启动的检测；若它所属的域名已被删除，则回退到最近一次已完成检测（Redis 列表 `ipfilter:cf:done` 保留最近 5 条），仍无可用任务时显示空态。运行中的任务超过 50 秒没有心跳会标记为中断，避免服务重启后一直停在「检测中」。

检测使用 Go 标准库直接连接候选 IP，保留网址原始 Host、TLS SNI 和证书校验，不使用环境 HTTP 代理。HTTP 2xx / 3xx 计为可用，不跟随跳转；403、5xx、证书错误或超时均不计为可用。仅检测可用性，不额外判断 Cloudflare 响应头，不测量延迟或带宽。

每轮结束后，同一批结果写入三处：共用 IP 池（`cf_ip_pool`）、该域名的独立结果（`cf_results`）与轮次统计（`cf_target_rounds`），并更新 `cf_targets.last_checked_at`。因此域名详情既能列出「该域名返回的 IP」，也能按轮次给出可用率；旧数据没有轮次记录时，可用率回退为按域名结果计算。PostgreSQL 保留每个地址/IP 的最新检测结果；复测失败会移除可用记录，未检测或停止时尚未完成的 IP 保留旧结果。Redis 保存 24 小时的任务进度，服务中断需重新开始检测。升级后运行 `npm run db:init` 创建 `cf_targets`、`cf_results`、`cf_target_rounds` 表并回填 `last_checked_at`，再重启 `ip-list-worker`。

网段的 ASN 和服务商留空时会在保存时自动获取（RIPEstat 路由 ASN 与所属机构，Redis 缓存 24 小时），也可手动填写。查询失败不影响保存，并提示重试；修改 CIDR 会清除旧归属并重新查询。私有网段不查询，多 ASN 会完整展示；查询结果无法覆盖整个网段时不自动填充。服务启动时及每 30 分钟自动补全缺失的 ASN / 服务商，保留手动填写内容。升级需运行 `npm run db:init` 扩大 ASN 字段容量。归属信息会展示在代理可用 IP 和 CF 地址详情中；重叠网段优先采用有信息的最具体网段。可用 IP 列表可生成所有已启用协议节点的分享链接，保留认证、SNI 和传输参数，仅替换连接 IP。

相邻网段按各自 CIDR 独立保存，检测时只做重叠去重，不会把两个 `/23` 自动并成一个 `/22`；需要合并时先确认 SQL 里网段、协议池禁用行与历史记录三处都改到位，否则禁用状态会按 `(network_id, cidr)` 失配而失效。

升级运行后端 `-init` 会将旧网段迁移为独立配置，移除节点关联和访问策略；相同 CIDR 合并，保留备注和补充信息，任一副本启用则保留启用状态。若原任务选择了合并删除的网段，需重新选择。

本机启用 Clash 等 TUN 代理时，代理节点扫描可能经过已有代理，不能据此保证本地直连可用。可设置 `PROBE_INTERFACE=en0`（替换为实际物理网卡名）并重启 `ip-list-worker`，使用 mihomo 的网卡绑定功能指定检测出口；再重新扫描以更新旧结果。该配置不改变 CF 检测出口。

代理检测可设置 `PROBE_KERNEL=xray`，并通过 `XRAY_BIN` 指定已安装的 Xray 可执行文件（默认 `/usr/local/bin/xray`）。重启 `ip-list-worker` 后，正常扫描任务中的 HTTPUpgrade、XHTTP、gRPC、WS 和 TCP 请求将由 Xray 执行，停用 mihomo 检测路径；CF 检测保持原有直连方式。每个 IP 使用独立的 Xray 进程和私有 Unix socket，进程在检测结束、超时或取消时回收；超时包含进程启动时间，只有实际代理 HTTP 请求成功才记录可用。此方式会增加并发扫描的进程与内存开销，所有节点任务合计最多并行检测 64 个 IP，排队时间不占用单个 IP 的超时。设置 `PROBE_KERNEL=mihomo` 后重启可回退。现阶段保留 mihomo 的分享链接转换器以兼容已有配置。

## 入口证书校验

代理扫描先对候选 IP 的节点端口建立 3 次独立 TLS 连接，保留节点原始 SNI，严格验证域名、信任链和有效期，然后进行实际代理请求检测。每个 IP 的扫描超时覆盖整个校验过程。TLS 节点必须配置 SNI；明文节点保留原有代理连通性检测，不标记为证书已验证。

`/certificate-issues` 页面（同名受保护 GET API）显示证书异常的 IP、协议、SNI、实际证书和失败原因。相同 SNI 下存在未解决证书异常的 IP 不进入可用列表、节点生成或延迟探针目标。普通连接超时不作为证书错误；已有证书错误保留到重新校验成功。不同 SNI 的结果独立处理，手动黑名单保持独立。

升级后，历史未检查证书的可用结果暂不进入可用池，服务启动后会在后台对历史可用结果补做证书和代理请求检测；也可重新执行连通性检测。多次校验只能降低间歇性错误漏检概率，无法保证入口今后永远不变化。

### 网站优选解析

DNS 配置的 `website_enabled` 启用后，所选 DNS 服务商自动维护 `url.<托管域名>`，使用 CF 共用池中可用、未拉黑且探针采样健康的香港、日本、新加坡 IP。网站优选 IP 使用相同的 P95 平均延迟与地区基准阈值策略；每类记录最多保留 `max_ips` 个 IP，按延迟择优。已有国家子域名仍使用代理池。

延迟探针同时测量代理池与 CF 池，网站解析使用所选在线探针在观察窗口内成功采样的 P95 去峰平均值。新 IP 需有至少两次跨越一分钟的新鲜采样；监控或归属查询中断时保留解析，连续失败满 5 分钟后才会移除。CNAME 只提供目标 IP，网站自身的 Host、HTTPS 证书与回源配置仍需由相应服务支持。

网站解析仍会按配置的业务 HTTPS 地址校验证书和 HTTP 状态；同一记录有健康替代 IP 时移除待确认旧 IP，没有健康替代或检测器整体异常时才暂留旧解析，暂留不代表已验证可用。通知仍仅在云端实际 IP 变更成功后发送。

节点发布检测可使用 `node_test_samples` 中独立维护的测试链接；有启用的专用样本时，只使用这些样本校验候选 IP，不混入业务节点。未配置专用样本时沿用已启用的业务 TLS 样本。专用凭据不进入业务节点列表及分享链接，样本变化会重新开始恢复观察。每轮优先复查最久未检测的 IP，避免检测预算耗尽使后面的地址长期得不到检测机会。
