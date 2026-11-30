# Adding a component

This guide defines the repository contract for adding an operand component to
the HyperFleet Operator. A component is a package that renders Kubernetes
objects and reports health; it is not a new controller.

In this document, **operator bundle definition** means the ordered component set
selected by `spec.bundle` in `internal/bundle`. It is different from the **OLM
bundle**, the release artifact under `bundle`/`config/manifests`.

## Contents

- [Component contract](#component-contract)
- [Implementation sequence](#implementation-sequence)
  - [Classify the component](#1-classify-the-component)
  - [Create the package and constructor](#2-create-the-package-and-constructor)
  - [Extend resolver inputs and the bundle definition](#3-extend-resolver-inputs-and-the-bundle-definition)
  - [Register object kinds, watches, cache access, and RBAC](#4-register-object-kinds-watches-cache-access-and-rbac)
  - [Integrate configuration and rollout behavior](#5-integrate-configuration-and-rollout-behavior)
  - [Define health and status rollup](#6-define-health-and-status-rollup)
  - [Add observability](#7-add-observability)
  - [Add the image and related-image plumbing](#8-add-the-image-and-related-image-plumbing)
- [Required verification](#required-verification)
- [Structural review checklist](#structural-review-checklist)

## Component contract

Every component implements `internal/bundle.Component`:

```go
type Component interface {
	Name() string
	Render(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig) ([]client.Object, error)
	Conditions(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig, applied []client.Object) ([]metav1.Condition, error)
	Rollout() component.RolloutTarget
	ReferencedSecrets(cr *hyperfleetv1alpha1.HyperFleetConfig) []component.SecretReference
}
```

`Render` is a pure desired-state function. It must not read from or write to the
cluster. Return typed objects with complete `TypeMeta`, stable names and
namespaces, labels/selectors, and deterministic ordering. The controller adds
the `HyperFleetConfig` controller owner reference and applies objects with
server-side apply and force ownership.

Derive every operand's labels, selectors, and `ObjectMeta` from one
`component.Identity` (`internal/component/metadata.go`) rather than spelling the
`app.kubernetes.io/*` labels out per component. `Labels()` is the full set for
object and pod-template metadata; `SelectorLabels()` is the immutable subset for
Deployment, Service, and NetworkPolicy selectors, which cannot change after
creation. The identity's `Component` value is the stable component name used in
the `operand` metric label.

`Conditions` is also cluster-I/O-free. `internal/apply.Objects` refreshes the
rendered objects in place after applying them, so this method must derive health
from the supplied `applied` slice. It should return the component-level
`Available` and `Progressing` observations needed by the controller's rollup and
must use the published reason constants. Deployment-backed components also
return `Degraded` via `component.DegradedCondition`, which is `True` only when
the Deployment's rollout has stalled (`ProgressDeadlineExceeded`). The
controller adds its own `Degraded` signals for reconcile errors and missing
Secrets; if either is present, it is what the top-level `Degraded` condition
reports.

`Conditions` must return at least one condition — normally `Available` — on
every successful call, even when health cannot be determined (report a
pessimistic `Available=False` with the published reason constants). A
bundle-wide test enforces this at implementation time; at runtime the
controller only logs a component that reports no conditions without an error,
and the rollup then treats it as absent — which can report `Available=True`
while that component's actual health is unknown — so an empty return is a
contract violation, not a way to opt out of health reporting.

`Rollout` tells the controller which ConfigMaps feed the component's config-hash
annotation and which Deployment carries it. A change to one of those ConfigMaps
therefore rolls only the component that owns it.

`ReferencedSecrets` returns a list of the Secrets that this component's pods
consume. The controller computes a hash from them and writes it as an annotation
in the Deployment's pod template (`spec.template.metadata.annotations`). When a
Secret rotates, only the affected component's pods roll. If Secrets are missing,
the missing Secrets are listed in the Degraded condition.

## Implementation sequence

### 1. Classify the component

Decide whether the operand is:

- **Shared tier**: present for every usable bundle and registered by
  `sharedTier`.
- **Bundle-specific**: selected only for one or more bundle values and
  registered by `bundleSpecific`.

Do not expose internal machinery in `HyperFleetConfig` merely because a new
component needs configuration. The CR contains durable partner intent, not
implementation layout. Any new field requires an API compatibility review,
validation/defaulting tests, regenerated CRDs, sample and reference updates,
and an explanation of why an operator-internal default is insufficient.

### 2. Create the package and constructor

Add a focused package under `internal/component/<name>`. Follow the API
component's separation between component construction/health and manifest
rendering when useful. The constructor should accept only resolved inputs it
needs, such as image, namespace, or operator-derived configuration.

Add unit tests for at least:

- stable component name and default image behavior;
- the complete rendered object set and TypeMeta;
- labels, selectors, service accounts, volumes, ports, probes, resources, and
  security context relevant to the workload;
- optional and invalid configuration paths;
- missing, unavailable, partially ready, rolling, and stable status states;
- deterministic rendering.

### 3. Extend resolver inputs and the bundle definition

Add constructor inputs to `internal/bundle.Config`, wire them from
`HyperFleetConfigReconciler`, and populate them in `cmd/main.go` where
appropriate. Register the component in `sharedTier` or `bundleSpecific` in its
dependency-safe order. Update resolver tests for every bundle value, component
order, constructor error, and incomplete component configuration. A bundle
definition must never silently resolve to a nonfunctional component set.

### 4. Register object kinds, watches, cache access, and RBAC

If the component introduces a Kubernetes kind not already returned by
`controller.NamespacedOperandTypes`, add a fresh typed object there. That list
drives both controller `.Owns(...)` watches and cache scoping; adding RBAC alone
is insufficient.

Add or adjust kubebuilder RBAC markers in the controller and run
`make manifests`. Confirm the generated cluster role, namespaced operand role,
and role bindings grant only required verbs. Update tests that assert watched
types, cache configuration, or RBAC parity. Cluster-scoped operand kinds need an
explicit architecture and ownership review rather than being inserted into the
namespaced list.

### 5. Integrate configuration and rollout behavior

A component opts into config-driven rollouts through two methods. The
controller's `stampConfigHash` does the rest, driven entirely by what the
component returns; no component names live in the controller.

- `Rollout()` tells the controller which ConfigMaps feed the component's
  config-hash annotation and which Deployment carries it, so a ConfigMap change
  rolls only the component that owns it. It returns a `component.RolloutTarget`:
  one `ConfigEntry` (ConfigMap name and data key) for every ConfigMap the
  component's pods consume, plus the name of the Deployment to stamp. The
  controller hashes each entry's rendered data and writes the result to that
  Deployment's pod-template annotation `hyperfleet.redhat.com/config-hash`. A
  ConfigMap left out of the entries can change without restarting the pods.
- `ReferencedSecrets()` returns a `component.SecretReference` (a role and
  the Secret name) for every Secret the pods consume, including conditional ones.
  The controller folds each Secret's `resourceVersion` into that component's
  own hash, so a rotation rolls only the components that reference it.

Constraints:

- A missing Secret must stay distinguishable from a present but empty one.
  `computeConfigHash` handles this; do not bypass it with a custom hash.
- Hash only the `resourceVersion`. Never copy Secret values into hashes.
- Cover the new component with tests: a change to each of its ConfigMaps rolls
  only that component, a Secret rotation rolls only the components that
  reference it, and a missing Secret is hashed as absent and reported as
  Degraded. `TestStampConfigHash*` in `hyperfleetconfig_rollout_test.go` and the
  rollout specs in `hyperfleetconfig_controller_test.go` are the models to
  follow.

### 6. Define health and status rollup

Use current Deployment generation, desired/updated/available replica counts,
and old replicas to distinguish unavailable, partially ready, progressing, and
complete rollout states. If a component is not Deployment-backed, define an
equivalent, testable readiness contract before implementation.

Prefer the existing operator-level condition types and reasons. If a genuinely
new published reason is necessary, add a constant, update every writer and
rollup test, and update the
[`HyperFleetConfig` reference](hyperfleetconfig-reference.md#condition-reasons)
in the same change.

### 7. Add observability

Ensure operator-level reconcile duration and error metrics retain the standard
`component="operator"` label. Operand readiness and rollout metrics carry the
stable component name in their `operand` label, using the same identity exposed
as `app.kubernetes.io/component` on rendered operand objects. Ensure the
applied-configuration hash includes relevant rendered and referenced inputs.
Update [the metrics reference](metrics.md) for any new metric or label value
contract. Never place credentials or Secret data in labels.

### 8. Add the image and related-image plumbing

If the component has a container image, define one stable
`RELATED_IMAGE_HYPERFLEET_<COMPONENT>` environment variable and trace it all the
way through:

1. Environment-variable constant, and a compiled-in default image. A component
   may omit the default and fail on an empty image instead. Sentinel does: the
   operator exits at startup when the variable is unset (`cmd/main.go`), and
   `Render` returns an error on an empty image.
2. `cmd/main.go`, reconciler fields, and `bundle.Config`.
3. Makefile default/export and image/build targets.
4. `config/manager/kustomization.yaml`.
5. `config/manifests/dev/patch-images.yaml`.
6. `config/manifests/prod/kustomization.yaml` and the generated CSV's
   `spec.relatedImages`. operator-sdk generates `spec.relatedImages` from the
   manager's `RELATED_IMAGE_*` environment variables, so the CSV base needs no
   edit.
7. Unit/e2e expectations and disconnected-delivery documentation where the
   release workflow changes.

The dev and prod overlays currently use positional JSON-patch paths for manager
environment variables. Inserting or reordering entries can patch the wrong
array item while still producing valid YAML. Render and inspect both overlays;
do not validate only the base.

Each overlay `replace` writes a whole `{name, value}` object, so it discards
whatever entry held that index, whatever its name. The overlays must therefore
cover exactly the base's `RELATED_IMAGE_*` indices, though not necessarily in
the base's order. Check the rendered environment by variable name, not by index.

For production, related images must be digest-pinned and must match every
operand image and every `RELATED_IMAGE_` value in the CSV. The validator under
`validators/related-images` enforces that relationship. See
[Adding a component image to the nudge chain](olm.md#adding-a-component-image-to-the-nudge-chain)
for the cross-repository nudge workflow and
[Merge order for a new component image](olm.md#merge-order-for-a-new-component-image)
for the order to merge it in.

## Required verification

Run these from the repository root:

```sh
make manifests generate
make lint
make test
make test-e2e-kind KIND_CLUSTER=hyperfleet-operator-component-dev
```

Use a dedicated e2e cluster name; the successful target deletes it, while a
failed Go test leaves it behind for diagnosis. See the
[developer guide](developer-guide.md#end-to-end-tests).

Render the manager and production OLM overlay with the repository-pinned
kustomize tool and inspect all images, environment variables, RBAC objects, and
CSV related images:

```sh
go tool -modfile=tools/go.mod kustomize build config/manager
go tool -modfile=tools/go.mod kustomize build config/manifests/prod
```

The development OLM overlay is intentionally generated and git-ignored; a fresh
checkout contains only `config/manifests/dev/patch-images.yaml`. Materialize the
same `kustomization.yaml` that `make bundle-build` uses before rendering it:

```sh
export RELATED_IMAGE_HYPERFLEET_API=<api-image>
export RELATED_IMAGE_HYPERFLEET_OPERATOR=<operator-image>
export RELATED_IMAGE_HYPERFLEET_SENTINEL=<sentinel-image>

envsubst < config/manifests/dev/patch-images.yaml > config/manifests/dev/kustomization.yaml
go tool -modfile=tools/go.mod kustomize build config/manifests/dev
```

The production overlay may require the digest-valued substitutions documented
in the OLM guide. A successful YAML render alone does not prove its image
contract is valid.

## Structural review checklist

Before requesting review, verify the change as one complete vertical slice:

- The component has a single responsibility and obeys the pure render/health
  contract.
- Every supported bundle resolves to the intended ordered set, and incomplete
  bundles fail explicitly.
- New kinds are watched, cached, owned, and authorized consistently.
- Apply behavior, garbage collection, immutable-field handling, and rollout
  triggers are tested.
- Status rollup stays correct with mixed healthy, progressing, and failed
  components.
- Image values have one unbroken path from build input to rendered operand and
  OLM `relatedImages`.
- Development, production, connected, and disconnected render paths are not
  accidentally coupled to local defaults.
- CRD, RBAC, deep-copy, samples, documentation, and generated OLM output agree.
- Unit, envtest, lint, and dedicated-cluster e2e checks pass.
- A reviewer who did not implement the component can use the docs and tests to
  explain its registration, lifecycle, health, and release impact.
