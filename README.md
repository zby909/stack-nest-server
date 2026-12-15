<div align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/stacknest-banner-dark.svg">
    <img src="docs/images/stacknest-banner.svg" alt="StackNest — Your projects. Your server." width="1280">
  </picture>

  <p><strong>静态站点与 Docker 应用，一个轻量的部署控制台。</strong></p>
  <p>为个人开发者和小团队准备，在自己的服务器上部署、预览和管理项目。</p>

  <p>
    <a href="docs/deployment/INSTALL_RELEASE.md"><strong>开始部署 →</strong></a> ·
    <a href="https://github.com/zby909/stack-nest-server/releases">下载版本</a> ·
    <a href="docs/README.md">文档</a> ·
    <a href="https://github.com/zby909/stack-nest-web">Web 仓库</a>
  </p>

  <p>
    <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-2563eb?style=flat-square" alt="Apache-2.0 license"></a>
    <a href="docs/deployment/INSTALL_RELEASE.md"><img src="https://img.shields.io/badge/deploy-Docker_Compose-2496ed?style=flat-square&amp;logo=docker&amp;logoColor=white" alt="Deploy with Docker Compose"></a>
    <a href="go.mod"><img src="https://img.shields.io/badge/backend-Go-00add8?style=flat-square&amp;logo=go&amp;logoColor=white" alt="Built with Go"></a>
    <a href="https://github.com/zby909/stack-nest-server/actions/workflows/check.yml"><img src="https://github.com/zby909/stack-nest-server/actions/workflows/check.yml/badge.svg" alt="Server checks"></a>
  </p>
</div>

## 一个地方，管理两种项目

| 📄 静态站点 | 🐳 Docker 应用 | 🛠️ 日常管理 |
| --- | --- | --- |
| 上传单个 HTML、ZIP 或 RAR<br>断点续传，独立预览与确认发布<br>保留当前版与上一版，可随时回退 | 上传本地镜像包或填写仓库地址<br>先建空应用，交给 AI 构建和部署<br>配置环境变量、持久化目录，查看日志与用量 | 邮箱验证码登录与成员权限<br>操作日志、服务器状态与诊断<br>备份、恢复，以及整套实例迁移 |

支持手机布局和明暗主题。CPU、内存与上传容量均有限制；磁盘硬配额及局域网保护按部署环境启用。

> 成员权限保护后台操作；静态站点、Docker 应用和独立预览地址默认公开。

## 看看界面

**上传 → 预览 → 发布。** 静态项目集中管理，版本与空间占用一目了然。

![StackNest 静态项目管理界面，展示项目列表、发布状态和存储用量](https://raw.githubusercontent.com/zby909/stack-nest-web/main/docs/images/projects-desktop.png)

**管理 Docker 应用。** 列表显示运行状态和实际内存，点开应用可查看磁盘和配置明细。

![StackNest Docker 应用列表，展示健康、内存和常用操作](https://raw.githubusercontent.com/zby909/stack-nest-web/main/docs/images/docker-desktop.png)

<details>
  <summary><strong>📱 手机布局 · 🌙 深色主题与平台诊断</strong></summary>
  <br>
  <p align="center"><img src="https://raw.githubusercontent.com/zby909/stack-nest-web/main/docs/images/projects-mobile.png" alt="手机上的项目列表" width="320"></p>
  <img src="https://raw.githubusercontent.com/zby909/stack-nest-web/main/docs/images/system-desktop.png" alt="深色主题下的服务器状态与平台诊断">
</details>

<sub>以上为实际界面截图，使用虚构的演示数据。</sub>

## 在自己的服务器上运行

使用 [Docker 部署包](docs/deployment/INSTALL_RELEASE.md)在 **Linux amd64** 上配置并启动平台。安装后可以上传 [示例站点](examples/README.md)，体验预览与发布。

家用电脑或没有公网 IP 的服务器可以使用 [Cloudflare Tunnel](docs/deployment/HOME_SERVER_TUNNEL.md)。

## 文档

| 目录 | 内容 |
| --- | --- |
| [项目介绍](docs/overview/README.md) | 功能与适用场景 |
| [部署与运维](docs/deployment/README.md) | 安装、备份、升级、恢复与迁移 |
| [使用指南](docs/usage/README.md) | 静态项目、Docker 应用与自动部署 |
| [架构与开发](docs/architecture/README.md) | 工作原理、开发测试与版本发布 |

后端使用 **Go · PostgreSQL · Ent · Atlas**；管理界面使用 **React · TypeScript · Vite · Tailwind CSS**。

## 参与与许可

欢迎通过 [Issue](https://github.com/zby909/stack-nest-server/issues)反馈问题和使用场景。提交改动前请阅读 [贡献指南](CONTRIBUTING.md)。

Copyright 2026 zby909 and StackNest contributors. 使用 [Apache-2.0](LICENSE) 许可，第三方内容保留原许可，见 [NOTICE](NOTICE)。
