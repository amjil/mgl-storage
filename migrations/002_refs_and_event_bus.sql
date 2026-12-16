-- Cross-service object reference table (out-of-order safe via active/released state).
CREATE TABLE IF NOT EXISTS storage_object_refs (
    ref_source    VARCHAR(50)  NOT NULL, -- e.g. 'messaging'
    ref_id        VARCHAR(128) NOT NULL, -- e.g. attachment_id
    resource_type VARCHAR(20)  NOT NULL, -- 'file' | 'image'
    object_id     UUID         NOT NULL,
    status        VARCHAR(20)  NOT NULL DEFAULT 'active',
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    released_at   TIMESTAMPTZ,

    PRIMARY KEY (ref_source, ref_id),
    CONSTRAINT storage_object_refs_type_check CHECK (resource_type IN ('file', 'image')),
    CONSTRAINT storage_object_refs_status_check CHECK (status IN ('active', 'released'))
);

CREATE INDEX IF NOT EXISTS idx_storage_object_refs_active
    ON storage_object_refs (resource_type, object_id)
    WHERE status = 'active';

-- Standard mgl-event-bus tables
CREATE TABLE IF NOT EXISTS consumed_events (
    event_id      VARCHAR(64)  NOT NULL,
    consumer_name VARCHAR(128) NOT NULL,
    consumed_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    PRIMARY KEY (event_id, consumer_name)
);

CREATE INDEX IF NOT EXISTS idx_consumed_events_consumed_at
    ON consumed_events (consumed_at);

CREATE TABLE IF NOT EXISTS outbox_events (
    id              VARCHAR(64)  PRIMARY KEY,
    subject         VARCHAR(255) NOT NULL,
    payload         JSONB        NOT NULL,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    published_at    TIMESTAMPTZ,
    attempts        INTEGER      NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    last_error      TEXT
);

CREATE INDEX IF NOT EXISTS idx_outbox_events_pending
    ON outbox_events (next_attempt_at ASC, created_at ASC)
    WHERE published_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_outbox_events_published_at
    ON outbox_events (published_at)
    WHERE published_at IS NOT NULL;
