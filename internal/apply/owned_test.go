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

package apply

import (
	"context"
	"os"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
)

// Inject one competing write at the boundary between ownership read and write.
type beforeWriteClient struct {
	client.Client
	beforeWrite func()
}

func (c beforeWriteClient) Apply(ctx context.Context, cfg runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	c.beforeWrite()
	return c.Client.Apply(ctx, cfg, opts...)
}

func (c beforeWriteClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c.beforeWrite()
	return c.Client.Create(ctx, obj, opts...)
}

func (c beforeWriteClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	c.beforeWrite()
	return c.Client.Delete(ctx, obj, opts...)
}

func TestGuardedOperandsAgainstAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires kube-apiserver and etcd; use make test")
	}
	g := NewWithT(t)
	env := &envtest.Environment{UseExistingCluster: ptr.To(false)}
	cfg, err := env.Start()
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() { g.Expect(env.Stop()).To(Succeed()) })
	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(hyperfleetv1alpha1.AddToScheme(scheme)).To(Succeed())
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	g.Expect(err).NotTo(HaveOccurred())

	owner := &hyperfleetv1alpha1.HyperFleetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: hyperfleetv1alpha1.SingletonName, UID: "fleet-owner"},
	}
	desired := func(name string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: configMapKind},
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
			Data:       map[string]string{"value": "desired"},
		}
	}

	t.Run("create repair and prune", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		obj := desired("owned")
		g.Expect(OwnedObject(ctx, c, c, owner, scheme, obj)).To(Succeed())
		g.Expect(metav1.IsControlledBy(obj, owner)).To(BeTrue())
		obj.Data["value"] = "drifted"
		g.Expect(c.Update(ctx, obj)).To(Succeed())
		obj = desired(obj.Name)
		g.Expect(OwnedObject(ctx, c, c, owner, scheme, obj)).To(Succeed())
		g.Expect(obj.Data["value"]).To(Equal("desired"))
		// A steady-state apply does not keep bumping the object's revision.
		rv := obj.ResourceVersion
		steady := desired(obj.Name)
		g.Expect(OwnedObject(ctx, c, c, owner, scheme, steady)).To(Succeed())
		g.Expect(steady.ResourceVersion).To(Equal(rv))
		pending, err := DeleteOwnedObject(ctx, c, c, owner, desired(obj.Name))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(pending).To(BeTrue())
		pending, err = DeleteOwnedObject(ctx, c, c, owner, desired(obj.Name))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(pending).To(BeFalse())
	})

	t.Run("prune of an unserved kind is a no-op", func(t *testing.T) {
		g := NewWithT(t)
		// A kind whose CRD is gone or was never installed cannot hold an
		// owned operand: cleanup must skip it rather than fail, so a partial
		// API set still prunes the operands whose APIs remain served.
		absent := &unstructured.Unstructured{}
		absent.SetGroupVersionKind(schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"})
		absent.SetNamespace("default")
		absent.SetName("absent")
		pending, err := DeleteOwnedObject(t.Context(), c, c, owner, absent)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(pending).To(BeFalse())
	})

	const createAction = "create"
	for _, action := range []string{createAction, "apply", "delete"} {
		t.Run("concurrent foreign object before "+action, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			n := "race-" + action
			obj := desired(n)
			if action != createAction {
				g.Expect(OwnedObject(ctx, c, c, owner, scheme, obj)).To(Succeed())
			}
			foreign := desired(n)
			foreign.Data["value"] = "untouched"
			w := beforeWriteClient{Client: c, beforeWrite: func() {
				if action != createAction {
					g.Expect(c.Delete(ctx, obj)).To(Succeed())
				}
				g.Expect(c.Create(ctx, foreign)).To(Succeed())
			}}
			if action == "delete" {
				_, err := DeleteOwnedObject(ctx, w, c, owner, desired(n))
				g.Expect(apierrors.IsConflict(err)).To(BeTrue(), "%v", err)
			} else {
				g.Expect(OwnedObject(ctx, w, c, owner, scheme, desired(n))).NotTo(Succeed())
			}
			unchanged := desired(n)
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(unchanged), unchanged)).To(Succeed())
			g.Expect(unchanged.UID).To(Equal(foreign.UID))
			g.Expect(unchanged.ResourceVersion).To(Equal(foreign.ResourceVersion))
			g.Expect(unchanged.OwnerReferences).To(BeEmpty())
			g.Expect(unchanged.Data["value"]).To(Equal("untouched"))
		})
	}

	t.Run("deletion between read and apply does not recreate", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		obj := desired("deleted-before-apply")
		g.Expect(OwnedObject(ctx, c, c, owner, scheme, obj)).To(Succeed())
		w := beforeWriteClient{Client: c, beforeWrite: func() { g.Expect(c.Delete(ctx, obj)).To(Succeed()) }}
		g.Expect(OwnedObject(ctx, w, c, owner, scheme, desired(obj.Name))).NotTo(Succeed())
		g.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(obj), obj))).To(BeTrue())
	})

	t.Run("ownership edited without replacing object", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		obj := desired("owner-edited")
		g.Expect(OwnedObject(ctx, c, c, owner, scheme, obj)).To(Succeed())
		w := beforeWriteClient{Client: c, beforeWrite: func() {
			obj.OwnerReferences = nil
			obj.Data["value"] = "untouched"
			g.Expect(c.Update(ctx, obj)).To(Succeed())
		}}
		err := OwnedObject(ctx, w, c, owner, scheme, desired(obj.Name))
		g.Expect(apierrors.IsConflict(err)).To(BeTrue(), "%v", err)
		unchanged := desired(obj.Name)
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), unchanged)).To(Succeed())
		g.Expect(unchanged.ResourceVersion).To(Equal(obj.ResourceVersion))
		g.Expect(unchanged.OwnerReferences).To(BeEmpty())
		g.Expect(unchanged.Data).To(Equal(obj.Data))
	})

	t.Run("ownerless operand stays unchanged despite a stamped desired owner", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		live := desired("ownerless")
		live.Data["value"] = "operator must not take over"
		g.Expect(c.Create(ctx, live)).To(Succeed())
		want := desired(live.Name)
		g.Expect(OwnedObject(ctx, c, c, owner, scheme, want)).To(MatchError(ErrForeignOwner))
		_, err := DeleteOwnedObject(ctx, c, c, owner, want)
		g.Expect(err).To(MatchError(ErrForeignOwner))
		actual := &corev1.ConfigMap{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(live), actual)).To(Succeed())
		g.Expect(actual.ResourceVersion).To(Equal(live.ResourceVersion))
		g.Expect(actual.OwnerReferences).To(BeEmpty())
		g.Expect(actual.Data).To(Equal(live.Data))
	})

	t.Run("foreign controller", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		foreign := desired("foreign")
		foreign.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(owner,
			hyperfleetv1alpha1.GroupVersion.WithKind(configKind))}
		foreign.OwnerReferences[0].UID = types.UID("another-installation")
		g.Expect(c.Create(ctx, foreign)).To(Succeed())
		g.Expect(OwnedObject(ctx, c, c, owner, scheme, desired(foreign.Name))).To(MatchError(ContainSubstring("not controlled")))
		_, err := DeleteOwnedObject(ctx, c, c, owner, desired(foreign.Name))
		g.Expect(err).To(MatchError(ContainSubstring("not controlled")))
	})
}
