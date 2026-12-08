CREATE TABLE IF NOT EXISTS storage_files (
    id UUID PRIMARY KEY,

    owner_id UUID NOT NULL,
    app_name VARCHAR(50) NOT NULL,

    object_key TEXT NOT NULL UNIQUE,

    original_name TEXT NOT NULL,
    mime_type VARCHAR(100) NOT NULL,

    file_size BIGINT NOT NULL CHECK (file_size >= 0),
    sha256 VARCHAR(64),

    visibility VARCHAR(20) NOT NULL DEFAULT 'private',
    status VARCHAR(20) NOT NULL DEFAULT 'active',

    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at TIMESTAMPTZ,

    CONSTRAINT storage_files_visibility_check
        CHECK (visibility IN ('private', 'public')),

    CONSTRAINT storage_files_status_check
        CHECK (status IN ('active', 'deleting', 'delete_failed', 'deleted'))
);

CREATE INDEX IF NOT EXISTS idx_storage_files_owner_app
    ON storage_files (owner_id, app_name);

CREATE INDEX IF NOT EXISTS idx_storage_files_status
    ON storage_files (status);

CREATE TABLE IF NOT EXISTS storage_images (
    id UUID PRIMARY KEY,

    owner_id UUID NOT NULL,
    app_name VARCHAR(50) NOT NULL,

    visibility VARCHAR(20) NOT NULL DEFAULT 'private',
    status VARCHAR(20) NOT NULL DEFAULT 'active',

    width INTEGER NOT NULL,
    height INTEGER NOT NULL,

    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at TIMESTAMPTZ,

    CONSTRAINT storage_images_visibility_check
        CHECK (visibility IN ('private', 'public')),

    CONSTRAINT storage_images_status_check
        CHECK (status IN ('active', 'deleting', 'delete_failed', 'deleted')),

    CONSTRAINT storage_images_dimensions_check
        CHECK (width > 0 AND height > 0)
);

CREATE INDEX IF NOT EXISTS idx_storage_images_owner_app
    ON storage_images (owner_id, app_name);

CREATE INDEX IF NOT EXISTS idx_storage_images_status
    ON storage_images (status);

CREATE TABLE IF NOT EXISTS storage_image_variants (
    id UUID PRIMARY KEY,

    image_id UUID NOT NULL REFERENCES storage_images (id),
    variant_type VARCHAR(20) NOT NULL,

    object_key TEXT NOT NULL UNIQUE,
    mime_type VARCHAR(100) NOT NULL,

    file_size BIGINT NOT NULL CHECK (file_size >= 0),
    width INTEGER NOT NULL,
    height INTEGER NOT NULL,
    sha256 VARCHAR(64),

    status VARCHAR(20) NOT NULL DEFAULT 'active',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT storage_image_variants_type_check
        CHECK (variant_type IN ('original', 'medium', 'thumbnail')),

    CONSTRAINT storage_image_variants_status_check
        CHECK (status IN ('active', 'deleting', 'delete_failed', 'deleted')),

    CONSTRAINT storage_image_variants_dimensions_check
        CHECK (width > 0 AND height > 0),

    UNIQUE (image_id, variant_type)
);

CREATE INDEX IF NOT EXISTS idx_storage_image_variants_image
    ON storage_image_variants (image_id);

CREATE INDEX IF NOT EXISTS idx_storage_image_variants_status
    ON storage_image_variants (status);

CREATE TABLE IF NOT EXISTS storage_cleanup_tasks (
    id UUID PRIMARY KEY,

    object_key TEXT NOT NULL UNIQUE,

    retry_count INTEGER NOT NULL DEFAULT 0,
    next_retry_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_error TEXT,

    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_storage_cleanup_tasks_next_retry
    ON storage_cleanup_tasks (next_retry_at);
