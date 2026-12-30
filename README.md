<div align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/stacknest-banner-dark.svg">
    <img src="docs/images/stacknest-banner.svg" alt="StackNest — Your projects. Your server." width="1280">
  </picture>

  <p><strong>在自己的服务器上发布静态站点，运行 Docker 应用。</strong></p>
  <p>StackNest 是面向个人和小团队的自托管部署平台，支持网页操作、命令行和 AI 助手。</p>

  <p>
    <a href="docs/deployment/INSTALL_RELEASE.md"><strong>安装平台 →</strong></a> ·
    <a href="#看看界面">界面预览</a> ·
    <a href="#下载指南">下载指南</a> ·
    <a href="#交给-ai-部署">AI 部署</a> ·
    <a href="docs/README.md">文档</a>
  </p>

  <p>
    <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-2563eb?style=flat-square" alt="Apache-2.0 license"></a>
    <a href="https://github.com/zby909/stack-nest-server/releases/latest"><img src="https://img.shields.io/github/v/release/zby909/stack-nest-server?style=flat-square" alt="最新正式版"></a>
    <a href="go.mod"><img src="https://img.shields.io/badge/backend-Go-00add8?style=flat-square&amp;logo=go&amp;logoColor=white" alt="Built with Go"></a>
    <a href="https://github.com/zby909/stack-nest-server/actions/workflows/check.yml"><img src="https://github.com/zby909/stack-nest-server/actions/workflows/check.yml/badge.svg" alt="Server checks"></a>
  </p>
</div>

- **[发布静态站点](examples/README.md#静态站点)**　上传单个 HTML、ZIP 或 RAR，先分享预览链接，确认后再发布。更新或回退都沿用原网址。
- **[运行 Docker 应用](examples/README.md#docker-应用)**　填写镜像地址，或直接上传 `docker save` 导出的镜像包。可查看日志、健康状态和资源用量，也能[回退到上一版镜像](docs/usage/DOCKER_APPS.md#回退到上一版镜像)。
- **[与团队协作](docs/usage/README.md#登录与成员)**　按邮箱邀请成员，设置每人的应用数量和内存预算，从操作日志查看谁在何时更新了项目。

> [!NOTE]
> 适合彼此信任的团队。邮箱登录保护管理后台，**已发布的站点、Docker 应用和预览链接默认公开**。

## 看看界面

以下截图来自使用示例数据的管理台。也可以[在本机体验交互界面](https://github.com/zby909/stack-nest-web/blob/main/stacknest-html-design-neutral/README.md)，无需启动后端。

![StackNest 静态项目管理界面，展示项目列表、发布状态和存储用量](https://raw.githubusercontent.com/zby909/stack-nest-web/main/docs/images/projects-desktop.png)

<details>
  <summary><strong>Docker 应用详情 · 健康检查、资源用量与访问统计</strong></summary>
  <br>
  <img src="https://raw.githubusercontent.com/zby909/stack-nest-web/main/docs/images/app-detail-desktop.png" alt="应用的健康状态、内存、磁盘和近七天访问情况">
</details>

<details>
  <summary><strong>手机布局 · 深色主题与平台诊断</strong></summary>
  <br>
  <p align="center"><img src="https://raw.githubusercontent.com/zby909/stack-nest-web/main/docs/images/projects-mobile.png" alt="手机上的项目列表" width="320"></p>
  <img src="https://raw.githubusercontent.com/zby909/stack-nest-web/main/docs/images/system-desktop.png" alt="深色主题下的服务器状态与平台诊断">
</details>

## 下载指南

| 你想做什么 | 从哪里开始 |
| --- | --- |
| 安装平台 | 下载 `stacknest-vX.Y.Z-linux-amd64.tar.gz`，按[安装指南](docs/deployment/INSTALL_RELEASE.md)启动整套服务，无需单独安装前端。 |
| 用 CLI 或 CI 更新项目 | 下载配套的 [`stacknest-deploy` 工具包](docs/usage/README.md#下载-cli)，按运行命令的电脑选择系统和架构。 |
| 让 AI 部署项目 | 在管理台点「自动部署 → 交给 AI 部署」下载带管理地址的 Skill，或手动配置 [GitHub 通用版](skills/stacknest-deploy/)。 |

平台和 CLI 都在 [GitHub Releases](https://github.com/zby909/stack-nest-server/releases/latest) 下载。同名的 `.sha256` 文件用于校验下载包。

**平台**通过 Docker Compose 运行在一台 Linux amd64 服务器上。准备好域名、HTTPS 证书和 SMTP 发信邮箱。没有公网 IP 时可参考[家用电脑部署](docs/deployment/HOME_SERVER_TUNNEL.md)。

**每个 Docker 应用**运行一个 HTTP 容器。请在本地或 CI 构建镜像，平台不构建源码，也不执行用户的 Compose 文件。[镜像要求与兼容性](docs/usage/DOCKER_APPS.md#复用已有镜像)

## 交给 AI 部署

可以先在管理台创建空项目或空应用，预留访问地址。在「自动部署」中创建专属 Token，存到代码仓库外的私有文件。安装 Skill 后，告诉 AI 文件路径，不要把 Token 原文发进聊天。

- **[静态项目](docs/usage/AUTOMATION.md#让-ai-使用)** 默认先生成预览，确认后再发布。
- **[Docker 应用](docs/usage/DOCKER_AUTOMATION.md#交给-ai)** 直接更新正式服务。创建 Token 时选择允许的镜像来源。若要同时调整环境变量、端口或持久化目录，勾选「允许修改应用配置」。

**示例指令 · 上传本地镜像包**

> 用 StackNest 部署当前项目。Token 文件在 `../app.token`。请在本机构建 Linux amd64 镜像，检查端口和数据目录，直接上传镜像包。等健康检查通过后，把访问链接发给我。

## 文档

| 目录 | 内容 |
| --- | --- |
| [项目介绍](docs/overview/README.md) | 功能与适用场景 |
| [部署与运维](docs/deployment/README.md) | 安装、备份、升级、恢复与迁移 |
| [使用指南](docs/usage/README.md) | 静态项目、Docker 应用与自动部署 |
| [架构与开发](docs/architecture/README.md) | 工作原理、开发测试与版本发布 |

本仓库包含 Go API、Runner、CLI、Skill 和部署工具。[Web 仓库](https://github.com/zby909/stack-nest-web)包含 React 管理界面和交互预览。

## 参与与许可

欢迎通过 [Issue](https://github.com/zby909/stack-nest-server/issues) 反馈问题和使用场景。提交改动前请阅读[贡献指南](CONTRIBUTING.md)。

Copyright 2026 zby909 and StackNest contributors. 使用 [Apache-2.0](LICENSE) 许可，第三方内容保留原许可，见 [NOTICE](NOTICE)。
