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

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const fixtureManifest = `apiVersion: v1
kind: Service
metadata:
  name: hyperfleet-postgres
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: hyperfleet-postgres
`

func TestPostgresFixtureSecretOwnership(t *testing.T) {
	for _, collision := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", collision), func(t *testing.T) {
			ctx := context.Background()
			const namespace = "test"
			client := fake.NewClientset()
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: postgresTLSSecretName, UID: "owned"}}
			if collision {
				if _, err := client.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
					t.Fatalf("create pre-existing Secret: %v", err)
				}
			}
			fixture := &postgresFixture{client: client, namespace: namespace}
			err := fixture.createSecret(ctx, secret, &fixture.tlsUID)
			if collision {
				if !apierrors.IsAlreadyExists(err) || fixture.tlsUID != "" {
					t.Fatalf("collision must not acquire ownership: UID=%q, err=%v", fixture.tlsUID, err)
				}
			} else if err != nil || fixture.tlsUID != "owned" {
				t.Fatalf("creation must record ownership before returning: UID=%q, err=%v", fixture.tlsUID, err)
			}
			// Cleanup must work even when setup stops immediately after creation.
			if err := fixture.cleanup(ctx); err != nil {
				t.Fatalf("cleanup after Secret creation: %v", err)
			}
			_, err = client.CoreV1().Secrets(namespace).Get(ctx, postgresTLSSecretName, metav1.GetOptions{})
			if collision && err != nil {
				t.Fatalf("pre-existing Secret was not preserved: %v", err)
			}
			if !collision && !apierrors.IsNotFound(err) {
				t.Fatalf("owned Secret was not removed: %v", err)
			}
		})
	}
}

func TestPostgresFixtureOwnership(t *testing.T) {
	const namespace = "test"
	const ownedTLS = "owned-tls"
	ctx := context.Background()
	for _, tc := range []struct {
		name               string
		existing           []runtime.Object
		wantCreateError    bool
		wantService        types.UID
		wantDeployment     types.UID
		wantTLS            types.UID
		ownTLS             bool
		replaceDeployment  bool
		wantCleanupFailure bool
	}{
		{name: "created resources and TLS secret are removed", ownTLS: true, existing: []runtime.Object{
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: postgresTLSSecretName, Namespace: namespace, UID: ownedTLS}},
		}},
		{name: "existing service and TLS secret are preserved", existing: []runtime.Object{
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name: postgresOperandName, Namespace: namespace, UID: "existing-service"}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: postgresTLSSecretName, Namespace: namespace, UID: "existing-tls"}},
		}, wantCreateError: true, wantService: "existing-service", wantTLS: "existing-tls"},
		{name: "deployment collision cleans only owned resources", ownTLS: true, existing: []runtime.Object{
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Name: postgresOperandName, Namespace: namespace, UID: "existing-deployment"}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: postgresTLSSecretName, Namespace: namespace, UID: ownedTLS}},
		}, wantCreateError: true, wantDeployment: "existing-deployment"},
		{name: "replacement deployment and its TLS material are preserved", replaceDeployment: true, ownTLS: true,
			existing: []runtime.Object{&corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: postgresTLSSecretName, Namespace: namespace, UID: ownedTLS}}},
			wantDeployment: "replacement", wantTLS: ownedTLS, wantCleanupFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset(tc.existing...)
			client.PrependReactor("create", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
				obj := action.(clienttesting.CreateAction).GetObject().(metav1.Object)
				if obj.GetUID() == "" {
					obj.SetUID(types.UID("created-" + action.GetResource().Resource))
				}
				return false, nil, nil
			})
			client.PrependReactor("delete", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
				deleteAction := action.(clienttesting.DeleteAction)
				object, err := client.Tracker().Get(action.GetResource(), namespace, deleteAction.GetName())
				if err != nil {
					return true, nil, err
				}
				preconditions := deleteAction.GetDeleteOptions().Preconditions
				if preconditions == nil || preconditions.UID == nil {
					return true, nil, fmt.Errorf("missing UID precondition")
				}
				if *preconditions.UID != object.(metav1.Object).GetUID() {
					return true, nil, apierrors.NewConflict(action.GetResource().GroupResource(),
						deleteAction.GetName(), fmt.Errorf("UID mismatch"))
				}
				return false, nil, nil
			})
			fixture := &postgresFixture{client: client, namespace: namespace}
			if tc.ownTLS {
				fixture.tlsUID = ownedTLS
			}
			err := fixture.createFrom(ctx, strings.NewReader(fixtureManifest))
			if (err != nil) != tc.wantCreateError {
				t.Fatalf("createFrom() error = %v", err)
			}
			if tc.replaceDeployment {
				resource := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
				if err := client.Tracker().Delete(resource, namespace, postgresOperandName); err != nil {
					t.Fatalf("remove original Deployment: %v", err)
				}
				_, err := client.AppsV1().Deployments(namespace).Create(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
					Name: postgresOperandName, Namespace: namespace, UID: "replacement"}}, metav1.CreateOptions{})
				if err != nil {
					t.Fatalf("create replacement Deployment: %v", err)
				}
			}
			err = fixture.cleanup(ctx)
			if (err != nil) != tc.wantCleanupFailure {
				t.Fatalf("cleanup() error = %v", err)
			}
			service, err := client.CoreV1().Services(namespace).Get(ctx, postgresOperandName, metav1.GetOptions{})
			if tc.wantService == "" {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("service should be absent: %v", err)
				}
			} else if err != nil || service.UID != tc.wantService {
				t.Fatalf("service = %v, error = %v", service, err)
			}
			deployment, err := client.AppsV1().Deployments(namespace).Get(ctx, postgresOperandName, metav1.GetOptions{})
			if tc.wantDeployment == "" {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("deployment should be absent: %v", err)
				}
			} else if err != nil || deployment.UID != tc.wantDeployment {
				t.Fatalf("deployment = %v, error = %v", deployment, err)
			}
			secret, err := client.CoreV1().Secrets(namespace).Get(ctx, postgresTLSSecretName, metav1.GetOptions{})
			if tc.wantTLS == "" {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("TLS secret should be absent: %v", err)
				}
			} else if err != nil || secret.UID != tc.wantTLS {
				t.Fatalf("TLS secret = %v, error = %v", secret, err)
			}
		})
	}
}
