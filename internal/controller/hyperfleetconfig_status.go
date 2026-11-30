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
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
)

// aggregateStatus rolls up each component's reported Conditions plus the
// controller-level Degraded signal (a missing referenced Secret, or a
// reconcile error) into the CR's top-level status.conditions, publishes the
// per-component conditions in status.components, and sets
// status.observedGeneration. It reports whether anything actually changed, so
// Reconcile can skip a no-op Status().Update() call.
//
// Available is the AND of every component's Available condition.
// Progressing is the OR of every component's Progressing condition. Degraded
// merges controller-level signals (missing referenced Secrets, reconcile
// errors) with component-reported Degraded (e.g. a stuck rollout). Controller
// signals take precedence when both are present.
//
// componentsCollected must be true only when every component's Conditions()
// was actually gathered this reconcile (the render/apply/Conditions loop ran
// to completion without error). When false — Reconcile aborted early, e.g.
// a failed apply before any component reported in —
// Available/Progressing and status.components are deliberately left untouched
// rather than defaulted to a fabricated healthy value: with zero fresh data,
// publishing "True" would contradict the Degraded=True this same reconcile is
// about to report, and would misrepresent an operand whose real state was
// never checked. Degraded is always evaluated regardless, since a reconcile
// error is itself the signal.
func aggregateStatus(cr *hyperfleetv1alpha1.HyperFleetConfig, componentConditions []hyperfleetv1alpha1.ComponentConditions, componentsCollected bool, missingSecrets []string, reconcileErr error) bool {
	changed := false

	flat := flattenConditions(componentConditions)
	var conditions []metav1.Condition

	// Degraded: start from Degraded=False, then override it with the first
	// failure found. Controller-level signals take precedence over components:
	// a missing Secret first, since it is usually the root cause of a
	// downstream reconcile error (e.g. a mount failure), then a reconcile
	// error, then the first component reporting Degraded=True. The
	// reconcile-error message deliberately does NOT echo reconcileErr.Error():
	// status.conditions is readable by any principal with get/list on this
	// cluster-scoped CRD, and wrapped errors can contain internal network
	// details. The caller logs the real error.
	degradedCondition := metav1.Condition{
		Type:    hyperfleetv1alpha1.ConditionDegraded,
		Status:  metav1.ConditionFalse,
		Reason:  hyperfleetv1alpha1.ReasonAsExpected,
		Message: "no failure detected",
	}
	if len(missingSecrets) > 0 {
		degradedCondition = metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionDegraded,
			Status:  metav1.ConditionTrue,
			Reason:  hyperfleetv1alpha1.ReasonReferencedSecretMissing,
			Message: "referenced secret(s) missing in the operator's namespace: " + strings.Join(missingSecrets, ", "),
		}
	} else if reconcileErr != nil {
		degradedCondition = metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionDegraded,
			Status:  metav1.ConditionTrue,
			Reason:  hyperfleetv1alpha1.ReasonReconcileError,
			Message: "the last reconcile failed; see the operator's logs for details",
		}
	} else if componentsCollected {
		for _, c := range flat {
			if c.Type == hyperfleetv1alpha1.ConditionDegraded && c.Status == metav1.ConditionTrue {
				degradedCondition = c
				break
			}
		}
	}
	conditions = append(conditions, degradedCondition)

	if componentsCollected {
		// Available: True unless some component is not available, in which
		// case the first such component's condition is surfaced.
		availableCondition := metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionAvailable,
			Status:  metav1.ConditionTrue,
			Reason:  hyperfleetv1alpha1.ReasonDeploymentAvailable,
			Message: "all components are available",
		}
		for _, c := range flat {
			if c.Type == hyperfleetv1alpha1.ConditionAvailable && c.Status != metav1.ConditionTrue {
				availableCondition = c
				break
			}
		}
		conditions = append(conditions, availableCondition)

		// Progressing: the first component not reporting False wins (True,
		// or Unknown when it cannot tell, rather than claiming completion);
		// otherwise the first stalled component (Progressing=False/
		// ProgressDeadlineExceeded) is surfaced, since a stall shares the
		// False status with a completed rollout; otherwise RolloutComplete.
		progressingCondition := metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionProgressing,
			Status:  metav1.ConditionFalse,
			Reason:  hyperfleetv1alpha1.ReasonRolloutComplete,
			Message: "all components have completed rollout",
		}
		var stalled *metav1.Condition
		for i, c := range flat {
			if c.Type != hyperfleetv1alpha1.ConditionProgressing {
				continue
			}
			if c.Status != metav1.ConditionFalse {
				progressingCondition = c
				stalled = nil
				break
			}
			if stalled == nil && c.Reason == hyperfleetv1alpha1.ReasonProgressDeadlineExceeded {
				stalled = &flat[i]
			}
		}
		if stalled != nil {
			progressingCondition = *stalled
		}
		conditions = append(conditions, progressingCondition)
	}

	// Once all conditions are collected, set them on the CR's status.conditions
	for _, cond := range conditions {
		cond.ObservedGeneration = cr.Generation
		if meta.SetStatusCondition(&cr.Status.Conditions, cond) {
			changed = true
		}
	}

	if componentsCollected {
		if setComponentStatuses(cr, componentConditions) {
			changed = true
		}
		if cr.Status.ObservedGeneration != cr.Generation {
			cr.Status.ObservedGeneration = cr.Generation
			changed = true
		}
	}

	return changed
}

// flattenConditions concatenates every component's conditions, preserving the
// bundle's component order, so the rollup helpers can walk them as one list.
func flattenConditions(componentConditions []hyperfleetv1alpha1.ComponentConditions) []metav1.Condition {
	total := 0
	for _, entry := range componentConditions {
		total += len(entry.Conditions)
	}
	flat := make([]metav1.Condition, 0, total)
	for _, entry := range componentConditions {
		flat = append(flat, entry.Conditions...)
	}
	return flat
}

// setComponentStatuses publishes the per-component conditions to
// status.components. Entries are rebuilt fresh each reconcile — sorted by
// component name for deterministic output and pruned of condition types a
// component no longer reports — while each condition's LastTransitionTime is
// carried over from the previously published entry when its status is
// unchanged, mirroring how meta.SetStatusCondition treats the top-level
// conditions. It reports whether the published entries changed, so
// Reconcile can skip a no-op Status().Update() call.
func setComponentStatuses(cr *hyperfleetv1alpha1.HyperFleetConfig, componentConditions []hyperfleetv1alpha1.ComponentConditions) bool {
	byName := func(a, b hyperfleetv1alpha1.ComponentConditions) int {
		return strings.Compare(a.Name, b.Name)
	}

	// Build the new entry list: a sorted copy of the reports (the copy keeps
	// the reorder and the per-entry rewrites below off the caller's slice),
	// each component's conditions merged with its previously published entry.
	entries := make([]hyperfleetv1alpha1.ComponentConditions, len(componentConditions))
	copy(entries, componentConditions)
	slices.SortFunc(entries, byName)
	for i, entry := range entries {
		var prevConds []metav1.Condition
		// check for the previously published entry for this component, if any
		if p := findComponentEntry(cr.Status.Components, entry.Name); p != nil {
			prevConds = p.Conditions
		}

		// Rebuild the entry's condition list from the fresh report. Start by
		// seeding it with the previously published conditions of the types
		// still reported, so SetStatusCondition preserves their
		// LastTransitionTime when the status has not changed; a type the
		// component stopped reporting is not seeded and so is pruned. Then
		// overlay the fresh conditions: unchanged statuses keep the carried
		// timestamp, changed statuses get a new one.
		freshTypes := make(map[string]struct{}, len(entry.Conditions))
		for _, cond := range entry.Conditions {
			freshTypes[cond.Type] = struct{}{}
		}
		conds := make([]metav1.Condition, 0, len(entry.Conditions))
		for _, cond := range prevConds {
			if _, ok := freshTypes[cond.Type]; ok {
				conds = append(conds, cond)
			}
		}
		for _, cond := range entry.Conditions {
			cond.ObservedGeneration = cr.Generation
			meta.SetStatusCondition(&conds, cond)
		}
		entries[i].Conditions = conds
	}

	// Compare old against new: any difference — an added or removed
	// component, a name swap, or any condition change within an entry —
	// means the published status changed and must be persisted. The old list
	// is copied and sorted too, so the element-wise comparison does not
	// depend on the order the API server returned it in.
	prev := make([]hyperfleetv1alpha1.ComponentConditions, len(cr.Status.Components))
	copy(prev, cr.Status.Components)
	slices.SortFunc(prev, byName)
	changed := !slices.EqualFunc(prev, entries, func(a, b hyperfleetv1alpha1.ComponentConditions) bool {
		return a.Name == b.Name && slices.Equal(a.Conditions, b.Conditions)
	})
	cr.Status.Components = entries
	return changed
}

// findComponentEntry returns the previously published status entry for the
// named component, or nil if there is none.
func findComponentEntry(entries []hyperfleetv1alpha1.ComponentConditions, name string) *hyperfleetv1alpha1.ComponentConditions {
	for i := range entries {
		if entries[i].Name == name {
			return &entries[i]
		}
	}
	return nil
}
