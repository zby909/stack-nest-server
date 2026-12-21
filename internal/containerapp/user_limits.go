package containerapp

import (
	"context"
	"errors"
)

const (
	// DefaultUserMaxApps 是普通用户默认允许拥有的 Docker 应用上限。
	DefaultUserMaxApps = 3
	// DefaultUserTotalMemoryMiB 是普通用户默认的 Docker 应用预留内存总预算。
	DefaultUserTotalMemoryMiB = 1024
)

var (
	// ErrForbidden 表示操作者不具备修改用户应用预算所需的超管权限。
	ErrForbidden = errors.New("仅超级管理员可配置用户应用配额")
	// ErrUserLimitsExempt 表示管理员和超管仅受实例预算约束，不单独设置个人配额。
	ErrUserLimitsExempt = errors.New("管理员和超级管理员仅受实例预算限制，无需单独设置用户配额")
)

// quotaError 保留 ErrQuota 语义，同时向调用方提供明确的原因说明。
type quotaError struct{ message string }

// Error 返回可直接展示给用户的配额超限提示。
func (e quotaError) Error() string { return e.message }

// Unwrap 保留与 ErrQuota 的兼容性，便于上层统一映射状态码与清理暂存文件。
func (e quotaError) Unwrap() error { return ErrQuota }

// UserAppCountQuotaError 返回触发所有者应用数量上限时的明确错误。
func UserAppCountQuotaError(self bool) error {
	if self {
		return quotaError{message: "已达到你的应用数量配额上限，请删除闲置应用或联系超级管理员调整"}
	}
	return quotaError{message: "已达到应用所有者的应用数量配额上限，请联系超级管理员调整"}
}

// UserMemoryQuotaError 返回触发所有者预留内存上限时的明确错误。
func UserMemoryQuotaError(self bool) error {
	if self {
		return quotaError{message: "已超出你的应用内存配额预算，请调低内存、删除闲置应用或联系超级管理员调整"}
	}
	return quotaError{message: "已超出应用所有者的内存配额预算，请调低内存或联系超级管理员调整"}
}

// InstanceQuotaError 返回触发实例共享预算硬上限时的明确错误，不泄露他人用量。
func InstanceQuotaError() error {
	return quotaError{message: "实例应用数量或内存总预算不足，请联系超级管理员调整实例资源配置"}
}

// UserLimitsBelowUsageError 返回超管尝试把自定义预算设得低于用户已预留资源时的错误。
func UserLimitsBelowUsageError() error {
	return quotaError{message: "自定义预算不能低于该用户当前已预留的应用数或内存"}
}

// DefaultUserLimits 返回普通用户的默认 Docker 应用预算。
func DefaultUserLimits() Limits {
	return Limits{MaxApps: DefaultUserMaxApps, TotalMemoryMiB: DefaultUserTotalMemoryMiB}
}

// PersonalLimits 返回普通用户自己的 Docker 应用配额及当前预留，不含他人或宿主信息。
type PersonalLimits struct {
	MaxApps           int  `json:"maxApps"`
	TotalMemoryMiB    int  `json:"totalMemoryMiB"`
	UsedApps          int  `json:"usedApps"`
	ReservedMemoryMiB int  `json:"reservedMemoryMiB"`
	Customized        bool `json:"customized"`
}

// UserLimitsView 供超管查看或修改单个用户的 Docker 应用配额及预留状态。
type UserLimitsView struct {
	UserID             string `json:"userId"`
	Email              string `json:"email"`
	Role               string `json:"role"`
	Enforced           bool   `json:"enforced"`
	Customized         bool   `json:"customized"`
	MaxApps            int    `json:"maxApps,omitempty"`
	TotalMemoryMiB     int    `json:"totalMemoryMiB,omitempty"`
	UsedApps           int    `json:"usedApps"`
	AllocatedMemoryMiB int    `json:"allocatedMemoryMiB"`
	Revision           int64  `json:"revision"`
}

// UserLimitsList 返回全部用户的 Docker 应用配额及默认基准。
type UserLimitsList struct {
	Defaults Limits           `json:"defaults"`
	Users    []UserLimitsView `json:"users"`
}

// UserLimitsUpdate 描述超管设置自定义用户配额或恢复默认配额的输入。
type UserLimitsUpdate struct {
	TargetUserID     string
	ActorID          string
	SuperAdminEmail  string
	UseDefault       bool
	Limits           Limits
	ExpectedRevision int64
}

// PersonalLimits 返回当前普通用户自己的配额与预留；管理员或超管返回 nil。
func (s *Service) PersonalLimits(ctx context.Context, userID string) (*PersonalLimits, error) {
	if userID == "" {
		return nil, nil
	}
	return s.store.PersonalAppLimits(ctx, userID)
}

// ListUserLimits 返回所有账号的 Docker 应用配额与已预留用量，仅供超管使用。
func (s *Service) ListUserLimits(ctx context.Context, superAdminEmail string) (UserLimitsList, error) {
	users, err := s.store.ListUserAppLimits(ctx, superAdminEmail)
	if err != nil {
		return UserLimitsList{}, err
	}
	return UserLimitsList{Defaults: DefaultUserLimits(), Users: users}, nil
}

// UserLimits 返回指定用户的 Docker 应用配额及已预留用量，仅供超管使用。
func (s *Service) UserLimits(ctx context.Context, targetUserID, superAdminEmail string) (UserLimitsView, error) {
	if !ValidID(targetUserID) {
		return UserLimitsView{}, invalid("用户编号无效")
	}
	return s.store.UserAppLimits(ctx, targetUserID, superAdminEmail)
}

// UpdateUserLimits 校验输入范围后在数据库事务内保存或恢复用户默认预算。
func (s *Service) UpdateUserLimits(ctx context.Context, input UserLimitsUpdate) (UserLimitsView, error) {
	if input.ActorID == "" {
		return UserLimitsView{}, ErrForbidden
	}
	if !ValidID(input.TargetUserID) {
		return UserLimitsView{}, invalid("用户编号无效")
	}
	if input.ExpectedRevision < 0 {
		return UserLimitsView{}, invalid("配额版本无效")
	}
	if !input.UseDefault {
		if err := input.Limits.Validate(); err != nil {
			return UserLimitsView{}, err
		}
	}
	return s.store.UpdateUserAppLimits(ctx, input)
}
