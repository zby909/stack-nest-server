package deployclient

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const appHelp = `StackNest Docker 应用自动部署

  stacknest-deploy app status [--generation N]
  stacknest-deploy app check --file app.tar [--config-file private.json] [--expected-generation N]
  stacknest-deploy app deploy --image 仓库:标签或仓库@sha256:摘要 [--config-file private.json] [--no-wait]
  stacknest-deploy app deploy --file app.tar [--config-file private.json] [--expected-generation N] [--no-wait]
  stacknest-deploy app wait --generation N

使用应用专属 Token：STACKNEST_DEPLOY_TOKEN 或 --token-file；地址：STACKNEST_URL 或 --url。
check 只查询应用状态并在本地检查镜像包，不上传、不部署、不调用 Docker。JSON 中 blockers 阻断，warnings 仅提示，未验证运行时。
deploy 更新正式应用。--file 上传前自动执行相同本地预检，无需另跑 app check。阻断时不上传，端口警告写入标准错误。
用 app status 查看权限，空应用可按授权任选一种方式首次部署。
canConfigure 允许用 --config-file 提供私有 JSON 补丁。省略字段保留，envPatch 的值为 null 表示删除。
文件放在仓库和构建目录外，重试须使用相同补丁。镜像程序可以读取自身运行环境。
canDeployImage 对应 --image，已有仓库时只能更新同一仓库的版本。
canUploadImage 对应 --file，使用 docker save 导出的单个 Linux amd64 .tar，最大 2 GiB。切换到镜像包会清除仓库凭据。
默认等待最多 75 分钟，--timeout 可调整；超时或 Ctrl+C 不会取消已提交任务。
断线后用 app wait --generation N 继续等待。--no-wait 只提交，返回排队回执，不表示成功。
重试未确认的提交可同时指定 --request-id UUID 和 --expected-generation 原基线。
`

// configuredClient 共用凭据文件读取，禁止在命令行参数中直接提供明文 Token。
func configuredClient(base, tokenFile string) (*Client, error) {
	token := strings.TrimSpace(os.Getenv("STACKNEST_DEPLOY_TOKEN"))
	if tokenFile != "" {
		file, err := os.Open(tokenFile)
		if err != nil {
			return nil, errors.New("无法读取 Token 文件")
		}
		data, err := io.ReadAll(io.LimitReader(file, 1025))
		file.Close()
		if err != nil || len(data) > 1024 {
			return nil, errors.New("Token 文件无效或过大")
		}
		token = strings.TrimSpace(string(data))
	}
	return New(base, token)
}

// appMain 提供镜像提交、查询和等待；任何失败都使 CI 返回非零退出码。
func appMain(ctx context.Context, args []string, out, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(out, appHelp)
		return 0
	}
	action := args[0]
	if action == "check" {
		return appCheckMain(ctx, args[1:], out, stderr)
	}
	fs := flag.NewFlagSet("stacknest-deploy app "+action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	base := fs.String("url", os.Getenv("STACKNEST_URL"), "管理端地址")
	tokenFile := fs.String("token-file", "", "私有 Token 文件")
	var generation *int64
	var configFile, requestID string
	var image, file *string
	var expected int64
	var noWait *bool
	var timeout *time.Duration
	switch action {
	case "deploy":
		// 私有路径只接收一次，禁止传空值后静默退化为仅更新镜像。
		fs.Func("config-file", "私有 JSON 配置补丁", func(value string) error {
			if configFile != "" || strings.TrimSpace(value) == "" {
				return errors.New("配置文件重复或为空")
			}
			configFile = value
			return nil
		})
		image = fs.String("image", "", "仓库镜像地址，需指定标签或摘要")
		file = fs.String("file", "", "docker save 导出的单镜像 .tar 文件")
		// 明确传入的基线不得回退到自动选择当前代次，重试参数也不能覆盖前一个值。
		fs.Func("expected-generation", "原应用代次，默认读取一次当前代次", func(value string) error {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 1 || expected != 0 {
				return errors.New("部署基线重复或无效")
			}
			expected = n
			return nil
		})
		fs.Func("request-id", "重试未确认提交的原请求 UUID", func(value string) error {
			id, err := uuid.Parse(value)
			if err != nil || id.String() != value || requestID != "" {
				return errors.New("重试编号重复或无效")
			}
			requestID = value
			return nil
		})
		noWait = fs.Bool("no-wait", false, "只提交，不等待部署完成")
	case "status", "wait":
		generation = fs.Int64("generation", 0, "确切任务代次")
	default:
		fmt.Fprintln(stderr, "未知应用命令；使用 app --help 查看说明")
		return 2
	}
	if action != "status" {
		timeout = fs.Duration("timeout", 75*time.Minute, "等待上限")
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(out, appHelp)
			return 0
		}
		fmt.Fprintln(stderr, "应用命令参数无效，请使用 app --help 查看说明")
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "不接受未命名参数")
		return 2
	}
	if generation != nil && (*generation < 0 || action == "wait" && *generation == 0) {
		fmt.Fprintln(stderr, "请提供有效的 --generation")
		return 2
	}
	if action == "deploy" {
		if (strings.TrimSpace(*image) == "") == (strings.TrimSpace(*file) == "") {
			fmt.Fprintln(stderr, "请提供 --image 或 --file 其中一项和有效基线")
			return 2
		}
		if requestID != "" && expected < 1 {
			fmt.Fprintln(stderr, "重试须同时提供规范 --request-id 和原 --expected-generation")
			return 2
		}
	}
	if timeout != nil {
		if *timeout < time.Second || *timeout > 24*time.Hour {
			fmt.Fprintln(stderr, "--timeout 须在 1 秒至 24 小时之间")
			return 2
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	c, err := configuredClient(*base, *tokenFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	var result Application
	if action == "deploy" {
		if strings.TrimSpace(*file) != "" {
			result, err = c.uploadApplication(ctx, *file, expected, requestID, stderr, configFile)
		} else {
			result, err = c.deployApplication(ctx, *image, expected, requestID, configFile)
		}
		if err == nil {
			fmt.Fprintf(stderr, "已提交应用 %s · 代次 %d；断线可用 app wait --generation %d 继续等待。\n", result.Slug, result.Generation, result.Generation)
			if !*noWait {
				result, err = c.WaitApplication(ctx, result.AppID, result.Generation, stderr)
			}
		}
	} else {
		result, err = c.Application(ctx, *generation)
		if err == nil && action == "wait" {
			result, err = c.WaitApplication(ctx, result.AppID, *generation, stderr)
		}
	}
	if result.AppID != "" {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		if outputErr := encoder.Encode(result); outputErr != nil {
			fmt.Fprintln(stderr, "无法输出回执，请在后台核实任务")
			return 1
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, strings.ReplaceAll(err.Error(), c.Token, "[redacted]"))
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			fmt.Fprintln(stderr, "等待已结束，后台任务可能仍在执行；请查询原代次，不要盲目重新部署。")
		}
		return 1
	}
	return 0
}
