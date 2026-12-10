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

package desirestore

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component"
)

const (
	testComponentImage     = "example.com/desire-store:test"
	testComponentNamespace = "test"
)

func componentFixture() *hyperfleetv1alpha1.HyperFleetConfig {
	return &hyperfleetv1alpha1.HyperFleetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: hyperfleetv1alpha1.HyperFleetConfigSpec{
			DesireStore: hyperfleetv1alpha1.DesireStoreSpec{
				Database: hyperfleetv1alpha1.DesireStoreDatabaseSpec{
					MigrationSecretRef: hyperfleetv1alpha1.SecretReference{Name: "schema-owner"},
					RuntimeSecretRef:   hyperfleetv1alpha1.SecretReference{Name: "app-login"},
				},
			},
		},
	}
}

func renderedDeployment(t *testing.T, objs []client.Object) *appsv1.Deployment {
	t.Helper()
	for _, obj := range objs {
		if dep, ok := obj.(*appsv1.Deployment); ok && dep.Name == ResourceName {
			return dep
		}
	}
	t.Fatalf("Desire Store Deployment %q missing", ResourceName)
	return nil
}

func TestRenderDeterminism(t *testing.T) {
	g := NewWithT(t)
	cr := componentFixture()
	c := &Component{Image: testComponentImage, Namespace: testComponentNamespace}
	objs, err := c.Render(context.Background(), cr)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(objs).To(HaveLen(3))
	repeated, err := c.Render(context.Background(), cr)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(repeated).To(Equal(objs))
	for _, obj := range objs {
		g.Expect(obj.GetObjectKind().GroupVersionKind().Empty()).To(BeFalse())
	}
	serve := renderedDeployment(t, objs).Spec.Template.Spec.Containers[0]
	g.Expect(serve.LivenessProbe).NotTo(BeNil())
	g.Expect(serve.ReadinessProbe).NotTo(BeNil())
}

func TestRenderDatabaseIsolation(t *testing.T) {
	g := NewWithT(t)
	cr := componentFixture()
	c := &Component{Image: testComponentImage, Namespace: testComponentNamespace}
	objs, err := c.Render(context.Background(), cr)
	g.Expect(err).NotTo(HaveOccurred())
	dep := renderedDeployment(t, objs)
	migrate, serve := dep.Spec.Template.Spec.InitContainers[0], dep.Spec.Template.Spec.Containers[0]
	g.Expect(migrate.Args).To(Equal([]string{migrateCommand}))
	g.Expect(serve.Args).To(Equal([]string{serveCommand}))
	for _, container := range []struct {
		name, secret, volume string
	}{
		{migrateCommand, cr.Spec.DesireStore.Database.MigrationSecretRef.Name, "migration-db"},
		{serveCommand, cr.Spec.DesireStore.Database.RuntimeSecretRef.Name, "runtime-db"},
	} {
		actual := migrate
		if container.name == serveCommand {
			actual = serve
		}
		for _, variable := range actual.Env {
			if variable.ValueFrom != nil {
				g.Expect(variable.ValueFrom.SecretKeyRef.Name).To(Equal(container.secret))
			}
		}
		g.Expect(actual.VolumeMounts[0].Name).To(Equal(container.volume))
		g.Expect(actual.VolumeMounts[0].ReadOnly).To(BeTrue())
		g.Expect(dep.Spec.Template.Spec.Volumes).To(ContainElement(And(
			HaveField("Name", container.volume),
			HaveField("Secret.SecretName", container.secret),
			HaveField("Secret.Items", []corev1.KeyToPath{{Key: dbCAKey, Path: dbCAKey}}),
		)))
	}
	vars := make(map[string]string, len(serve.Env))
	for _, e := range serve.Env {
		vars[e.Name] = e.Value
	}
	g.Expect(vars).To(HaveKeyWithValue("HYPERFLEET_DB_SSL_MODE", "verify-full"))
	g.Expect(vars).To(HaveKeyWithValue("HYPERFLEET_WRISTBAND_JWKS_CA_FILE", jwksMountPath+"/"+jwksCAKey))
	g.Expect(vars).To(HaveKeyWithValue("HYPERFLEET_WRISTBAND_ISSUER", WristbandIssuer(c.Namespace)))
	g.Expect(vars).To(HaveKeyWithValue("HYPERFLEET_WRISTBAND_JWKS_URL", WristbandIssuer(c.Namespace)+"/.well-known/openid-connect/certs"))
	g.Expect(vars).To(HaveKeyWithValue("HYPERFLEET_DB_MAX_CONCURRENCY", "5"))
	g.Expect(vars).To(HaveKeyWithValue("HYPERFLEET_PARTITION_CLAIM", "hf_partition"))
	g.Expect(vars).To(HaveKeyWithValue("HYPERFLEET_WRISTBAND_AUDIENCE", "desire-store-api"))
	g.Expect(vars).To(HaveKeyWithValue("HYPERFLEET_SWEEPER_IDENTITY", "system:serviceaccount:test:desire-store-sweeper"))
	g.Expect(serve.VolumeMounts).To(ContainElement(corev1.VolumeMount{
		Name: jwksVolume, MountPath: jwksMountPath, ReadOnly: true,
	}))
	g.Expect(dep.Spec.Template.Spec.Volumes).To(ContainElement(And(
		HaveField("Name", jwksVolume),
		HaveField("Secret.SecretName", jwksCASecretName),
		HaveField("Secret.Items", []corev1.KeyToPath{{Key: jwksCAKey, Path: jwksCAKey}}),
	)))
}

func TestComponentContract(t *testing.T) {
	g := NewWithT(t)
	cr := componentFixture()
	c := &Component{}
	g.Expect(c.Name()).To(Equal(ResourceName))
	g.Expect(c.ReferencedSecrets(cr)).To(Equal([]component.SecretReference{
		{Role: "migration-database", SecretName: "schema-owner"},
		{Role: "runtime-database", SecretName: "app-login"},
		{Role: "authorino-jwks-ca", SecretName: jwksCASecretName},
	}))
	g.Expect(c.Rollout().DeploymentName).To(Equal(ResourceName))
}

func TestComponentConditions(t *testing.T) {
	g := NewWithT(t)
	cr := componentFixture()
	c := &Component{Image: testComponentImage, Namespace: testComponentNamespace}
	objs, err := c.Render(context.Background(), cr)
	g.Expect(err).NotTo(HaveOccurred())
	dep := renderedDeployment(t, objs)
	conditions, err := c.Conditions(context.Background(), cr, objs)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(conditions[0].Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditions[1].Status).To(Equal(metav1.ConditionTrue))
	g.Expect(conditions[1].Reason).To(Equal(hyperfleetv1alpha1.ReasonRolloutInProgress))
	dep.Status.AvailableReplicas, dep.Status.UpdatedReplicas, dep.Status.Replicas = 1, 1, 1
	conditions, err = c.Conditions(context.Background(), cr, objs)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(conditions[0].Status).To(Equal(metav1.ConditionTrue))
	g.Expect(conditions[1].Status).To(Equal(metav1.ConditionFalse))
	g.Expect(conditions[1].Reason).To(Equal(hyperfleetv1alpha1.ReasonRolloutComplete))
	dep.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}}
	conditions, err = c.Conditions(context.Background(), cr, objs)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(conditions[1].Reason).To(Equal(hyperfleetv1alpha1.ReasonProgressDeadlineExceeded))
	g.Expect(conditions[2].Status).To(Equal(metav1.ConditionTrue))
	g.Expect(conditions[2].Reason).To(Equal(hyperfleetv1alpha1.ReasonProgressDeadlineExceeded))
}

func TestRenderRequiredInputs(t *testing.T) {
	for _, input := range []string{"image", "migration", "runtime"} {
		t.Run(input, func(t *testing.T) {
			g := NewWithT(t)
			cr := componentFixture()
			c := &Component{Image: testComponentImage, Namespace: testComponentNamespace}
			switch input {
			case "image":
				c.Image = ""
			case "migration":
				cr.Spec.DesireStore.Database.MigrationSecretRef.Name = ""
			case "runtime":
				cr.Spec.DesireStore.Database.RuntimeSecretRef.Name = ""
			}
			_, err := c.Render(context.Background(), cr)
			g.Expect(err).To(MatchError(ContainSubstring("required")))
		})
	}
}
