-- 旧凭据继续只能更新镜像，静态项目不能授予容器配置权限。
ALTER TABLE deploy_tokens ADD COLUMN can_configure boolean NOT NULL DEFAULT false;
ALTER TABLE deploy_tokens ADD CONSTRAINT deploy_tokens_configure_app_check
    CHECK (NOT can_configure OR app_id IS NOT NULL);

-- 回执只绑定带密钥的补丁摘要，空串兼容未携带补丁的历史请求。
ALTER TABLE app_deploy_requests ADD COLUMN config_mac varchar(64) NOT NULL DEFAULT '';

-- 首次部署也需能恢复原配置，密文随任务结束清除，不依赖 Token 或回执的存续。
ALTER TABLE container_apps ADD COLUMN previous_sealed text NOT NULL DEFAULT '';
