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
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component"
)

// Readiness contract for gateway operands that are not backed by a
// Deployment (docs/component-pattern.md §6): the Authorino-reconciled
// AuthConfig and the Gateway API Gateway programmed by Envoy Gateway
// (ADR-0036). The evaluators are pure: they read the status apply.Objects
// refreshed into the supplied objects and never touch the cluster, so unit
// tests can feed constructed objects (HYPERFLEET-1537).
//
// Every state yields the full Available/Progressing/Degraded trio:
// serving (all True), pending (Available=False, Progressing=True,
// Degraded=False — never a healthy status while pending), or rejected
// (Degraded=True with the reason naming the failure, so it is surfaced
// rather than swallowed). A missing operand is pending, not healthy.

// AuthConfigConditions derives the gateway AuthConfig operand's conditions
// from the live status of the supplied AuthConfig object (already refreshed
// in place by apply.Objects). A nil object means the AuthConfig was not
// applied this reconcile.
func AuthConfigConditions(authConfig client.Object) []metav1.Condition {
	u, _ := authConfig.(*unstructured.Unstructured)
	if u == nil {
		return pendingConditions(hyperfleetv1alpha1.ReasonAuthConfigNotReady, "the gateway AuthConfig is not applied")
	}

	ready, rejected, detail := authConfigState(u)
	switch {
	case ready:
		return []metav1.Condition{
			available("the gateway AuthConfig is ready and its hosts are linked"),
			progressingComplete(),
			degradedAsExpected(),
		}
	case rejected:
		return []metav1.Condition{
			unavailable(hyperfleetv1alpha1.ReasonAuthConfigInvalid,
				"Authorino could not load the gateway AuthConfig: "+detail),
			progressingComplete(),
			degraded(hyperfleetv1alpha1.ReasonAuthConfigInvalid,
				"Authorino could not load the gateway AuthConfig: "+detail),
		}
	default:
		return pendingConditions(hyperfleetv1alpha1.ReasonAuthConfigNotReady, detail)
	}
}

// authConfigState reports the Authorino AuthConfig's readiness tri-state.
// Readiness requires all spec hosts linked (order-insensitively) and both
// conditions True. Rejection is Authorino's reason "Invalid": any load
// error, e.g. translation failed or a referenced Secret is missing — not
// necessarily a spec problem. Ready=False/HostsNotLinked while hosts are
// still linking is pending, not rejection. Authorino v0.28 exposes no
// observedGeneration, so freshness cannot be claimed; unreadable or absent
// fields read as absent, keeping the verdict pending.
func authConfigState(u *unstructured.Unstructured) (ready, rejected bool, detail string) {
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	hosts, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "hosts")
	linked, _, _ := unstructured.NestedStringSlice(u.Object, "status", "summary", "hostsReady")
	readyCond := namedCondition(conditions, "Ready")
	availableCond := namedCondition(conditions, "Available")

	hostsReady := len(hosts) > 0 && slices.Equal(sortedCopy(hosts), sortedCopy(linked))

	switch {
	case hostsReady && statusOf(readyCond) == metav1.ConditionTrue && statusOf(availableCond) == metav1.ConditionTrue:
		return true, false, ""
	case readyCond != nil && statusOf(readyCond) == metav1.ConditionFalse && reasonOf(readyCond) == "Invalid":
		return false, true, messageOf(readyCond)
	default:
		return false, false, "the gateway AuthConfig is applied but Authorino has not reported it ready yet"
	}
}

// AuthorinoConditions derives the Authorino operand's conditions from the
// live status of the Authorino instance Deployment. That Deployment is owned
// by the authorino-operator, so it is not in the operator's applied set; the
// re-land's Conditions() fetches it. The AuthConfig's Ready=True is
// Authorino's own report and goes stale when the instance is down, so the
// instance itself must be checked (HYPERFLEET-1537). A nil Deployment is
// pending, not healthy.
func AuthorinoConditions(dep *appsv1.Deployment) []metav1.Condition {
	if dep == nil {
		return pendingConditions(hyperfleetv1alpha1.ReasonDeploymentUnavailable,
			"the Authorino instance Deployment has not been observed yet")
	}
	return []metav1.Condition{
		authorinoAvailable(dep),
		authorinoProgressing(dep),
		component.DegradedCondition(dep, "Authorino"),
	}
}

// authorinoAvailable mirrors the API component's Available contract, scaled
// to the Authorino instance Deployment's replica counts.
func authorinoAvailable(dep *appsv1.Deployment) metav1.Condition {
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	switch {
	case dep.Status.AvailableReplicas >= desired && desired > 0:
		return available("the Authorino instance Deployment is available")
	case dep.Status.AvailableReplicas == 0:
		return unavailable(hyperfleetv1alpha1.ReasonDeploymentUnavailable,
			"the Authorino instance Deployment has no available replicas")
	default:
		return unavailable(hyperfleetv1alpha1.ReasonDeploymentNotReady,
			fmt.Sprintf("the Authorino instance Deployment has %d/%d replicas available", dep.Status.AvailableReplicas, desired))
	}
}

// authorinoProgressing mirrors the API component's Progressing contract.
func authorinoProgressing(dep *appsv1.Deployment) metav1.Condition {
	if component.IsProgressDeadlineExceeded(dep) {
		return metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionProgressing,
			Status:  metav1.ConditionFalse,
			Reason:  hyperfleetv1alpha1.ReasonProgressDeadlineExceeded,
			Message: component.ProgressDeadlineExceededMessage("Authorino"),
		}
	}
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	if dep.Status.ObservedGeneration < dep.Generation ||
		dep.Status.UpdatedReplicas < desired ||
		dep.Status.Replicas != dep.Status.UpdatedReplicas ||
		dep.Status.AvailableReplicas < dep.Status.UpdatedReplicas {
		return metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionProgressing,
			Status:  metav1.ConditionTrue,
			Reason:  hyperfleetv1alpha1.ReasonRolloutInProgress,
			Message: "the Authorino instance Deployment rollout has not completed",
		}
	}
	return progressingComplete()
}

// Gateway API Programmed=False reasons that are terminal — the gateway
// cannot be programmed without a spec or infrastructure change. Other
// reasons (NoResources, AddressNotAssigned, ...) are transient while Envoy
// Gateway is still working, so they stay pending. AddressNotUsable is
// treated as terminal: the requested addresses cannot be used, and no
// amount of retrying changes that.
var terminalProgrammedReasons = map[string]struct{}{
	"Invalid":          {},
	"AddressNotUsable": {},
}

// listenersState reports whether every reported listener is programmed at
// the current generation. The gateway-level Programmed stays True while a
// listener is broken on a running gateway (e.g. its cert Secret
// disappeared; Envoy Gateway keeps the old pods and Service), so the
// listener conditions are the only signal. A current failure wins over a
// pending signal regardless of listener order; only Programmed=True
// counts as serving.
func listenersState(u *unstructured.Unstructured) (ok, pending bool, detail string) {
	listeners, _, _ := unstructured.NestedSlice(u.Object, "status", "listeners")
	if len(listeners) == 0 {
		return false, true, "the gateway listeners have not been reported yet"
	}
	for _, raw := range listeners {
		l, _ := raw.(map[string]any)
		name, _ := l["name"].(string)
		conds, _, _ := unstructured.NestedSlice(l, "conditions")
		programmed := namedCondition(conds, "Programmed")
		switch {
		case programmed != nil && statusOf(programmed) == metav1.ConditionFalse && currentGeneration(u, programmed):
			// A current failure wins over any pending signal, regardless of
			// listener order.
			return false, false, fmt.Sprintf("listener %s is not programmed: %s", name, messageOf(programmed))
		case programmed == nil:
			pending = true
			detail = "the gateway listener " + name + " has not reported its status yet"
		case !currentGeneration(u, programmed):
			pending = true
			detail = "the gateway listener " + name + " status is not current"
		case statusOf(programmed) != metav1.ConditionTrue:
			// Unknown or unreadable statuses are not a verdict either way.
			pending = true
			detail = "the gateway listener " + name + " has not reported a programmed status"
		}
	}
	return !pending, pending, detail
}

// GatewayConditions derives the Gateway operand's conditions from the live
// status of the supplied Gateway API Gateway object (unstructured; no
// gateway-api Go dependency). A nil object means the Gateway was not applied
// this reconcile. Per ADR-0036, "Envoy ready" is the Programmed condition,
// not a directly-reconciled Deployment. Stale conditions (observed against a
// previous generation) never decide the verdict, in either direction:
// unreadable or absent status reads as absent, keeping the verdict pending.
func GatewayConditions(gateway client.Object) []metav1.Condition {
	u, _ := gateway.(*unstructured.Unstructured)
	if u == nil {
		return pendingConditions(hyperfleetv1alpha1.ReasonGatewayNotReady, "the gateway Gateway is not applied")
	}

	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	programmed := namedCondition(conditions, "Programmed")
	accepted := namedCondition(conditions, "Accepted")

	switch {
	case statusOf(programmed) == metav1.ConditionTrue && currentGeneration(u, programmed) &&
		statusOf(accepted) == metav1.ConditionTrue && currentGeneration(u, accepted):
		listenersOK, listenersPending, detail := listenersState(u)
		switch {
		case listenersOK:
			return []metav1.Condition{
				available("the gateway is accepted and programmed by Envoy Gateway"),
				progressingComplete(),
				degradedAsExpected(),
			}
		case listenersPending:
			return pendingConditions(hyperfleetv1alpha1.ReasonGatewayNotReady, detail)
		default:
			return []metav1.Condition{
				unavailable(hyperfleetv1alpha1.ReasonGatewayInvalid,
					"Envoy Gateway cannot program the gateway: "+detail),
				progressingComplete(),
				degraded(hyperfleetv1alpha1.ReasonGatewayInvalid,
					"the gateway is not programmable; check the Gateway spec and its Secrets: "+detail),
			}
		}
	case accepted != nil && statusOf(accepted) == metav1.ConditionFalse && currentGeneration(u, accepted):
		// Envoy Gateway evaluated the current spec and rejects the Gateway,
		// e.g. an unsupported listener or protocol.
		return []metav1.Condition{
			unavailable(hyperfleetv1alpha1.ReasonGatewayInvalid,
				"Envoy Gateway rejected the gateway: "+messageOf(accepted)),
			progressingComplete(),
			degraded(hyperfleetv1alpha1.ReasonGatewayInvalid,
				"the gateway is not accepted by Envoy Gateway; check the Gateway spec and the Envoy Gateway controller: "+messageOf(accepted)),
		}
	case statusOf(accepted) == metav1.ConditionTrue && currentGeneration(u, accepted) &&
		programmed != nil && statusOf(programmed) == metav1.ConditionFalse &&
		currentGeneration(u, programmed) && isTerminalProgrammed(reasonOf(programmed)):
		// Accepted at the current generation but not programmable for a
		// terminal reason: Envoy Gateway evaluated the desired state and
		// cannot program it.
		return []metav1.Condition{
			unavailable(hyperfleetv1alpha1.ReasonGatewayInvalid,
				"Envoy Gateway cannot program the gateway: "+messageOf(programmed)),
			progressingComplete(),
			degraded(hyperfleetv1alpha1.ReasonGatewayInvalid,
				"the gateway is accepted but not programmable; check the Gateway spec and the Envoy Gateway controller: "+messageOf(programmed)),
		}
	default:
		return pendingConditions(hyperfleetv1alpha1.ReasonGatewayNotReady,
			"the gateway is not programmed by Envoy Gateway yet")
	}
}

// isTerminalProgrammed reports whether a Programmed=False reason is terminal.
func isTerminalProgrammed(reason string) bool {
	_, ok := terminalProgrammedReasons[reason]
	return ok
}

// pendingConditions builds the never-healthy-while-pending condition set
// (HYPERFLEET-1537).
func pendingConditions(reason, detail string) []metav1.Condition {
	return []metav1.Condition{
		unavailable(reason, detail),
		{
			Type:    hyperfleetv1alpha1.ConditionProgressing,
			Status:  metav1.ConditionTrue,
			Reason:  reason,
			Message: detail,
		},
		degradedAsExpected(),
	}
}

func available(message string) metav1.Condition {
	return metav1.Condition{
		Type:    hyperfleetv1alpha1.ConditionAvailable,
		Status:  metav1.ConditionTrue,
		Reason:  hyperfleetv1alpha1.ReasonDeploymentAvailable,
		Message: message,
	}
}

func unavailable(reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:    hyperfleetv1alpha1.ConditionAvailable,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	}
}

func degraded(reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:    hyperfleetv1alpha1.ConditionDegraded,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	}
}

func progressingComplete() metav1.Condition {
	return metav1.Condition{
		Type:    hyperfleetv1alpha1.ConditionProgressing,
		Status:  metav1.ConditionFalse,
		Reason:  hyperfleetv1alpha1.ReasonRolloutComplete,
		Message: "the gateway operand has completed rollout",
	}
}

func degradedAsExpected() metav1.Condition {
	return metav1.Condition{
		Type:    hyperfleetv1alpha1.ConditionDegraded,
		Status:  metav1.ConditionFalse,
		Reason:  hyperfleetv1alpha1.ReasonAsExpected,
		Message: "no failure detected",
	}
}

// namedCondition returns the status.conditions entry with the given type, as
// a map, or nil when unreadable or absent.
func namedCondition(conditions []any, name string) map[string]any {
	for _, raw := range conditions {
		c, _ := raw.(map[string]any)
		if c["type"] == name {
			return c
		}
	}
	return nil
}

// statusOf returns the condition map's "status" field. Empty when the
// condition is nil or unreadable.
func statusOf(c map[string]any) metav1.ConditionStatus {
	if c == nil {
		return ""
	}
	s, _ := c["status"].(string)
	return metav1.ConditionStatus(s)
}

// reasonOf returns the condition map's "reason" field. Empty when the
// condition is nil or unreadable.
func reasonOf(c map[string]any) string {
	if c == nil {
		return ""
	}
	r, _ := c["reason"].(string)
	return r
}

// messageOf returns the condition map's "message" field, defaulting to a
// generic detail when unreadable.
func messageOf(c map[string]any) string {
	if c == nil {
		return "no detail reported"
	}
	m, _ := c["message"].(string)
	if m == "" {
		return "no detail reported"
	}
	return m
}

// currentGeneration reports whether the condition was observed against the
// object's current generation, so a stale condition does not masquerade as
// a current verdict. Conditions without an observable observedGeneration
// are treated as current.
func currentGeneration(u *unstructured.Unstructured, c map[string]any) bool {
	observed, found, err := unstructured.NestedInt64(c, "observedGeneration")
	if err != nil || !found {
		return true
	}
	return observed == u.GetGeneration()
}

// sortedCopy returns a sorted copy of the slice, so readiness comparisons
// are order-insensitive without mutating the object under inspection.
func sortedCopy(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

// FindAuthConfig returns the AuthConfig from the applied object list, or nil
// when absent. The controller passes apply.Objects' refreshed objects here.
func FindAuthConfig(applied []client.Object) client.Object {
	return findNamed(applied, "authorino.kuadrant.io", "AuthConfig", AuthConfigName)
}

// FindGateway returns the Gateway API Gateway from the applied object list,
// or nil when absent.
func FindGateway(applied []client.Object) client.Object {
	return findNamed(applied, "gateway.networking.k8s.io", "Gateway", gatewayServiceName)
}

func findNamed(applied []client.Object, group, kind, name string) client.Object {
	for _, o := range applied {
		gvk := o.GetObjectKind().GroupVersionKind()
		if gvk.Group == group && gvk.Kind == kind && o.GetName() == name {
			return o
		}
	}
	return nil
}
