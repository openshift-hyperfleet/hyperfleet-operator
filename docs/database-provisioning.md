# PostgreSQL provisioning

Platform administrators provision PostgreSQL, its roles and its Secrets before
creating `HyperFleetConfig`. The operator does not provision PostgreSQL; its
managed workloads connect to it using the referenced Secrets. Rollout tracking
reads database Secret metadata, not their contents. Kubernetes RBAC grants the
operator service account permission to read Secret contents; protect access to
that service account.

Desire Store deployment is deferred until HYPERFLEET-1534. Its reference names
are required in the CR, but its database, roles, Secrets and JWKS are not needed
by the currently deployed components. The Desire Store instructions below are
for that future deployment; the API database and TLS requirements apply now.

| Database | Login | Use |
|---|---|---|
| `hyperfleet` | Provisioned API role | API migrations and runtime |
| `desire_store` | `desire_store_migrate` | Schema owner and migrations |
| `desire_store` | `desire_store_app` | Runtime DML only |

The PostgreSQL server must use TLS with a certificate whose SAN covers each
configured `db.host`. Supply its issuing CA bundle in every Secret as
`db.ca.crt`. API and Desire Store use hostname verification (`verify-full`).
Existing installations must enable TLS and provide the CA before upgrading.

## Desire Store roles and schema

Run this once as a PostgreSQL administrator using `psql`. Choose unique strong
passwords and protect the terminal and SQL session. `\prompt` avoids putting
passwords in shell arguments; do not save session output containing credentials.
Provision the existing `hyperfleet` database and its non-superuser API login role
separately. Supply that role below so revoking PUBLIC access preserves API access.

```sql
\prompt 'API role: ' api_role
REVOKE CONNECT, TEMPORARY ON DATABASE hyperfleet FROM PUBLIC;
GRANT CONNECT, TEMPORARY ON DATABASE hyperfleet TO :"api_role";
\prompt 'Migration password: ' migrate_password
\prompt 'Runtime password: ' app_password
CREATE ROLE desire_store_migrate LOGIN PASSWORD :'migrate_password'
  NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT;
CREATE ROLE desire_store_app LOGIN PASSWORD :'app_password'
  NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT;
CREATE DATABASE desire_store CONNECTION LIMIT 13;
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
```

The example's connection limit assumes one replica, one surge replica, a pool of
five connections per replica and one migration connection. Size for
`(replicas + surge) × pool + migrations`, plus at least 10% reserve, and account
for administrative connections and the server-wide connection limit. Adjust the
database limit for your actual rollout and operational needs.

## Secrets

Create these in the operator namespace using files readable only by the
administrator. Each file holds the corresponding value without a trailing newline.
The Desire Store database name must be `desire_store`; its two users and passwords
must be distinct. Never commit these files.

```bash
for role in hyperfleet-db desire-store-db-migrate desire-store-db-app; do
  kubectl -n hyperfleet-system create secret generic "$role" \
    --from-file=db.host="$role/host" --from-file=db.port="$role/port" \
    --from-file=db.name="$role/name" --from-file=db.user="$role/user" \
    --from-file=db.password="$role/password" --from-file=db.ca.crt="$role/ca.crt"
done
```

Reference these names in the [HyperFleetConfig](hyperfleetconfig-reference.md).
The migration Secret is supplied only to the init container; the runtime Secret
only to the service container. Rotation triggers a workload rollout.

If the database is protected by NetworkPolicy, its administrator must allow TCP
5432 (or the configured port) from pods selected by
`app.kubernetes.io/name=hyperfleet-api` and `app.kubernetes.io/name=desire-store`
in the operator namespace. The operator does not own the PostgreSQL policy.

Desire Store will also require the `authorino-ds` OIDC endpoint and a trusted
TLS certificate to retrieve wristband signing keys. Provisioning and rotation
of that internal trust are deferred to the gateway integration
(HYPERFLEET-1967); no JWKS CA Secret is required for the current deployment.
