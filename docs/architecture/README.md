# 架构与开发

StackNest 面向可信成员使用的单服务器实例。服务分工与请求路径见下文。

[开发与测试](DEVELOPMENT.md) · [版本发布](RELEASING.md) · [前端文档](https://github.com/zby909/stack-nest-web/blob/main/docs/README.md) · [部署与运维](../deployment/README.md)

## 服务分工

| 服务       | 职责                                             |
| ---------- | ------------------------------------------------ |
| Nginx      | 提供管理端前端、读取正式静态文件、按域名分发请求 |
| Go API     | 邮箱认证、权限、上传、版本和应用任务             |
| Runner     | 管理 Docker 容器、代理应用请求、采样资源         |
| PostgreSQL | 用户、会话、项目、版本、任务和配置               |
| migrate    | 启动时执行数据库迁移，成功后退出                 |

前端是 Nginx 中的构建文件，不需要 Node 服务。API 和 Runner 使用同一 Go 镜像的不同子命令。

```mermaid
flowchart LR
    Browser["浏览器"] --> Nginx["Nginx"]
    Nginx --> Web["管理端前端"]
    Nginx --> Static["正式静态文件"]
    Nginx --> API["Go API"]
    API --> DB["PostgreSQL"]
    API --> Data["业务数据卷"]
    API --> Runner["Runner"]
    Runner --> Docker["Docker Engine"]
    Docker --> Apps["各应用的容器与网络"]
    Runner --> Apps
```

## 访问入口

普通服务器由 Nginx 直接处理 HTTPS。Cloudflare 普通代理仍通过 HTTPS 连接服务器。

Tunnel 则由宿主 cloudflared 主动建立加密连接，再通过本机 HTTP 交给 Nginx；服务器不需要公网入站端口。

四个平台服务在容器中运行；可选 cloudflared、联网保护及备份定时器在宿主运行。

## 请求如何找到项目

Nginx 按 Host 分流。正式站点直接读取文件；预览和应用由 Go 查询数据库，确认记录仍有效。

Nginx 通过 Docker 内部 DNS 定期刷新 API 地址，后端容器重建换 IP 后自动恢复连接，无需重启入口。

- 管理域名：前端页面和管理 API。
- `stack-nest-{slug}`：Nginx 直接读取已发布静态文件。
- `stack-nest--{版本UUID}`：Go 检查版本仍保留后提供预览。
- `stack-nest--app-{slug}`：Go 按唯一的 slug 查到目标容器，再由 Runner 转发到应用私有端口。应用尚未运行或数据库暂时不可用时返回 503。
- 其他一级域名由 Go 按固定标签和允许的前缀查询 `app_domains`，通过应用 ID 关联最新容器。所有入口共用一个 HTTP 端口，访问量按应用合计。
- 未配置的域名或不存在的项目：404。

后台和项目使用不同来源。上传站点自己的 `/api` 不会成为平台管理 API。

## 归属与会话

项目所有者保存在 PostgreSQL，创建时由服务端登录用户决定。目录、slug 和 UUID 用于定位资源，不能替代权限校验。

普通用户管理自己的项目，管理员管理全部，超管另管理角色、网络、应用域名和实例预算。[成员权限](../usage/README.md#登录与成员)由服务端校验。部署指定的超管身份在读取会话时生效，额外授予的角色保存在数据库中。调整角色时在同一事务内复核操作者权限和目标原角色，撤销目标的会话和验证码。

操作和登录事件共用轮转日志。成员视图按账号 ID 过滤，登录事件仅本人和超管可见，先过滤再分页。登录事件不保存验证码、会话令牌或 IP。

HTTPS 会话使用 Secure、HttpOnly、SameSite 和主机限定 Cookie。应用代理过滤管理 Cookie，限制应用 Cookie 的父域作用域。

站点和预览内容默认公开。预览按部署 ID 查找所属项目，仅在版本仍保留且项目未暂停时可访问。后台列表在数据库查询时按所有者筛选，管理员可查看全部项目。

## 上传与版本切换

浏览器上传 HTML 或归档时，默认从 512 KiB 分片开始，网络失败后逐步缩小至 64 KiB；服务端最大接收 4 MiB，末片可以更小。每次以服务端确认的偏移继续，连续失败后停止自动重试并保留进度。

完整接收后校验整个文件的 SHA-256。归档校验并解压，单 HTML 直接保存为 `index.html`；浏览器已经发送的字节不等于服务端已确认的字节。

每个项目保留当前版、上一版和一个草稿。发布通过同一数据卷内的目录移动切换；数据库与文件间保留恢复标记，启动时完成或撤销中断事务。该过程不承诺零停机。

草稿更新先在新版本目录校验文件，再在事务中核对正式版及旧草稿编号并切换引用，确认成功后清理旧文件。失败保留旧草稿；重复请求沿用固定上传编号，不能覆盖后来生成的版本。每个版本使用独立预览地址。

`pending`、`changes`、`trash` 是内部恢复目录，不能作为普通临时文件清理。`trash` 不是用户回收站。

## Docker 应用隔离

平台的四个服务在 Compose 网络中，每个用户应用另有独立 bridge。Runner 接入应用网络代理请求，应用不接入平台网络，也不发布宿主端口。

只有 Runner 挂载 Docker socket；API 通过私有 Unix socket 请求固定操作。Runner 只管理带本实例标签的资源，不接受任意宿主目录或宿主命令。自定义 Entrypoint 与 Cmd 只传给目标容器，不经过宿主 shell。

本地镜像包与静态站点分开续传。API 验证整包 SHA-256 后把文件交给队列，Runner 校验单镜像清单、平台、卷、层摘要和展开体积，使用自己的标签重建导入流。原始仓库标签不写入宿主 Docker。配置更新和重建按已部署的镜像 ID 复用。

应用沿用镜像 USER，可以是容器内 root；禁止 privileged、host 网络、Docker socket 和任意宿主挂载，并设置 CPU、内存、PID 与日志限制。

容器共享宿主内核，当前信任边界是个人和团队成员。Runner 持有 Docker 高权限，属于受信任组件。

### 联网保护

默认应用网络为 internal，不能主动访问公网。可选 Go 宿主服务维护自己的 nftables 表，只约束平台应用网桥。

规则允许公网和 Linux 本机服务，阻止配置的其他局域网目标；在 DNAT 前识别本机地址，因此宿主发布端口仍可访问。应用对访客连接的回复允许通过。

网卡地址与补充 CIDR 共同确定禁止范围。NAT 虚拟机只能识别自身网段，外部家庭网络需要补充配置。应用 DNS 使用指定公共解析器。

服务周期核对规则，状态缺失或过期时 Runner 拒绝新的联网操作。配置入口只对超管开放。[配置步骤](../deployment/NETWORK_EGRESS.md)

### 磁盘配额

CPU 与内存由 cgroups 限制，磁盘容量由 XFS Project Quota 限制。

传统 overlay2 的 size 约束容器可写层；Runner 为每应用的主目录 `data` 与附加目录 `volumes/<目标路径 SHA-256>` 设置同一 XFS 项目编号，共享容量和 inode 配额。命名卷不会自动受可写层上限约束。

配额需要 XFS、ftype=1、prjquota 和匹配的 Docker 存储布局。root 应用也不能通过被 seccomp 禁止的配额属性修改撤销限额。[启用步骤](../deployment/STORAGE_QUOTAS.md)

## 数据、备份与升级

| 存储             | 内容                                       |
| ---------------- | ------------------------------------------ |
| `postgres-data`  | 用户、会话、项目、版本、任务、配置密文     |
| `stacknest-data` | 站点、草稿、恢复标记、上传、日志、应用数据 |
| `runner-control` | 内部 Unix socket                           |
| `backup-status`  | 备份摘要，非完整备份                       |

`STACKNEST_AUTH_SECRET` 还派生 Docker 配置加密密钥，升级和迁移保留原值。

备份停止 API 和正在运行的应用，保存同一时点的数据库及文件，再恢复原状态。迁移包额外保存镜像与运行配置；未完成上传不打包。

应用更新失败只尝试恢复容器，不撤销应用自己的数据库或文件修改。[备份与升级](../deployment/OPERATIONS.md) · [迁移](../deployment/MIGRATION.md)

## 缓存

正式静态站点使用 `no-cache`：浏览器可保存，但每次使用前验证。Nginx 的 ETag 与 Last-Modified 命中时返回 304。

API、版本预览、Docker 应用和错误响应使用 `no-store`。Cloudflare 应尊重源站标头，避免同名 CSS 等文件仍使用旧缓存。

## 版本发布

GitHub Actions 按两仓库同名标签固定提交，检查、构建并实际启动三个镜像。成功后推送 GHCR、记录镜像摘要并生成部署包。

部署包只包含公开清单中的配置与工具，不带实例密码或业务数据。三个 IMAGE 固定摘要，用户显式升级，不自动跟随 latest。[发布步骤](RELEASING.md)

## 源码分工

| 目录                                             | 内容                        |
| ------------------------------------------------ | --------------------------- |
| `internal/httpserver`                            | 路由、认证边界与契约转换    |
| `internal/auth`、`internal/postgres`             | 邮箱、角色、数据事务        |
| `internal/project`、`internal/staticdeploy`      | 静态项目与文件发布          |
| `internal/resumable`、`internal/storage`         | 续传与空间保护              |
| `internal/containerapp`、`internal/dockerrunner` | 应用任务、Docker 操作与代理 |
| `internal/egress`                                | 宿主网络保护                |
| `cmd/stacknest-deploy`、`internal/deployclient`、`internal/deploytoken`、`skills/stacknest-deploy` | 自动部署 CLI、项目凭据与 AI Skill |
| `openapi`、`migrations`                          | 接口契约、数据库迁移        |
| `deploy`                                         | 入口、备份、迁移和部署工具  |
