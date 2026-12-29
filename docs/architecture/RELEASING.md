# 发布版本

[后端工作流](../../.github/workflows/release.yml)统一发布镜像与部署包，前端使用独立仓库的同名标签。

## 准备

- 两个仓库启用 Actions，后端允许 `contents: write` 和 `packages: write`。
- 前端默认是同账号的 `stack-nest-web`。改名 / Fork 时设置 Actions Variable `STACKNEST_WEB_REPOSITORY=账号/仓库`。
- 私有前端需要 Secret `STACKNEST_WEB_READ_TOKEN`，仅授权读取其内容。

## 发布

先推送代码，再按顺序推送标签；版本号换为实际值：

先在 web 仓库执行：

```bash
git tag -a v1.0.0 -m "StackNest v1.0.0"
git push origin v1.0.0
```

再在 server 仓库执行：

```bash
git tag -a v1.0.0 -m "StackNest v1.0.0"
git push origin v1.0.0
```

后端标签触发发布。`v1.0.0-rc.1` 等标签生成预发布。也可在 **Publish release → Run workflow** 填两个仓库已存在的标签。

不要移动已发布标签或提前创建同名 Release。

## 产物

工作流固定源码提交，检查、构建并实际启动镜像，再推送 GHCR。构建任务保存部署包和 CLI；发布任务先上传到草稿，核对全部附件的 SHA-256 后才公开 Release。

推送前使用独立数据库与临时 TLS 邮箱，从真实浏览器完成登录、上传、预览、发布、更新和回退；任何一步失败都停止发布。部署包包含首次配置向导 `bin/stacknest-setup`。

| 产物                                | 内容                    |
| ----------------------------------- | ----------------------- |
| `stacknest-app`                     | API 与 Runner           |
| `stacknest-web`                     | 前端与 Nginx            |
| `stacknest-migrate`                 | 数据库迁移              |
| `stacknest-版本-linux-amd64.tar.gz` | Compose、模板和维护工具 |
| 同名 `.sha256`                      | 校验文件                |
| `stacknest-deploy-版本-系统-架构` | 独立部署 CLI，支持 Linux / Windows / macOS 的 amd64 / arm64，附校验文件 |

镜像路径为 `ghcr.io/账号/stacknest-组件:版本`。部署包固定镜像摘要，不自动跟随 latest。

构建时把同一版本及各仓库提交号注入 API 和 Web，后台“服务器状态”可查看。手动构建镜像可传 `--build-arg VERSION=版本 --build-arg REVISION=提交号`；未传则标为 dev / unknown。镜像与部署包同时携带 LICENSE / NOTICE。

首次发布后确认三个包均为 Public，验证未登录拉取。流程不会部署使用者的服务器。

## 隔离发布冒烟

在 Linux amd64 测试机或 CI 使用配套的 `server/` 与 `web/` 检出目录。准备 Go、Docker Engine、Buildx、Compose 和[浏览器测试依赖](DEVELOPMENT.md#部署工具检查)。为 `stacknest-app`、`stacknest-web`、`stacknest-migrate` 准备同一前缀、版本和实际提交号的本地镜像。从 `server/` 运行现有入口，替换示例前缀和版本。

```bash
python3 deploy/check_release.py --image-prefix local --version v1.10.0
```

脚本创建随机 Compose 项目，沿用独立数据库、临时 TLS 邮箱、回环 Nginx 和 Runner。它编译当前源码的 `stacknest-deploy` 和 [smoke-http](../../deploy/smoke-http/main.go)，本地构建三个单镜像包，执行 `docker save` 后移除构建标签。Runner 通过真实上传和导入获得镜像。

1. 浏览器完成静态站点回归后，复用登录会话创建空应用和允许上传及修改配置的临时 Token。首版用 `--config-file` 设置端口、健康检查、环境变量和两个挂载目录。每次 `app check` 和 `app deploy --file` 都使用相同的归档、配置和基线代次。
2. v1 经匿名 HTTP 入口将计数从 0 写到 1。v2 从附加持久化目录 `/app/data` 读到 1，再写到 2。两个版本的镜像编号应不同。
3. 故障版修改变量和健康检查，通过预检后在启动时主动退出。CLI 须返回非零，失败代次须有对应的启动日志和失败记录。原 v2 容器、变量名和检查路径应恢复，匿名入口仍应返回 v2 和计数 2。
4. 在 `GET /api/apps/{id}/deployments` 核对 `rollback` 指向 v1 的原始代次、镜像引用和镜像编号。通过管理会话提交 `POST /api/apps/{id}/rollback`，`expectedGeneration` 使用失败代次，`targetGeneration` 使用 v1 代次。收到 202 后只等待新代次，确认运行镜像回到 v1，计数仍为 2。

结束时撤销临时 Token，删除测试应用，等待管理接口和匿名入口均返回 404。浏览器脚本在本轮临时目录写入完成标记，配套 Web 脚本缺失该步骤时发布检查会失败。编排脚本销毁本次 Compose 项目和数据卷，按本次实例标签和镜像标签清理残留容器、网络和镜像。

## 重试

| 失败阶段               | 处理                             |
| ---------------------- | -------------------------------- |
| 前端检出               | 仓库名、同名标签、私有仓库凭据   |
| 检查 / 构建            | 查看日志，修复代码后用新版本标签 |
| GHCR 推送              | Packages 权限、仓库关联          |
| `publish` 失败 | 点击 **Re-run failed jobs**，复用同一次构建的包，无需重建镜像 |

发布器按草稿 ID 续传同一次构建的附件。遇到临时错误或同名冲突时会等待 GitHub 同步，再核对大小和 SHA-256。全部附件核对通过后才公开版本。

构建材料和浏览器失败报告保留 7 天。材料过期后需重新构建；若已有未完成草稿，先核对原因，不能用新构建覆盖其附件。

[用户部署](../deployment/INSTALL_RELEASE.md) · [流程原理](README.md#版本发布)
