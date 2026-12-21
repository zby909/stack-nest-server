package auth

import (
	"context"
	"errors"
)

// RoleSuperAdmin 标记部署指定或经授权的实例维护者。
const RoleSuperAdmin = "superadmin"

// IsAdmin 让超管继承项目、用户和服务器资源管理能力。
func IsAdmin(role string) bool { return role == RoleAdmin || role == RoleSuperAdmin }

// SuperAdminEmail 返回部署指定的超管邮箱，供数据库事务内复核超管权限。
func (s *Service) SuperAdminEmail() string { return s.superAdminEmail }

// CanManageSuperAdmins 将超管的授权和撤销保留给部署指定的账号。
func (s *Service) CanManageSuperAdmins(actor User) bool {
	return actor.ID != "" && actor.Role == RoleSuperAdmin && s.superAdminEmail != "" && actor.Email == s.superAdminEmail
}

// RoleProtected 标记由启动配置维护的角色，不能在后台修改。
func (s *Service) RoleProtected(user User) bool {
	return user.Email != "" && (user.Email == s.superAdminEmail || user.Email == s.bootstrapAdminEmail)
}

// ValidRoleChange 仅允许逐级调整，授予和撤销超管都必须经过管理员角色。
func ValidRoleChange(expected, role string) bool {
	return expected == RoleAdmin && (role == RoleUser || role == RoleSuperAdmin) ||
		role == RoleAdmin && (expected == RoleUser || expected == RoleSuperAdmin)
}

// AddAdministrator 只有超管可以创建管理员，不能通过该接口直接授予超管。
func (s *Service) AddAdministrator(ctx context.Context, actor User, raw string) (User, error) {
	if actor.Role != RoleSuperAdmin || actor.ID == "" {
		return User{}, ErrForbidden
	}
	email, err := NormalizeEmail(raw)
	if err != nil {
		return User{}, err
	}
	return s.store.AddAdministrator(ctx, email, actor.ID, s.superAdminEmail)
}

// RoleChange 把权限判断所需的身份和部署保护范围带入同一事务。
type RoleChange struct {
	ActorID, TargetID, Expected, Role string
	SuperAdminEmail, BootstrapEmail   string
}

// ChangeUserRole 仅允许调整其他人的角色，额外保护超管授权。
func (s *Service) ChangeUserRole(ctx context.Context, actor User, id, expected, role string) (User, error) {
	if actor.Role != RoleSuperAdmin || actor.ID == "" || actor.ID == id || !ValidRoleChange(expected, role) {
		return User{}, ErrForbidden
	}
	if (role == RoleSuperAdmin || expected == RoleSuperAdmin) && !s.CanManageSuperAdmins(actor) {
		return User{}, ErrForbidden
	}
	return s.store.ChangeUserRole(ctx, RoleChange{
		ActorID: actor.ID, TargetID: id, Expected: expected, Role: role,
		SuperAdminEmail: s.superAdminEmail, BootstrapEmail: s.bootstrapAdminEmail,
	})
}

// SetSuperAdmin 只允许把已存在的管理员指定为超管，普通用户不能被配置直接提升。
func (s *Service) SetSuperAdmin(ctx context.Context, raw string) error {
	email, err := NormalizeEmail(raw)
	if err != nil {
		return err
	}
	user, err := s.store.FindUserByEmail(ctx, email)
	if err != nil {
		return err
	}
	if !IsAdmin(user.Role) {
		return errors.New("configured super administrator must be an existing administrator")
	}
	s.superAdminEmail = email
	return nil
}

// effectiveUser 叠加部署指定的超管身份，其他账号沿用数据库中的角色。
func (s *Service) effectiveUser(user User) User {
	if user.Role == RoleAdmin && user.Email == s.superAdminEmail {
		user.Role = RoleSuperAdmin
	}
	return user
}
