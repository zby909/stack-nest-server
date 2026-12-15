package httpserver

import (
	"context"
	"net/http"
	"time"

	"stacknest/server/internal/auth"
	"stacknest/server/internal/backup"
	"stacknest/server/internal/project"
)

// storageBreakdown 各来源可能不在同一个挂载点，独立报告，缺失不当作零。
type storageBreakdown struct {
	CheckedAt     time.Time    `json:"checkedAt"`
	Images        *imageSpace  `json:"images,omitempty"`
	Sites         *siteSpace   `json:"sites,omitempty"`
	Backups       *backupSpace `json:"backups,omitempty"`
	DatabaseBytes *int64       `json:"databaseBytes,omitempty"`
	UploadBytes   *int64       `json:"uploadBytes,omitempty"`
}

type imageSpace struct {
	Bytes     int64 `json:"bytes"`
	Count     int   `json:"count"`
	Removable int   `json:"removable"`
}

type siteSpace struct {
	Bytes    int64 `json:"bytes"`
	Count    int   `json:"count"`
	Versions int   `json:"versions"`
}

type backupSpace struct {
	Bytes int64 `json:"bytes"`
	Count int   `json:"count"`
}

// summarizeSites 汇总正式、历史和待发布版本，任一项目统计失败就不提供有误的合计。
func summarizeSites(items []project.Summary) *siteSpace {
	sites := &siteSpace{Count: len(items)}
	for _, item := range items {
		if item.UsageErr != nil {
			return nil
		}
		for _, files := range item.Usage {
			sites.Versions++
			sites.Bytes += files.Bytes
		}
	}
	return sites
}

// GetStorageBreakdown 仅为超管按需汇总，不返回镜像引用、目录、项目名或备份详情。
func (s *Server) GetStorageBreakdown(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.auth == nil || s.requestUser(r).Role != auth.RoleSuperAdmin {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "仅超级管理员可查看空间明细"})
		return
	}
	if !s.storageMu.TryLock() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有分析正在运行，请稍后重试"})
		return
	}
	defer s.storageMu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	var report storageBreakdown
	if status, err := backup.Read(s.config.BackupStatusFile, time.Now()); err == nil && status.LastSuccess != nil {
		report.Backups = &backupSpace{Bytes: status.RetainedBytes, Count: status.RetainedCount}
	}
	if size, err := s.uploads.ArchiveBytes(ctx); err == nil {
		if images, err := s.imageUploads.ArchiveBytes(ctx); err == nil {
			size += images
			report.UploadBytes = &size
		}
	}
	if s.config.DatabaseSize != nil {
		if size, err := s.config.DatabaseSize(ctx); err == nil && size >= 0 {
			report.DatabaseBytes = &size
		}
	}
	if s.projects != nil {
		if items, err := s.projects.List(ctx, s.deploymentActor(r)); err == nil {
			report.Sites = summarizeSites(items)
		}
	}
	if s.config.Apps != nil {
		if inventory, err := s.config.Apps.Images(ctx); err == nil && inventory.TotalBytes >= 0 {
			images := &imageSpace{Bytes: inventory.TotalBytes, Count: len(inventory.Images)}
			for _, item := range inventory.Images {
				if item.Removable {
					images.Removable++
				}
			}
			report.Images = images
		}
	}
	report.CheckedAt = time.Now().UTC()
	writeJSON(w, http.StatusOK, report)
}
