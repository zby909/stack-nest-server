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

直接上传需要 v1.5.0 或更新版本的 CLI 和平台。本地构建前检查 `.dockerignore`，将 Token、密钥和导出的镜像包放在构建目录外。

```bash
stacknest-deploy app status --token-file /私有目录/app.token
docker build --platform linux/amd64 -t myapp:v1 .
docker save -o ../myapp.tar myapp:v1
stacknest-deploy app deploy --file ../myapp.tar --token-file /私有目录/app.token
```

上传中断时，用原文件和输出中的 `--expected-generation`、`--request-id` 续传。任务已提交则直接等待该代次。

仓库来源改用以下命令。

```bash
stacknest-deploy app deploy --image ghcr.io/owner/app@sha256:实际摘要 \
  --token-file /私有目录/app.token
```

PowerShell 使用 `./stacknest-deploy.exe`。也可通过环境变量 `STACKNEST_DEPLOY_TOKEN` 注入 Token。

空应用或镜像包应用可首次指定可匿名拉取的仓库镜像。已有仓库时只允许更换**同一仓库地址的标签或摘要**，并沿用拉取凭据。更换仓库地址请在后台操作。切换到镜像包会清除仓库凭据。两种方式都保留端口、环境变量、资源、健康路径和数据目录。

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
