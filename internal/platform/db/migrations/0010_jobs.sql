-- Asynchronous job framework and artifact storage (M2 ticket 01).
--
-- Every data-in/data-out operation of M2 (import, export, audit export,
-- table restore, search reindex) runs as one job. A job is a row with a
-- status machine, an attempt counter and a worker lease: a worker claims a
-- pending job by writing its id and a lease deadline, renews the lease while
-- it works, and a job whose lease expired is recovered by the next sweep
-- (requeued while attempts remain, failed otherwise).
--
-- The artifact table stores the downloadable output of a job (dry-run report,
-- export, audit export). The bytes live on local disk under ARTIFACT_DIR;
-- the row owns the metadata, the checksum and the 7-day expiry. Only the id
-- is ever used to look an artifact up, so the on-disk path never contains
-- anything a caller supplied.

CREATE TABLE IF NOT EXISTS jobs (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    created_by text,
    type text NOT NULL CHECK (type IN ('import','export','audit_export','table_restore','search_reindex')),
    status text NOT NULL CHECK (status IN ('pending','running','succeeded','failed','cancelled','expired')),
    params jsonb NOT NULL DEFAULT '{}'::jsonb,
    progress smallint NOT NULL DEFAULT 0 CHECK (progress BETWEEN 0 AND 100),
    phase text NOT NULL DEFAULT '',
    attempt integer NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    max_attempts integer NOT NULL DEFAULT 1 CHECK (max_attempts >= 1),
    worker_id text,
    lease_until timestamptz,
    error jsonb,
    result jsonb,
    created_at timestamptz NOT NULL,
    started_at timestamptz,
    finished_at timestamptz,
    expires_at timestamptz NOT NULL
);

-- The tenant's job list, newest first.
CREATE INDEX IF NOT EXISTS jobs_tenant_created_idx ON jobs (tenant_id, created_at DESC);
-- The claim query and the lease sweep both walk (status, lease_until).
CREATE INDEX IF NOT EXISTS jobs_status_lease_idx ON jobs (status, lease_until);
-- Per-tenant, per-type history (imports/exports of one table).
CREATE INDEX IF NOT EXISTS jobs_tenant_type_created_idx ON jobs (tenant_id, type, created_at DESC);

CREATE TABLE IF NOT EXISTS job_artifacts (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    job_id text NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    kind text NOT NULL CHECK (kind IN ('dry_run_report','export','audit_export')),
    filename text NOT NULL,
    content_type text NOT NULL,
    byte_size bigint NOT NULL CHECK (byte_size >= 0),
    checksum_sha256 text NOT NULL,
    storage_path text NOT NULL,
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    deleted_at timestamptz
);

CREATE INDEX IF NOT EXISTS job_artifacts_job_idx ON job_artifacts (job_id);
-- The expiry sweep only ever sees live rows.
CREATE INDEX IF NOT EXISTS job_artifacts_expires_idx ON job_artifacts (expires_at) WHERE deleted_at IS NULL;
