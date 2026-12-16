CREATE TABLE app_domains (
    id text PRIMARY KEY,
    app_id text NOT NULL REFERENCES container_apps(id) ON DELETE CASCADE,
    pattern text NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (length(pattern) BETWEEN 1 AND 63 AND pattern ~ '^[a-z0-9]([a-z0-9-]*[a-z0-9])?(-[*])?$')
);
CREATE INDEX app_domains_app ON app_domains(app_id);
