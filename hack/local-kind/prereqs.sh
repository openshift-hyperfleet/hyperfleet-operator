#!/usr/bin/env bash
# Provision the dependencies HyperFleetConfig needs, on the current kubectl
# context: PostgreSQL with TLS, RabbitMQ and the Secrets that
# config/samples/hyperfleet_v1alpha1_hyperfleetconfig.yaml references. Local development only; requires cert-manager.
set -euo pipefail

NS="${OPERATOR_NAMESPACE:-hyperfleet-system}"
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$DIR/../.." && pwd)"
export OPERATOR_NAMESPACE="$NS"
"$DIR/check-context.sh"
kubectl() {
  command "${KUBECTL:-kubectl}" --context "kind-${LOCAL_KIND_CLUSTER:-hyperfleet}" "$@"
}

if ! kubectl get namespace "$NS" >/dev/null 2>&1; then
  kubectl create namespace "$NS"
fi

# shellcheck disable=SC2016 # envsubst expands this variable after rendering.
go tool -modfile="$root/tools/go.mod" kustomize build "$DIR" | envsubst '${OPERATOR_NAMESPACE}' | kubectl apply -n "$NS" -f -

kubectl -n "$NS" wait --for=condition=Ready certificate/dev-postgres --timeout=120s

# cert-manager stores the issuing CA next to each serving certificate; the
# Secrets below take it as-is (still base64) in their data fields.
ca_of() {
  kubectl -n "$NS" get secret "$1" -o 'jsonpath={.data.ca\.crt}'
}
pg_ca="$(ca_of dev-postgres-tls)"
if [ -z "$pg_ca" ]; then
  echo "ERROR: secret dev-postgres-tls has no ca.crt" >&2
  exit 1
fi

# Passwords match hack/local-kind/postgres-init.sql and postgres.yaml.
db_secret() {
  local name="$1" database="$2" user="$3" password="$4"
  kubectl -n "$NS" apply -f - <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: ${name}
type: Opaque
stringData:
  db.host: dev-postgres
  db.port: "5432"
  db.name: ${database}
  db.user: ${user}
  db.password: ${password}
data:
  db.ca.crt: ${pg_ca}
EOF
}
db_secret hyperfleet-db hyperfleet hyperfleet hyperfleet
db_secret desire-store-db-migrate desire_store desire_store_migrate desire_store_migrate
db_secret desire-store-db-app desire_store desire_store_app desire_store_app

for deployment in dev-postgres dev-rabbitmq; do
  kubectl -n "$NS" rollout status "deployment/${deployment}" --timeout=3m
done

echo "OK: local dependencies ready in namespace ${NS}"
