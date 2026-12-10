# GitHub Actions 构建与生产部署

推送到 `main` 后，[Build and deploy](https://github.com/cytusc/ip-list/actions/workflows/cicd.yml) 自动检查、构建、发布到生产服务器。也可以在 Actions 页面选择 Run workflow 手动运行。其他分支的手动运行只构建，不部署。

## 构建产物

流水线在 Ubuntu 24.04 x64 上运行前端 lint、类型检查、Go 单元测试和 vet、Rust 控制面测试，再构建 Go worker、Rust 控制面、六个平台的延迟探针和 Next.js 静态导出。依赖真实数据库的测试需要额外的测试环境变量，默认不运行这部分集成测试。

发布包包含 `out/` 静态页面、Rust 控制面、Go worker、探针下载程序和安装脚本，不再包含 Node.js 或 Go 控制面。不会包含 `.env`。Actions 的 Artifacts 中保留发布包及 SHA-256 校验文件 30 天，文件名包含完整提交 SHA。

服务器只接收、校验和解压发布包，不执行 `npm install`、`next build`、`go build` 或 `cargo build`。

### 上线前的真实 PostgreSQL 回归

构建作业的 `Require all six snapshot and Rust blacklist cases against this job's database` 步骤执行 `python3 -I scripts/ci/check-postgres-release-gates.py`。仅接受本作业声明的 `TEST_DATABASE_URL`（localhost:5432 / ipguard_test / postgres）及 `CI_POSTGRES_SERVICE_ID`。先比对从 runner 和该容器实际读取的数据库名、角色、超级用户标志及 PostgreSQL 集群标识，再执行 6 个 `TestAvailableIPSnapshot*` 指定用例和 Rust 的 `rest::node_links::tests::blacklist_vetoes_node_cf_and_combined_export_paths`。Go 检查逐个 run/pass 事件；Rust 用完整路径、`--exact` 并要求恰好通过 1 个。未配置数据库、被跳过、0 命中、集群不一致或测试失败都会阻断后续发布。

## GitHub 配置

仓库 Settings → Secrets and variables → Actions 中配置以下 secrets：

| 名称 | 内容 |
| --- | --- |
| `DEPLOY_HOST` | 生产服务器地址 |
| `DEPLOY_USER` | 当前部署脚本需要 root |
| `DEPLOY_PORT` | SSH 端口，默认 22 |
| `DEPLOY_SSH_KEY` | 专用 SSH 私钥，公钥写入服务器 authorized_keys |
| `DEPLOY_KNOWN_HOSTS` | 已核对的服务器 SSH 主机公钥记录 |

仓库变量 `PRODUCTION_URL` 设置生产站点地址。生产部署使用 `production` environment；可以在该环境中添加审批或分支限制。

## 服务器约定

部署脚本适用于现有 Linux x64 + systemd 安装：

- `ipguard` 用户和组已存在。
- `ip-list-worker.service`、`ip-list-web.service` 由发布包安装/启用；两种服务的基础单元都随包提供；已有基础单元和其他自定义 drop-in 保留，旧的 `ip-list-api.service` 会被停止并禁用。
- `/etc/ip-list.env` 保存运行配置和密钥，包括 `DATABASE_URL`、`REDIS_URL`、`APP_ORIGIN`、`APP_ENV=production`、固定的 `PROBE_CREDENTIAL_KEY`、`PROBE_TLS_PIN`（自签证书时）、`CONTROL_INTERNAL_TOKEN`（`openssl rand -hex 32`）和可选的 `CONTROL_DB_POOL_SIZE`（默认 8）。
- 如果旧环境文件仍设置 `API_URL=http://127.0.0.1:8081`，请改为 `http://127.0.0.1:3000/api`，或删除该变量使用默认值。
- 发布会停用旧 `ip-list-daily-scan.timer` 并停止对应服务；保留每日维护。回滚到旧版本时不会自动清理本次留下的 ASN 进度。
- `CONTROL_INTERNAL_TOKEN` 必须同时提供给 Rust 控制面和 Go worker；Go 只信任携带该值的内部请求，浏览器 Cookie 不再传给 Go。
- 数据库升级使用 `ipguard-worker -init`，一次性执行后退出；环境文件仍需提供有效 `ADMIN_USERNAME`、`ADMIN_PASSWORD`，已有管理员密码不会被覆盖。
- 初始化/迁移默认允许 5 分钟，可在环境文件设置 `DB_INIT_TIMEOUT=10m` 调整；worker 普通启动仍使用 10 秒连接超时。
- PostgreSQL 在本机运行，可通过 `postgres` 系统用户执行 `pg_dump`。
- 已安装 `curl`、Python 3、PostgreSQL 客户端和 `flock`。
- Go worker 监听 `127.0.0.1:8082`，Rust 控制面监听 `127.0.0.1:3000`，Nginx 提供外部 HTTPS。Go worker 不暴露公网端口。

既有 systemd 的 `EnvironmentFile` 和 Xray 配置继续生效。部署通过 `release.conf` drop-in 指定发布目录及启动命令。

## 发布和恢复

1. 发布包传到 `/var/tmp/ip-list-cicd/<run-id>-<attempt>/` 并校验 SHA-256。
2. 将校验过的普通文件解包到 root 的私有临时目录，再发布为只读的 `/opt/ip-list-releases/<commit-sha>/`。候选包的链接、特殊文件、异常路径或缺失文件会在停服前被拒绝。
3. 对比发布包的数据库指纹（`backend/internal/ipguard/schema.sql`、`web.go` 和 `bootstrap.go`）。变化时才备份，PostgreSQL 备份保存到 `/opt/ip-list-backups/cicd/deploy-<time>-<id>/database.dump`。
4. 停止 Web、worker 和旧的 API；数据库指纹变化时，用新 worker 的 `-init` 执行初始化/迁移；可信指纹相同则跳过备份和迁移。新装需备份、初始化；无法验证旧版本指纹时在切换前停止，见下文。
5. 原子更新 `/opt/ip-list-current` 链接，重启 worker 和 Web 两个服务。
6. 检查服务状态、worker `/health` 和控制面 `/health`、`/login/`。同时检查 `/probe-downloads/install.sh` 可用、`/REVISION` 返回 404。失败时恢复旧指针、基础单元、release.conf 及这三个应用服务原来的启用/运行状态；之前停用的不会被误拉起。

首次部署前的 `/opt/ip-list` 源码安装保留；第一次部署失败可直接恢复原服务。自动恢复只切回应用版本，**不会自动还原数据库**。数据库变更需要兼容旧版应用；不兼容的迁移应安排维护和人工恢复。数据库备份包含敏感数据，目录仅允许 root 访问。

在部署成功或应用回退完成后按原有策略清理；不会为通过[容量门槛](capacity-guard.md)而删除文件：

- 发布目录只保留 `/opt/ip-list-current` 和 `/opt/ip-list-previous` 指向的当前及上一版；失败的新版本在恢复旧版后删除。
- CI/CD 数据库备份只保留最近 3 份完整备份，残缺备份自动删除；其他目录中的历史备份不受此规则影响。
- 上传目录在流水线成功或失败退出时删除；取消运行遗留的上传包和解压目录超过 24 小时后，在下次部署时清理。

发布串行执行，服务器另用 `flock` 防止重复部署。服务器采用 systemd 运行预构建产物，不产生 Docker 镜像或容器。

需要手动部署或回退到保留的构建时，从对应 Actions 运行下载 artifact，解压其中的 tar.gz 和 sha256 到同一目录，在服务器运行：

```sh
bash scripts/deploy-release.sh <完整提交SHA> /path/to/ip-list-<完整提交SHA>.tar.gz
```

`deploy-release.sh`、`cleanup-deployments.py`、`capacity_guard.py` 必须从已认证的发布来源一起获取并放在同一个只允许 root 写入的目录。切勿以 root 身份运行旧 `ipguard` 可写发布目录内的脚本。手动回退会比较数据库指纹，变化时执行初始化/迁移，需先确认版本兼容。

查看当前版本及运行状态：

```sh
cat /opt/ip-list-current/REVISION
systemctl status ip-list-worker ip-list-web
journalctl -u ip-list-worker -u ip-list-web -f
```

## 发布目录与旧版本兼容

- Rust 的静态根固定为 `/opt/ip-list-current/out`。安装脚本和各平台探针仍由原来的 `/probe-downloads/...` 提供；`bin/`、`scripts/`、`REVISION` 和 `DATABASE_FINGERPRINT` 不在网页根下。服务以 `ipguard` 运行，发布树只允许 root 改写。业务状态仍在原数据库/缓存；临时工作留在系统临时目录，不需要给发布树写权限。
- 本次已知旧版 `d154565533379bdf9e419c686e6bd3e28bb72caf` 的数据库指纹由该提交的三个 Git 原始文件按 CI 规则计算，不读取旧服务账号可写目录作为可信依据。若换成其他旧版且目录不可信，从对应的已认证构建产物核对指纹后，可由管理员单独提供 `/etc/ip-list-deploy-baselines/<旧版本 SHA>.sha256`，仅一行 64 位指纹，文件和上级目录须由 root 控制。不得直接拷贝旧服务可修改的文件充当证明。
- 新部署器只接收独立 `out/` 布局，旧版平铺压缩包会在停服前被拒绝。升级失败时用原有目录、原有单元配置恢复旧程序，不强行改写旧目录或把旧版套进新布局。回退到旧版也会恢复它原有的静态暴露面，不能视为已加固；数据库永不自动恢复。恢复不完整会保留 `recovery-deploy-*` 快照供人工排查。独立诊断和日常维护是应用验收后的安装步骤，失败会单独告警，不回退已验收的应用。
- 不发布也可校验：`bash scripts/deploy-release.sh --verify <SHA> dist/ip-list-<SHA>.tar.gz`。该模式不需要 root，只在临时目录验包，不访问 systemd 或数据库。
- 离线测试：`python3 -m unittest discover -s scripts/tests -p 'test_release_layout.py'`；在允许用户命名空间的 Linux x86_64 上，`bash scripts/tests/test_release_transaction.sh` 用独立文件系统、假 systemd/数据库和禁网环境演练新机、失败和回退。没有隔离能力会跳过，不会降级为直接操作宿主机。
