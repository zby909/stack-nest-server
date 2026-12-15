-- 空应用占用全局配额，不生成部署记录或待执行任务。
ALTER TABLE container_apps DROP CONSTRAINT container_apps_status_check;
ALTER TABLE container_apps ADD CONSTRAINT container_apps_status_check
    CHECK (status IN ('empty','pending','deploying','ready','stopped','error'));
ALTER TABLE container_apps ADD CONSTRAINT container_apps_empty_check
    CHECK (status <> 'empty' OR (action='' AND image_id='' AND active_sealed='' AND container_id=''));

-- 已签发的 CI 凭据不会因此获得上传本地程序的权限。
ALTER TABLE deploy_tokens ADD COLUMN can_upload_image boolean NOT NULL DEFAULT false;
ALTER TABLE deploy_tokens ADD CONSTRAINT deploy_tokens_image_target_check
    CHECK (NOT can_upload_image OR app_id IS NOT NULL);
