package postgres

import (
	"context"
	"database/sql"
	"errors"
	"stacknest/server/internal/appdomain"
	"stacknest/server/internal/containerapp"
)

// AppDomains 按创建顺序列出应用的额外入口。
func (s *Store) AppDomains(ctx context.Context, id string) ([]containerapp.Domain, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,pattern FROM app_domains WHERE app_id=$1 ORDER BY created_at,id", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []containerapp.Domain{}
	for rows.Next() {
		var item containerapp.Domain
		if err = rows.Scan(&item.ID, &item.Pattern); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// BindAppDomain 串行化低频绑定写入，防止并发操作各自通过前缀冲突检查。
func (s *Store) BindAppDomain(ctx context.Context, id string, d containerapp.Domain) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(714581139)"); err != nil {
		return err
	}
	var action string
	err = tx.QueryRowContext(ctx, "SELECT action FROM container_apps WHERE id=$1 FOR SHARE", id).Scan(&action)
	if errors.Is(err, sql.ErrNoRows) {
		return containerapp.ErrNotFound
	}
	if err != nil {
		return err
	}
	if action == "delete" {
		return containerapp.ErrBusy
	}
	rows, err := tx.QueryContext(ctx, "SELECT pattern FROM app_domains")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pattern string
		if err = rows.Scan(&pattern); err != nil {
			return err
		}
		if appdomain.Overlap(pattern, d.Pattern) {
			return containerapp.ErrDomainTaken
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO app_domains(id,app_id,pattern) VALUES($1,$2,$3)", d.ID, id, d.Pattern); err != nil {
		return err
	}
	return tx.Commit()
}

// UnbindAppDomain 限定应用和绑定双重身份，返回实际移除的规则用于审计。
func (s *Store) UnbindAppDomain(ctx context.Context, id, bindingID string) (string, error) {
	var pattern string
	err := s.db.QueryRowContext(ctx, "DELETE FROM app_domains WHERE app_id=$1 AND id=$2 RETURNING pattern", id, bindingID).Scan(&pattern)
	if errors.Is(err, sql.ErrNoRows) {
		return "", containerapp.ErrNotFound
	}
	return pattern, err
}

// DomainRoute 按唯一键查询当前容器，部署替换时无需修改域名配置。
func (s *Store) DomainRoute(ctx context.Context, keys []string) (containerapp.Route, error) {
	var target containerapp.Route
	err := s.db.QueryRowContext(ctx, `SELECT a.id,a.container_id,a.action,a.status FROM app_domains d
  JOIN container_apps a ON a.id=d.app_id WHERE d.pattern=ANY($1::text[])`, keys).
		Scan(&target.ID, &target.ContainerID, &target.Action, &target.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return target, containerapp.ErrNotFound
	}
	return target, err
}
