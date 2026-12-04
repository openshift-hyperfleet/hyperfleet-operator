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
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"

	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/gateway"
)

const (
	statusField        = "status"
	typeField          = "type"
	observedGeneration = "observedGeneration"
)

func TestAuthConfigReadinessForPinnedAuthorino(t *testing.T) {
	const primary = "hyperfleet-gateway.hyperfleet-system.svc"
	const alternate = primary + ".cluster.local"
	const ready = "Ready"
	for _, tt := range []struct {
		name       string
		hostsReady []any
		conditions []string
		wantReady  bool
	}{
		{
			name:       "matching hosts in a different order without observedGeneration",
			hostsReady: []any{alternate, primary},
			conditions: []string{ready, "Available"},
			wantReady:  true,
		},
		{
			name:       "same count but different hosts",
			hostsReady: []any{primary, "old.example.test"},
			conditions: []string{ready, "Available"},
		},
		{
			name:       "Ready without Available",
			hostsReady: []any{alternate, primary},
			conditions: []string{ready},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Authorino 0.28 omits observedGeneration in its status conditions.
			conditions := make([]any, 0, len(tt.conditions))
			for _, condition := range tt.conditions {
				conditions = append(conditions, map[string]any{typeField: condition, statusField: string(metav1.ConditionTrue)})
			}
			obj := &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{"hosts": []any{primary, alternate}},
				statusField: map[string]any{
					"summary":    map[string]any{"hostsReady": tt.hostsReady},
					"conditions": conditions,
				},
			}}
			obj.SetGeneration(3)
			if got := authConfigReady(obj); got != tt.wantReady {
				t.Fatalf("authConfigReady = %t, want %t", got, tt.wantReady)
			}
		})
	}
}

func TestGatewayPolicyRejectsStaleConditions(t *testing.T) {
	g := NewWithT(t)
	conditions := []any{map[string]any{
		typeField: "Accepted", statusField: string(metav1.ConditionTrue), observedGeneration: int64(2),
	}}
	g.Expect(conditionTrue(conditions, "Accepted", 2)).To(BeTrue())
	g.Expect(conditionTrue(conditions, "Accepted", 3)).To(BeFalse())
	g.Expect(conditionTrue(conditions, "ResolvedRefs", 2)).To(BeFalse())
}

func TestGatewayPolicyAttachment(t *testing.T) {
	const section = "https"
	const accepted = "Accepted"
	const resolved = "ResolvedRefs"
	const generation = int64(3)
	const namespace = "operator"
	target := &unstructured.Unstructured{}
	target.SetGroupVersionKind(schema.FromAPIVersionAndKind(gatewayAPI, "Gateway"))
	target.SetName("test-gateway")
	target.SetNamespace(namespace)
	for _, tt := range []struct {
		name, controller, section, namespace string
		observed                             int64
		resolved, ready                      bool
	}{
		{"current listener", gateway.ControllerName, section, namespace, generation, true, true},
		{"foreign controller", "example.test/controller", section, namespace, generation, true, false},
		{"wrong section", gateway.ControllerName, "other", namespace, generation, true, false},
		{"foreign namespace", gateway.ControllerName, section, "other", generation, true, false},
		{"stale policy", gateway.ControllerName, section, namespace, generation - 1, true, false},
		{"unresolved references", gateway.ControllerName, section, namespace, generation, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			condition := func(kind string) map[string]any {
				return map[string]any{typeField: kind, statusField: string(metav1.ConditionTrue), observedGeneration: tt.observed}
			}
			conditions := []any{condition(accepted)}
			if tt.resolved {
				conditions = append(conditions, condition(resolved))
			}
			policy := &unstructured.Unstructured{Object: map[string]any{
				statusField: map[string]any{"ancestors": []any{map[string]any{
					"controllerName": tt.controller,
					"ancestorRef": map[string]any{"group": target.GroupVersionKind().Group, "kind": target.GetKind(),
						"name": target.GetName(), "namespace": tt.namespace, "sectionName": tt.section},
					"conditions": conditions,
				}}},
			}}
			policy.SetGeneration(generation)
			if got := attachedTo(target, section, policy, "ancestors", "ancestorRef", accepted, resolved); got != tt.ready {
				t.Errorf("attachedTo = %t, want %t", got, tt.ready)
			}
		})
	}
}

func TestGatewayRequiresCompletedDeploymentRollout(t *testing.T) {
	for _, tt := range []struct {
		name                      string
		observed                  int64
		total, updated, available int32
		ready                     bool
	}{
		{"complete", 2, 1, 1, 1, true},
		{"stale generation", 1, 1, 1, 1, false},
		{"previous replica still present", 2, 2, 1, 1, false},
		{"no updated replica", 2, 1, 0, 1, false},
		{"updated replica not available", 2, 1, 1, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](1)},
				Status: appsv1.DeploymentStatus{ObservedGeneration: tt.observed, Replicas: tt.total,
					UpdatedReplicas: tt.updated, AvailableReplicas: tt.available}}
			d.Generation = 2
			if got := deploymentCurrent(d); got != tt.ready {
				t.Errorf("deploymentCurrent = %t, want %t", got, tt.ready)
			}
		})
	}
}
