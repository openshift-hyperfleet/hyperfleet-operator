# Developer guide

This guide is for contributors changing the HyperFleet Operator. It covers the
repository, the reconciliation path, and the checks required before review. For
the public custom resource contract, use the
[`HyperFleetConfig` reference](hyperfleetconfig-reference.md). For the design
behind packaging HyperFleet as an operator, read
[ADR-0019](https://github.com/openshift-hyperfleet/architecture/blob/main/hyperfleet/adrs/0019-package-hyperfleet-as-operator.md).
For external PostgreSQL setup, see [database provisioning](database-provisioning.md).

Installation and release workflows are intentionally kept in the
[OLM guide](olm.md) and [disconnected-install guide](disconnected-install.md),
not duplicated here.

## Prerequisites

- Go 1.26.7, matching `go.mod`. Make defaults to `GOTOOLCHAIN=go1.26.7`, while honoring an explicit environment or command-line override. For direct `go` commands on a newer toolchain, use the same prefix; the pinned golangci-lint does not support Go 1.27.
- FIPS mode is enabled only in the manager container image. Local builds and
  tests do not enable it by default. The Dockerfile selects `GOFIPS140=v1.0.0`
  and builds the whole `./cmd` package with `-tags=fips,no_openssl` so that
  `cmd/fips.go` enables FIPS and rejects runtime attempts to disable it.
  `no_openssl` selects Go's native crypto backend on Red Hat Go. The image build
  checks the module, compiled FIPS default, and startup with `GOLANG_FIPS=1`.
  The related-images validator is build-time tooling, not a shipped service.

  Use `make test` for the non-E2E suite: it prepares `KUBEBUILDER_ASSETS` through
  `setup-envtest` and excludes `test/e2e`. A direct
  `go test ./...` does not perform that setup and also selects the E2E package.
  Run live E2E separately with `make test-e2e-kind` or `make test-e2e-ci` as
  described in [End-to-end tests](#end-to-end-tests).

  Do not set `fips140ems=0` through `GODEBUG`, `godebug` in `go.mod`/`go.work`,
  or `//go:debug` in the main package: it disables TLS 1.2 EMS enforcement.
  The Dockerfile rejects this compiled override even alongside `fips140=on`.
  Neither that build check nor the runtime FIPS-mode guard detects a
  deployment-time `GODEBUG=fips140ems=0` override; deployment configuration must
  be reviewed separately.
- Docker or Podman for local Kind development. Both local and E2E Kind flows support Podman
  with `KIND_EXPERIMENTAL_PROVIDER=podman`.
- `envsubst` (provided by gettext) for development OLM bundle overlays and `make local-up-kind`.
- `kubectl` and access to the cluster used for local runs.
- Kind v0.33.0 for end-to-end tests; cluster creation pins its Kubernetes v1.37.0
  node image through `KIND_NODE_IMAGE`.
- [pre-commit](https://pre-commit.com/#install) for the repository git hooks.
- Network access when tools, envtest assets, base images, or cert-manager must be
  downloaded.

Repository tools such as `controller-gen`, `golangci-lint`, `kustomize`, and
`setup-envtest` are pinned in `tools/go.mod` and invoked through `go tool`; a
separate global installation is not required.

Run `make install-hooks` once after cloning to install the git hooks (LeakTK
secret scanning, commit message validation, Go tooling checks, and file
hygiene), configured in `.pre-commit-config.yaml`.

The current `.devcontainer/devcontainer.json` still selects Go 1.24 and does not
meet the `go.mod` requirement. Until that file is upgraded, do not treat the
devcontainer as a supported build environment for this branch.

## Contents

- [Prerequisites](#prerequisites)
- [Repository layout](#repository-layout)
- [Reconciliation model](#reconciliation-model)
- [Local development workflow](#local-development-workflow)
  - [Running the operator from the host](#running-the-operator-from-the-host)
  - [Running the operator in a cluster](#running-the-operator-in-a-cluster)
  - [Quick start with kind](#quick-start-with-kind-local-up-kind)
- [End-to-end tests](#end-to-end-tests)
- [Generated and release-facing files](#generated-and-release-facing-files)
- [Troubleshooting local development](#troubleshooting-local-development)

## Repository layout

| Path | Responsibility |
|---|---|
| `api/v1alpha1` | `HyperFleetConfig` and `ManagementClusterRegistration` APIs, validation markers, defaults, status vocabulary, and generated deep-copy code. |
| `cmd` | Manager startup, scheme registration, flags, related-image input, and controller wiring. |
| `internal/controller` | Reconciliation, watches, Secret resolution, server-side apply orchestration, rollout hashing, status rollup, and metrics. |
| `internal/bundle` | Resolves `spec.bundle` into an ordered set of components. |
| `internal/component` | Component implementations. Each renders desired objects and derives health from the applied objects. |
| `internal/apply` | Owner-reference handling and server-side apply. |
| `internal/registrationpolicy` | The admission policy that rejects duplicate registration issuers and partitions, and the controller that keeps it applied. |
| `config/crd` | Generated CRD manifests. Do not hand-edit generated bases. |
| `config/rbac` | Generated RBAC plus role aggregation and namespace-scoped operand access. |
| `config/manager` | Base manager Deployment and image substitutions. |
| `config/manifests` | OLM CSV bases and development/production overlays. |
| `config/samples` | Example installation configuration and management-cluster registration. |
| `test/e2e` | Kind-based end-to-end setup and Ginkgo suite. |
| `validators` | Bundle validation, including digest-pinned related images. |
| `hack` | Build, validation, and disconnected-mirroring helpers, and the throwaway dependencies of `make local-up-kind` (`hack/local-kind`). |
| `tools` | Pinned Go tool dependencies used by the Makefile. |

## Reconciliation model

There is one controller for the singleton `HyperFleetConfig`; components do not
get independent controllers. A separate controller in `internal/registrationpolicy`
maintains the registration uniqueness admission policy; it is cluster admission
configuration, not an operand. At a high level, one `HyperFleetConfig`
reconciliation:

1. Reads `HyperFleetConfig/cluster` and establishes the operator namespace.
2. Resolves referenced Secrets.
3. Calls `bundle.Resolve` to obtain shared components followed by
   bundle-specific components.
4. Calls each component's pure `Render` method.
5. Adds rollout hashes for rendered configuration and referenced Secrets.
6. Applies every object with server-side apply and the `HyperFleetConfig` as
   controller owner. The applied objects are refreshed in place with their
   current server status.
7. Passes those refreshed objects to each component's `Conditions` method and
   rolls component health into `Available`, `Progressing`, and `Degraded`.
8. Updates status and reconciliation metrics.

Read `internal/controller/hyperfleetconfig_controller.go` from top to bottom
before changing this flow. See the [component pattern](component-pattern.md)
before adding an operand.

## Local development workflow

Repository coding-agent guidance lives in [`AGENTS.md`](../AGENTS.md).

Start by confirming that generated files agree with the API and RBAC markers:

```sh
make manifests generate
git diff --check
```

Run static analysis and the full non-e2e suite:

```sh
make lint
make test
```

`make test` deliberately runs `manifests`, `generate`, `fmt`, `vet`, downloads
the matching envtest control-plane binaries, and then runs all Go packages
except `test/e2e` with coverage. It can therefore update generated or formatted
files. Always inspect `git diff` after it completes.

For a quick iteration on pure packages, run the relevant Go tests directly, for
example:

```sh
go test ./internal/bundle ./internal/component/api ./internal/apply
```

Controller tests require envtest. Use `make test` rather than assuming locally
installed Kubernetes control-plane binaries are compatible.

### Running the operator from the host

With a usable current kubeconfig:

```sh
make install
make run OPERATOR_NAMESPACE=hyperfleet-system
```

The namespace must exist and contain the Secrets used by active components.
`make run` executes the operator on the host; it does not
create the namespace, database, credentials, issuer, or certificates. Apply a
sample only after replacing its example values with reachable dependencies.

### Running the operator in a cluster

See [Component Install Tracker](component-install-tracker.md) for latest
requirements regarding installation of operator.

### Gateway prerequisite bootstrap (development)

Select the connected test cluster in your kubeconfig and use an installer authorized to create shared controllers, custom resource definitions, admission resources, and their access grants.

```sh
make deploy GATEWAY_PREREQUISITES=true
```

The Envoy proxy, cert-manager and Authorino images come from `registry.redhat.io`, which requires authentication. A cluster without a global pull secret needs credentials on every node. See [Kind node registry credentials](#kind-node-registry-credentials).

The command verifies the [pinned manifests](../config/gateway-prerequisites/README.md), installs missing prerequisites, and waits for readiness before deploying the operator. It does not enable or expose the gateway. The bootstrap runs only on Kubernetes 1.33–1.36, the window qualified for the pinned prerequisites, independent of the base operator's support floor.

- **Retry:** Rerun an interrupted bootstrap. Compatible prerequisites are reused unchanged. Fix partial or incompatible prerequisite sets installed by another tool through their original installer.
- **Restart:** The opt-in deploy restarts an existing manager when needed. If you install prerequisites separately, restart the manager so it can watch the gateway resources.
- **Default deploy and removal:** Plain `make deploy` skips bootstrap and may restart the manager after an opt-in deploy. `make undeploy` leaves shared prerequisites in place.

### Quick start with kind (`local-up-kind`)

For trying the operator or iterating on it without following the install docs by
hand. Requires `kind`, `kubectl`, `envsubst` and `docker` or `podman`:

For Podman, export `KIND_EXPERIMENTAL_PROVIDER=podman` before running the commands.

```sh
make local-up-kind
kubectl get hyperfleetconfig cluster
kubectl get pods -n hyperfleet-system
make local-down-kind   # deletes the kind cluster
```

It uses the kind cluster `hyperfleet` and the namespace `hyperfleet-system`, and
runs these steps, each also available on its own:

1. Creates the kind cluster if it does not exist and selects its kubectl context.
2. `make install-cert-manager`: installs cert-manager. It is a prerequisite of the
   local dependencies, not something the operator installs or needs.
3. `make local-kind-load-image`: builds the operator image from the current
   checkout with `podman` if present, otherwise `docker`, for the host
   architecture, and loads it into the cluster.
4. `make local-kind-deploy-operator`: installs the CRDs and deploys the manager
   in the selected namespace. An image ID annotation rolls it when the image changes;
   the local-only deployment uses `IfNotPresent` even for `:latest`.
5. `make local-kind-prereqs`: runs [`hack/local-kind/prereqs.sh`](../hack/local-kind/prereqs.sh),
   which provisions PostgreSQL with TLS, RabbitMQ and their Secrets. It also
   creates Desire Store database Secrets and provisions its roles from
   [`postgres-init.sql`](../hack/local-kind/postgres-init.sql) for future use.
   It does not create the unused JWKS CA Secret.
6. `make local-kind-apply-cr`: applies
   [`config/samples`](../config/samples/hyperfleet_v1alpha1_hyperfleetconfig.yaml)
   and prints how to inspect its status.

Everything under `hack/local-kind` is throwaway, with fixed passwords and no
persistence. It is independent of the e2e suite and is not for anything shared.
The target reuses an existing cluster of the chosen name; use only a dedicated,
disposable cluster. The standalone helpers verify that the current context points
to that Kind cluster. `local-down-kind` deletes the selected cluster, even if it
already existed. The quick start changes the current kubeconfig context and does
not restore the previous context on teardown. Re-running `local-up-kind` reapplies
the same resources.

By default the operator image is built every time, so the cluster runs your
checkout. The operand images (API and Sentinel) come from their published
`:latest` tags (`RELATED_IMAGE_HYPERFLEET_*` in the Makefile).

Desire Store is not deployed until HYPERFLEET-1967 provides its gateway and
ingress boundary. Its required CR reference names do not affect readiness.
Removing it from the bundle does not delete operands created by older development
builds; remove those explicitly from a disposable cluster or recreate the cluster
before testing this revision.

```sh
make local-up-kind LOCAL_KIND_CLUSTER=my-dev OPERATOR_NAMESPACE=my-ns
make local-up-kind BUILD_IMAGES=false   # reuse the operator image already built as LOCAL_IMG
make local-up-kind BUILD_IMAGES=false LOCAL_IMG=localhost/hyperfleet-operator:mine  # your own build
make install-cert-manager CERT_MANAGER_VERSION=<version> LOCAL_KIND_CLUSTER=my-dev
make local-kind-prereqs LOCAL_KIND_CLUSTER=my-dev OPERATOR_NAMESPACE=my-ns
make local-kind-apply-cr LOCAL_KIND_CLUSTER=my-dev
```

## End-to-end tests

### E2E - Kind

```sh
make test-e2e-kind KIND_CLUSTER=hyperfleet-operator-dev
```

The target creates the named Kind cluster only when it does not already exist. The suite requires KUBECONFIG to be set; kind writes the cluster context into the file it points at.
With `--kind-mode=true` the test suite handles building and loading the operator image (`make image`), installing the CRDs (`make install`), and deploying the operator manifests (`make deploy`).
The cluster's CNI must enforce NetworkPolicy: the PostgreSQL fixture checks
that an unapproved pod cannot connect after its ingress policy is applied.
The pinned node image includes Kind's NetworkPolicy-enabled `kindnetd` (see
[Kind v0.33.0 implementation](https://github.com/kubernetes-sigs/kind/blob/v0.33.0/images/kindnetd/cmd/kindnetd/main.go)).
Reused clusters and custom `KIND_NODE_IMAGE` values must provide equivalent
enforcement; the suite fails if the isolation check does not pass.

`SKIP_CERT_MANAGER_INSTALL` is used to indicate whether the cert-manager should be installed or not. Set `SKIP_CERT_MANAGER_INSTALL=true` only when a compatible cert-manager is already present or the scenario does not require it:

```sh
make test-e2e-kind KIND_CLUSTER=hyperfleet-operator-dev SKIP_CERT_MANAGER_INSTALL=true
```

The test suite runs to completion or failure. On completion the Kind cluster gets deleted. On failure, the cleanup step is skipped and cluster can be debugged. Preserve any useful diagnostics, then remove the dedicated cluster explicitly:

```sh
make destroy-kind-cluster KIND_CLUSTER=hyperfleet-operator-dev
```

Use the separate gateway scenario to test the opt-in install on a clean
disposable Kind cluster. It leaves cert-manager installation to the gateway
bootstrap, then verifies workload readiness, drift repair, route recreation,
generated Envoy Deployment recreation, and garbage collection while shared
prerequisites remain installed.
Give the Kind nodes `registry.redhat.io` credentials first, as described in
[Kind node registry credentials](#kind-node-registry-credentials), and point
`KUBECONFIG` at the dedicated cluster's file:

```sh
make test-e2e-gateway-kind KIND_CLUSTER=hyperfleet-gateway-dev
```

#### Kind node registry credentials

The gateway pulls the Envoy proxy, cert-manager and Authorino from
`registry.redhat.io`. A Kind node has no global pull secret, so the pods stay in
`ImagePullBackOff` until the kubelet on each node holds credentials. You need a
Red Hat registry account or a registry service account.

1. Write a `config.json` with inline `auths` credentials for `registry.redhat.io`.
   A `credsStore` or `credHelpers` entry does not work, because the node has no
   credential helper binary.
2. Set `KUBECONFIG` to a dedicated file and create the cluster by name. The
   target `pre-e2e-checks` fails unless `KUBECONFIG` is set and the file exists.
   Pass a node image inside the Kubernetes 1.33–1.36 window of the pinned
   prerequisites. A newer default node image makes the bootstrap fail.
3. Copy the file to each node and restart the kubelet. Use `podman` instead of
   `docker` when kind runs on podman.

```sh
export KUBECONFIG="$PWD/hyperfleet-gateway-dev.kubeconfig"
kind create cluster --name hyperfleet-gateway-dev --image kindest/node:v1.36.1
for node in $(kind get nodes --name hyperfleet-gateway-dev); do
  docker cp /path/to/config.json "${node}:/var/lib/kubelet/config.json"
  docker exec "${node}" systemctl restart kubelet.service
done
make test-e2e-gateway-kind KIND_CLUSTER=hyperfleet-gateway-dev
```

The make target reuses the existing cluster of that name. A passing run deletes
the cluster, so repeat the procedure for each new cluster. Do not commit the
`config.json` file.

### E2E - CI

```sh
make test-e2e-ci
```

We run this target as a step in the presubmit prow job. A cluster will be "claimed" and KUBECONFIG points to it. The job has already built the operator and bundle and run `operator-sdk run bundle ...` before we run this target. We assume that the operator manifests and CRDs are installed and running, so the aforementioned steps in [the Kind flow above](#e2e---kind) are skipped.

`OPERATOR_NAMESPACE` is the namespace the operator and its
resources were installed into. It defaults to `hyperfleet-system` and must be
overridden if the target cluster installed them elsewhere, e.g.

```sh
make test-e2e-ci OPERATOR_NAMESPACE=...
```

The suite creates a disposable PostgreSQL Service and Deployment and removes
them after the run. It fails rather than adopting existing resources with those
names; use an isolated test installation and remove fixtures left by older runs
before retrying.

If the test has completed successfully, the presubmit job will pass. If not the logs from the prow run will be logged in the PR checks section.

### E2E - Upgrades

For published N−1 → N bundles on a prepared isolated cluster, use the separate
[OLM Classic upgrade suite](upgrade-testing.md). Its ordinary helper tests run
under `make test`; live execution requires `make test-e2e-upgrade` and explicit
release/scenario inputs.

## Generated and release-facing files

Changes to API markers, RBAC markers, watched operand types, manager environment
variables, or related images have generated and overlay consequences. At
minimum:

1. Run `make manifests generate`.
2. Inspect changes under `config/crd/bases`, `config/rbac`, and generated Go
   files; do not edit those outputs by hand.
3. Build both development and production kustomize overlays when image or
   environment-variable ordering changes.
4. Validate the OLM bundle's `spec.relatedImages` for production delivery. See
   the [component image workflow](component-pattern.md#8-add-the-image-and-related-image-plumbing)
   and [OLM guide](olm.md).

## Troubleshooting local development

| Symptom | What to check |
|---|---|
| `make bundle-build` cannot find `envsubst` | Install gettext. The development bundle overlay is generated from `config/manifests/dev/patch-images.yaml` with `envsubst`; the generated `kustomization.yaml` is ignored by Git. |
| Controller tests cannot start envtest | Run `make test` with network access so `setup-envtest` can obtain the Kubernetes control-plane binaries matching the Go module's Kubernetes dependencies. |
| An e2e run leaves a Kind cluster behind | Preserve the failure diagnostics, then run `make destroy-kind-cluster KIND_CLUSTER=<dedicated-cluster-name>`. Do not use a shared or valuable cluster name: the normal successful path deletes it too. |
| Generated files change unexpectedly | Run `make manifests generate`, inspect the diff, and keep only changes caused by the API, RBAC, or controller markers you intentionally changed. |
| `make run` cannot reconcile the sample | Confirm that `OPERATOR_NAMESPACE` exists and contains the referenced Secrets, then check that the database is reachable from the manager and API workloads. |
