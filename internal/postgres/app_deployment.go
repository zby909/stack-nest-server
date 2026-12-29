package postgres

import (
	"context"
	"database/sql"
	"errors"

	"stacknest/server/internal/containerapp"
	"stacknest/server/internal/deploytoken"
)

// appDeploymentGrant 在提交事务内重新校验撤销、过期、角色和归属，不依赖 HTTP 早先的授权。
func appDeploymentGrant(ctx context.Context, tx *sql.Tx, grant deploytoken.Grant, owner string) error {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT t.id FROM deploy_tokens t JOIN auth_users u ON u.id=t.creator_user_id
		WHERE t.id=$1 AND t.app_id=$2 AND t.owner_user_id=$3 AND t.expires_at>clock_timestamp() AND u.id=$4
		AND t.can_upload_image=$5 AND t.image_source=$6 AND t.can_configure=$7 AND (u.id=$3 OR u.role IN ('admin','superadmin')) FOR SHARE OF t,u`,
		grant.ID, grant.AppID, owner, grant.User.ID, grant.CanUploadImage, grant.ImageSource, grant.CanConfigure).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return deploytoken.ErrInvalid
	}
	return err
}

// SaveAppImage 在实例锁事务内原子校验凭据、所有者角色、配额与回执，相同请求仅返回原代次。
func (s *Store) SaveAppImage(ctx context.Context, a containerapp.App, grant deploytoken.Grant, input containerapp.ImageUpdate) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err = lockAppBudget(ctx, tx); err != nil {
		return 0, err
	}
	var generation int64
	var owner, status string
	var oldMemory int
	err = tx.QueryRowContext(ctx, "SELECT generation,owner_user_id,status,memory_mib FROM container_apps WHERE id=$1 FOR UPDATE", grant.AppID).Scan(&generation, &owner, &status, &oldMemory)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, containerapp.ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	_, uploaded := containerapp.ArchiveID(input.Image)
	archiveReceipt := input.Image == ""
	if owner != grant.OwnerID || a.ID != grant.AppID || !a.AllowsDeployment(grant.Token, uploaded || archiveReceipt) {
		return 0, deploytoken.ErrInvalid
	}
	if err = appDeploymentGrant(ctx, tx, grant, owner); err != nil {
		return 0, err
	}
	if input.ConfigPatch != nil && !grant.CanConfigure {
		return 0, containerapp.ErrConfigureDenied
	}
	if (input.ConfigPatch != nil) != (input.ConfigMAC != "") {
		return 0, containerapp.ErrInvalid
	}
	var ownerRole string
	if err = tx.QueryRowContext(ctx, "SELECT role FROM auth_users WHERE id=$1 FOR SHARE", owner).Scan(&ownerRole); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, deploytoken.ErrInvalid
		}
		return 0, err
	}
	var requestID, tokenID, image, configMAC string
	var expected, result int64
	err = tx.QueryRowContext(ctx, "SELECT request_id::text,token_id,image,expected_generation,generation,config_mac FROM app_deploy_requests WHERE app_id=$1", a.ID).Scan(&requestID, &tokenID, &image, &expected, &result, &configMAC)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err == nil && requestID == input.RequestID {
		_, wasArchive := containerapp.ArchiveID(image)
		if tokenID != grant.ID || (image != input.Image && !(archiveReceipt && wasArchive)) || expected != input.ExpectedGeneration || result != generation || configMAC != input.ConfigMAC {
			return 0, containerapp.ErrConflict
		}
		return result, tx.Commit()
	}
	if archiveReceipt || generation != input.ExpectedGeneration || a.Generation != generation {
		return 0, containerapp.ErrConflict
	}
	if status == "pending" || status == "deploying" {
		return 0, containerapp.ErrBusy
	}
	reservedMemory := oldMemory
	if a.MemoryMiB > reservedMemory {
		reservedMemory = a.MemoryMiB
	}
	if err = checkAppQuota(ctx, tx, owner, ownerRole, grant.User.ID, false, oldMemory, reservedMemory); err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE container_apps SET previous_sealed=CASE WHEN $5 THEN sealed ELSE '' END,sealed=$2,generation=generation+1,action='deploy',status='pending',error='',actor_id=$3,actor_email=$4,updated_at=now() WHERE id=$1`, a.ID, a.Sealed, grant.User.ID, grant.User.Email, input.ConfigPatch != nil)
	if err != nil {
		return 0, err
	}
	result = generation + 1
	_, err = tx.ExecContext(ctx, `INSERT INTO app_deploy_requests(app_id,token_id,request_id,image,expected_generation,generation,config_mac) VALUES($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT(app_id) DO UPDATE SET token_id=EXCLUDED.token_id,request_id=EXCLUDED.request_id,image=EXCLUDED.image,expected_generation=EXCLUDED.expected_generation,generation=EXCLUDED.generation,config_mac=EXCLUDED.config_mac`, a.ID, grant.ID, input.RequestID, input.Image, generation, result, input.ConfigMAC)
	if err != nil {
		return 0, err
	}
	if err = queueAppDeployment(ctx, tx, a.ID, input.Image, "automation", ""); err != nil {
		return 0, err
	}
	return result, tx.Commit()
}
