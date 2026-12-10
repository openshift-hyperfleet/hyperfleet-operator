#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
namespace="${OPERATOR_NAMESPACE:-hyperfleet-system}"
image="${LOCAL_IMG:?LOCAL_IMG is required}"
tool="${CONTAINER_TOOL:?CONTAINER_TOOL is required}"
kubectl="${KUBECTL:-kubectl}"
"$root/hack/local-kind/check-context.sh"
context="kind-${LOCAL_KIND_CLUSTER:-hyperfleet}"
dir="$(mktemp -d)"
trap 'rm -rf "$dir"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
cp -R "$root/config" "$dir/config"

image_id="$("$tool" image inspect --format '{{.Id}}' "$image")"
export RELATED_IMAGE_HYPERFLEET_OPERATOR="$image"
cat > "$dir/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: ${namespace}
resources:
- config/default
patches:
- target:
    group: apps
    version: v1
    kind: Deployment
    name: hyperfleet-operator-controller-manager
  patch: |-
    - op: add
      path: /spec/template/spec/containers/0/imagePullPolicy
      value: IfNotPresent
    - op: add
      path: /spec/template/metadata/annotations/hyperfleet.redhat.com~1local-image-id
      value: "${image_id}"
EOF
go tool -modfile="$root/tools/go.mod" kustomize build --load-restrictor LoadRestrictionsNone "$dir" |
  envsubst | "$kubectl" --context "$context" apply -f -
