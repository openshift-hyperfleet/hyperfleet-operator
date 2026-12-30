# `HyperFleetConfig` reference

`HyperFleetConfig` is the complete partner-facing configuration and
installation-health API for the HyperFleet Operator. This document describes
the current `hyperfleet.redhat.com/v1alpha1` schema and its implemented behavior.
The generated CRD remains the admission-time source of truth.

## Contents

- [Resource identity](#resource-identity)
- [Example](#example)
- [Specification](#specification)
  - [TLS port advertisement](#tls-port-advertisement)
  - [Gateway](#gateway)
  - [Referenced Secret contracts](#referenced-secret-contracts)
  - [Identity providers](#identity-providers)
  - [Tenant dimensions](#tenant-dimensions)
  - [Current sizing limitation](#current-sizing-limitation)
- [Status reference](#status-reference)
  - [Operator conditions versus API resource conditions](#operator-conditions-versus-api-resource-conditions)
  - [Operator condition types](#operator-condition-types)
  - [Condition reasons](#condition-reasons)

## Resource identity

| Property | Value |
|---|---|
| API version | `hyperfleet.redhat.com/v1alpha1` |
| Kind | `HyperFleetConfig` |
| Scope | Cluster |
| Short name | `hfc` |
| Required name | `cluster` |
| Status subresource | Enabled |

The object has no `metadata.namespace`. Its CEL validation fixes the name to
`cluster`, making it a cluster-scoped singleton.

## Example

```yaml
apiVersion: hyperfleet.redhat.com/v1alpha1
kind: HyperFleetConfig
metadata:
  name: cluster
spec:
  bundle: cloud-capi
  api:
    database:
      secretRef:
        name: hyperfleet-db
    tls:
      secretRef:
        name: hyperfleet-api-tls
      caConfigMapName: hyperfleet-api-ca
    profile: small
  desireStore:
    database:
      migrationSecretRef:
        name: desire-store-db-migrate
      runtimeSecretRef:
        name: desire-store-db-app
  authentication:
    audience: hyperfleet-api
    identityProviders:
      - issuer: https://idcs-example.identity.oraclecloud.com
        tenantDimensions:
          tenancy_ocid:
            claim: tenancy_ocid
      - issuer: https://idcs-example-2.identity.oraclecloud.com
        identityClaim: preferred_username
        tenantDimensions:
          tenancy_ocid:
            value: ocid1.tenancy.oc1..aaaa
          compartment_id:
            claim: compartment_id
  gateway:
    enabled: true
    publicHostname: api.example.com
```

All referenced Secrets belong in the operator's namespace, not in a namespace
on the CR. The default operator namespace is `hyperfleet-system`, but deployment
configuration can change it.

## Specification

| Field | Required | Default | Validation and behavior |
|---|---:|---|---|
| `spec.bundle` | Yes | None | Immutable. Accepted values are `cloud-capi` and `onprem-agent`. `onprem-agent` is a placeholder. The operator cannot resolve it yet, and reconciliation fails. Use `cloud-capi`. |
| `spec.api` | Yes | None | Partner-facing HyperFleet API configuration. |
| `spec.api.database` | Yes | None | External PostgreSQL configuration; the operator does not provision a database. |
| `spec.api.database.secretRef` | Yes | None | Name-only reference to the database Secret in the operator namespace. |
| `spec.api.database.secretRef.name` | Yes | None | DNS-1123 subdomain, 1 to 253 characters. |
| `spec.api.tls` | No | No `server.tls` block; API serves plain HTTP when the gateway is disabled | Optional API-serving TLS configuration. With the gateway enabled and `tls` unset, the operator generates API serving TLS from its internal CA. See [TLS port advertisement](#tls-port-advertisement). |
| `spec.api.tls.secretRef` | Conditional | None | Required when `tls` is present; name-only reference in the operator namespace. |
| `spec.api.tls.secretRef.name` | Conditional | None | DNS-1123 subdomain, 1 to 253 characters. |
| `spec.api.tls.caConfigMapName` | Conditional | None | Required when the gateway is enabled and `tls` is set. DNS-1123 subdomain, 1 to 253 characters. See [gateway](#gateway). |
| `spec.api.profile` | No | `small` | Mutable. Accepted values are `small`, `medium`, and `large`. See [current sizing limitation](#current-sizing-limitation). |
| `spec.desireStore` | Yes | None | Reference names are validated, but Desire Store deployment is deferred until HYPERFLEET-1967. |
| `spec.desireStore.database` | Yes | None | External PostgreSQL connection; the operator does not provision it. |
| `spec.desireStore.database.migrationSecretRef.name` | Yes | None | DNS-1123 Secret name for the schema owner. |
| `spec.desireStore.database.runtimeSecretRef.name` | Yes | None | DNS-1123 Secret name for the runtime role. |
| `spec.authentication` | Yes | None | Default audience and identity providers. No `enabled` switch. See [identity providers](#identity-providers). |
| `spec.authentication.audience` | No | `hyperfleet-api` | Default audience, 1 to 253 chars when set. Defaults to `hyperfleet-api`. |
| `spec.authentication.identityProviders` | Yes | None | Map-list keyed by `issuer`, 1 to 64 entries, duplicates rejected. |
| `spec.authentication.identityProviders[].issuer` | Yes | None | HTTPS URL, host, no `?`/`#`/trailing `/`, 1 to 2048 chars. |
| `spec.authentication.identityProviders[].identityClaim` | No | `sub` | Claim naming caller, `^[A-Za-z0-9._-]+$`, 1 to 128 chars. |
| `spec.authentication.identityProviders[].tenantDimensions` | No | Bundle preset | Per-dimension source: exactly one of `claim` or `value`. A dimension not listed uses the bundle preset, which trusts the token claim of the same name; see [tenant dimensions](#tenant-dimensions). Dimension name `^[A-Za-z0-9._-]{1,63}$`. |
| `spec.authentication.identityProviders[].tenantDimensions[dim].claim` | Conditional | None | Claim name, `^[A-Za-z0-9._-]+$`, 1 to 256 chars. |
| `spec.authentication.identityProviders[].tenantDimensions[dim].value` | Conditional | None | Fixed value, `^[A-Za-z0-9._-]+$`, 1 to 255 chars. |
| `spec.gateway` | No | None | Optional internal API gateway; admission rejects enabling it for bundles other than `cloud-capi`. See [gateway](#gateway). |
| `spec.gateway.enabled` | No | `false` | Activates the internal gateway and its reconciliation. |
| `spec.gateway.publicHostname` | No | None | Exact fully qualified DNS hostname, at least two labels, IP addresses rejected. Adds an authentication host match only; does not expose the gateway. |

### TLS port advertisement

When `spec.api.tls` is set, the API listener serves HTTPS and the rendered
operands advertise that: the API container port and the Service port are named
`https` (instead of `http`) and the Service sets `appProtocol: https`, so
Kubernetes-aware proxies and service meshes route to the listener as TLS.
Clients must call the API Service with `https://` in that case; a plaintext
request fails with `Client sent an HTTP request to an HTTPS server`. With
`spec.api.tls` unset and the gateway disabled, the ports keep their `http`
names and no `appProtocol` is set, leaving plain-HTTP routing unchanged. With
the gateway enabled and `spec.api.tls` unset, the operator generates API
serving TLS from its internal CA and the ports and `appProtocol` follow the
TLS form.

Certificate hostname requirements: the Sentinels reach the API at its
in-cluster Service DNS name, so the certificate in the `tls.secretRef` Secret
must be valid for `hyperfleet-api.<operator-namespace>.svc`. A certificate
whose SANs do not include that name fails TLS verification in the Sentinel
clients.

With the gateway disabled, the operator does not configure custom CA trust for
Sentinel's direct API connection. Sentinel cannot verify a private-CA-issued
API certificate unless that CA is already trusted by the image. With the
gateway enabled, the partner CA (`caConfigMapName`) is used only for the
gateway's backend verification of the API.

### Gateway

`spec.gateway` is optional, disabled by default, and can be enabled only on the
`cloud-capi` bundle. Enabling it deploys the internal API gateway — Envoy
Gateway resources, Authorino, and the rendered `AuthConfig` — behind a
generated in-cluster Service, `hyperfleet-gateway.<operator-namespace>.svc`,
serving HTTPS on port 443. Operator-managed Sentinel is routed through the
gateway with ServiceAccount authentication and the operator CA. With the
gateway disabled, the install is unchanged: Sentinel keeps its direct API URL
and no gateway operands exist.

Sentinel loads the mounted gateway CA at startup and adds it only to its API
client's trust pool. Broker and other connections keep their default trust.

- **Prerequisites:** the shared gateway controllers and custom resource
  definitions (Envoy Gateway, the Authorino operator, cert-manager) are
  installed by the gateway-capable install flow (`make deploy
  GATEWAY_PREREQUISITES=true`, or the documented OLM pre-install step), not by
  the running manager. A base install missing them must rerun that flow before
  enabling the gateway; the install flow rolls the manager when it adds APIs
  that were absent at startup. If the gateway is enabled but its watches are
  missing, the manager logs the installer or restart action at info level and
  leaves the workloads unchanged. Disabling the gateway still prunes the operands it
  owns through the APIs that remain served, so a prerequisite API removed
  after startup does not block cleanup of the rest.
- **Rollouts:** the API route stays published while the API or a shared
  gateway controller rolls out. If `spec` changes while a shared controller is
  not ready, the operator withdraws the route until it can apply the change.
- **API TLS:** with `spec.api.tls` unset, the operator generates API serving
  TLS from its internal CA and the gateway verifies it. With `spec.api.tls`
  set, admission additionally requires `caConfigMapName`, and the gateway
  verifies the API certificate against that CA bundle and the API Service DNS
  name. Missing or unusable CA configuration withdraws the API route; the
  gateway never falls back to plaintext, system trust, or the installation CA
  for an explicit override. A wrong CA or a certificate without the Service
  DNS name fails backend verification.
- **`publicHostname`:** adds the exact hostname to the authentication host
  match alongside the internal Service names. It accepts a fully qualified
  DNS hostname only (at least two labels; no wildcard, IP address, URL, or
  port). It does not expose the gateway: no public listener, Service, route,
  or certificate is created from it; public exposure is separate work
  (HYPERFLEET-1536).
- **Disable and status:** setting `enabled: false` or removing `gateway`
  prunes only installation-owned gateway operands; shared prerequisites and
  partner Secrets and ConfigMaps are retained. The gateway currently
  publishes no entry in `status.components`.

### Referenced Secret contracts

| Reference | Required Secret type | Required keys | Notes |
|---|---|---|---|
| `spec.api.database.secretRef` | No type requirement | `db.host`, `db.port`, `db.name`, `db.user`, `db.password`, `ca.crt` | API database; migration and runtime use the same credentials. |
| `spec.desireStore.database.migrationSecretRef` | No type requirement | `db.host`, `db.port`, `db.name`, `db.user`, `db.password`, `ca.crt` | Desire Store schema-owner credentials; mounted only by the init container. |
| `spec.desireStore.database.runtimeSecretRef` | No type requirement | Same as migration Secret | Desire Store runtime credentials; mounted only by the service container. |
| `spec.api.tls.secretRef` | `kubernetes.io/tls` | `tls.crt`, `tls.key` | Used when `spec.api.tls` is present. |

The API database client requires TLS with hostname verification. Desire Store
references are required by the schema but are not resolved or consumed while its
deployment is deferred. Trust for the internal Authorino JWKS endpoint is not
partner configuration; its provisioning is deferred to HYPERFLEET-1967. See
[database provisioning](database-provisioning.md).

The schema validates reference names, but it cannot validate another object's
namespace, existence, type, or keys. The reconciler resolves active-component
references in the operator namespace. A missing active Secret produces
`Degraded=True/ReferencedSecretMissing`; the desired Deployment still contains
the reference and can recover when the Secret is created.

Creating, updating, or deleting a referenced Secret triggers a later reconcile.
The operator rolls the affected pods when a referenced Secret changes so they use
current credential or certificate material, without copying Secret values into
rendered configuration. Rollout tracking watches and reads Secret metadata rather
than database Secret payloads.

### Identity providers

`spec.authentication` is required — there is no way to turn authentication
off. It declares the default audience and the accepted identity providers:

- `audience` is the token audience. It defaults to `hyperfleet-api` when
  omitted. Today it controls the ServiceAccount token projected for the
  operator-managed components that call the API.
- `identityProviders` lists the accepted issuers (1-64, keyed by `issuer`).
  For each tenant dimension, set exactly one of `claim` (JWT claim name) or
  `value` (fixed string); dimensions an entry does not list fall back to the
  bundle preset, which reads the token's claim as is (see
  [tenant dimensions](#tenant-dimensions)).

These fields are validated at admission. Enforcement happens at the gateway:
with `spec.gateway.enabled: true`, requests routed through the gateway are
authenticated against the listed issuers and receive a signed wristband. The
API itself does not yet validate tokens, so requests that bypass the gateway
and call the API Service directly are not authenticated until API-side
enforcement lands (HYPERFLEET-1950).

### Tenant dimensions

A tenant dimension is one part of the tenant the API scopes a caller to. The
bundle decides which dimensions exist, and the gateway copies each one into the
signed token the API trusts:

| Bundle | Dimension key | Preset claim | Required |
|---|---|---|---|
| `cloud-capi` | `tenancy_ocid` | `tenancy_ocid` | Yes |
| `cloud-capi` | `compartment_id` | `compartment_id` | No |
| `onprem-agent` | `org` | `org_id` | Yes |
| `onprem-agent` | `project` | `project_id` | No |

The presets are defined in `internal/tenant/tenant.go`; the table must match it.

Each provider gets its value for a dimension from, in order:

1. `value`: the fixed string you set. A token cannot override it, even if it
   carries a claim of the same name.
2. `claim`: the token claim you name. A name other than the preset claim is
   mapped onto it.
3. **Nothing listed: the bundle preset.** The gateway takes the token's claim
   named in the *Preset claim* column as is. **The operator does not check or
   fix that value**; whoever can put that claim into a token issued by this
   provider chooses the tenant.

A missing required claim makes the gateway reject the request for human
callers. A missing optional claim leaves that dimension empty, so the API scopes
that caller by its remaining dimensions only and it matches resources in every
value of the missing one. That broader visibility is a supported capability
([ADR-0027](https://github.com/openshift-hyperfleet/architecture/blob/main/hyperfleet/adrs/0027-tenant-dimension-cardinality.md)),
so only let a provider omit an optional claim if it may grant that wider scope.

A dimension claim must be a single string. If the token carries anything else
for it, such as an array from a groups claim mapped onto a dimension, the
gateway denies the request: there is no safe way to pick one value. Map a
single-valued claim, or set `value`.

Trusting the preset claim is right only when the provider's administrators
cannot set it themselves, for example a claim the identity service fills in.
For an identity provider whose claims you do not control, set `value` for
**every** dimension you care about, at least the required one:

```yaml
identityProviders:
  - issuer: https://untrusted.idp.example.com
    tenantDimensions:
      tenancy_ocid:
        value: tenant-a   # fixed; the token's tenancy_ocid is ignored
```

A dimension key that is not in the table for the bundle is an error when the
gateway configuration is rendered, so a misspelled key cannot silently fall back
to the preset.

### Current sizing limitation

The schema accepts `small`, `medium`, and `large`, defaults to `small`, and
allows the field to change. The current API renderer does not branch on that
value: all three profiles render one replica with the same requests
(`100m` CPU, `128Mi` memory) and limits (`500m` CPU, `512Mi` memory), with no
profile-specific HPA or PDB. The field currently expresses future sizing
intent, not a sizing guarantee.

## Status reference

`status` contains:

| Field | Meaning |
|---|---|
| `status.observedGeneration` | Latest `.metadata.generation` for which the operator completed component-health collection and status rollup. |
| `status.conditions` | Map-like list keyed by condition `type`, using Kubernetes `metav1.Condition`. Carries the aggregated health of all bundle components. |
| `status.components` | Map-like list keyed by component `name`, carrying the individual conditions observed for each bundle component. |

### Operator conditions versus API resource conditions

There are two independent condition layers:

- The **operator layer** is `HyperFleetConfig.status.conditions`. It answers
  whether the operator installed and is maintaining the selected operands. Its
  types are `Available`, `Progressing`, and `Degraded`, following the relevant
  OpenShift `ClusterOperator` convention from
  [ADR-0019](https://github.com/openshift-hyperfleet/architecture/blob/main/hyperfleet/adrs/0019-package-hyperfleet-as-operator.md).
- The **HyperFleet API layer** is status on resources managed through the API.
  Its resource-condition vocabulary is non-exhaustive: fixed types include
  `Available`, `Health`, `Reconciled`, `Finalized`, and
  `LastKnownReconciled`, plus per-adapter `<Adapter>Successful` conditions and
  mapped conditions when applicable. An API resource's `Available` condition is
  distinct from the operator's `HyperFleetConfig` `Available` condition. See
  [ADR-0007](https://github.com/openshift-hyperfleet/architecture/blob/main/hyperfleet/adrs/0007-conditions-based-status-model.md)
  and
  [ADR-0008](https://github.com/openshift-hyperfleet/architecture/blob/main/hyperfleet/adrs/0008-dynamic-status-aggregation.md).

An operator `Available=True` does not assert that partner-managed resources are
reconciled. Conversely, an API resource's success does not establish that the
operator can maintain every operand.

### Operator condition types

`HyperFleetConfig` reports conditions at two levels, using the same three types:

- **Top-level** (`status.conditions`): the overall health of HyperFleet, rolled
  up from every component.
- **Component-level** (`status.components`): each operand's own health. See
  [Per-component conditions](#per-component-conditions).

#### Top-level

| Type | True means | False means |
|---|---|---|
| `Available` | Every component reports available. | At least one component is missing, unavailable, or not fully ready. |
| `Progressing` | At least one component is rolling out. | All observed components have completed rollout, or a rollout has stalled (`ProgressDeadlineExceeded`). |
| `Degraded` | The latest reconcile found a missing referenced Secret, another reconciliation error, or an operand Deployment has exceeded its progress deadline. | No failure signal was found. |

#### Component-level

| Type | True means | False means |
|---|---|---|
| `Available` | All of the component's desired Deployment replicas are available. | The component's Deployment is missing or not all desired replicas are available. |
| `Progressing` | The component's Deployment does not exist yet or has not completed rollout of its current generation. | The rollout has completed, or has stalled (`ProgressDeadlineExceeded`). |
| `Degraded` | The component's Deployment has exceeded its progress deadline. | No stalled rollout was found. |

For the API component, `/readyz` requires a working database connection.
Consequently, `Available=True` implies the API Deployment has ready replicas
whose readiness checks can reach the configured PostgreSQL database; it is
stronger than the `/healthz` liveness check.
Desire Store is not included in status until its deployment is enabled.

### Condition reasons

Every operator condition write uses one of these constants. Treat these strings
as published vocabulary rather than free-form text.

| Condition | Status | Reason | Meaning |
|---|---|---|---|
| `Available` | `True` | `DeploymentAvailable` | All components are available; the API Deployment reports all desired replicas available. |
| `Available` | `False` | `DeploymentUnavailable` | An operand Deployment is absent or has zero available replicas. |
| `Available` | `False` | `DeploymentNotReady` | A Deployment has some, but not all, desired replicas available. |
| `Progressing` | `True` | `RolloutInProgress` | An operand Deployment has not completed rollout of its current generation. |
| `Progressing` | `False` | `RolloutComplete` | All observed operand Deployments are fully rolled out and stable. |
| `Progressing` | `False` | `ProgressDeadlineExceeded` | An operand Deployment has exceeded its progress deadline; the rollout has stalled. |
| `Degraded` | `False` | `AsExpected` | No reconciliation failure was detected. |
| `Degraded` | `True` | `ReferencedSecretMissing` | A database or TLS Secret reference does not resolve in the operator namespace. |
| `Degraded` | `True` | `ReconcileError` | Any other error prevented the latest reconcile from reaching or maintaining the desired state. |
| `Degraded` | `True` | `ProgressDeadlineExceeded` | An operand Deployment has exceeded its progress deadline; the rollout has stalled and may require administrator intervention. |

Each condition's `observedGeneration` is the CR generation against which that
specific condition was evaluated. `lastTransitionTime` changes only when the
condition's status changes, not on every reconcile.

If reconciliation fails before component health can be checked, the operator
does not invent new `Available` or `Progressing` values and does not advance the
top-level `status.observedGeneration`. It re-evaluates only `Degraded` for the
new generation, preserving the last actually observed component health.

### Per-component conditions

`status.components` carries the conditions of each bundle component under its
name (e.g. `api` or `sentinel-clusters`), using the same `metav1.Condition`
type and the same reason vocabulary as the top-level conditions, but scoped to
that single component. Recognized types are `Available`, `Progressing`, and
`Degraded`. A component's `Degraded` is `True` only when its Deployment's
rollout has stalled (`ProgressDeadlineExceeded`). Reconcile errors and missing
Secrets are reported only in the top-level `Degraded` condition; if either is
present, it is what the top-level condition reports.

The list is sorted by component name and rebuilt on every successful reconcile:
an entry is removed when its component disappears from the bundle, and a
condition type no longer reported by a component is dropped from its entry.
Each condition's `observedGeneration` and `lastTransitionTime` follow the same
semantics as the top-level conditions. Like the top-level `Available` and
`Progressing`, per-component entries are left untouched when reconciliation
fails before component health is collected. Consequently, a per-component
condition's `observedGeneration` can be behind the current
`.metadata.generation` after a failed reconcile — it is always in lockstep with
`status.observedGeneration`, since both are updated together on a reconcile
that collects component health. It catches up on the next reconcile that
successfully collects that component's health.
