ALTER TABLE app_limits
    ADD COLUMN max_memory_mib integer NOT NULL DEFAULT 1024 CHECK (max_memory_mib BETWEEN 64 AND 16384),
    ADD COLUMN max_cpus double precision NOT NULL DEFAULT 1 CHECK (max_cpus BETWEEN 0.1 AND 16);

ALTER TABLE container_apps
    DROP CONSTRAINT container_apps_memory_mib_check,
    ADD CONSTRAINT container_apps_memory_mib_check CHECK (memory_mib BETWEEN 64 AND 16384);
