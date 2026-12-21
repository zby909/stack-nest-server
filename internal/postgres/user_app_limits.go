package postgres

import (
	"context"
	"database/sql"
	"errors"

	"stacknest/server/internal/auth"
	"stacknest/server/internal/containerapp"
)

const userLimitsSelect = `SELECT u.id,u.email,u.role,l.max_apps,l.total_memory_mib,COALESCE(l.revision,0),count(a.id),COALESCE(sum(a.memory_mib),0)
	FROM auth_users u
	LEFT JOIN user_app_limits l ON l.user_id=u.id
	LEFT JOIN container_apps a ON a.owner_user_id=u.id`

// isSuperAdminAccount 在事务内判断账号是否为超管，同时兼容部署指定的超管邮箱。
func isSuperAdminAccount(role, email, superAdminEmail string) bool {
	return role == auth.RoleSuperAdmin || (role == auth.RoleAdmin && superAdminEmail != "" && email == superAdminEmail)
}

// effectiveAccountRole 叠加部署指定的超管身份，与会话层保持一致。
func effectiveAccountRole(role, email, superAdminEmail string) string {
	if isSuperAdminAccount(role, email, superAdminEmail) {
		return auth.RoleSuperAdmin
	}
	return role
}

// scanUserLimitsView 组装超管视角下的单用户预算与预留汇总。
func scanUserLimitsView(row interface{ Scan(...any) error }, superAdminEmail string) (containerapp.UserLimitsView, error) {
	var id, email, role string
	var maxApps, totalMemory sql.NullInt32
	var revision int64
	var usedApps, allocatedMemory int
	if err := row.Scan(&id, &email, &role, &maxApps, &totalMemory, &revision, &usedApps, &allocatedMemory); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return containerapp.UserLimitsView{}, containerapp.ErrNotFound
		}
		return containerapp.UserLimitsView{}, err
	}
	effectiveRole := effectiveAccountRole(role, email, superAdminEmail)
	view := containerapp.UserLimitsView{
		UserID:             id,
		Email:              email,
		Role:               effectiveRole,
		Enforced:           !auth.IsAdmin(effectiveRole),
		UsedApps:           usedApps,
		AllocatedMemoryMiB: allocatedMemory,
		Revision:           revision,
	}
	if view.Enforced {
		if maxApps.Valid && totalMemory.Valid {
			view.Customized = true
			view.MaxApps = int(maxApps.Int32)
			view.TotalMemoryMiB = int(totalMemory.Int32)
		} else {
			defaults := containerapp.DefaultUserLimits()
			view.MaxApps = defaults.MaxApps
			view.TotalMemoryMiB = defaults.TotalMemoryMiB
		}
	}
	return view, nil
}

// transactionUserLimits 在持有实例锁的事务中读取普通用户的有效应用预算。
func transactionUserLimits(ctx context.Context, tx *sql.Tx, userID string) (containerapp.Limits, error) {
	var maxApps, totalMemory sql.NullInt32
	err := tx.QueryRowContext(ctx, "SELECT max_apps,total_memory_mib FROM user_app_limits WHERE user_id=$1", userID).Scan(&maxApps, &totalMemory)
	if errors.Is(err, sql.ErrNoRows) {
		return containerapp.DefaultUserLimits(), nil
	}
	if err != nil {
		return containerapp.Limits{}, err
	}
	if !maxApps.Valid || !totalMemory.Valid {
		return containerapp.DefaultUserLimits(), nil
	}
	return containerapp.Limits{MaxApps: int(maxApps.Int32), TotalMemoryMiB: int(totalMemory.Int32)}, nil
}

// checkAppQuota 在持有实例锁的事务中依次检查真实所有者的个人预算与实例硬上限。
// 存量超额时允许维持原内存更新和降额，但在应用数已超额或内存超限时禁止新增应用或增加内存。
func checkAppQuota(ctx context.Context, tx *sql.Tx, ownerID, ownerRole, actorID string, create bool, oldMemory, reservedMemory int) error {
	memoryDelta := reservedMemory - oldMemory
	if !auth.IsAdmin(ownerRole) {
		userLimits, err := transactionUserLimits(ctx, tx, ownerID)
		if err != nil {
			return err
		}
		var ownerCount, ownerMemory int
		if err = tx.QueryRowContext(ctx, "SELECT count(*),COALESCE(sum(memory_mib),0) FROM container_apps WHERE owner_user_id=$1", ownerID).Scan(&ownerCount, &ownerMemory); err != nil {
			return err
		}
		if create && ownerCount >= userLimits.MaxApps || memoryDelta > 0 && ownerCount > userLimits.MaxApps {
			return containerapp.UserAppCountQuotaError(actorID == ownerID)
		}
		if memoryDelta > 0 && ownerMemory+memoryDelta > userLimits.TotalMemoryMiB {
			return containerapp.UserMemoryQuotaError(actorID == ownerID)
		}
	}
	limits, err := transactionLimits(ctx, tx)
	if err != nil {
		return err
	}
	var count, memory int
	if err = tx.QueryRowContext(ctx, "SELECT count(*),COALESCE(sum(memory_mib),0) FROM container_apps").Scan(&count, &memory); err != nil {
		return err
	}
	if create && count >= limits.MaxApps || memoryDelta > 0 && (count > limits.MaxApps || memory+memoryDelta > limits.TotalMemoryMiB) {
		return containerapp.InstanceQuotaError()
	}
	return nil
}

// PersonalAppLimits 以同一快照返回普通用户自己的配额和预留，管理员和超管返回 nil。
func (s *Store) PersonalAppLimits(ctx context.Context, userID string) (*containerapp.PersonalLimits, error) {
	var role string
	var maxApps, totalMemory sql.NullInt32
	var usedApps, reservedMemory int
	err := s.db.QueryRowContext(ctx, `SELECT u.role,l.max_apps,l.total_memory_mib,
		(SELECT count(*) FROM container_apps a WHERE a.owner_user_id=u.id),
		(SELECT COALESCE(sum(a.memory_mib),0) FROM container_apps a WHERE a.owner_user_id=u.id)
		FROM auth_users u LEFT JOIN user_app_limits l ON l.user_id=u.id
		WHERE u.id=$1`, userID).Scan(&role, &maxApps, &totalMemory, &usedApps, &reservedMemory)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if auth.IsAdmin(role) {
		return nil, nil
	}
	limits := containerapp.DefaultUserLimits()
	customized := maxApps.Valid && totalMemory.Valid
	if customized {
		limits = containerapp.Limits{MaxApps: int(maxApps.Int32), TotalMemoryMiB: int(totalMemory.Int32)}
	}
	return &containerapp.PersonalLimits{
		MaxApps:           limits.MaxApps,
		TotalMemoryMiB:    limits.TotalMemoryMiB,
		UsedApps:          usedApps,
		ReservedMemoryMiB: reservedMemory,
		Customized:        customized,
	}, nil
}

// ListUserAppLimits 一次查询全部用户的 Docker 应用预算和预留资源，仅向超管暴露。
func (s *Store) ListUserAppLimits(ctx context.Context, superAdminEmail string) ([]containerapp.UserLimitsView, error) {
	rows, err := s.db.QueryContext(ctx, userLimitsSelect+` GROUP BY u.id,u.email,u.role,l.max_apps,l.total_memory_mib,l.revision ORDER BY u.created_at,u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]containerapp.UserLimitsView, 0)
	for rows.Next() {
		view, err := scanUserLimitsView(rows, superAdminEmail)
		if err != nil {
			return nil, err
		}
		result = append(result, view)
	}
	return result, rows.Err()
}

// UserAppLimits 查询单个用户的 Docker 应用预算和当前预留，供超管弹窗刷新。
func (s *Store) UserAppLimits(ctx context.Context, userID, superAdminEmail string) (containerapp.UserLimitsView, error) {
	return scanUserLimitsView(s.db.QueryRowContext(ctx, userLimitsSelect+` WHERE u.id=$1 GROUP BY u.id,u.email,u.role,l.max_apps,l.total_memory_mib,l.revision`, userID), superAdminEmail)
}

// UpdateUserAppLimits 在实例锁事务内复核操作者超管身份、目标角色、乐观版本和已用量，保存或恢复默认预算。
func (s *Store) UpdateUserAppLimits(ctx context.Context, input containerapp.UserLimitsUpdate) (containerapp.UserLimitsView, error) {
	if input.ExpectedRevision < 0 {
		return containerapp.UserLimitsView{}, containerapp.ErrInvalid
	}
	if !input.UseDefault {
		if err := input.Limits.Validate(); err != nil {
			return containerapp.UserLimitsView{}, err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return containerapp.UserLimitsView{}, err
	}
	defer tx.Rollback()
	if err = lockAppBudget(ctx, tx); err != nil {
		return containerapp.UserLimitsView{}, err
	}
	// 事务内复核操作者仍为超管（含部署指定超管），避免刚被降级的账号继续修改预算。
	var actorRole, actorEmail string
	if err = tx.QueryRowContext(ctx, "SELECT role,email FROM auth_users WHERE id=$1 FOR SHARE", input.ActorID).Scan(&actorRole, &actorEmail); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return containerapp.UserLimitsView{}, containerapp.ErrForbidden
		}
		return containerapp.UserLimitsView{}, err
	}
	if !isSuperAdminAccount(actorRole, actorEmail, input.SuperAdminEmail) {
		return containerapp.UserLimitsView{}, containerapp.ErrForbidden
	}
	var targetEmail, targetRole string
	if err = tx.QueryRowContext(ctx, "SELECT email,role FROM auth_users WHERE id=$1 FOR SHARE", input.TargetUserID).Scan(&targetEmail, &targetRole); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return containerapp.UserLimitsView{}, containerapp.ErrNotFound
		}
		return containerapp.UserLimitsView{}, err
	}
	if auth.IsAdmin(targetRole) {
		return containerapp.UserLimitsView{}, containerapp.ErrUserLimitsExempt
	}
	var currentMaxApps, currentTotalMemory sql.NullInt32
	var currentRevision int64
	hasRow := true
	err = tx.QueryRowContext(ctx, "SELECT max_apps,total_memory_mib,revision FROM user_app_limits WHERE user_id=$1 FOR UPDATE", input.TargetUserID).Scan(&currentMaxApps, &currentTotalMemory, &currentRevision)
	if errors.Is(err, sql.ErrNoRows) {
		hasRow = false
		currentRevision = 0
	} else if err != nil {
		return containerapp.UserLimitsView{}, err
	}
	if input.ExpectedRevision != currentRevision {
		return containerapp.UserLimitsView{}, containerapp.ErrConflict
	}
	var usedApps, allocatedMemory int
	if err = tx.QueryRowContext(ctx, "SELECT count(*),COALESCE(sum(memory_mib),0) FROM container_apps WHERE owner_user_id=$1", input.TargetUserID).Scan(&usedApps, &allocatedMemory); err != nil {
		return containerapp.UserLimitsView{}, err
	}
	defaults := containerapp.DefaultUserLimits()
	view := containerapp.UserLimitsView{
		UserID:             input.TargetUserID,
		Email:              targetEmail,
		Role:               targetRole,
		Enforced:           true,
		UsedApps:           usedApps,
		AllocatedMemoryMiB: allocatedMemory,
		Revision:           currentRevision,
	}
	if input.UseDefault {
		view.Customized = false
		view.MaxApps = defaults.MaxApps
		view.TotalMemoryMiB = defaults.TotalMemoryMiB
		if hasRow && (currentMaxApps.Valid || currentTotalMemory.Valid) {
			if _, err = tx.ExecContext(ctx, "UPDATE user_app_limits SET max_apps=NULL,total_memory_mib=NULL,revision=revision+1,updated_at=now() WHERE user_id=$1", input.TargetUserID); err != nil {
				return containerapp.UserLimitsView{}, err
			}
			view.Revision = currentRevision + 1
		}
		return view, tx.Commit()
	}
	if input.Limits.MaxApps < usedApps || input.Limits.TotalMemoryMiB < allocatedMemory {
		return containerapp.UserLimitsView{}, containerapp.UserLimitsBelowUsageError()
	}
	if !hasRow {
		if _, err = tx.ExecContext(ctx, "INSERT INTO user_app_limits(user_id,max_apps,total_memory_mib,revision,updated_at) VALUES($1,$2,$3,1,now())", input.TargetUserID, input.Limits.MaxApps, input.Limits.TotalMemoryMiB); err != nil {
			return containerapp.UserLimitsView{}, err
		}
		view.Revision = 1
	} else {
		if _, err = tx.ExecContext(ctx, "UPDATE user_app_limits SET max_apps=$2,total_memory_mib=$3,revision=revision+1,updated_at=now() WHERE user_id=$1", input.TargetUserID, input.Limits.MaxApps, input.Limits.TotalMemoryMiB); err != nil {
			return containerapp.UserLimitsView{}, err
		}
		view.Revision = currentRevision + 1
	}
	view.Customized = true
	view.MaxApps = input.Limits.MaxApps
	view.TotalMemoryMiB = input.Limits.TotalMemoryMiB
	return view, tx.Commit()
}
