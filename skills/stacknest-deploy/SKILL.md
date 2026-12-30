---
name: stacknest-deploy
description: "为 StackNest 编写或检查 Dockerfile、打包单容器多进程应用、部署静态网站或 Docker 应用。支持镜像包部署前检查、上传、仓库镜像更新、空应用首次部署、自动部署、续传和结果查询。不用于安装平台。"
---

# StackNest 部署

使用 `stacknest-deploy` CLI 执行上传、校验和发布。除非用户明确要求，遇错不改用浏览器登录、上传或发布，也不自行重写 HTTP 请求。

如果 AI 工具拦截了终端执行、文件读取或联网，请说明具体受阻的操作，并申请该操作需要的权限。CLI 尚未运行时，不要把问题归因于管理端地址或 Token。获准后从受阻步骤继续，无需默认开启完全访问。

## 选择流程

- HTML / HTM / ZIP / RAR 或静态构建产物按[静态站点](references/static.md)处理。用户已授权静态部署时，核对目标后继续上传，缺少默认首页时由用户选择。默认生成预览，明确要求上线时发布该次确切版本，不重复确认。
- 为 StackNest 编写 Dockerfile、构建或检查镜像时，先读 [Docker 应用](references/docker.md) 的「单镜像制作规范」。仅制作镜像时按目标端口和持久化目录适配，无需 Token 或安装 CLI，不推送、不部署。
- 只需核对镜像包与指定应用是否匹配时，读 [Docker 应用](references/docker.md)，用 `app status` 确认目标和代次，再执行 `app check --file app.tar --expected-generation N`。报告阻断项、建议和未验证的运行条件后结束，不上传、不部署。
- Docker 首次部署、上传、更新或查询时读 [Docker 应用](references/docker.md)。核对镜像来源、端口、健康路径和持久化目录。已获部署授权时，v1.10.0+ CLI 直接运行 `app deploy --file`，上传前会自动预检，无需另跑 `app check`。阻断时停止。`app deploy` 直接更新正式应用。查询或配置请求不授权部署。
- 默认沿用应用配置。v1.10.0+ 平台和 CLI 支持 `--config-file`。仅在用户明确要求核对或应用补丁、`app status` 返回 `canConfigure: true` 时引用用户指定的私有 JSON 文件。仅授权检查时只执行 `app check`。不读取或输出文件内容，不把凭据放入镜像、代码或聊天。若权限不足，停止并说明需要勾选「允许修改应用配置」，不丢弃补丁继续部署。
- 用户仅要求初始化或配置客户端时，验证连接和绑定目标后结束，不上传、不发布。类型未知且已有 Token 时，可用只读 `status`、`app status` 识别。两个都拒绝认证时修复凭据，不猜目标。
- 用户要求更新本 Skill 时，从[官方 Skill 目录](https://github.com/zby909/stack-nest-server/tree/main/skills/stacknest-deploy)同步到当前安装目录，保留已有的 `references/local-config.md`（含平台预填地址和私有配置）。

## 连接与本机配置

管理端应使用后台根地址，例如 `https://admin.example.com`。用户复制的是已确认的后台页面（如 `/projects/项目名/settings`）时，只取同一来源的协议、主机和端口。不能把项目站点、预览链接或 API 地址当作管理端。提示地址格式不正确时，先核对预填地址和本次输入，再用根地址执行只读 `status` 或 `app status`。来源不明或与已有凭据绑定冲突时停止。

1. 读取 [本机配置](references/local-config.md)。依次使用本次指定的地址、项目配置或 `STACKNEST_URL`、已绑定的管理端、平台预填的默认管理端。有地址就不再询问。不同管理端之间不复用 Token；地址与凭据绑定冲突时先停止核对。依次检查已配置的 CLI、PATH 和下方默认位置，不遍历其他项目寻找凭据。
2. 用 `version`、`--help` 检查 CLI 和平台兼容性。静态上传需 `v1.0.0-rc.2+`，替换草稿需 `v1.0.0-rc.4+`，Docker 仓库部署需 `v1.0.0-rc.10+`，本地镜像包部署需 `v1.5.0+`，空应用首次部署仓库镜像或双来源授权需 `v1.8.0+`。独立 `app check` 和 `app deploy --file` 自动预检需 `v1.10.0+` CLI 和可返回 `canUploadImage` 的平台。工具缺失或版本过低时按下方步骤安装兼容版本。
3. 已有对应的 `STACKNEST_DEPLOY_TOKEN` 时直接使用，不打印凭据值。只询问仍缺少的 Token 文件路径或管理端地址。CLI 缺失时按下方规则安装。**不用索要项目名称或 slug**；目标由 Token 查询识别。
4. 静态执行 `status`，读取 `id / slug / siteUrl`；Docker 执行 `app status`，读取 `appId / slug / url`。展示识别结果即可；只有与用户明确目标或保存的身份不符、或多个凭据无法选择时才澄清。Token 只绑定一个已有资源，静态和应用凭据不能混用。
5. 配置验证后，在私有安装副本的 `references/local-config.md` 或用户指定私有位置，记录 CLI 路径、URL、资源类型、ID、slug、访问地址和 Token 文件路径。保留其他资源记录，不保存 Token 原文。受 Git 跟踪的模板不写本机配置；没有可写私有位置或用户要求仅本次使用时不保存，也不阻断已授权操作。

尚无 Token 时，引导用户在后台创建：静态在“项目详情 → 设置 → 自动部署”，需要正式发布时授予发布权限；Docker 在“应用详情 → 自动部署”，它可直接更新正式应用。只接收 Token 文件路径，不让用户把内容发进聊天。

## CLI 安装位置

用户指定的位置优先，已有兼容工具继续复用。首次安装或需要另装兼容版本时，默认使用以下用户级位置，供不同项目共用：

| 系统 | 默认可执行文件 |
| --- | --- |
| Windows | `%LOCALAPPDATA%\StackNest\bin\stacknest-deploy.exe` |
| macOS | `"$HOME/Library/Application Support/StackNest/bin/stacknest-deploy"` |
| Linux | `${XDG_DATA_HOME:-$HOME/.local/share}/stacknest/bin/stacknest-deploy` |

展开环境变量和用户目录后使用绝对路径。识别系统与架构，从[官方发布页](https://github.com/zby909/stack-nest-server/releases)下载兼容版本到临时目录，校验配套 SHA-256 并运行 `version` 核对后，再安装到目标位置；保留 LICENSE / NOTICE，Unix 下设置可执行权限。安装失败保留原工具，不自动迁移或删除旧路径。

macOS（`uname -s` 为 `Darwin`）按 `uname -m` 选包，`arm64` 对应 `darwin-arm64`，`x86_64` 对应 `darwin-amd64`。例如下载官方附件 `stacknest-deploy-版本-darwin-arm64.tar.gz` 和对应的 `.sha256` 文件，在同一目录执行 `shasum -a 256 -c stacknest-deploy-版本-darwin-arm64.tar.gz.sha256`。“版本”须含 `v` 前缀。

默认路径含空格，使用 `cli="$HOME/Library/Application Support/StackNest/bin/stacknest-deploy"`。先运行 `"$cli" version` 检查本机执行情况（不发请求），再用 `"$cli" status` 和已配置的地址、凭据核对静态项目。失败时报告所在步骤、退出码和脱敏错误，不关闭系统安全功能。

将实际 CLI 路径记入私有配置，后续直接复用。不需要修改 PATH 或管理员权限。默认位置不可写时再询问替代位置，不退回每个项目各装一份。

## 执行与交付

- 凭据交由 CLI 从 `--token-file` 或已有环境变量读取，不拼入命令行、写进 Skill、源码、Git 或输出。远程使用 HTTPS，HTTP 仅用于本机回环隧道。
- 参数分别传递，检查退出码；标准输出为 JSON，标准错误为进度，分别解析。CLI 已有有限重试，额外恢复按对应流程执行。
- 鉴权、校验、配额和版本冲突时停止；不通过改目标、改基线、丢弃草稿或无限重试强行完成。
- 保存本次回执中的版本或任务代次，后续确认、续传、等待都绑定原目标，不盲目跟随最新任务。
- 访问返回地址，按站点内容或应用实际入口核实。区分“部署已完成”和“外网访问验证未完成”，不因访问验证失败再次部署。
- 返回资源、实际状态、链接和必要编号。静态预览默认公开；Docker 失败恢复容器不等于撤销业务数据变化。
