# 第一次部署

先按[安装指南](../docs/deployment/INSTALL_RELEASE.md)启动平台，再选一个示例试用。

## 静态站点

下载 [hello-stacknest.zip](https://github.com/zby909/stack-nest-server/raw/refs/heads/main/examples/hello-stacknest.zip)，在后台「部署静态项目」中填写名称并上传。打开待发布版本的预览地址，确认后点「发布此版本」。

[示例站点](static-site/index.html)只有一个 HTML 文件，没有外部依赖。修改文案后，在本目录运行以下命令重新打包。

```bash
python3 -m zipfile -c hello-stacknest.zip static-site/index.html
```

Windows 也可以把 `static-site/index.html` 压缩为 ZIP。上传新包，预览后发布。可在版本页退回上一正式版。

## Docker 应用

已有 Linux amd64 的 HTTP 服务镜像？在「Docker 应用 → 部署应用」中填入可拉取的镜像地址，或[直接上传镜像包](../docs/usage/DOCKER_APPS.md#直接上传镜像包)。

还没有镜像时，可试用仓库中的 [smoke-http](../deploy/smoke-http/)。在装有 Go 和 Docker 的开发机上，进入本仓库源码根目录，用 Bash 构建并导出镜像，无需推送到镜像仓库。

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o deploy/smoke-http/smoke-http ./deploy/smoke-http
docker build --load --platform linux/amd64 --provenance=false -t stacknest-demo:v1 deploy/smoke-http
docker save -o ../stacknest-demo.tar stacknest-demo:v1
```

1. 点「部署应用 → 上传镜像包」，选择仓库上一级目录中的 `stacknest-demo.tar`。
2. 容器端口填 `8080`，健康路径填 `/`，环境变量留空。
3. 部署成功后点「打开应用」，看到 **Docker HTTP v1** 即可。

示例包含公开的测试接口，请勿填入真实密钥，体验完可删除该示例应用。[应用配置说明](../docs/usage/DOCKER_APPS.md)
