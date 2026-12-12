package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"stacknest/server/internal/auth"
)

// AddAdministrator 在插入时锁定并复核授权人，防止被降级的超管继续创建管理员。
func (s *Store) AddAdministrator(ctx context.Context, email, actorID, superAdminEmail string) (auth.User, error) {
	var user auth.User
	err := s.db.QueryRowContext(ctx, `INSERT INTO auth_users (id,email,role,created_at)
		SELECT $1,$2,'admin',now() FROM (
			SELECT id FROM auth_users WHERE id=$3 AND (role='superadmin' OR (role='admin' AND email=$4)) FOR SHARE
		) AS authorized RETURNING id,email,role,created_at`,
		uuid.NewString(), email, actorID, superAdminEmail).Scan(&user.ID, &user.Email, &user.Role, &user.CreatedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return auth.User{}, auth.ErrForbidden
	case uniqueViolation(err):
		return auth.User{}, auth.ErrExists
	default:
		return user, err
	}
}

// ChangeUserRole 在同一事务内复核操作者、变更目标角色并清理失效凭据。
func (s *Store) ChangeUserRole(ctx context.Context, change auth.RoleChange) (auth.User, error) {
	id, expected, role := change.TargetID, change.Expected, change.Role
	if change.ActorID == id || !auth.ValidRoleChange(expected, role) {
		return auth.User{}, auth.ErrForbidden
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return auth.User{}, err
	}
	defer tx.Rollback()
	var user auth.User
	err = tx.QueryRowContext(ctx, "SELECT id,email,role,created_at FROM auth_users WHERE id=$1 FOR UPDATE", id).Scan(&user.ID, &user.Email, &user.Role, &user.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return user, auth.ErrNotFound
	}
	if err != nil {
		return user, err
	}
	if user.Email == change.SuperAdminEmail || user.Email == change.BootstrapEmail {
		return user, auth.ErrForbidden
	}
	if user.Role != expected {
		return user, auth.ErrRoleConflict
	}
	// 只有指定超管能调整其他超管。普通授权请求也须防止排队期间操作者已降级。
	var actorRole, actorEmail string
	err = tx.QueryRowContext(ctx, "SELECT role,email FROM auth_users WHERE id=$1 FOR SHARE", change.ActorID).Scan(&actorRole, &actorEmail)
	if errors.Is(err, sql.ErrNoRows) {
		return user, auth.ErrForbidden
	}
	if err != nil {
		return user, err
	}
	configured := actorEmail == change.SuperAdminEmail && auth.IsAdmin(actorRole)
	if !configured && (actorRole != auth.RoleSuperAdmin || role == auth.RoleSuperAdmin || expected == auth.RoleSuperAdmin) {
		return user, auth.ErrForbidden
	}
	if _, err = tx.ExecContext(ctx, "UPDATE auth_users SET role=$1 WHERE id=$2", role, id); err != nil {
		return user, err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM auth_challenges WHERE user_id=$1", id); err != nil {
		return user, err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM auth_sessions WHERE user_id=$1", id); err != nil {
		return user, err
	}
	// 降级时撤销跨用户授权，提升时也清除旧版本遗留的失效凭据，避免重新生效。
	if role == auth.RoleUser || expected == auth.RoleUser {
		if _, err = tx.ExecContext(ctx, "DELETE FROM deploy_tokens WHERE creator_user_id=$1 AND owner_user_id<>$1", id); err != nil {
			return user, err
		}
	}
	user.Role = role
	return user, tx.Commit()
}
