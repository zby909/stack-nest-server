package containerapp

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"stacknest/server/internal/appdomain"
)

// Domain 只保存一级标签，实际后缀由当前实例决定。
type Domain struct {
	ID      string `json:"id"`
	Pattern string `json:"pattern"`
}

var ErrDomainTaken = errors.New("域名已绑定或与已有域名前缀重叠")

// DomainStore 通过绑定 ID 删除，避免旧页面误删后来重新绑定的同名规则。
type DomainStore interface {
	AppDomains(context.Context, string) ([]Domain, error)
	BindAppDomain(context.Context, string, Domain) error
	UnbindAppDomain(context.Context, string, string) (string, error)
	DomainRoute(context.Context, []string) (Route, error)
}

// DomainApp 校验管理范围，不读取镜像凭据明文，也不依赖容器运行状态。
func (s *Service) DomainApp(ctx context.Context, id string, actor Actor) (App, error) {
	if !ValidID(id) {
		return App{}, ErrNotFound
	}
	return s.store.App(ctx, id, actor)
}

// Domains 返回当前应用的额外域名。
func (s *Service) Domains(ctx context.Context, a App) ([]Domain, error) {
	return s.store.AppDomains(ctx, a.ID)
}

// BindDomain 规范化绑定并拒绝平台保留入口。
func (s *Service) BindDomain(ctx context.Context, a App, pattern, admin string) (Domain, error) {
	d := Domain{ID: uuid.NewString(), Pattern: strings.ToLower(strings.TrimSpace(pattern))}
	if !appdomain.Valid(d.Pattern) {
		return Domain{}, invalid("请填写一级域名或动态前缀，如 ai 或 ai-*，总长不超过 63 个字符")
	}
	if appdomain.Reserved(d.Pattern, admin) {
		return Domain{}, invalid("该域名或前缀与平台保留地址冲突")
	}
	return d, s.store.BindAppDomain(ctx, a.ID, d)
}

// UnbindDomain 只解除指定应用的确切绑定。
func (s *Service) UnbindDomain(ctx context.Context, a App, id string) (string, error) {
	if !ValidID(id) {
		return "", ErrNotFound
	}
	return s.store.UnbindAppDomain(ctx, a.ID, id)
}

// ResolveDomain 查询固定与动态路由，任何未知域名都不回退到控制台。
func (s *Service) ResolveDomain(ctx context.Context, label, admin string) (Route, error) {
	keys := appdomain.Candidates(label)
	if len(keys) == 0 || appdomain.Reserved(label, admin) {
		return Route{}, ErrNotFound
	}
	return s.store.DomainRoute(ctx, keys)
}
