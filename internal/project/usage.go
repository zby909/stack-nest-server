package project

import (
	"context"
	"errors"
	"fmt"
)

// Summary 将本次读取的文件统计与项目版本放在一起，统计失败不影响项目展示。
type Summary struct {
	Project
	Usage    map[string]PublishedFiles
	UsageErr error
}

// List 在同一读锁内批量读取可见项目并统计对应目录，避免对每个项目再次查询数据库。
func (s *Service) List(ctx context.Context, actor Actor) ([]Summary, error) {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	values, err := s.store.List(ctx, actor)
	if err != nil {
		return nil, err
	}
	items := make([]Summary, len(values))
	for i, value := range values {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		items[i].Project = value
		items[i].Usage, items[i].UsageErr = s.measureUsage(ctx, value)
	}
	return items, nil
}

// FileUsageAs 在文件切换锁内核对归属和部署编号，避免把新版本大小算到旧版本上。
func (s *Service) FileUsageAs(ctx context.Context, expected Project, actor Actor) (map[string]PublishedFiles, error) {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	current, err := s.GetAs(ctx, expected.Slug, actor)
	if err != nil {
		return nil, err
	}
	if current.ID != expected.ID || len(current.Deployments) != len(expected.Deployments) {
		return nil, ErrVersionConflict
	}
	for i, deployment := range current.Deployments {
		if i > 1 || deployment.ID != expected.Deployments[i].ID {
			return nil, ErrVersionConflict
		}
	}
	if (current.Draft == nil) != (expected.Draft == nil) || current.Draft != nil && current.Draft.ID != expected.Draft.ID {
		return nil, ErrVersionConflict
	}
	return s.measureUsage(ctx, current)
}

// measureUsage 仅在调用方持有读锁时测量，缺失的版本保持未知。
func (s *Service) measureUsage(ctx context.Context, current Project) (map[string]PublishedFiles, error) {
	if len(current.Deployments) == 0 && current.Draft == nil {
		return nil, nil
	}
	if len(current.Deployments) > 2 {
		return nil, ErrVersionConflict
	}
	usage := make(map[string]PublishedFiles, len(current.Deployments))
	var failures []error
	for i, deployment := range current.Deployments {
		files, err := s.publisher.Measure(ctx, current.Slug, i == 1)
		if err != nil {
			failures = append(failures, fmt.Errorf("measure deployment %s: %w", deployment.ID, err))
			continue
		}
		usage[deployment.ID] = files
	}
	if current.Draft != nil {
		files, err := s.publisher.MeasureAt(ctx, current.Slug, current.Draft.ID)
		if err != nil {
			failures = append(failures, err)
		} else {
			usage[current.Draft.ID] = files
		}
	}
	return usage, errors.Join(failures...)
}
