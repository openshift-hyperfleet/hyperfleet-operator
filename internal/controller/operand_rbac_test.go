/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestOperandRoleNetworkPolicyPermissions is a manifest assertion over the
// generated config/rbac/role.yaml. The Sentinel component renders a
// deny-all-ingress NetworkPolicy, so the manager needs server-side-apply and
// watch access to it, but never delete: operands carry the HyperFleetConfig
// owner reference and are removed by garbage collection.
func TestOperandRoleNetworkPolicyPermissions(t *testing.T) {
	t.Parallel()

	if !slices.ContainsFunc(NamespacedOperandTypes(), func(object client.Object) bool {
		return reflect.TypeOf(object) == reflect.TypeFor[*networkingv1.NetworkPolicy]()
	}) {
		t.Fatal("NetworkPolicy is not a namespaced operand; revisit its RBAC grant before removing it")
	}

	data, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	if err != nil {
		t.Fatalf("read generated RBAC role: %v", err)
	}
	// role.yaml is multi-document: the cluster-scoped CRD access comes first.
	// Select the namespaced operand Role that the markers generate.
	var operatorRole *rbacv1.Role
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for operatorRole == nil {
		document := &rbacv1.Role{}
		switch err := decoder.Decode(document); {
		case errors.Is(err, io.EOF):
			t.Fatal("generated RBAC role.yaml does not contain a Role")
		case err != nil:
			t.Fatalf("unmarshal generated RBAC role: %v", err)
		case document.Kind == "Role":
			operatorRole = document
		}
	}
	role := operatorRole
	if role.Name != "manager-role" || role.Namespace != "hyperfleet-system" {
		t.Fatalf("generated role = %s/%s, want hyperfleet-system/manager-role", role.Namespace, role.Name)
	}

	var networkPolicyRules []rbacv1.PolicyRule
	for _, rule := range role.Rules {
		// A delete on any namespaced operand contradicts the documented
		// owner-reference garbage-collection lifecycle.
		if slices.Contains(rule.Verbs, "delete") {
			t.Errorf("generated role grants delete on apiGroups %v resources %v; operand cleanup relies on owner-reference GC",
				rule.APIGroups, rule.Resources)
		}
		if slices.Contains(rule.APIGroups, "networking.k8s.io") &&
			slices.Contains(rule.Resources, "networkpolicies") {
			networkPolicyRules = append(networkPolicyRules, rule)
		}
	}

	if len(networkPolicyRules) != 1 {
		t.Fatalf("generated role has %d networkpolicies rules, want exactly 1", len(networkPolicyRules))
	}
	wantVerbs := []string{"create", "get", "list", "patch", "update", "watch"}
	gotVerbs := slices.Clone(networkPolicyRules[0].Verbs)
	slices.Sort(gotVerbs)
	if !slices.Equal(gotVerbs, wantVerbs) {
		t.Fatalf("networkpolicies verbs = %v, want %v", gotVerbs, wantVerbs)
	}
}
