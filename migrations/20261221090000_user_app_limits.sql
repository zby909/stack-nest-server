-- 按用户覆盖 Docker 应用预算；未设置或恢复默认时普通用户采用默认配额，管理员和超管仅受实例预算限制。
CREATE TABLE user_app_limits (
    user_id text PRIMARY KEY REFERENCES auth_users(id) ON DELETE CASCADE,
    max_apps integer CHECK (max_apps IS NULL OR max_apps BETWEEN 1 AND 100),
    total_memory_mib integer CHECK (total_memory_mib IS NULL OR total_memory_mib BETWEEN 64 AND 131072),
    revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((max_apps IS NULL) = (total_memory_mib IS NULL))
);
