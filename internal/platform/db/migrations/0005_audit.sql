-- 0005: audit log (append-only) and alerts (aggregated, acknowledgeable).

CREATE TABLE IF NOT EXISTS audit_logs (
	id text PRIMARY KEY,
	tenant_id text,
	actor_id text,
	action text NOT NULL,
	resource_type text NOT NULL,
	resource_id text NOT NULL DEFAULT '',
	before_summary jsonb,
	after_summary jsonb,
	request_id text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL
);

CREATE INDEX IF NOT EXISTS audit_logs_tenant_time_idx ON audit_logs (tenant_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS audit_logs_time_idx ON audit_logs (created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS audit_logs_actor_time_idx ON audit_logs (actor_id, created_at DESC);
CREATE INDEX IF NOT EXISTS audit_logs_action_time_idx ON audit_logs (action, created_at DESC);
CREATE INDEX IF NOT EXISTS audit_logs_resource_idx ON audit_logs (resource_type, resource_id);

-- Append-only guard: rows may only be deleted by audit_purge_before().
CREATE OR REPLACE FUNCTION audit_logs_reject_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
	RAISE EXCEPTION 'audit_logs is append-only' USING ERRCODE = '42501';
END;
$$;

DROP TRIGGER IF EXISTS audit_logs_no_update ON audit_logs;
CREATE TRIGGER audit_logs_no_update BEFORE UPDATE ON audit_logs
FOR EACH ROW EXECUTE FUNCTION audit_logs_reject_change();

DROP TRIGGER IF EXISTS audit_logs_no_truncate ON audit_logs;
CREATE TRIGGER audit_logs_no_truncate BEFORE TRUNCATE ON audit_logs
FOR EACH STATEMENT EXECUTE FUNCTION audit_logs_reject_change();

CREATE OR REPLACE FUNCTION audit_logs_reject_delete() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
	IF coalesce(current_setting('onp.audit_purge', true), '') = 'on' THEN
		RETURN OLD;
	END IF;
	RAISE EXCEPTION 'audit_logs is append-only' USING ERRCODE = '42501';
END;
$$;

DROP TRIGGER IF EXISTS audit_logs_no_delete ON audit_logs;
CREATE TRIGGER audit_logs_no_delete BEFORE DELETE ON audit_logs
FOR EACH ROW EXECUTE FUNCTION audit_logs_reject_delete();

-- Retention cleanup. The bypass setting is scoped to this call and reset
-- before returning, so the deletion window never leaks into the caller.
CREATE OR REPLACE FUNCTION audit_purge_before(cutoff timestamptz, batch_size integer DEFAULT 1000)
RETURNS integer
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = public, pg_temp
AS $$
DECLARE
	removed integer;
BEGIN
	IF batch_size IS NULL OR batch_size < 1 THEN
		RAISE EXCEPTION 'batch size must be positive' USING ERRCODE = '22023';
	END IF;
	BEGIN
		PERFORM set_config('onp.audit_purge', 'on', true);
		DELETE FROM audit_logs
		 WHERE id IN (
			SELECT id FROM audit_logs
			 WHERE created_at < cutoff
			 ORDER BY created_at
			 LIMIT batch_size
		 );
		GET DIAGNOSTICS removed = ROW_COUNT;
		PERFORM set_config('onp.audit_purge', 'off', true);
		RETURN removed;
	EXCEPTION WHEN OTHERS THEN
		PERFORM set_config('onp.audit_purge', 'off', true);
		RAISE;
	END;
END;
$$;

-- Alerts aggregate by level + source + summary fingerprint in 5 minute
-- buckets. tenant_key keeps per-tenant windows from merging while still
-- allowing platform-level rows (tenant_id NULL).
CREATE TABLE IF NOT EXISTS alerts (
	id text PRIMARY KEY,
	tenant_id text,
	tenant_key text GENERATED ALWAYS AS (COALESCE(tenant_id, '')) STORED,
	level text NOT NULL CHECK (level IN ('warning','error','critical')),
	source text NOT NULL,
	fingerprint text NOT NULL,
	summary text NOT NULL,
	context jsonb,
	window_start timestamptz NOT NULL,
	event_count integer NOT NULL DEFAULT 1 CHECK (event_count > 0),
	first_seen_at timestamptz NOT NULL,
	last_seen_at timestamptz NOT NULL,
	acknowledged_at timestamptz,
	acknowledged_by text
);

CREATE UNIQUE INDEX IF NOT EXISTS alerts_window_key ON alerts (tenant_key, fingerprint, window_start);
CREATE INDEX IF NOT EXISTS alerts_list_idx ON alerts (tenant_key, last_seen_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS alerts_level_idx ON alerts (level, last_seen_at DESC);
CREATE INDEX IF NOT EXISTS alerts_unacked_idx ON alerts (acknowledged_at) WHERE acknowledged_at IS NULL;
