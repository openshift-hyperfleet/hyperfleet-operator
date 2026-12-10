#!/usr/bin/env bash
set -euo pipefail

kind="${KIND:-kind}"
kubectl="${KUBECTL:-kubectl}"
cluster="${LOCAL_KIND_CLUSTER:-hyperfleet}"
context="kind-${cluster}"

if [[ "$("$kubectl" config current-context)" != "$context" ]]; then
  echo "ERROR: current context must be ${context}; run 'kind export kubeconfig --name ${cluster}' first" >&2
  exit 1
fi

if ! "$kind" get clusters | grep -Fxq -- "$cluster"; then
  echo "ERROR: Kind cluster ${cluster} does not exist" >&2
  exit 1
fi

config="$(mktemp)"
trap 'rm -f "$config"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
"$kind" get kubeconfig --name "$cluster" > "$config"
for field in server certificate-authority-data; do
  path="{.clusters[0].cluster.${field}}"
  expected="$("$kubectl" --kubeconfig "$config" config view --raw --minify -o "jsonpath=${path}")"
  actual="$("$kubectl" config view --raw --minify --context "$context" -o "jsonpath=${path}")"
  if [[ -z "$expected" || "$actual" != "$expected" ]]; then
    echo "ERROR: current context does not match the Kind cluster ${cluster}" >&2
    exit 1
  fi
done
