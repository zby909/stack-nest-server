-- 空值保留旧 Token 的来源匹配规则，只有显式授权才能切换来源。
ALTER TABLE deploy_tokens ADD COLUMN image_source varchar(8) NOT NULL DEFAULT '';
ALTER TABLE deploy_tokens ADD CONSTRAINT deploy_tokens_image_source_check CHECK (
    image_source = '' OR (
        app_id IS NOT NULL AND image_source IN ('archive', 'registry', 'both')
        AND can_upload_image = (image_source IN ('archive', 'both'))
    )
);
