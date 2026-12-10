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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"

	"github.com/openshift-hyperfleet/hyperfleet-operator/test/utils"
)

type postgresFixture struct {
	client        kubernetes.Interface
	namespace     string
	serviceUID    types.UID
	deploymentUID types.UID
	tlsUID        types.UID
	databaseUID   types.UID
	policyUID     types.UID
	canaryUID     types.UID
}

func newPostgresFixture(namespace string) (*postgresFixture, error) {
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{},
	).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes client: %w", err)
	}
	return &postgresFixture{client: client, namespace: namespace}, nil
}

func (f *postgresFixture) create(ctx context.Context) error {
	dir, err := utils.GetProjectDir()
	if err != nil {
		return err
	}
	file, err := os.Open(filepath.Join(dir, "test/e2e/postgres.yaml"))
	if err != nil {
		return fmt.Errorf("open PostgreSQL fixture: %w", err)
	}
	defer func() { _ = file.Close() }()
	return f.createFrom(ctx, file)
}

func (f *postgresFixture) createFrom(ctx context.Context, input io.Reader) error {
	decoder := utilyaml.NewYAMLOrJSONDecoder(input, 4096)
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("decode PostgreSQL fixture: %w", err)
		}
		var meta metav1.TypeMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			return fmt.Errorf("decode PostgreSQL fixture kind: %w", err)
		}
		switch meta.Kind {
		case "Service":
			var service corev1.Service
			if err := json.Unmarshal(raw, &service); err != nil {
				return fmt.Errorf("decode PostgreSQL Service: %w", err)
			}
			if service.Name != postgresOperandName || f.serviceUID != "" {
				return fmt.Errorf("unexpected PostgreSQL Service %q", service.Name)
			}
			created, err := f.client.CoreV1().Services(f.namespace).Create(ctx, &service, metav1.CreateOptions{})
			if err != nil {
				return fmt.Errorf("create PostgreSQL Service: %w", err)
			}
			f.serviceUID = created.UID
		case "Deployment":
			var deployment appsv1.Deployment
			if err := json.Unmarshal(raw, &deployment); err != nil {
				return fmt.Errorf("decode PostgreSQL Deployment: %w", err)
			}
			if deployment.Name != postgresOperandName || f.deploymentUID != "" {
				return fmt.Errorf("unexpected PostgreSQL Deployment %q", deployment.Name)
			}
			created, err := f.client.AppsV1().Deployments(f.namespace).Create(ctx, &deployment, metav1.CreateOptions{})
			if err != nil {
				return fmt.Errorf("create PostgreSQL Deployment: %w", err)
			}
			f.deploymentUID = created.UID
		default:
			return fmt.Errorf("unexpected PostgreSQL fixture kind %q", meta.Kind)
		}
	}
	if f.serviceUID == "" || f.deploymentUID == "" {
		return fmt.Errorf("PostgreSQL fixture must create a Service and Deployment with UIDs")
	}
	return nil
}

func (f *postgresFixture) createSecret(ctx context.Context, secret *corev1.Secret, uid *types.UID) error {
	created, err := f.client.CoreV1().Secrets(f.namespace).Create(ctx, secret, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("create Secret %s: %w", secret.Name, err)
	}
	*uid = created.UID
	if *uid == "" {
		return fmt.Errorf("created Secret %s has no UID", secret.Name)
	}
	return nil
}

func (f *postgresFixture) cleanup(ctx context.Context) error {
	var errs []error
	deleteAndWait := func(name string, uid types.UID, remove func(context.Context, string, metav1.DeleteOptions) error,
		get func(context.Context, string, metav1.GetOptions) (metav1.Object, error)) error {
		if uid == "" {
			return nil
		}
		err := remove(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid},
			PropagationPolicy: ptr.To(metav1.DeletePropagationForeground)})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("delete %s: %w", name, err)
		}
		err = wait.PollUntilContextTimeout(ctx, time.Second, cleanupTimeout, true, func(ctx context.Context) (bool, error) {
			obj, err := get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			if err != nil {
				return false, err
			}
			return obj.GetUID() != uid, nil
		})
		if err != nil {
			return fmt.Errorf("wait for %s deletion: %w", name, err)
		}
		return nil
	}
	pods := f.client.CoreV1().Pods(f.namespace)
	errs = append(errs, deleteAndWait("pod/e2e-postgres-canary", f.canaryUID,
		func(ctx context.Context, _ string, opts metav1.DeleteOptions) error {
			return pods.Delete(ctx, "e2e-postgres-canary", opts)
		},
		func(ctx context.Context, _ string, opts metav1.GetOptions) (metav1.Object, error) {
			return pods.Get(ctx, "e2e-postgres-canary", opts)
		}))
	deployments := f.client.AppsV1().Deployments(f.namespace)
	deploymentErr := deleteAndWait("deployment/"+postgresOperandName, f.deploymentUID,
		func(ctx context.Context, _ string, opts metav1.DeleteOptions) error {
			return deployments.Delete(ctx, postgresOperandName, opts)
		},
		func(ctx context.Context, _ string, opts metav1.GetOptions) (metav1.Object, error) {
			return deployments.Get(ctx, postgresOperandName, opts)
		})
	errs = append(errs, deploymentErr)
	services := f.client.CoreV1().Services(f.namespace)
	errs = append(errs, deleteAndWait("service/"+postgresOperandName, f.serviceUID,
		func(ctx context.Context, _ string, opts metav1.DeleteOptions) error {
			return services.Delete(ctx, postgresOperandName, opts)
		},
		func(ctx context.Context, _ string, opts metav1.GetOptions) (metav1.Object, error) {
			return services.Get(ctx, postgresOperandName, opts)
		}))
	// Keep the network policy and credentials if the owned PostgreSQL pod did not stop.
	if deploymentErr != nil {
		return errors.Join(errs...)
	}
	policies := f.client.NetworkingV1().NetworkPolicies(f.namespace)
	errs = append(errs, deleteAndWait("networkpolicy/e2e-postgres-ingress", f.policyUID,
		func(ctx context.Context, _ string, opts metav1.DeleteOptions) error {
			return policies.Delete(ctx, "e2e-postgres-ingress", opts)
		},
		func(ctx context.Context, _ string, opts metav1.GetOptions) (metav1.Object, error) {
			return policies.Get(ctx, "e2e-postgres-ingress", opts)
		}))
	secrets := f.client.CoreV1().Secrets(f.namespace)
	for _, secret := range []struct {
		name string
		uid  types.UID
	}{{postgresTLSSecretName, f.tlsUID}, {postgresSecretName, f.databaseUID}} {
		errs = append(errs, deleteAndWait("secret/"+secret.name, secret.uid,
			func(ctx context.Context, _ string, opts metav1.DeleteOptions) error {
				return secrets.Delete(ctx, secret.name, opts)
			},
			func(ctx context.Context, _ string, opts metav1.GetOptions) (metav1.Object, error) {
				return secrets.Get(ctx, secret.name, opts)
			}))
	}
	return errors.Join(errs...)
}
