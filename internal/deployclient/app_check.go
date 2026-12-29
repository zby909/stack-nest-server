package deployclient

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// appCheckReport 只输出核对目标和镜像声明所需的字段，不序列化应用或镜像原始配置。
type appCheckReport struct {
	OK              bool          `json:"ok"`
	RuntimeVerified bool          `json:"runtimeVerified"`
	AppID           string        `json:"appId,omitempty"`
	Slug            string        `json:"slug,omitempty"`
	Generation      int64         `json:"generation,omitempty"`
	Port            int           `json:"port,omitempty"`
	ArchiveBytes    int64         `json:"archiveBytes,omitempty"`
	Image           *checkedImage `json:"image,omitempty"`
	Blockers        []checkIssue  `json:"blockers"`
	Warnings        []checkIssue  `json:"warnings"`
}

type checkIssue struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// appCheckMain 单独解析只读参数，避免接受部署开关或在解析错误中回显输入。
func appCheckMain(ctx context.Context, args []string, out, stderr io.Writer) int {
	fs := flag.NewFlagSet("stacknest-deploy app check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	options := make(map[string]string)
	for _, name := range []string{"url", "token-file", "file", "config-file", "expected-generation"} {
		// 每个选项只允许出现一次，避免覆盖已选目标、凭据、文件或代次。
		fs.Func(name, "", func(value string) error {
			if _, seen := options[name]; seen || strings.TrimSpace(value) == "" {
				return errors.New("选项重复或为空")
			}
			options[name] = value
			return nil
		})
	}
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(out, appHelp)
		return 0
	}
	base := options["url"]
	if base == "" {
		base = os.Getenv("STACKNEST_URL")
	}
	var expected int64
	if value, set := options["expected-generation"]; set && err == nil {
		expected, err = strconv.ParseInt(value, 10, 64)
		if expected < 1 {
			err = errors.New("无效基线")
		}
	}
	r := appCheckReport{Blockers: []checkIssue{}, Warnings: []checkIssue{}}
	code := 0
	if err != nil || fs.NArg() != 0 || options["file"] == "" {
		r.block("arguments", "请使用 app check --file app.tar [--config-file 私有文件] [--expected-generation 正整数]，不接受部署参数")
		code = 2
	} else if c, err := configuredClient(base, options["token-file"]); err != nil {
		r.block("configuration", "请检查管理端地址及应用 Token 文件或环境变量")
		code = 2
	} else {
		r.check(ctx, c, options["file"], options["config-file"], expected)
		if len(r.Blockers) > 0 {
			code = 1
		}
	}
	r.OK = code == 0
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(r); err != nil {
		fmt.Fprintln(stderr, "无法输出预检结果")
		return 1
	}
	return code
}

// block 添加可供脚本按代码识别的阻断项。
func (r *appCheckReport) block(code, message string) {
	r.Blockers = append(r.Blockers, checkIssue{code, message})
}

// check 只通过 app status 读取一次目标快照，目标不满足要求时不再读取本地镜像。
func (r *appCheckReport) check(ctx context.Context, c *Client, file, configFile string, expected int64) {
	app, err := c.Application(ctx, expected)
	if err != nil {
		var api *APIError
		errors.As(err, &api)
		switch {
		case api != nil && api.Status == http.StatusUnauthorized:
			r.block("authentication", "应用认证失败，请核对管理端和应用 Token")
		case api != nil && api.Status == http.StatusForbidden:
			r.block("permission", "管理端拒绝访问，请核对应用 Token 权限和连接方式")
		case (api != nil && api.Status == http.StatusConflict) || (expected > 0 && app.Generation > 0 && app.Generation != expected):
			r.block("generation", "应用代次已变化，请重新核对 app status，不要直接更换基线")
		default:
			r.block("status", "无法读取有效的 app status，请检查连接和管理端响应")
		}
		return
	}
	if _, err := app.preparePatch(configFile, false); err != nil {
		code := "config_patch"
		if !app.CanConfigure {
			code = "permission"
		}
		r.block(code, err.Error())
		return
	}
	r.checkTarget(app, c.Token)
	if len(r.Blockers) != 0 {
		return
	}
	f, info, err := openAppArchive(file)
	if err != nil {
		r.block("file", errCheckFile.Error())
		return
	}
	defer f.Close()
	r.inspect(ctx, app, c.Token, f, info)
}

// checkTarget 复用已认证的应用快照，不再发起状态请求。
func (r *appCheckReport) checkTarget(app Application, token string) {
	if len(app.AppID) > 128 || len(app.Slug) > 128 || strings.ContainsFunc(app.AppID+app.Slug, unicode.IsControl) {
		r.block("status", "app status 返回的应用标识无效")
		return
	}
	r.AppID = strings.ReplaceAll(app.AppID, token, "[redacted]")
	r.Slug = strings.ReplaceAll(app.Slug, token, "[redacted]")
	r.Generation, r.Port = app.Generation, app.Port
	if !app.CanUploadImage {
		r.block("permission", "app status 未授权 --file，请使用允许上传镜像包的应用 Token")
	}
	if app.Status == "pending" || app.Status == "deploying" {
		r.block("busy", "应用正在执行任务，请等待完成并重新核对代次")
	}
	if len(app.ExtraDataPaths) > 7 || len(app.ExtraDataPaths) > 0 && app.DataPath == "" {
		r.block("status", "应用持久化目录信息不完整，请在管理台核对")
	}
}

// inspect 用同一份文件执行只读检查和部署前检查，仅读取偏移，不移动上传游标。
func (r *appCheckReport) inspect(ctx context.Context, app Application, token string, f *os.File, info os.FileInfo) {
	r.ArchiveBytes = info.Size()
	image, err := inspectCheckArchive(ctx, f, info.Size())
	if !archiveUnchanged(f, info) {
		r.block("file", "镜像包在检查期间发生变化，请重新确认文件")
		return
	}
	if err != nil {
		switch {
		case ctx.Err() != nil:
			r.block("canceled", "本地预检已中止")
		case errors.Is(err, errCheckSize):
			r.block("image_size", "镜像层解压总量或文件逻辑大小超过 2 GiB，请精简镜像")
		case errors.Is(err, errCheckLayer):
			r.block("layer", "镜像层无效或超出支持范围，请重新导出镜像")
		default:
			r.block("archive", "镜像包格式无效、元数据超限或存在歧义，请用 docker save 导出单个镜像")
		}
		return
	}
	r.compare(app, image, token)
}

// checkBeforeUpload 把预检结果写入部署诊断，标准输出继续只用于部署回执。
func (c *Client) checkBeforeUpload(ctx context.Context, app Application, f *os.File, info os.FileInfo, progress io.Writer) error {
	var report appCheckReport
	report.checkTarget(app, c.Token)
	if len(report.Blockers) == 0 {
		report.inspect(ctx, app, c.Token, f, info)
	}
	if progress != nil {
		for _, warning := range report.Warnings {
			fmt.Fprintf(progress, "预检警告 [%s] %s\n", warning.Code, warning.Message)
		}
	}
	if len(report.Blockers) == 0 {
		return nil
	}
	var reasons []string
	for _, blocker := range report.Blockers {
		reasons = append(reasons, "["+blocker.Code+"] "+blocker.Message)
	}
	return errors.New("镜像包预检未通过，未上传：" + strings.Join(reasons, "；"))
}

// compare 逐项匹配卷的完整路径，端口只用于提示，不推断监听、健康或运行结果。
func (r *appCheckReport) compare(app Application, image checkedImage, token string) {
	if image.OS != "linux" || image.Architecture != "amd64" {
		r.block("platform", "平台需要 linux/amd64 镜像，请按目标平台重新构建")
	}
	image.OS = strings.ReplaceAll(image.OS, token, "[redacted]")
	image.Architecture = strings.ReplaceAll(image.Architecture, token, "[redacted]")
	var missing []string
	for i, dir := range image.Volumes {
		image.Volumes[i] = strings.ReplaceAll(dir, token, "[redacted]")
		if dir != app.DataPath && !slices.Contains(app.ExtraDataPaths, dir) {
			missing = append(missing, image.Volumes[i])
		}
	}
	r.Image = &image
	if len(missing) > 0 {
		r.block("volumes", "镜像卷未逐一匹配 dataPath 或 extraDataPaths，请在管理台核对 "+strings.Join(missing, "、"))
	}
	switch {
	case len(image.Ports) == 0:
		r.Warnings = append(r.Warnings, checkIssue{"port_undeclared", "镜像未声明 TCP 端口，请确认进程实际监听应用端口"})
	case app.Port < 1 || app.Port > 65535:
		r.Warnings = append(r.Warnings, checkIssue{"port_unknown", "app status 未提供有效端口，请在管理台核对"})
	case !slices.Contains(image.Ports, app.Port):
		r.Warnings = append(r.Warnings, checkIssue{"port_mismatch", "声明的 TCP 端口不包含应用端口，请核对实际监听配置"})
	}
}
