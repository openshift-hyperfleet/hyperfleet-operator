-- Local development only. Runs once, on first start of the dev PostgreSQL pod,
-- through the image's /docker-entrypoint-initdb.d hook, as the bootstrap
-- superuser connected to the `hyperfleet` database.
--
-- Desire Store roles and grants follow docs/database-provisioning.md, with fixed
-- passwords. The local API uses the bootstrap superuser, so no API grant is needed.
-- Keep the passwords in sync with hack/local-kind/prereqs.sh.

REVOKE CONNECT, TEMPORARY ON DATABASE hyperfleet FROM PUBLIC;

CREATE ROLE desire_store_migrate LOGIN PASSWORD 'desire_store_migrate'
  NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT;
CREATE ROLE desire_store_app LOGIN PASSWORD 'desire_store_app'
  NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT;
CREATE DATABASE desire_store CONNECTION LIMIT 12;
REVOKE CONNECT, TEMPORARY ON DATABASE desire_store FROM PUBLIC;
GRANT CONNECT ON DATABASE desire_store TO desire_store_migrate, desire_store_app;
GRANT TEMPORARY ON DATABASE desire_store TO desire_store_migrate;

\connect desire_store
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
CREATE SCHEMA desire_store AUTHORIZATION desire_store_migrate;
GRANT USAGE ON SCHEMA desire_store TO desire_store_app;
ALTER ROLE desire_store_app IN DATABASE desire_store SET search_path TO desire_store;
ALTER DEFAULT PRIVILEGES FOR ROLE desire_store_migrate IN SCHEMA desire_store
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO desire_store_app;
