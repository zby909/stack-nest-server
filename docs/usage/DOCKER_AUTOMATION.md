# 自动部署 Docker 应用

可在本机构建后直接上传，也可以让 CI 推送到镜像仓库。CLI 默认等待部署及健康检查完成，失败返回非零退出码。

## 准备

1. 选择现有应用，或在「Docker 应用 → 创建空应用」填好端口和运行配置。
2. 打开「自动部署」创建 Token，选择镜像包（`--file`）、仓库镜像（`--image`）或两者均可。空应用也能直接部署公开仓库镜像。
3. Token 存入私有文件或 GitHub Secret，不写进代码、聊天或命令行参数。

选择来源需使用 v1.8.0+ 平台和 CLI。用 `app status` 查看上传权限 `canUploadImage` 和仓库权限 `canDeployImage`。旧 Token 权限不变，来源不符会返回 403，需重新签发。

Token 原文只显示一次，默认 30 天有效，最多保留 10 个，可随时撤销。过期、创建者失去权限或应用归属变化后，后续请求被拒绝。撤销不会取消已接受的后台任务。

## 交给 AI

在应用「自动部署」中点击「交给 AI 部署」，下载并安装 Skill。平台会预填已配置的 HTTPS 管理地址。告诉 AI 本地项目目录或新镜像地址，以及应用 Token 文件路径。更新时保留 `references/local-config.md`。

可以说「用 stacknest-deploy 把当前项目在本地构建成镜像，直接上传并部署，等健康检查通过后给我链接」。AI 可以用 Token 识别应用、端口和检查路径。

## 本机使用

按 [CLI 下载与校验](README.md#下载-cli)准备工具。将 `STACKNEST_URL` 设为管理端 HTTPS 地址，本机 SSH 隧道也可使用 `http://localhost:18080`。

### 可选的应用配置补丁

v1.10.0+ 平台和 CLI 支持在空应用首部署或已有应用更新时同时修改配置。创建应用 Token 时勾选「允许修改应用配置」，通过 `app status` 确认 `canConfigure` 为 `true`。此项默认关闭，旧 Token 没有该权限。配置权限独立于镜像来源，无权提交补丁时服务端返回 403。Token 不允许单独保存配置，也不能修改资源配额、应用身份、域名或仓库拉取凭据。

将私有 JSON 文件放在仓库、构建目录和上传包之外，仅允许部署账号读取。CLI 的 `--config-file` 只接收文件路径。不要把文件内容发给 AI、输出到 CI 日志或写入命令行。下面的示例将删除 `OLD_FLAG`，请按需删改字段。

```json
{
  "port": 8080,
  "healthPath": "/ready",
  "dataPath": "/app/data",
  "extraDataPaths": ["/app/cache"],
  "entrypoint": ["/app/server"],
  "cmd": ["serve", "--http"],
  "envPatch": {"MODE": "prod", "OPTIONAL": "", "OLD_FLAG": null}
}
```

- 只提供需要修改的字段。省略字段保留原值。`envPatch` 逐键增改，空字符串保留为空值，`null` 仅用于删除指定变量。服务端合并后最多 64 个变量，总长度 16 KiB。不能提交完整 `env`、`replaceEnv`、未知字段或重复键。整个部署请求最多 512 KiB。
- `cmd`、`entrypoint` 是参数数组，`[]` 恢复镜像默认值。`healthPath` 设为 `""` 使用端口检查。`extraDataPaths` 整体替换，`[]` 清除附加目录。清除所有挂载时同时传 `"dataPath": ""` 和 `"extraDataPaths": []`。主目录与附加目录互换会改变数据映射，修改目录不会迁移数据。
- 自动部署 API 和 CLI 不返回环境变量值、启动参数或仓库密码。即使没有配置权限，**镜像程序也能读取自身运行环境和挂载数据**。只授权可信的镜像和部署流程。

以下三条命令按需选一条。`app check` 只查询状态并本地检查，补丁不发送到服务器。`app deploy --file` 会自动执行相同检查。两者按合并后的端口和目录核对镜像声明。服务端依据已加密保存的完整配置复核原参数和变量合并后的限制。

```bash
stacknest-deploy app check --file ../myapp.tar --config-file /私有目录/patch.json --expected-generation 7 --token-file /私有目录/app.token
stacknest-deploy app deploy --file ../myapp.tar --config-file /私有目录/patch.json --expected-generation 7 --token-file /私有目录/app.token
stacknest-deploy app deploy --image example/app:v2 --config-file /私有目录/patch.json --expected-generation 7 --token-file /私有目录/app.token
```

部署时补丁仅随最终请求的 `configPatch` 提交。镜像和配置按同一代次入队。失败或取消后恢复原配置，包括首次部署前的空应用配置，已写入的数据不回退。重试时保持原 Token、镜像、请求编号、基线和补丁。相同请求只取回原回执，改变或省略原补丁会产生冲突。冲突时核对 `app status`，不要直接更换基线覆盖。

### 镜像包部署前检查

v1.10.0+ CLI 的 `app deploy --file` 默认在上传前执行本地预检。直接部署时无需另跑 `app check`。预检复用部署已查询的应用状态和已打开的文件，不额外发送请求。遇到阻断会在创建上传前退出，端口警告写入标准错误，标准输出仍保留给部署回执。

只需要检查时，使用 `stacknest-deploy app check --file app.tar [--expected-generation N]`。它使用应用 Token 查询 `app status`，随后在本地解析归档，不上传、不部署，也不修改应用配置。已有 `.tar` 时无需 Docker。管理端需提供 `canUploadImage`，缺少明确上传授权时预检会停止。

先核对 `appId` 和 `generation`。以下示例假设代次为 7，请替换为实际值。省略 `--expected-generation` 时检查当前代次，指定时须为正整数。直接上传需要 v1.5.0 或更新版本的 CLI 和平台。本地构建前检查 `.dockerignore`，将 Token、密钥和导出的镜像包放在构建目录外。已有镜像包可跳过构建和导出。

```bash
stacknest-deploy app status --token-file /私有目录/app.token
docker build --platform linux/amd64 -t myapp:v1 .
docker save -o ../myapp.tar myapp:v1
```

只读预检和正式部署选用对应命令。需要独立 JSON 报告时执行以下命令。

```bash
stacknest-deploy app check --file ../myapp.tar --expected-generation 7 --token-file /私有目录/app.token
```

标准输出为 JSON。脚本应同时检查退出码、`ok`、`appId` 和 `generation`。

| 字段 | 含义 |
| --- | --- |
| `blockers` | 阻断项数组，每项有 `code` 和 `message`。有阻断时 `ok` 为 `false`，退出码为 1，参数或连接配置错误为 2。 |
| `warnings` | 建议数组，格式相同。未声明 TCP 端口或声明不含应用端口只给出建议。仅有建议时退出码为 0。 |
| `archiveBytes`、`image.sizeBytes` | 前者是本地归档字节数，后者是所有层解压后的 tar 字节总量。目标或文件检查提前失败时会省略尚未取得的字段。 |
| `port`、`image.ports`、`image.volumes` | 应用端口、镜像声明的 TCP 端口和卷。每个声明卷须精确匹配 `dataPath` 或 `extraDataPaths` 之一。`/data` 无法覆盖声明的 `/data/db`。 |
| `runtimeVerified` | 恒为 `false`。预检无法确认进程监听、健康路径、目录可写性、服务器剩余空间或迁移兼容性。 |

预检支持单个 Linux amd64 镜像的 `docker save` tar。经典布局和 OCI blob 布局都须包含根 `manifest.json`。归档、普通或 gzip 层解压总量、文件逻辑大小总量各限 2 GiB，文件名最长 200 字节。最多 125 层，清单和配置各限 1 MiB。空层镜像也需声明 `rootfs.type` 为 `layers`，`diff_ids` 数量须与层数相符。允许多层引用同一个 OCI blob，每次引用分别计量。重复文件名、多个镜像、引用缺失、危险路径或超限元数据会阻断。服务端仍会校验层摘要、授权和代次，并执行实际导入和就绪检查。

### 正式部署

确认目标和权限后，使用同一文件、Token 和已核对的代次部署。若应用正在执行任务或代次已变，先查明原因，不要自动覆盖新版本。若需要同时调整端口或挂载目录，按上节使用已授权的配置补丁。

```bash
stacknest-deploy app deploy --file ../myapp.tar --expected-generation 7 --token-file /私有目录/app.token
```

上传中断时，用原文件和输出中的 `--expected-generation`、`--request-id` 续传。原代次上的续传仍做预检。提交结果不明且当前代次已前进一代时，原请求可按原基线尝试取回回执，服务端会重新核对权限和请求归属。已确认提交的任务直接等待该代次。

仓库来源改用以下命令。

```bash
stacknest-deploy app deploy --image ghcr.io/owner/app@sha256:实际摘要 \
  --token-file /私有目录/app.token
```

PowerShell 使用 `./stacknest-deploy.exe`。也可通过环境变量 `STACKNEST_DEPLOY_TOKEN` 注入 Token。

空应用或镜像包应用可首次指定可匿名拉取的仓库镜像。已有仓库时只允许更换**同一仓库地址的标签或摘要**，并沿用拉取凭据。更换仓库地址请在后台操作。切换到镜像包会清除仓库凭据。未携带补丁时，两种方式都保留端口、环境变量、资源、健康路径和数据目录。

标准输出为 JSON，进度写到标准错误。`deploy` 默认最多等待 75 分钟，可用 `--timeout 90m` 调整。`--no-wait` 仅返回入队回执，不代表部署成功。

断线或 Ctrl+C 不取消服务器任务。用回执中的代次继续查询或等待：

```bash
stacknest-deploy app status --generation 8 --token-file /私有目录/app.token
stacknest-deploy app wait --generation 8 --token-file /私有目录/app.token
```

代次变化时停止，不跟随其他更新。提交请求自动有界重试且保持原请求编号；若提交未确认，先查看后台，再按 CLI 输出的原 `--request-id` 和 `--expected-generation` 重试。每应用只保存最近一次提交回执，不能把旧任务重放为新部署。

## GitHub Actions

将 [工作流模板](../../examples/github-actions/deploy-docker.yml) 复制到**用户应用仓库**的 `.github/workflows/deploy.yml`，仓库中应已有 Dockerfile。

| 配置 | 内容 |
| --- | --- |
| Variable `STACKNEST_URL` | 管理端 HTTPS 地址，Runner 必须能访问 |
| Variable `STACKNEST_CLI_VERSION` | 确切的 CLI 版本号，例如 `v1.0.2` |
| Secret `STACKNEST_DEPLOY_TOKEN` | 本应用的部署 Token |
| Variable `STACKNEST_IMAGE_PREFIX`（可选） | 镜像代理前缀，如 `gh-proxy.com/docker/`；直连留空 |

模板在 `main` 推送或手动运行时，构建 Linux amd64 镜像、推送 GHCR，并把本次构建的摘要交给平台。默认镜像地址为小写的 `ghcr.io/账号/仓库`，须与后台所填仓库相同；按实际 Dockerfile、构建参数和主分支调整。

后台使用镜像代理时，前缀只用于提交给 StackNest 的地址；构建推送仍发往 GHCR。

私有 GHCR 镜像仍需在 StackNest 后台配置可拉取该包的凭据，构建任务的 `GITHUB_TOKEN` 不会自动交给服务器。部署 Token 只注入部署步骤；模板不在 Pull Request 上使用它，并串行部署同一仓库的应用。

更新失败仍沿用平台已有的旧容器恢复逻辑，**不撤销应用数据库或文件变更**。原理见 [Docker 应用](DOCKER_APPS.md)，接口见 [自动部署协议](../../openapi/app-automation.yaml)。静态站点继续使用[原有流程](AUTOMATION.md)。
