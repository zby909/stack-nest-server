package postgres

import (
	"context"
	"database/sql"
	"errors"
	"stacknest/server/internal/containerapp"
)

// PreviousAppImage 从同一应用的成功记录中定位仍受清理保护的上一份不同镜像。
func (s *Store) PreviousAppImage(ctx context.Context, id, current string) (*containerapp.RollbackTarget, error) {
	return previousAppImage(ctx, s.db, id, current)
}

// previousAppImage 在展示和入队事务中共用同一查询，当前镜像漂移时不返回目标。
func previousAppImage(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id, current string) (*containerapp.RollbackTarget, error) {
	var previous containerapp.RollbackTarget
	err := q.QueryRowContext(ctx, `WITH successes AS (
		SELECT generation,image,image_id FROM app_deployments
		WHERE app_id=$1 AND status='succeeded' AND image_id<>''
	) SELECT generation,image,image_id FROM successes
	WHERE image_id<>$2 AND (SELECT image_id FROM successes ORDER BY generation DESC LIMIT 1)=$2
	ORDER BY generation DESC LIMIT 1`, id, current).Scan(&previous.Generation, &previous.Image, &previous.ImageID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !containerapp.ValidImageID(previous.ImageID) {
		return nil, nil
	}
	return &previous, nil
}

// queueAppDeployment 在十条可见记录外保护最近两份不同的成功镜像，避免连续失败挤掉上一版。
func queueAppDeployment(ctx context.Context, tx *sql.Tx, id, image, source, rollbackImageID string) error {
	// 回退任务的目标内容编号随任务落库。容器表继续保留当前编号，失败时仍可恢复。
	_, err := tx.ExecContext(ctx, `INSERT INTO app_deployments(app_id,generation,image,actor_email,source,image_id)
		SELECT id,generation,$2,actor_email,$3,$4 FROM container_apps WHERE id=$1`, id, image, source, rollbackImageID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM app_deployments WHERE app_id=$1 AND generation NOT IN
		(SELECT generation FROM app_deployments WHERE app_id=$1 ORDER BY generation DESC LIMIT 10)
		AND generation NOT IN (SELECT MAX(generation) FROM app_deployments
			WHERE app_id=$1 AND status='succeeded' AND image_id<>''
			GROUP BY image_id ORDER BY MAX(generation) DESC LIMIT 2)`, id)
	return err
}

// AppImageHistory 一次读出各应用成功使用过的镜像，按最后使用时间倒序去重。
func (s *Store) AppImageHistory(ctx context.Context) (map[string][]containerapp.Deployment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT app_id,generation,image,image_id FROM (
		SELECT DISTINCT ON (app_id,image_id) app_id,generation,image,image_id FROM app_deployments
		WHERE status='succeeded' AND image_id<>'' ORDER BY app_id,image_id,generation DESC
	) successes ORDER BY app_id,generation DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make(map[string][]containerapp.Deployment)
	for rows.Next() {
		var id string
		var item containerapp.Deployment
		if err := rows.Scan(&id, &item.Generation, &item.Image, &item.ImageID); err != nil {
			return nil, err
		}
		items[id] = append(items[id], item)
	}
	return items, rows.Err()
}

// AppDeployments 返回已由服务层验证归属的有界部署记录。
func (s *Store) AppDeployments(ctx context.Context, id string) ([]containerapp.Deployment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT generation,image,image_id,actor_email,source,status,message,queued_at,started_at,finished_at
		FROM app_deployments WHERE app_id=$1 ORDER BY generation DESC LIMIT 10`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []containerapp.Deployment{}
	for rows.Next() {
		var item containerapp.Deployment
		if err := rows.Scan(&item.Generation, &item.Image, &item.ImageID, &item.ActorEmail, &item.Source, &item.Status, &item.Message, &item.QueuedAt, &item.StartedAt, &item.FinishedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
