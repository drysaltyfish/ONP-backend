CREATE TABLE IF NOT EXISTS idempotency_keys (
	tenant_id text NOT NULL DEFAULT '',
	key text NOT NULL,
	method text NOT NULL,
	path text NOT NULL,
	request_hash text NOT NULL,
	state text NOT NULL CHECK (state IN ('pending','completed')),
	status_code integer NOT NULL DEFAULT 0,
	response_body bytea,
	lease_until timestamptz,
	expires_at timestamptz NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (tenant_id, key)
);

CREATE INDEX IF NOT EXISTS idempotency_keys_expires_at_idx ON idempotency_keys (expires_at);
