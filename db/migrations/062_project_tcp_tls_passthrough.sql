-- 062: TLS passthrough for the per-project TCP route (migration 051).
--
-- FALSE (every existing route): Traefik terminates TLS with a Let's Encrypt
-- cert and hands plaintext to tcp_host_port, exactly as before.
-- TRUE: Traefik only reads the SNI and forwards the encrypted bytes untouched.
-- The project terminates TLS itself with its own certificate, which is what
-- lets it verify client certificates (mutual TLS). No ACME cert is requested.
--
-- Meaningless without a route: the API resets it whenever the route is cleared.
--
-- Rollback ORDER MATTERS: first roll the muvee server back to a build without
-- this column (older builds ignore it, but they terminate TLS on passthrough
-- routes), THEN drop it. Dropping it first makes every project query fail.
-- Rollback: ALTER TABLE projects DROP COLUMN IF EXISTS tcp_tls_passthrough;
-- DELETE FROM schema_migrations WHERE filename = '062_project_tcp_tls_passthrough.sql';

ALTER TABLE projects
    ADD COLUMN IF NOT EXISTS tcp_tls_passthrough BOOLEAN NOT NULL DEFAULT FALSE;
