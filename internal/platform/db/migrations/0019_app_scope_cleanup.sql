-- Application ownership of roles and role bindings (ticket 21).
--
-- roles.app_id and role_bindings.app_id are plain text columns: 0003_policy.sql
-- predates the apps table (0006_data.sql), so no foreign key ties a row to an
-- application of the same tenant. The write path now refuses an app_id that is
-- not an application of the caller's tenant, but rows written before that guard
-- can still name an application that never existed or no longer exists, and a
-- row with no application has no cleanup path either: apps cascade to tables,
-- records and bindings, but nothing cascades to roles.app_id.
--
-- This migration removes that class of row and records how many it removed,
-- so the repair stays visible after the upgrade instead of only living in the
-- server notice. The foreign key itself lands in a later round (spec decision
-- D11): refusing to start on historical dirty data costs more than one round of
-- application-level enforcement.
--
-- A soft-deleted application still owns its rows: the row exists, so a restore
-- brings the roles back. Only an application row that is absent altogether makes
-- its roles and bindings orphans.
--
-- Re-runnable: a second application of this file finds nothing to remove and
-- only touches the report timestamp.

CREATE TABLE IF NOT EXISTS app_scope_cleanups (
    version          text PRIMARY KEY,
    roles_removed    bigint NOT NULL DEFAULT 0,
    bindings_removed bigint NOT NULL DEFAULT 0,
    cleaned_at       timestamptz NOT NULL
);

DO $$
DECLARE
    orphan_roles    bigint;
    orphan_bindings bigint;
BEGIN
    SELECT count(*) INTO orphan_roles
      FROM roles r
     WHERE NOT EXISTS (SELECT 1 FROM apps a
                        WHERE a.id = r.app_id AND a.tenant_id = r.tenant_id);

    SELECT count(*) INTO orphan_bindings
      FROM role_bindings b
     WHERE NOT EXISTS (SELECT 1 FROM apps a
                        WHERE a.id = b.app_id AND a.tenant_id = b.tenant_id)
        OR NOT EXISTS (SELECT 1 FROM roles r WHERE r.id = b.role_id);

    IF orphan_roles > 0 OR orphan_bindings > 0 THEN
        RAISE NOTICE 'app-scope cleanup: removing % role(s) and % role binding(s) whose application is missing',
            orphan_roles, orphan_bindings;

        -- Bindings first: orphan_bindings counts only what this explicit DELETE
        -- removes. The role delete below also cascades into role_bindings
        -- (ON DELETE CASCADE), but a cascade removal is not added to the count: a
        -- binding whose own app_id is alive but whose role belongs to a missing
        -- application is removed by the cascade and does NOT appear in
        -- bindings_removed. Read that column as the explicit-deletion count, not
        -- as a complete audit of the rows that disappeared.
        DELETE FROM role_bindings b
         WHERE NOT EXISTS (SELECT 1 FROM apps a
                            WHERE a.id = b.app_id AND a.tenant_id = b.tenant_id)
            OR NOT EXISTS (SELECT 1 FROM roles r WHERE r.id = b.role_id);

        DELETE FROM roles r
         WHERE NOT EXISTS (SELECT 1 FROM apps a
                            WHERE a.id = r.app_id AND a.tenant_id = r.tenant_id);
    END IF;

    -- One report row per migration version, accumulated: a re-application adds
    -- what it removed to what earlier applications removed.
    INSERT INTO app_scope_cleanups (version, roles_removed, bindings_removed, cleaned_at)
    VALUES ('0019_app_scope_cleanup.sql', orphan_roles, orphan_bindings, now())
    ON CONFLICT (version) DO UPDATE
       SET roles_removed    = app_scope_cleanups.roles_removed + EXCLUDED.roles_removed,
           bindings_removed = app_scope_cleanups.bindings_removed + EXCLUDED.bindings_removed,
           cleaned_at       = EXCLUDED.cleaned_at;
END $$;
