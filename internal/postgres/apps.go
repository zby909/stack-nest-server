package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"stacknest/server/internal/auth"
	"stacknest/server/internal/containerapp"
)

const appColumns = `a.id,a.owner_user_id,u.email,a.name,a.slug,a.sealed,a.active_sealed,a.previous_sealed,a.image_id,a.container_id,a.generation,a.action,a.status,a.error,a.actor_id,a.actor_email,a.created_at,a.updated_at,a.memory_mib`

// scanApp 从固定列顺序读取持久化应用。
func scanApp(row interface{ Scan(...any) error }) (containerapp.App, error) {
	return scanAppRow(row, false)
}

// scanAppRow 领取时一次读出持久化的回退编号，避免在任务重试时改用可变标签。
func scanAppRow(row interface{ Scan(...any) error }, claim bool) (containerapp.App, error) {
	var a containerapp.App
	fields := []any{&a.ID, &a.OwnerID, &a.OwnerEmail, &a.Name, &a.Slug, &a.Sealed, &a.ActiveSealed, &a.PreviousSealed, &a.ImageID, &a.ContainerID, &a.Generation, &a.Action, &a.Status, &a.Error, &a.ActorID, &a.ActorEmail, &a.CreatedAt, &a.UpdatedAt, &a.MemoryMiB}
	if claim {
		fields = append(fields, &a.RollbackImageID)
	}
	err := row.Scan(fields...)
	if errors.Is(err, sql.ErrNoRows) {
		return a, containerapp.ErrNotFound
	}
	return a, err
}

// Apps 在数据库内限制普通用户的可见范围。
func (s *Store) Apps(ctx context.Context, actor containerapp.Actor) ([]containerapp.App, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+appColumns+" FROM container_apps a JOIN auth_users u ON u.id=a.owner_user_id WHERE ($1 OR a.owner_user_id=$2) ORDER BY a.created_at DESC", actor.Admin, actor.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []containerapp.App{}
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, a)
	}
	return result, rows.Err()
}

// App 以相同的不存在响应隐藏他人的应用。
func (s *Store) App(ctx context.Context, id string, actor containerapp.Actor) (containerapp.App, error) {
	return scanApp(s.db.QueryRowContext(ctx, "SELECT "+appColumns+" FROM container_apps a JOIN auth_users u ON u.id=a.owner_user_id WHERE a.id=$1 AND ($2 OR a.owner_user_id=$3)", id, actor.Admin, actor.ID))
}

// AppRoute 按唯一 slug 查询公开路由，无需读取用户信息或容器配置密文。
func (s *Store) AppRoute(ctx context.Context, slug string) (containerapp.Route, error) {
	var target containerapp.Route
	err := s.db.QueryRowContext(ctx, "SELECT id,container_id,action,status FROM container_apps WHERE slug=$1", slug).
		Scan(&target.ID, &target.ContainerID, &target.Action, &target.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return target, containerapp.ErrNotFound
	}
	return target, err
}

// SaveApp 在同一事务内验证操作者、真实所有者角色、乐观版本、个人预算和实例硬上限。
func (s *Store) SaveApp(ctx context.Context, a containerapp.App, actor containerapp.Actor, create bool) error {
	if a.RollbackImageID != "" && (create || a.Status != "pending") {
		return containerapp.ErrConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockAppBudget(ctx, tx); err != nil {
		return err
	}
	var actorRole string
	if err = tx.QueryRowContext(ctx, "SELECT role FROM auth_users WHERE id=$1 FOR SHARE", actor.ID).Scan(&actorRole); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return containerapp.ErrNotFound
		}
		return err
	}
	canManageAll := actor.Admin && auth.IsAdmin(actorRole)
	ownerID, ownerRole := actor.ID, actorRole
	oldMemory := 0
	var activeSealed string
	if !create {
		var generation int64
		var status, currentImage string
		if err = tx.QueryRowContext(ctx, "SELECT owner_user_id,generation,status,memory_mib,active_sealed,image_id FROM container_apps WHERE id=$1 AND ($2 OR owner_user_id=$3) FOR UPDATE", a.ID, canManageAll, actor.ID).Scan(&ownerID, &generation, &status, &oldMemory, &activeSealed, &currentImage); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return containerapp.ErrNotFound
			}
			return err
		}
		if status == "pending" || status == "deploying" || generation != a.Generation || a.Status == "empty" && status != "empty" {
			return containerapp.ErrBusy
		}
		if a.RollbackImageID != "" {
			target, err := previousAppImage(ctx, tx, a.ID, currentImage)
			if err != nil {
				return err
			}
			if ownerID != a.OwnerID || activeSealed == "" || activeSealed != a.ActiveSealed || target == nil || target.ImageID != a.RollbackImageID || target.Image != a.Image {
				return containerapp.ErrConflict
			}
		}
		if ownerID != actor.ID {
			if err = tx.QueryRowContext(ctx, "SELECT role FROM auth_users WHERE id=$1 FOR SHARE", ownerID).Scan(&ownerRole); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return containerapp.ErrNotFound
				}
				return err
			}
		}
	}
	limits, err := transactionLimits(ctx, tx)
	if err != nil {
		return err
	}
	if err = limits.CheckContainer(a.MemoryMiB, a.CPUs); err != nil {
		return err
	}
	// 更新期间保留旧版与候选版中较大的额度，失败恢复不会占用别人的预算。
	if !create && a.MemoryMiB < oldMemory && activeSealed != "" {
		a.MemoryMiB = oldMemory
	}
	if err = checkAppQuota(ctx, tx, ownerID, ownerRole, actor.ID, create, oldMemory, a.MemoryMiB); err != nil {
		return err
	}
	status, action := "pending", "deploy"
	if a.Status == "empty" {
		status, action = "empty", ""
	}
	if create {
		_, err = tx.ExecContext(ctx, `INSERT INTO container_apps(id,owner_user_id,name,slug,sealed,memory_mib,actor_id,actor_email,status,action) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ID, actor.ID, a.Name, a.Slug, a.Sealed, a.MemoryMiB, actor.ID, actor.Email, status, action)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE container_apps SET name=$2,sealed=$3,memory_mib=$4,generation=generation+1,action=$7,status=$8,error='',actor_id=$5,actor_email=$6,updated_at=now() WHERE id=$1`, a.ID, a.Name, a.Sealed, a.MemoryMiB, actor.ID, actor.Email, action, status)
	}
	var conflict *pgconn.PgError
	if errors.As(err, &conflict) && conflict.Code == "23505" {
		return containerapp.ErrBusy
	}
	if err != nil {
		return err
	}
	if status == "empty" {
		return tx.Commit()
	}
	if err = queueAppDeployment(ctx, tx, a.ID, a.Image, "web", a.RollbackImageID); err != nil {
		return err
	}
	return tx.Commit()
}

// QueueApp 在实例锁事务内复核身份、角色与版本并提交生命周期操作。
func (s *Store) QueueApp(ctx context.Context, id string, actor containerapp.Actor, action string, generation int64) (containerapp.App, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return containerapp.App{}, err
	}
	defer tx.Rollback()
	if err = lockAppBudget(ctx, tx); err != nil {
		return containerapp.App{}, err
	}
	var actorRole string
	if err = tx.QueryRowContext(ctx, "SELECT role FROM auth_users WHERE id=$1 FOR SHARE", actor.ID).Scan(&actorRole); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return containerapp.App{}, containerapp.ErrNotFound
		}
		return containerapp.App{}, err
	}
	canManageAll := actor.Admin && auth.IsAdmin(actorRole)
	result, err := tx.ExecContext(ctx, `UPDATE container_apps SET generation=generation+1,action=$4,status='pending',error='',actor_id=$5,actor_email=$6,updated_at=now() WHERE id=$1 AND ($2 OR owner_user_id=$3) AND generation=$7 AND status NOT IN ('pending','deploying') AND (status<>'empty' OR $4='delete')`, id, canManageAll, actor.ID, action, actor.ID, actor.Email, generation)
	if err != nil {
		return containerapp.App{}, err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		var exists bool
		err = tx.QueryRowContext(ctx, "SELECT true FROM container_apps WHERE id=$1 AND ($2 OR owner_user_id=$3)", id, canManageAll, actor.ID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return containerapp.App{}, containerapp.ErrNotFound
		}
		if err != nil {
			return containerapp.App{}, err
		}
		return containerapp.App{}, containerapp.ErrBusy
	}
	updated, err := scanApp(tx.QueryRowContext(ctx, "SELECT "+appColumns+" FROM container_apps a JOIN auth_users u ON u.id=a.owner_user_id WHERE a.id=$1", id))
	if err != nil {
		return containerapp.App{}, err
	}
	return updated, tx.Commit()
}

// RecoverApps 将进程中断的持久化任务重新排队；运行器按编号与代次幂等恢复。
func (s *Store) RecoverApps(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "UPDATE container_apps SET status='pending' WHERE status='deploying'")
	return err
}

// CancelPendingApp 只结束仍在排队的同一部署；已领取或已完成的任务不被覆盖。
func (s *Store) CancelPendingApp(ctx context.Context, a containerapp.App) error {
	_, err := s.db.ExecContext(ctx, `WITH canceled AS (
        UPDATE container_apps SET status='error',action='',error=$3,sealed=$4,previous_sealed='',memory_mib=$5,updated_at=now()
        WHERE id=$1 AND generation=$2 AND status='pending' AND action='deploy' RETURNING id,generation)
        UPDATE app_deployments d SET status='canceled',image_id='',message=$3,finished_at=now()
        FROM canceled c WHERE d.app_id=c.id AND d.generation=c.generation AND d.finished_at IS NULL`, a.ID, a.Generation, containerapp.ErrDeployCanceled.Error(), a.Sealed, a.MemoryMiB)
	return err
}

// ClaimApp 原子领取一个任务，不将长时间拉镜像放在数据库事务里。
func (s *Store) ClaimApp(ctx context.Context) (containerapp.App, error) {
	return scanAppRow(s.db.QueryRowContext(ctx, `WITH picked AS (
        SELECT id FROM container_apps WHERE status='pending' ORDER BY updated_at FOR UPDATE SKIP LOCKED LIMIT 1
    ), updated AS (
        UPDATE container_apps SET status='deploying' WHERE id IN (SELECT id FROM picked) RETURNING *
    ), history AS (
        UPDATE app_deployments d SET status='deploying',started_at=COALESCE(d.started_at,now())
        FROM updated a WHERE d.app_id=a.id AND d.generation=a.generation AND d.finished_at IS NULL
        RETURNING d.image_id
    ) SELECT `+appColumns+`, COALESCE((SELECT image_id FROM history),'') FROM updated a JOIN auth_users u ON u.id=a.owner_user_id`), true)
}

// CompleteApp 只完成领取的代次，删除失败时保留配置与数据供重试。
func (s *Store) CompleteApp(ctx context.Context, a containerapp.App, result containerapp.Result, message string) error {
	if a.Action == "delete" && message == "" {
		_, err := s.db.ExecContext(ctx, "DELETE FROM container_apps WHERE id=$1 AND generation=$2", a.ID, a.Generation)
		return err
	}
	status := "ready"
	if result.State != "running" {
		status = "stopped"
	}
	if message != "" {
		status = "error"
	}
	historyStatus, imageID := "succeeded", result.ImageID
	if message != "" {
		historyStatus, imageID = "failed", ""
	}
	if message == containerapp.ErrDeployCanceled.Error() {
		historyStatus = "canceled"
	}
	_, err := s.db.ExecContext(ctx, `WITH completed AS (
        UPDATE container_apps SET status=$3,action='',error=$4,sealed=$5,active_sealed=$6,previous_sealed='',container_id=$7,image_id=$8,memory_mib=$9,updated_at=now()
        WHERE id=$1 AND generation=$2 RETURNING id,generation)
        UPDATE app_deployments d SET status=$10,image_id=$11,message=left($4,4096),finished_at=now()
        FROM completed a WHERE d.app_id=a.id AND d.generation=a.generation AND d.finished_at IS NULL`,
		a.ID, a.Generation, status, message, a.Sealed, a.ActiveSealed, result.ContainerID, result.ImageID, a.MemoryMiB, historyStatus, imageID)
	return err
}
