# Docker 应用

仅制作或审查镜像时，直接按下方制作规范检查。部署前先在平台建立应用，空应用也能签发 Token。用 `app --help` 确认 CLI 支持所需命令。

## 目标与授权

先执行 `app status`，从 Token 自动识别 `appId / slug / url / generation / image`；不要求用户补填应用名。对照本次明确目标及保存的应用 ID，不只按 slug 选凭据。

平台和 CLI v1.8.0+ 支持选择镜像来源，空应用也可首次部署仓库镜像。按 `app status` 判断权限：

- `canDeployImage: true` 可用 `--image`，`canUploadImage: true` 可用 `--file`。两者都允许时优先按用户指定的来源。只有本地源码时优先本地构建上传，无需推送仓库。
- 缺少 `canDeployImage` 时先检查 CLI 版本。旧平台的空应用和镜像包应用只支持上传，仓库应用只支持同仓库更新。
- 权限不符或收到来源限制 403 时停止，请用户在「自动部署」签发对应权限的 Token。切换到镜像包会清除已保存的仓库拉取凭据。

用户明确要求部署指定镜像时可直接执行，不重复确认。仅要求查询、配置 Skill 或修改代码时不自动部署。Docker 没有预览命令；用户只要预览时，不把请求改成正式更新。

## 单镜像制作规范

本地镜像包和仓库镜像都使用单个 Linux amd64 容器，平台不运行 Compose。只对外提供一个 HTTP 入口，监听 `0.0.0.0` 的目标 `port`。不要把数据库密码或真实数据打进镜像。

- **持久化**：沿用应用的 `dataPath`。例如挂载 `/data`，把 MySQL、Redis 和上传文件的实际写入路径分别设为 `/data/mysql`、`/data/redis`、`/data/uploads`，确认各进程有写权限。需要持久化但未配置目录时，先在后台配置再部署。
- **卷检查**：用 `docker image inspect --format '{{json .Config.Volumes}}' "$tag"` 检查最终镜像。可不声明 `VOLUME`，若有声明（含基础镜像继承的卷），所有卷都须与 `dataPath` 或 `extraDataPaths` 中的路径逐一匹配。最多 1 个主目录和 7 个附加目录，路径不可嵌套。附加目录按路径保留数据，不要擅自改名或调整主目录。旧平台只支持主目录。挂载 `/data` 时不要另声明 `/data/mysql`。
- **进程管理**：内置 MySQL、Redis 时仅监听回环地址或使用 Unix 套接字。用 Supervisor 等管理进程，等依赖就绪再启动业务，关键进程持续失败时让容器退出。收到停止信号先停业务，再让数据库正常落盘退出。
- **资源与健康**：按应用实际配额限制连接池和缓存。单容器默认上限 1 核、1024 MiB，超管可调整，进程和线程合计最多 128 个。`healthPath` 仅在关键依赖可用时返回 2xx，未配置时平台只检查端口。
- **初始化与验证**：只在首次空库时初始化。用临时数据目录启动并写入测试记录，重建容器后挂回同一目录，确认记录仍可读。数据库迁移前先备份并验证兼容性，回退容器不会回滚数据库。

## 本地构建和直接上传

使用 v1.5.0+。确认 `app status` 的 `canUploadImage` 为 true，核对 `port / healthPath / dataPath / extraDataPaths` 和当前 `generation`。空应用显示 `empty`。仅使用用户授权的项目和构建上下文，检查 Dockerfile、.dockerignore 和运行端口。Token、密钥及导出包放在构建目录外，切勿作为构建参数或镜像内容。已有镜像包可跳过构建和导出。

```bash
docker build --platform linux/amd64 -t "$tag" .
docker save -o "$archive" "$tag"
"$cli" app deploy --url "$url" --token-file "$tokenFile" --file "$archive" --expected-generation "$generation"
```

只用单个 Linux amd64 镜像的 docker save .tar，归档和解压各限 2 GiB。不用 docker export，也无需推送仓库。上传中断用同一包、原 `--request-id` 和 `--expected-generation` 续传。校验失败或代次冲突时停止。缺少 Docker 或权限不匹配时说明阻碍，不擅自推送到公网。

## 仓库镜像

空应用或镜像包应用可指定可匿名拉取的仓库镜像。已有仓库时只允许更换**同一仓库地址的版本**，保留代理前缀，优先使用不可变 SHA-256 摘要。两种方式均沿用端口、环境变量、资源、健康路径、启动参数和持久化目录。缺少配置时请用户在控制台补齐。新建应用可导入 `docker run`，只提取配置，不迁移命名卷文件。Entrypoint、Cmd 可在高级设置按 JSON 数组配置，勿放密钥。

缺少新镜像地址时，只询问该项；不把当前镜像当成待部署的新版本。没有用户相应授权，不额外构建、推送镜像或修改项目 CI。

## 仓库部署与通用查询

下面是 Bash 示例；PowerShell 使用 `& $cli`。使用已有凭据环境变量时省略 `--token-file`。

```bash
"$cli" app status --url "$url" --token-file "$tokenFile"
"$cli" app deploy --url "$url" --token-file "$tokenFile" --image "$image"
"$cli" app status --url "$url" --token-file "$tokenFile" --generation "$generation"
"$cli" app wait --url "$url" --token-file "$tokenFile" --generation "$generation"
```

`app deploy` 直接更新正式应用，默认最多等待 75 分钟，可按需要指定 `--timeout 90m`。保留回执中的 `appId / generation / status / url`。`ready` 表示该任务已通过配置的就绪检查；非零退出码是失败，旧容器仍可访问也不代表本次更新成功。

只有用户明确要求只提交时才用 `--no-wait`；返回 `pending / deploying` 只表示已入队或正在处理，不能报告已上线。

## 中断与结果不明

- 等待超时、网络断线或 Ctrl+C 不取消后台任务。用原回执的 `generation` 执行 `app status` 或 `app wait`；不要重新 `app deploy` 来“继续”。
- 提交未确认时，CLI 错误会给出原 `request-id` 和 `expected-generation`。先核对状态；需要重试时同时沿用两者与原镜像：

  ```bash
  "$cli" app deploy --url "$url" --token-file "$tokenFile" --image "$image" \
    --request-id "$requestId" --expected-generation "$expectedGeneration"
  ```

- 缺失原编号且不能确认提交结果时，只查询并说明情况，不自动生成新请求。每应用只保留最近一次自动部署回执；409 或代次变化时停止，不跟随别人的新任务或换基线覆盖。
- 401 / 403、镜像地址、权限、容量问题不循环重试。失败可在后台“失败详情”查看启动输出；恢复旧容器不撤销数据库或文件变更。

返回确切任务状态及应用地址，按应用实际页面或用户提供的健康路径验证；后端服务不一定在根路径提供页面。访问验证失败不重新部署。

## 接入 GitHub Actions

用户要求配置 CI 时，参考[工作流模板](https://github.com/zby909/stack-nest-server/blob/main/examples/github-actions/deploy-docker.yml)，按项目实际 Dockerfile、分支和镜像仓库调整。配置 `STACKNEST_URL`、固定的 `STACKNEST_CLI_VERSION`，将应用 Token 存为 Secret `STACKNEST_DEPLOY_TOKEN`。

CI 构建并推送 Linux amd64 镜像，使用本次构建摘要部署并等待结果。同一应用串行执行，部署 Token 只注入部署步骤，不在外部 PR 中使用。代理前缀 `STACKNEST_IMAGE_PREFIX` 只加在提交给 StackNest 的地址上，推送仍到真实仓库；私有镜像拉取凭据在平台维护。
