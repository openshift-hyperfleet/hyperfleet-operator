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

package component

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
)

const deploymentTimedOutReason = "ProgressDeadlineExceeded"

// IsProgressDeadlineExceeded reports whether dep's Progressing condition is
// False with reason ProgressDeadlineExceeded for the Deployment's current
// generation.
func IsProgressDeadlineExceeded(dep *appsv1.Deployment) bool {
	if dep == nil || dep.Status.ObservedGeneration < dep.Generation {
		return false
	}
	for _, c := range dep.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing {
			return c.Status == corev1.ConditionFalse && c.Reason == deploymentTimedOutReason
		}
	}
	return false
}

// ProgressDeadlineExceededMessage is the message for a stalled rollout,
// shared by the Degraded and Progressing conditions so they cannot drift.
// subject names the operand, e.g. "API" or "Sentinel (clusters)".
func ProgressDeadlineExceededMessage(subject string) string {
	return fmt.Sprintf("the %s Deployment has exceeded its progress deadline", subject)
}

// DegradedCondition reports Degraded=True when dep has exceeded its progress
// deadline, indicating a stalled rollout. Absent or normally-progressing
// Deployments are not degraded. subject names the operand in the message,
// e.g. "API" or "Sentinel (clusters)".
func DegradedCondition(dep *appsv1.Deployment, subject string) metav1.Condition {
	if IsProgressDeadlineExceeded(dep) {
		return metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionDegraded,
			Status:  metav1.ConditionTrue,
			Reason:  hyperfleetv1alpha1.ReasonProgressDeadlineExceeded,
			Message: ProgressDeadlineExceededMessage(subject),
		}
	}
	return metav1.Condition{
		Type:    hyperfleetv1alpha1.ConditionDegraded,
		Status:  metav1.ConditionFalse,
		Reason:  hyperfleetv1alpha1.ReasonAsExpected,
		Message: fmt.Sprintf("the %s Deployment has no failure detected", subject),
	}
}
