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

package gateway

import (
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
)

// Repeated host names for goconst: the same values must appear across the
// ready/pending/rejected cases to make the state transitions comparable.
const (
	testGatewayHost = "hyperfleet-gateway.hyperfleet-system.svc"
	testHostA       = "a.example.com"
	testHostB       = "b.example.com"
)

// authConfigObject builds an unstructured AuthConfig carrying the status
// fragments authConfigState reads: spec.hosts, status.summary.hostsReady and
// status.conditions.
func authConfigObject(t *testing.T, hosts, hostsReady []string, conds ...map[string]any) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "authorino.kuadrant.io", Version: "v1beta3", Kind: "AuthConfig"})
	u.SetName(AuthConfigName)
	u.SetNamespace("hyperfleet-system")
	if err := unstructured.SetNestedStringSlice(u.Object, hosts, "spec", "hosts"); err != nil {
		t.Fatalf("set spec.hosts: %v", err)
	}
	if err := unstructured.SetNestedStringSlice(u.Object, hostsReady, "status", "summary", "hostsReady"); err != nil {
		t.Fatalf("set status.summary.hostsReady: %v", err)
	}
	if len(conds) > 0 {
		anyConds := make([]any, len(conds))
		for i, c := range conds {
			anyConds[i] = c
		}
		if err := unstructured.SetNestedSlice(u.Object, anyConds, "status", "conditions"); err != nil {
			t.Fatalf("set status.conditions: %v", err)
		}
	}
	return u
}

// authorinoCondition builds an Authorino status condition fragment.
func authorinoCondition(name, status, reason, message string) map[string]any {
	return map[string]any{"type": name, "status": status, "reason": reason, "message": message}
}

// gatewayObject builds an unstructured Gateway API Gateway carrying the
// status fragments GatewayConditions reads.
func gatewayObject(t *testing.T, conds ...map[string]any) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "Gateway"})
	u.SetName(gatewayServiceName)
	u.SetNamespace("hyperfleet-system")
	u.SetGeneration(2)
	if len(conds) > 0 {
		anyConds := make([]any, len(conds))
		for i, c := range conds {
			anyConds[i] = c
		}
		if err := unstructured.SetNestedSlice(u.Object, anyConds, "status", "conditions"); err != nil {
			t.Fatalf("set status.conditions: %v", err)
		}
	}
	return u
}

// gatewayAPICondition builds a Gateway API status condition fragment.
func gatewayAPICondition(name, status string, observedGeneration int64, reason, message string) map[string]any {
	return map[string]any{
		"type": name, "status": status, "reason": reason, "message": message,
		"observedGeneration": observedGeneration,
	}
}

// listenerStatus builds a status.listeners entry.
func listenerStatus(name string, conds ...map[string]any) map[string]any {
	anyConds := make([]any, len(conds))
	for i, c := range conds {
		anyConds[i] = c
	}
	return map[string]any{"name": name, "conditions": anyConds}
}

// setListeners attaches status.listeners to the Gateway fixture.
func setListeners(t *testing.T, u *unstructured.Unstructured, listeners ...map[string]any) {
	t.Helper()
	anyListeners := make([]any, len(listeners))
	for i, l := range listeners {
		anyListeners[i] = l
	}
	if err := unstructured.SetNestedSlice(u.Object, anyListeners, "status", "listeners"); err != nil {
		t.Fatalf("set status.listeners: %v", err)
	}
}

func conditionByType(conds []metav1.Condition, condType string) metav1.Condition {
	for _, c := range conds {
		if c.Type == condType {
			return c
		}
	}
	return metav1.Condition{}
}

func TestAuthConfigConditionsReady(t *testing.T) {
	g := NewWithT(t)

	obj := authConfigObject(t,
		[]string{testGatewayHost},
		[]string{testGatewayHost},
		authorinoCondition("Ready", "True", "Reconciled", ""),
		authorinoCondition("Available", "True", "HostsLinked", ""),
	)

	conds := AuthConfigConditions(obj)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionTrue))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
}

// Hosts linked out of order still count as ready: the comparison is
// order-insensitive.
func TestAuthConfigConditionsReadyUnorderedHosts(t *testing.T) {
	g := NewWithT(t)

	obj := authConfigObject(t,
		[]string{testHostA, testHostB},
		[]string{testHostB, testHostA},
		authorinoCondition("Ready", "True", "Reconciled", ""),
		authorinoCondition("Available", "True", "HostsLinked", ""),
	)

	conds := AuthConfigConditions(obj)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionTrue))
}

// Applied with no status yet: pending — never healthy, never degraded.
func TestAuthConfigConditionsPendingNeverHealthy(t *testing.T) {
	g := NewWithT(t)

	obj := authConfigObject(t, []string{testGatewayHost}, nil)

	conds := AuthConfigConditions(obj)
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonAuthConfigNotReady))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
}

// Authorino reports Ready=False/HostsNotLinked while hosts are still
// linking (v0.28 status updater): pending while a host conflict remains,
// not degraded.
func TestAuthConfigConditionsPartiallyLinkedHostsPending(t *testing.T) {
	g := NewWithT(t)

	obj := authConfigObject(t,
		[]string{testHostA, testHostB},
		[]string{testHostA},
		authorinoCondition("Ready", "False", "HostsNotLinked", "one or more hosts are not linked to the resource"),
		authorinoCondition("Available", "False", "HostsNotLinked", "no hosts linked to the resource"),
	)

	conds := AuthConfigConditions(obj)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonAuthConfigNotReady))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
}

// Guards the hosts-linkage check in the ready verdict: with Ready and
// Available both True but a host not linked, the verdict must stay pending —
// without the linkage check this reports ready off a stale conditions pair.
func TestAuthConfigConditionsReadyTrueUnlinkedHostPending(t *testing.T) {
	g := NewWithT(t)

	obj := authConfigObject(t,
		[]string{testHostA, testHostB},
		[]string{testHostA},
		authorinoCondition("Ready", "True", "Reconciled", ""),
		authorinoCondition("Available", "True", "HostsLinked", ""),
	)

	conds := AuthConfigConditions(obj)
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonAuthConfigNotReady))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
}

// HYPERFLEET-1537: a load failure Authorino reports as Invalid surfaces as
// Degraded. The message must not point at spec.authentication: Invalid
// covers any load error, e.g. a missing referenced Secret.
func TestAuthConfigConditionsRejectedIsDegraded(t *testing.T) {
	g := NewWithT(t)

	obj := authConfigObject(t,
		[]string{testGatewayHost},
		[]string{testGatewayHost},
		authorinoCondition("Ready", "False", "Invalid", "failed to translate authconfig: invalid host pattern"),
		authorinoCondition("Available", "False", "HostsNotLinked", ""),
	)

	conds := AuthConfigConditions(obj)
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonAuthConfigInvalid))
	g.Expect(available.Message).To(ContainSubstring("could not load the gateway AuthConfig"))
	g.Expect(available.Message).To(ContainSubstring("invalid host pattern"))

	degraded := conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded)
	g.Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(degraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonAuthConfigInvalid))
	g.Expect(degraded.Message).To(ContainSubstring("could not load the gateway AuthConfig"))
	g.Expect(degraded.Message).ToNot(ContainSubstring("spec.authentication"))
}

// A nil object (not applied this reconcile) is pending, not healthy.
func TestAuthConfigConditionsMissingObjectPending(t *testing.T) {
	g := NewWithT(t)

	conds := AuthConfigConditions(nil)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonAuthConfigNotReady))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
}

func TestGatewayConditionsProgrammed(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 2, "Accepted", ""),
		gatewayAPICondition("Programmed", "True", 2, "Programmed", ""),
	)
	setListeners(t, obj,
		listenerStatus("https", gatewayAPICondition("Programmed", "True", 2, "Programmed", "")),
	)

	conds := GatewayConditions(obj)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionTrue))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
}

// HYPERFLEET-1537, per review: a broken listener on a running gateway only
// shows in status.listeners, so serving requires every listener programmed
// at the current generation.
func TestGatewayConditionsBrokenListenerIsDegraded(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 2, "Accepted", ""),
		gatewayAPICondition("Programmed", "True", 2, "Programmed", ""),
	)
	setListeners(t, obj,
		listenerStatus("https", gatewayAPICondition("Programmed", "True", 2, "Programmed", "")),
		listenerStatus("other", gatewayAPICondition("Programmed", "False", 2, "Invalid", "secret not found")),
	)

	conds := GatewayConditions(obj)
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayInvalid))
	g.Expect(available.Message).To(ContainSubstring("listener other is not programmed"))
	g.Expect(available.Message).To(ContainSubstring("secret not found"))

	degraded := conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded)
	g.Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(degraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayInvalid))
}

// A programmed gateway with no listener report yet is pending, never
// healthy.
func TestGatewayConditionsListenersPending(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 2, "Accepted", ""),
		gatewayAPICondition("Programmed", "True", 2, "Programmed", ""),
	)

	conds := GatewayConditions(obj)
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayNotReady))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
}

// A stale listener Programmed condition is not a current verdict.
func TestGatewayConditionsStaleListenerIsPending(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 2, "Accepted", ""),
		gatewayAPICondition("Programmed", "True", 2, "Programmed", ""),
	)
	setListeners(t, obj,
		listenerStatus("https", gatewayAPICondition("Programmed", "False", 1, "Invalid", "stale failure")),
	)

	conds := GatewayConditions(obj)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayNotReady))
}

// Only True is a serving verdict for a listener: an Unknown status (or any
// other non-True value) keeps the gateway pending, never healthy.
func TestGatewayConditionsUnknownListenerIsPending(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 2, "Accepted", ""),
		gatewayAPICondition("Programmed", "True", 2, "Programmed", ""),
	)
	setListeners(t, obj,
		listenerStatus("https", gatewayAPICondition("Programmed", "Unknown", 2, "Pending", "")),
	)

	conds := GatewayConditions(obj)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayNotReady))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
}

// A current failure wins over a pending signal regardless of listener order:
// a listener without status first must not hide a broken listener second.
func TestGatewayConditionsBrokenListenerWinsOverPendingOrder(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 2, "Accepted", ""),
		gatewayAPICondition("Programmed", "True", 2, "Programmed", ""),
	)
	setListeners(t, obj,
		listenerStatus("pending-one"),
		listenerStatus("broken", gatewayAPICondition("Programmed", "False", 2, "Invalid", "secret not found")),
	)

	conds := GatewayConditions(obj)
	degraded := conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded)
	g.Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(degraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayInvalid))
	g.Expect(degraded.Message).To(ContainSubstring("listener broken is not programmed"))
}

// Stale True conditions observed against a previous generation must not
// decide the verdict: pending, not healthy. The healthy listener makes this
// guard the generation checks — with the checks dropped, this reports
// available.
func TestGatewayConditionsStaleTrueConditionsPending(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 1, "Accepted", ""),
		gatewayAPICondition("Programmed", "True", 1, "Programmed", ""),
	)
	setListeners(t, obj,
		listenerStatus("https", gatewayAPICondition("Programmed", "True", 2, "Programmed", "")),
	)

	conds := GatewayConditions(obj)
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayNotReady))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
}

// Each generation check is guarded on its own: a stale Programmed with a
// current Accepted is pending — dropping the Programmed freshness check
// alone would report available here.
func TestGatewayConditionsStaleProgrammedTrueIsPending(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 2, "Accepted", ""),
		gatewayAPICondition("Programmed", "True", 1, "Programmed", ""),
	)
	setListeners(t, obj,
		listenerStatus("https", gatewayAPICondition("Programmed", "True", 2, "Programmed", "")),
	)

	conds := GatewayConditions(obj)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayNotReady))
}

// The converse guard: a stale Accepted with a current Programmed is pending
// — dropping the Accepted freshness check alone would report available.
func TestGatewayConditionsStaleAcceptedTrueIsPending(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 1, "Accepted", ""),
		gatewayAPICondition("Programmed", "True", 2, "Programmed", ""),
	)
	setListeners(t, obj,
		listenerStatus("https", gatewayAPICondition("Programmed", "True", 2, "Programmed", "")),
	)

	conds := GatewayConditions(obj)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayNotReady))
}

// Not yet programmed: pending — never healthy while the data plane is not
// serving.
func TestGatewayConditionsNotProgrammedPending(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t, gatewayAPICondition("Accepted", "True", 2, "Accepted", ""))

	conds := GatewayConditions(obj)
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayNotReady))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
}

// A transient Programmed=False reason (Envoy Gateway still working, e.g.
// NoResources) stays pending, not degraded.
func TestGatewayConditionsTransientProgrammedReasonPending(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 2, "Accepted", ""),
		gatewayAPICondition("Programmed", "False", 2, "NoResources", "deploying data plane"),
	)

	conds := GatewayConditions(obj)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayNotReady))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
}

// Accepted but Programmed=False at the current generation for a terminal
// reason: Envoy Gateway evaluated the desired state and cannot serve it —
// degraded, naming the spec as the problem.
func TestGatewayConditionsNotProgrammableIsDegraded(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 2, "Accepted", ""),
		gatewayAPICondition("Programmed", "False", 2, "AddressNotUsable", "no usable addresses"),
	)

	conds := GatewayConditions(obj)
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayInvalid))
	g.Expect(available.Message).To(ContainSubstring("no usable addresses"))

	degraded := conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded)
	g.Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(degraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayInvalid))
}

// Accepted=False at the current generation: Envoy Gateway rejects the
// Gateway spec — degraded with the Accepted message.
func TestGatewayConditionsNotAcceptedIsDegraded(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "False", 2, "UnsupportedProtocol", "listener 0: unsupported protocol"),
	)

	conds := GatewayConditions(obj)
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayInvalid))
	g.Expect(available.Message).To(ContainSubstring("unsupported protocol"))

	degraded := conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded)
	g.Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(degraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayInvalid))
}

// A stale Programmable=False condition from a previous generation is not a
// current verdict: pending, not degraded.
func TestGatewayConditionsStaleProgrammedConditionIsPending(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 2, "Accepted", ""),
		gatewayAPICondition("Programmed", "False", 1, "AddressNotUsable", "stale failure"),
	)

	conds := GatewayConditions(obj)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayNotReady))
}

// A terminal Programmed=False at the current generation does not degrade
// when acceptance is stale: a previous-generation Accepted=True is not a
// current verdict, so the verdict stays pending.
func TestGatewayConditionsStaleAcceptedWithTerminalProgrammedPending(t *testing.T) {
	g := NewWithT(t)

	obj := gatewayObject(t,
		gatewayAPICondition("Accepted", "True", 1, "Accepted", ""),
		gatewayAPICondition("Programmed", "False", 2, "AddressNotUsable", "no usable addresses"),
	)

	conds := GatewayConditions(obj)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayNotReady))
}

func TestGatewayConditionsMissingObjectPending(t *testing.T) {
	g := NewWithT(t)

	conds := GatewayConditions(nil)
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonGatewayNotReady))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
}

// authorinoDeployment builds the Authorino instance Deployment with the
// given replica status. All counts equal means a fully rolled-out
// deployment at the current generation.
func authorinoDeployment(available, updated, replicas int32, progressing *metav1.Condition) *appsv1.Deployment {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: AuthorinoName, Namespace: "hyperfleet-system", Generation: 1},
		Spec:       appsv1.DeploymentSpec{Replicas: ptrTo(int32(1))},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1,
			Replicas:           replicas,
			UpdatedReplicas:    updated,
			AvailableReplicas:  available,
		},
	}
	if progressing != nil {
		dep.Status.Conditions = []appsv1.DeploymentCondition{{
			Type:   appsv1.DeploymentProgressing,
			Status: corev1.ConditionStatus(progressing.Status),
			Reason: progressing.Reason,
		}}
	}
	return dep
}

func ptrTo(i int32) *int32 { return &i }

func TestAuthorinoConditionsReady(t *testing.T) {
	g := NewWithT(t)

	conds := AuthorinoConditions(authorinoDeployment(1, 1, 1, nil))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionTrue))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
}

// HYPERFLEET-1537: the Authorino instance itself must be checked — the
// AuthConfig's Ready=True is Authorino's own report and goes stale when the
// instance is down, so a down instance is pending here, never healthy.
func TestAuthorinoConditionsDownIsPending(t *testing.T) {
	g := NewWithT(t)

	conds := AuthorinoConditions(authorinoDeployment(0, 1, 1, nil))
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonDeploymentUnavailable))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
}

func TestAuthorinoConditionsPartiallyReadyIsPending(t *testing.T) {
	g := NewWithT(t)

	dep := authorinoDeployment(1, 2, 2, nil)
	dep.Spec.Replicas = ptrTo(int32(2))

	conds := AuthorinoConditions(dep)
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonDeploymentNotReady))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
}

func TestAuthorinoConditionsStalledRolloutIsDegraded(t *testing.T) {
	g := NewWithT(t)

	dep := authorinoDeployment(0, 1, 1, &metav1.Condition{
		Status: metav1.ConditionFalse, Reason: "ProgressDeadlineExceeded",
	})

	conds := AuthorinoConditions(dep)
	degraded := conditionByType(conds, hyperfleetv1alpha1.ConditionDegraded)
	g.Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(degraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonProgressDeadlineExceeded))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))
}

func TestAuthorinoConditionsMissingDeploymentPending(t *testing.T) {
	g := NewWithT(t)

	conds := AuthorinoConditions(nil)
	available := conditionByType(conds, hyperfleetv1alpha1.ConditionAvailable)
	g.Expect(available.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonDeploymentUnavailable))
	g.Expect(conditionByType(conds, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
}

func TestFindAuthConfigAndGateway(t *testing.T) {
	g := NewWithT(t)

	authConfig := authConfigObject(t, []string{testHostA}, []string{testHostA})
	gateway := gatewayObject(t)
	other := &unstructured.Unstructured{}
	other.SetGroupVersionKind(schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"})
	other.SetName(gatewayServiceName)

	applied := []client.Object{other, authConfig, gateway}
	g.Expect(FindAuthConfig(applied)).To(Equal(authConfig))
	g.Expect(FindGateway(applied)).To(Equal(gateway))
	g.Expect(FindAuthConfig(nil)).To(BeNil())
	g.Expect(FindGateway(nil)).To(BeNil())
}
