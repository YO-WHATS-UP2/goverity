-- Every module path ever seen in index.golang.org.
CREATE TABLE modules (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    path       text        NOT NULL UNIQUE,
    first_seen timestamptz NOT NULL
);

-- Every module version, with the time the proxy first saw it.
-- This is the big table: tens of millions of rows.
CREATE TABLE module_versions (
    id        bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    module_id bigint      NOT NULL REFERENCES modules (id),
    version   text        NOT NULL,
    index_ts  timestamptz NOT NULL,
    UNIQUE (module_id, version)
);

-- "What arrived since X?" queries for the scheduler.
CREATE INDEX module_versions_index_ts ON module_versions (index_ts);

-- Resume points for feeds such as the module index.
CREATE TABLE ingest_state (
    feed       text PRIMARY KEY,
    cursor_ts  timestamptz NOT NULL,
    updated_at timestamptz NOT NULL
);
