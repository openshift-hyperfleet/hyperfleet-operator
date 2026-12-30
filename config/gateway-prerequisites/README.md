# Gateway prerequisite manifests

These local manifests are consumed by `make deploy GATEWAY_PREREQUISITES=true`. The installer verifies their SHA-256 digests before contacting the cluster. Do not apply them directly: the bootstrap preflights the full set, never adopts existing resources, and waits for readiness before deploying the manager.

The one-shot bootstrap writes human-readable progress and errors to stderr. Stdout is reserved for the optional rendered manager manifest.

| File | Pinned source |
| --- | --- |
| `cert-manager.yaml` | [cert-manager v1.21.3](https://github.com/cert-manager/cert-manager/releases/download/v1.21.3/cert-manager.yaml) with `--enable-certificate-owner-ref=true` on its controller. The owner references let Kubernetes collect certificate Secrets when the gateway is disabled. The controller, webhook and cainjector run Red Hat's `registry.redhat.io/cert-manager/jetstack-cert-manager-rhel9` v1.21.3 image, which holds all three binaries. Each container sets `command` to `/app/cmd/<name>/<name>`. The ACME solver is `jetstack-cert-manager-acmesolver-rhel9` v1.21.3. |
| `authorino.yaml` | [Authorino operator v0.27.0 build](https://github.com/Kuadrant/authorino-operator/blob/9965ff8cafce14f98b99ebc3756bc4c37841fa4a/config/deploy/manifests.yaml) with Red Hat's `registry.redhat.io/rhcl-1/authorino-rhel9-operator` 0.27.0 as the operator image and `registry.redhat.io/rhcl-1/authorino-rhel9` 0.28.0 as `RELATED_IMAGE_AUTHORINO`. |
| `envoy-gateway.yaml` | [Envoy Gateway v1.9.5](https://github.com/envoyproxy/gateway/releases/download/v1.9.5/install.yaml) with the controller image that HyperFleet builds in [hyperfleet-envoy-gateway](https://github.com/openshift-hyperfleet/hyperfleet-envoy-gateway), without `rateLimitDeployment` (HyperFleet uses local rate limits only), and with [the HyperFleet patch](https://github.com/openshift-hyperfleet/hyperfleet-infra/blob/ee00ab8/scripts/patch-envoy-gateway.sh) for GatewayNamespace placement, Lua extensions, and the topology webhook. The `Backend` API is enabled, because the operator uses it for TLS to Authorino and the API. |
| `envoy-rbac.yaml`, `gatewayclass.yaml` | [HyperFleet infra overlay at `ee00ab8`](https://github.com/openshift-hyperfleet/hyperfleet-infra/tree/ee00ab8/manifests), unmodified except the provenance header. |

The two overlay snapshots retain their original comments. References there to install or uninstall Make targets apply to hyperfleet-infra only. Here, the bootstrap installs them and `make undeploy` leaves them in place.

The snapshots are vendored copies of their pinned upstream sources, not generated output: every difference from upstream is a digest-pinned image, a modification named in the table above, or the provenance header each file carries. Verify a snapshot by diffing it against its pinned source instead of reviewing it line by line:

```bash
curl -fsSL -o /tmp/up.yaml https://github.com/envoyproxy/gateway/releases/download/v1.9.5/install.yaml
git diff --no-index /tmp/up.yaml config/gateway-prerequisites/envoy-gateway.yaml
```

The snapshots replace tagged container images (including Envoy's shutdown manager and cert-manager's ACME solver) with fully qualified registry index digests. The cert-manager and Authorino images come from `registry.redhat.io`, which needs authenticated pulls. The upstream snapshots are licensed under the [Apache License 2.0](../../LICENSE). The bootstrap does not upgrade an existing installation.

## Updating a snapshot

Snapshots change only intentionally. To move a pin: select the new upstream version, review its diff against the current pin, reapply the documented deltas (patch and image inventory), and update the file's checksum in [`cmd/gateway-prerequisites`](../../cmd/gateway-prerequisites/main.go) in the same change; `make test` verifies the pair. A divergence from upstream that the table above does not list is a defect, not a customization.
