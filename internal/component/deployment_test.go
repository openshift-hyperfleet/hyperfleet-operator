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

package component_test

import (
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component"
)

func TestIsProgressDeadlineExceededAndDegradedCondition(t *testing.T) {
	// deployment builds a Deployment at generation 2 whose controller has
	// observed observedGeneration and reports the given conditions.
	deployment := func(observedGeneration int64, conds ...appsv1.DeploymentCondition) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Generation: 2},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: observedGeneration,
				Conditions:         conds,
			},
		}
	}
	progressing := func(status corev1.ConditionStatus, reason string) appsv1.DeploymentCondition {
		return appsv1.DeploymentCondition{Type: appsv1.DeploymentProgressing, Status: status, Reason: reason}
	}

	tests := []struct {
		name    string
		dep     *appsv1.Deployment
		stalled bool
	}{
		{
			name:    "deadline exceeded for the current generation",
			dep:     deployment(2, progressing(corev1.ConditionFalse, "ProgressDeadlineExceeded")),
			stalled: true,
		},
		{
			// Right after a spec change the Deployment controller has not reset
			// the previous generation's timeout yet.
			name: "deadline exceeded for a stale generation is ignored",
			dep:  deployment(1, progressing(corev1.ConditionFalse, "ProgressDeadlineExceeded")),
		},
		{
			name: "no Progressing condition",
			dep: deployment(2, appsv1.DeploymentCondition{
				Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable",
			}),
		},
		{
			name: "Progressing=False with a different reason",
			dep:  deployment(2, progressing(corev1.ConditionFalse, "ReplicaSetCreateError")),
		},
		{
			name: "Progressing=True after the rollout completed",
			dep:  deployment(2, progressing(corev1.ConditionTrue, "NewReplicaSetAvailable")),
		},
		{
			name: "nil Deployment",
			dep:  nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			g.Expect(component.IsProgressDeadlineExceeded(tt.dep)).To(Equal(tt.stalled))

			degraded := component.DegradedCondition(tt.dep, "API")
			g.Expect(degraded.Type).To(Equal(hyperfleetv1alpha1.ConditionDegraded))
			if tt.stalled {
				g.Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(degraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonProgressDeadlineExceeded))
				g.Expect(degraded.Message).To(Equal("the API Deployment has exceeded its progress deadline"))
				return
			}
			g.Expect(degraded.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(degraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonAsExpected))
			g.Expect(degraded.Message).To(Equal("the API Deployment has no failure detected"))
		})
	}
}
