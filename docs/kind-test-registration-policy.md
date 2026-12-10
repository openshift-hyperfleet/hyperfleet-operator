# Test the registration uniqueness policy on kind

The operator creates a ValidatingAdmissionPolicy (VAP) and binding at runtime once the
`ManagementClusterRegistration` CRD exists. Needs Kubernetes **1.30+** (VAP GA).

## 0. Cluster

Run the commands from the repository root.

```sh
KUBECONFIG=$(mktemp)
export KUBECONFIG
make setup-kind-cluster KIND_CLUSTER=hf-policy
kind export kubeconfig --name hf-policy
kubectl create namespace hyperfleet-system
```

## 1. Install the operator

### Option A: run locally (fastest, no image)

```sh
make install                                   # CRDs
make run OPERATOR_NAMESPACE=hyperfleet-system  # leave running in a second terminal
```

`make run` may need the HyperFleetConfig dependencies or Secrets (see [developer guide](developer-guide.md)).
The policy controller does not depend on them.

### Option B: in-cluster

```sh
make image OPERATOR_IMG=localhost/hyperfleet-operator:dev-local
kind load docker-image localhost/hyperfleet-operator:dev-local --name hf-policy
# podman: podman save localhost/hyperfleet-operator:dev-local | kind load image-archive /dev/stdin --name hf-policy
make deploy RELATED_IMAGE_HYPERFLEET_OPERATOR=localhost/hyperfleet-operator:dev-local
kubectl -n hyperfleet-system rollout status deployment/hyperfleet-operator-controller-manager --timeout=120s
```

### Alternative: full automated flow (includes the policy check)

Run this on a separate disposable cluster instead of continuing with the manual
checks below. The suite creates its namespace and deletes the cluster on success.

```sh
make test-e2e-kind KIND_CLUSTER=hf-policy-e2e   # needs KUBECONFIG set
```

## 2. Verify the policy exists

```sh
kubectl get validatingadmissionpolicy,validatingadmissionpolicybinding \
  hyperfleet-operator-managementclusterregistration-uniqueness
```

Both should be present and owned by the CRD (`kubectl get vap <name> -o yaml | grep -A5 ownerReferences`).

## 3. Apply registrations

```sh
kubectl apply -f config/samples/hyperfleet_v1alpha1_managementclusterregistration.yaml   # mc-01: accepted

# Same partition, different issuer: rejected
kubectl apply -f - <<'EOF'
apiVersion: hyperfleet.redhat.com/v1alpha1
kind: ManagementClusterRegistration
metadata: {name: mc-02}
spec:
  issuerURL: https://issuer.mc-02.example.com
  subject: system:serviceaccount:hyperfleet:applier
  audience: hyperfleet-desire-store
  partition: mc-01
EOF
# expect: partition mc-01 is already bound by registration mc-01

# Same issuer, different partition: rejected
kubectl apply -f - <<'EOF'
apiVersion: hyperfleet.redhat.com/v1alpha1
kind: ManagementClusterRegistration
metadata: {name: mc-03}
spec:
  issuerURL: https://issuer.mc-01.example.com
  subject: system:serviceaccount:hyperfleet:applier
  audience: hyperfleet-desire-store
  partition: mc-03
EOF
# expect: issuerURL https://issuer.mc-01.example.com is already bound by registration mc-01

# Distinct values: accepted
kubectl apply -f - <<'EOF'
apiVersion: hyperfleet.redhat.com/v1alpha1
kind: ManagementClusterRegistration
metadata: {name: mc-04}
spec:
  issuerURL: https://issuer.mc-04.example.com
  subject: system:serviceaccount:hyperfleet:applier
  audience: hyperfleet-desire-store
  partition: mc-04
EOF
```

## 4. Extra checks

```sh
# Update of an existing record is allowed (compares with itself)
kubectl label managementclusterregistration mc-01 foo=bar

# Drift correction: delete the policy, the operator recreates it
kubectl delete vap hyperfleet-operator-managementclusterregistration-uniqueness
kubectl wait --for=create vap/hyperfleet-operator-managementclusterregistration-uniqueness --timeout=2m

# Terminating record can drop finalizers
kubectl patch managementclusterregistration mc-04 --type=merge -p '{"metadata":{"finalizers":["test/hold"]}}'
kubectl delete managementclusterregistration mc-04 --wait=false
kubectl patch managementclusterregistration mc-04 --type=merge -p '{"metadata":{"finalizers":null}}'     # must succeed
```

## 5. Cleanup

```sh
kind delete cluster --name hf-policy
rm -f "$KUBECONFIG"
unset KUBECONFIG
```
