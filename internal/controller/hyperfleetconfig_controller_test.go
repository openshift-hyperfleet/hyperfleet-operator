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

//nolint:goconst // Specs repeat fixture names and condition messages to keep expectations self-contained.
package controller

import (
	"bytes"
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/bundle"
	apicomponent "github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/api"
	desirestorecomponent "github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/desirestore"
	sentinelcomponent "github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/sentinel"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/metrics"
)

type metadataGuardClient struct {
	client.Client
	secretMetadataReads int
}

func (c *metadataGuardClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Secret); ok {
		return fmt.Errorf("Secret payload read is not permitted")
	}
	if metadata, ok := obj.(*metav1.PartialObjectMetadata); ok && metadata.GroupVersionKind().Kind == "Secret" {
		c.secretMetadataReads++
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// sentinelResourceTypes is the set of entity plurals for the cloud-capi bundle,
// derived from bundle.CloudCAPIEntities so the specs track the same entity set
// the operator renders sentinel instances for. deleteOperands and the
// operand-set spec iterate over it.
var sentinelResourceTypes = func() []string {
	types := make([]string, 0,
		len(bundle.CloudCAPIEntities))
	for _, e := range bundle.CloudCAPIEntities {
		types = append(types, e.Plural)
	}
	return types
}()

// Reconciler behavior specs (HYPERFLEET-1407). These run against envtest, which
// is apiserver + etcd only: there is NO garbage-collection controller and NO
// running manager. Two consequences shape the assertions below and must not be
// "fixed":
//   - GC is verified structurally (owner references are set with controller:true
//     and a matching UID); real cascade deletion is proven in the kind e2e.
//   - Self-healing is verified by deleting an operand and calling Reconcile again
//     directly; true Owns()-driven wake-ups also belong to e2e.

// deleteOperands removes all operands so each spec starts clean. envtest has no
// garbage collector, so tests delete them explicitly instead of deleting the CR.
func deleteOperands(ctx context.Context, namespace string) {
	GinkgoHelper()

	operands := make([]client.Object, 0, 6+5*len(sentinelResourceTypes))
	operands = append(operands,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: apicomponent.ResourceName, Namespace: namespace}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: apicomponent.ResourceName, Namespace: namespace}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: apicomponent.ResourceName, Namespace: namespace}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: apicomponent.ConfigMapName, Namespace: namespace}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: apicomponent.ResourceName, Namespace: namespace}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: apicomponent.ResourceName, Namespace: namespace}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "desire-store", Namespace: namespace}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "desire-store", Namespace: namespace}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "desire-store", Namespace: namespace}},
	)
	for _, rt := range sentinelResourceTypes {
		name := sentinelcomponent.ResourceName(rt)
		operands = append(operands,
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}},
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}},
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: sentinelcomponent.ConfigMapName(rt), Namespace: namespace}},
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: sentinelcomponent.BrokerConfigMapName(rt), Namespace: namespace}},
			&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}},
		)
	}
	for _, o := range operands {
		if err := k8sClient.Delete(ctx, o); err != nil && !errors.IsNotFound(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	}
}

var _ = Describe("HyperFleetConfig Controller", func() {
	const (
		operatorNamespace = "hyperfleet-system"
		apiImage          = "example.com/hyperfleet-api:test"
		sentinelImage     = "example.com/hyperfleet-sentinel:test"
		desireStoreImage  = "example.com/desire-store:test"
	)

	ctx := context.Background()
	typeNamespacedName := types.NamespacedName{Name: hyperfleetv1alpha1.SingletonName}

	// operandKey builds the lookup key for an operand in the operator namespace.
	operandKey := func(name string) types.NamespacedName {
		return types.NamespacedName{Name: name, Namespace: operatorNamespace}
	}

	var reconciler *HyperFleetConfigReconciler

	BeforeEach(func() {
		By("ensuring the operator namespace exists (envtest does not create it)")
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: operatorNamespace}}
		if err := k8sClient.Create(ctx, ns); err != nil && !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}

		By("creating the HyperFleetConfig singleton")
		existing := &hyperfleetv1alpha1.HyperFleetConfig{}
		if err := k8sClient.Get(ctx, typeNamespacedName, existing); errors.IsNotFound(err) {
			Expect(k8sClient.Create(ctx, validHyperFleetConfig())).To(Succeed())
		} else {
			// Any error other than NotFound leaves fixture state unknown: fail
			// loudly rather than let a spec run without its resource.
			Expect(err).NotTo(HaveOccurred())
		}

		// Both the singleton and the operands force fixed names, so tear them down
		// after every spec. deleteSingletonAndWait lives in suite_test.go.
		DeferCleanup(deleteSingletonAndWait, ctx)
		DeferCleanup(deleteOperands, ctx, operatorNamespace)

		reconciler = &HyperFleetConfigReconciler{
			Client:            k8sClient,
			Scheme:            k8sClient.Scheme(),
			OperatorNamespace: operatorNamespace,
			APIReader:         k8sClient,
			APIImage:          apiImage,
			SentinelImage:     sentinelImage,
			DesireStoreImage:  desireStoreImage,
			BrokerInfo:        &sentinelcomponent.BrokerInfo{Type: sentinelcomponent.BrokerTypeRabbitMQ},
		}
	})

	// createDBSecret creates the referenced database secret and registers its
	// cleanup; specs that rotate it update the returned object.
	createDBSecret := func() *corev1.Secret {
		GinkgoHelper()
		dbSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: testDBSecretName, Namespace: operatorNamespace},
			Data: map[string][]byte{
				apicomponent.SecretKeyDBHost:     []byte("db.example.com"),
				apicomponent.SecretKeyDBPort:     []byte("5432"),
				apicomponent.SecretKeyDBName:     []byte("hyperfleet"),
				apicomponent.SecretKeyDBUser:     []byte("hyperfleet"),
				apicomponent.SecretKeyDBPassword: []byte("original"),
			},
		}
		Expect(k8sClient.Create(ctx, dbSecret)).To(Succeed())
		DeferCleanup(func(ctx context.Context) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, dbSecret))).To(Succeed())
		})
		return dbSecret
	}

	// doReconcile runs one reconcile of the singleton and asserts it succeeds.
	doReconcile := func() {
		GinkgoHelper()
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: typeNamespacedName})
		Expect(err).NotTo(HaveOccurred())
	}

	// expectOwnedBy asserts the operand carries exactly one controller owner
	// reference pointing at the CR — the structural stand-in for GC in envtest.
	expectOwnedBy := func(obj client.Object, cr *hyperfleetv1alpha1.HyperFleetConfig) {
		GinkgoHelper()
		owners := obj.GetOwnerReferences()
		Expect(owners).To(HaveLen(1))
		Expect(owners[0].Kind).To(Equal("HyperFleetConfig"))
		Expect(owners[0].Name).To(Equal(cr.Name))
		Expect(owners[0].UID).To(Equal(cr.UID))
		Expect(owners[0].Controller).To(HaveValue(BeTrue()))
		Expect(owners[0].BlockOwnerDeletion).To(HaveValue(BeTrue()))
	}

	It("creates the full operand set, each owned by the CR", func() {
		cr := &hyperfleetv1alpha1.HyperFleetConfig{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, cr)).To(Succeed())

		By("reconciling the created resource")
		doReconcile()

		By("verifying each operand exists and is owned by the CR")
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), dep)).To(Succeed())
		expectOwnedBy(dep, cr)
		Expect(dep.Spec.Template.Spec.Containers).To(HaveLen(1))
		Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal(apiImage))

		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), svc)).To(Succeed())
		expectOwnedBy(svc, cr)
		Expect(svc.Spec.Ports).To(HaveLen(3))

		sa := &corev1.ServiceAccount{}
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), sa)).To(Succeed())
		expectOwnedBy(sa, cr)

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ConfigMapName), cm)).To(Succeed())
		expectOwnedBy(cm, cr)
		Expect(cm.Data).To(HaveKey("config.yaml"))

		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), role)).To(Succeed())
		expectOwnedBy(role, cr)
		Expect(role.Rules).To(BeEmpty())

		rb := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), rb)).To(Succeed())
		expectOwnedBy(rb, cr)

		By("verifying Desire Store is deferred")
		for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}, &corev1.ServiceAccount{}} {
			Expect(errors.IsNotFound(k8sClient.Get(ctx, operandKey(desirestorecomponent.ResourceName), obj))).To(BeTrue())
		}

		By("spot-checking sentinel operands for one resource type")
		sentinelName := sentinelcomponent.ResourceName("clusters")
		sDep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, operandKey(sentinelName), sDep)).To(Succeed())
		expectOwnedBy(sDep, cr)
		Expect(sDep.Spec.Template.Spec.Containers).To(HaveLen(1))
		Expect(sDep.Spec.Template.Spec.Containers[0].Image).To(Equal(sentinelImage))

		sSA := &corev1.ServiceAccount{}
		Expect(k8sClient.Get(ctx, operandKey(sentinelName), sSA)).To(Succeed())
		expectOwnedBy(sSA, cr)

		sCM := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, operandKey(sentinelcomponent.ConfigMapName("clusters")), sCM)).To(Succeed())
		expectOwnedBy(sCM, cr)
		Expect(sCM.Data).To(HaveKey(sentinelcomponent.ConfigFileKey))

		sBCM := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, operandKey(sentinelcomponent.BrokerConfigMapName("clusters")), sBCM)).To(Succeed())
		expectOwnedBy(sBCM, cr)
		Expect(sBCM.Data).To(HaveKey(sentinelcomponent.BrokerConfigFileKey))

		sNP := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, operandKey(sentinelName), sNP)).To(Succeed())
		expectOwnedBy(sNP, cr)

		By("verifying all sentinel resource types have Deployments")
		for _, rt := range sentinelResourceTypes {
			Expect(k8sClient.Get(ctx, operandKey(sentinelcomponent.ResourceName(rt)), &appsv1.Deployment{})).To(Succeed())
		}
	})

	It("does not start operands or publish partial component health while gateway preparation is pending", func() {
		cr := &hyperfleetv1alpha1.HyperFleetConfig{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, cr)).To(Succeed())
		cr.Spec.Gateway = &hyperfleetv1alpha1.GatewaySpec{Enabled: true}
		Expect(k8sClient.Update(ctx, cr)).To(Succeed())

		// This fixture has no gateway watches, so neither workload should start.
		var logs bytes.Buffer
		logCtx := logf.IntoContext(ctx, zap.New(zap.WriteTo(&logs)))
		result, err := reconciler.Reconcile(logCtx, ctrl.Request{NamespacedName: typeNamespacedName})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(gatewayRefresh))
		Expect(logs.String()).To(ContainSubstring("Run the gateway-capable setup and restart the manager if necessary"))
		Expect(errors.IsNotFound(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), &appsv1.Deployment{}))).To(BeTrue())
		Expect(errors.IsNotFound(k8sClient.Get(ctx, operandKey(sentinelcomponent.ResourceName("clusters")), &appsv1.Deployment{}))).To(BeTrue())

		Expect(k8sClient.Get(ctx, typeNamespacedName, cr)).To(Succeed())
		Expect(cr.Status.Components).To(BeEmpty())
		Expect(cr.Status.ObservedGeneration).To(BeZero())
		Expect(meta.FindStatusCondition(cr.Status.Conditions, hyperfleetv1alpha1.ConditionAvailable)).To(BeNil())
	})

	DescribeTable("preserves the existing operands while gateway preparation is pending", func(existingTLS bool) {
		cr := &hyperfleetv1alpha1.HyperFleetConfig{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, cr)).To(Succeed())
		if existingTLS {
			cr.Spec.API.TLS = &hyperfleetv1alpha1.TLSSpec{
				SecretRef: hyperfleetv1alpha1.SecretReference{Name: "existing-api-cert"},
			}
			Expect(k8sClient.Update(ctx, cr)).To(Succeed())
		}
		doReconcile()
		apiKey := operandKey(apicomponent.ResourceName)
		sentinelKey := operandKey(sentinelcomponent.ResourceName("clusters"))
		service, apiDeployment, sentinelDeployment := &corev1.Service{}, &appsv1.Deployment{}, &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, apiKey, service)).To(Succeed())
		Expect(k8sClient.Get(ctx, apiKey, apiDeployment)).To(Succeed())
		Expect(k8sClient.Get(ctx, sentinelKey, sentinelDeployment)).To(Succeed())

		Expect(k8sClient.Get(ctx, typeNamespacedName, cr)).To(Succeed())
		cr.Spec.Gateway = &hyperfleetv1alpha1.GatewaySpec{Enabled: true}
		cr.Spec.API.TLS = nil // Request the generated certificate in both cases.
		Expect(k8sClient.Update(ctx, cr)).To(Succeed())
		doReconcile()

		liveService, liveAPI, liveSentinel := &corev1.Service{}, &appsv1.Deployment{}, &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, apiKey, liveService)).To(Succeed())
		Expect(k8sClient.Get(ctx, apiKey, liveAPI)).To(Succeed())
		Expect(k8sClient.Get(ctx, sentinelKey, liveSentinel)).To(Succeed())
		Expect(liveService.ResourceVersion).To(Equal(service.ResourceVersion))
		Expect(liveAPI.ResourceVersion).To(Equal(apiDeployment.ResourceVersion))
		Expect(liveSentinel.ResourceVersion).To(Equal(sentinelDeployment.ResourceVersion))
	},
		Entry("keeps a base HTTP API serving", false),
		Entry("keeps an HTTPS API on its current certificate", true),
	)

	It("keeps the last complete applied-config digest while Sentinel is deferred", func() {
		dbSecret := createDBSecret()

		By("reconciling fully: the digest carries the complete configuration")
		doReconcile()
		complete := appliedConfigHash()

		By("deferring Sentinel while gateway preparation is pending")
		cr := &hyperfleetv1alpha1.HyperFleetConfig{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, cr)).To(Succeed())
		cr.Spec.Gateway = &hyperfleetv1alpha1.GatewaySpec{Enabled: true}
		Expect(k8sClient.Update(ctx, cr)).To(Succeed())
		doReconcile()
		// The pending reconcile skipped Sentinel, so the digest must not
		// report a configuration no Sentinel has received.
		Expect(appliedConfigHash()).To(Equal(complete))

		By("restoring a full reconcile after a secret rotation: the digest changes")
		Expect(k8sClient.Get(ctx, typeNamespacedName, cr)).To(Succeed())
		cr.Spec.Gateway = nil
		Expect(k8sClient.Update(ctx, cr)).To(Succeed())
		Expect(k8sClient.Get(ctx, operandKey(testDBSecretName), dbSecret)).To(Succeed())
		dbSecret.Data[apicomponent.SecretKeyDBPassword] = []byte("rotated-metric")
		Expect(k8sClient.Update(ctx, dbSecret)).To(Succeed())
		doReconcile()
		Expect(appliedConfigHash()).NotTo(Equal(complete))
	})

	It("restores the base configuration while gateway cleanup is held pending", func() {
		By("registering gateway watches for this spec")
		savedWatches := reconciler.GatewayWatchTypes
		DeferCleanup(func() { reconciler.GatewayWatchTypes = savedWatches })
		reconciler.GatewayWatchTypes = []client.Object{&unstructured.Unstructured{}}
		// Guarded gateway operand writes read live ownership through an
		// uncached reader; k8sClient talks straight to the API server.
		reconciler.APIReader = k8sClient

		dbSecret := createDBSecret()

		By("reconciling the base operands")
		doReconcile()
		apiKey := operandKey(apicomponent.ResourceName)
		apiDeployment := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, apiKey, apiDeployment)).To(Succeed())
		firstHash := apiDeployment.Spec.Template.Annotations[configHashAnnotation]

		By("installing gateway operands owned by the singleton, with the AuthConfig held")
		cr := &hyperfleetv1alpha1.HyperFleetConfig{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, cr)).To(Succeed())
		gw, err := bundle.GeneralGateway(cr.Spec.Bundle, operatorNamespace)
		Expect(err).NotTo(HaveOccurred())
		operands := gw.Identities(cr.Name)
		route := operands.Route.(*unstructured.Unstructured)
		authConfig := operands.AuthConfig.(*unstructured.Unstructured)
		Expect(controllerutil.SetControllerReference(cr, route, k8sClient.Scheme())).To(Succeed())
		Expect(controllerutil.SetControllerReference(cr, authConfig, k8sClient.Scheme())).To(Succeed())
		// A finalizer stands in for a stuck or slow controller: the AuthConfig
		// deletion is issued but never completes, holding the cleanup open.
		authConfig.SetFinalizers([]string{"hyperfleet.redhat.com/hold-cleanup"})
		Expect(k8sClient.Create(ctx, route)).To(Succeed())
		Expect(k8sClient.Create(ctx, authConfig)).To(Succeed())
		DeferCleanup(func() {
			held := &unstructured.Unstructured{}
			held.SetGroupVersionKind(authConfig.GetObjectKind().GroupVersionKind())
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(authConfig), held)
			if errors.IsNotFound(err) {
				return
			}
			Expect(err).NotTo(HaveOccurred())
			// Clearing the finalizer lets the API server finish an
			// already-issued deletion; the explicit delete covers a spec
			// that failed before the reconcile requested one, since
			// envtest runs no garbage collector.
			held.SetFinalizers(nil)
			Expect(k8sClient.Update(ctx, held)).To(Succeed())
			if err := k8sClient.Delete(ctx, held); err != nil && !errors.IsNotFound(err) {
				Expect(err).NotTo(HaveOccurred())
			}
		})

		caConfigMap := gatewayCAConfigMap(cr.Name, operatorNamespace, "c3R1Yg==")
		signingSecret := gatewaySigningSecret(operatorNamespace)
		Expect(controllerutil.SetControllerReference(cr, caConfigMap, k8sClient.Scheme())).To(Succeed())
		Expect(controllerutil.SetControllerReference(cr, signingSecret, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, caConfigMap)).To(Succeed())
		Expect(k8sClient.Create(ctx, signingSecret)).To(Succeed())

		By("rotating the database secret so the base render has new material to apply")
		dbSecret.Data[apicomponent.SecretKeyDBPassword] = []byte("rotated-while-held")
		Expect(k8sClient.Update(ctx, dbSecret)).To(Succeed())

		By("reconciling with cleanup held")
		// Each prune round completes one group: the first reconcile withdraws
		// the route and holds the base render; the second issues the
		// AuthConfig deletion, which the finalizer then holds open while the
		// base configuration rolls out.
		doReconcile()
		doReconcile()

		By("verifying the route was withdrawn")
		liveRoute := &unstructured.Unstructured{}
		liveRoute.SetGroupVersionKind(route.GetObjectKind().GroupVersionKind())
		Expect(errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(route), liveRoute))).To(BeTrue())

		By("verifying the AuthConfig deletion is held by its finalizer")
		heldAuth := &unstructured.Unstructured{}
		heldAuth.SetGroupVersionKind(authConfig.GetObjectKind().GroupVersionKind())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(authConfig), heldAuth)).To(Succeed())
		Expect(heldAuth.GetDeletionTimestamp()).NotTo(BeNil())

		By("verifying the base render rolled out despite the pending cleanup")
		Expect(k8sClient.Get(ctx, apiKey, apiDeployment)).To(Succeed())
		Expect(apiDeployment.Spec.Template.Annotations[configHashAnnotation]).NotTo(Equal(firstHash))

		By("verifying the key material was removed after the base render")
		Expect(errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(caConfigMap), &corev1.ConfigMap{}))).To(BeTrue())
		Expect(errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(signingSecret), &corev1.Secret{}))).To(BeTrue())
	})

	It("prunes gateway operands when no gateway watches are registered", func() {
		By("simulating a manager restarted after a prerequisite API was removed")
		// No watch registration at all: previously this skipped gateway
		// reconciliation entirely, leaving owned operands in place.
		reconciler.APIReader = k8sClient

		createDBSecret()
		doReconcile()

		By("installing gateway operands owned by the singleton")
		cr := &hyperfleetv1alpha1.HyperFleetConfig{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, cr)).To(Succeed())
		gw, err := bundle.GeneralGateway(cr.Spec.Bundle, operatorNamespace)
		Expect(err).NotTo(HaveOccurred())
		operands := gw.Identities(cr.Name)
		route := operands.Route.(*unstructured.Unstructured)
		authConfig := operands.AuthConfig.(*unstructured.Unstructured)
		Expect(controllerutil.SetControllerReference(cr, route, k8sClient.Scheme())).To(Succeed())
		Expect(controllerutil.SetControllerReference(cr, authConfig, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, route)).To(Succeed())
		Expect(k8sClient.Create(ctx, authConfig)).To(Succeed())

		By("reconciling with no watches registered")
		doReconcile()
		doReconcile()

		By("verifying the owned operands are gone")
		liveRoute := &unstructured.Unstructured{}
		liveRoute.SetGroupVersionKind(route.GetObjectKind().GroupVersionKind())
		Expect(errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(route), liveRoute))).To(BeTrue())
		liveAuth := &unstructured.Unstructured{}
		liveAuth.SetGroupVersionKind(authConfig.GetObjectKind().GroupVersionKind())
		Eventually(func() bool {
			return errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(authConfig), liveAuth))
		}).Should(BeTrue())
	})

	It("holds the base render until the owned route is gone", func() {
		By("registering gateway watches for this spec")
		savedWatches := reconciler.GatewayWatchTypes
		DeferCleanup(func() { reconciler.GatewayWatchTypes = savedWatches })
		reconciler.GatewayWatchTypes = []client.Object{&unstructured.Unstructured{}}
		reconciler.APIReader = k8sClient

		dbSecret := createDBSecret()

		By("reconciling the base operands")
		doReconcile()
		apiKey := operandKey(apicomponent.ResourceName)
		apiDeployment := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, apiKey, apiDeployment)).To(Succeed())
		firstHash := apiDeployment.Spec.Template.Annotations[configHashAnnotation]

		By("installing an owned route whose deletion a finalizer holds")
		cr := &hyperfleetv1alpha1.HyperFleetConfig{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, cr)).To(Succeed())
		gw, err := bundle.GeneralGateway(cr.Spec.Bundle, operatorNamespace)
		Expect(err).NotTo(HaveOccurred())
		route := gw.Identities(cr.Name).Route.(*unstructured.Unstructured)
		Expect(controllerutil.SetControllerReference(cr, route, k8sClient.Scheme())).To(Succeed())
		// A finalizer stands in for a foreign controller holding the route
		// open after the deletion is issued.
		route.SetFinalizers([]string{"hyperfleet.redhat.com/hold-cleanup"})
		Expect(k8sClient.Create(ctx, route)).To(Succeed())
		DeferCleanup(func() {
			held := &unstructured.Unstructured{}
			held.SetGroupVersionKind(route.GetObjectKind().GroupVersionKind())
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(route), held)
			if errors.IsNotFound(err) {
				return
			}
			Expect(err).NotTo(HaveOccurred())
			// Clearing the finalizer lets the API server finish an
			// already-issued deletion; the explicit delete covers a spec
			// that failed before the reconcile requested one, since
			// deleteOperands does not cover gateway resources and envtest
			// runs no garbage collector.
			held.SetFinalizers(nil)
			Expect(k8sClient.Update(ctx, held)).To(Succeed())
			if err := k8sClient.Delete(ctx, held); err != nil && !errors.IsNotFound(err) {
				Expect(err).NotTo(HaveOccurred())
			}
		})

		By("rotating the database secret so the base render has new material to apply")
		dbSecret.Data[apicomponent.SecretKeyDBPassword] = []byte("rotated-route-held")
		Expect(k8sClient.Update(ctx, dbSecret)).To(Succeed())

		By("reconciling while the route is held")
		doReconcile()

		By("verifying the route deletion is issued but held")
		heldRoute := &unstructured.Unstructured{}
		heldRoute.SetGroupVersionKind(route.GetObjectKind().GroupVersionKind())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(route), heldRoute)).To(Succeed())
		Expect(heldRoute.GetDeletionTimestamp()).NotTo(BeNil())

		By("verifying the base render did not replace the API transport")
		Expect(k8sClient.Get(ctx, apiKey, apiDeployment)).To(Succeed())
		Expect(apiDeployment.Spec.Template.Annotations[configHashAnnotation]).To(Equal(firstHash))

		By("releasing the held route and reconciling again")
		heldRoute.SetFinalizers(nil)
		Expect(k8sClient.Update(ctx, heldRoute)).To(Succeed())
		doReconcile()

		By("verifying the route is gone and the base render rolled out")
		Expect(errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(route), heldRoute))).To(BeTrue())
		Expect(k8sClient.Get(ctx, apiKey, apiDeployment)).To(Succeed())
		Expect(apiDeployment.Spec.Template.Annotations[configHashAnnotation]).NotTo(Equal(firstHash))
	})

	It("recreates an operand after out-of-band deletion (drift self-heals)", func() {
		By("reconciling to create the operands")
		doReconcile()

		By("deleting the Deployment out of band")
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), dep)).To(Succeed())
		Expect(k8sClient.Delete(ctx, dep)).To(Succeed())
		Eventually(func() bool {
			return errors.IsNotFound(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), &appsv1.Deployment{}))
		}).Should(BeTrue())

		By("reconciling again and asserting the Deployment reappears")
		doReconcile()
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), &appsv1.Deployment{})).To(Succeed())
	})

	It("is idempotent: a no-op reconcile does not rewrite operands", func() {
		By("reconciling to create the operands")
		doReconcile()

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), dep)).To(Succeed())
		depRV := dep.ResourceVersion
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ConfigMapName), cm)).To(Succeed())
		cmRV := cm.ResourceVersion

		By("reconciling again with no spec change")
		doReconcile()

		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), dep)).To(Succeed())
		Expect(dep.ResourceVersion).To(Equal(depRV), "server-side apply of identical state must be a no-op")
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ConfigMapName), cm)).To(Succeed())
		Expect(cm.ResourceVersion).To(Equal(cmRV), "server-side apply of identical state must be a no-op")
	})

	It("does not record a spurious rollout on a no-op reconcile against a real API server", func() {
		// detectRollouts hashes the live Deployment's pod template directly (to catch
		// out-of-band drift a stamped annotation could miss — see its doc comment).
		// A fake client would never expose the bug this guards against: only a real
		// API server injects defaults (DNSPolicy, RestartPolicy, SchedulerName, the
		// container's TerminationMessagePath/Policy, etc.) into the pod template that
		// component.Render never sets. If hashPodTemplate is not robust to those
		// additions, every reconcile — forever — looks like a config-triggered
		// rollout, because live is never equal to desired again after the first apply.
		By("reconciling to create the operands")
		doReconcile()

		configBefore := testutil.ToFloat64(
			metrics.OperandRollouts.WithLabelValues(apicomponent.ComponentName, metrics.TriggerConfig))
		imageBefore := testutil.ToFloat64(
			metrics.OperandRollouts.WithLabelValues(apicomponent.ComponentName, metrics.TriggerImage))

		By("reconciling twice more with no spec change")
		doReconcile()
		doReconcile()

		Expect(testutil.ToFloat64(
			metrics.OperandRollouts.WithLabelValues(apicomponent.ComponentName, metrics.TriggerConfig))).
			To(Equal(configBefore), "a no-op reconcile must not count a config-triggered rollout")
		Expect(testutil.ToFloat64(
			metrics.OperandRollouts.WithLabelValues(apicomponent.ComponentName, metrics.TriggerImage))).
			To(Equal(imageBefore), "a no-op reconcile must not count an image-triggered rollout")
	})

	It("stamps a config-hash on the Deployment and rolls it when a referenced secret rotates", func() {
		By("creating the referenced database secret")
		dbSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: testDBSecretName, Namespace: operatorNamespace},
			Data: map[string][]byte{
				apicomponent.SecretKeyDBHost:     []byte("db.example.com"),
				apicomponent.SecretKeyDBPort:     []byte("5432"),
				apicomponent.SecretKeyDBName:     []byte("hyperfleet"),
				apicomponent.SecretKeyDBUser:     []byte("hyperfleet"),
				apicomponent.SecretKeyDBPassword: []byte("original"),
			},
		}
		Expect(k8sClient.Create(ctx, dbSecret)).To(Succeed())
		DeferCleanup(func(ctx context.Context) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, dbSecret))).To(Succeed())
		}, ctx)

		By("reconciling and reading the stamped hash")
		doReconcile()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), dep)).To(Succeed())
		firstHash := dep.Spec.Template.Annotations[configHashAnnotation]
		Expect(firstHash).NotTo(BeEmpty())

		By("reconciling again with no change: the hash (and pod template) is stable")
		doReconcile()
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), dep)).To(Succeed())
		Expect(dep.Spec.Template.Annotations[configHashAnnotation]).To(Equal(firstHash))

		By("rotating the secret value and reconciling: the hash changes")
		Expect(k8sClient.Get(ctx, operandKey(testDBSecretName), dbSecret)).To(Succeed())
		dbSecret.Data[apicomponent.SecretKeyDBPassword] = []byte("rotated")
		Expect(k8sClient.Update(ctx, dbSecret)).To(Succeed())

		doReconcile()
		Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), dep)).To(Succeed())
		Expect(dep.Spec.Template.Annotations[configHashAnnotation]).NotTo(Equal(firstHash))
	})

	It("records observability metrics for the reconcile and its operands", func() {
		By("reconciling to create the operands")
		doReconcile()

		By("publishing the applied-config digest as a single info series")
		// SetAppliedConfigHash resets before setting, so exactly one series exists
		// regardless of how many times the suite has reconciled.
		Expect(testutil.CollectAndCount(metrics.AppliedConfig)).To(Equal(1))

		By("publishing operand readiness for the api component")
		// envtest is apiserver + etcd only: no deployment controller runs, so the
		// operand never reports Available. The gauge must still be published, at 0.
		Expect(testutil.ToFloat64(
			metrics.OperandReady.WithLabelValues(apicomponent.ComponentName))).To(Equal(0.0))

		By("counting a create-triggered rollout for the api operand")
		// The Deployment did not exist before this reconcile (BeforeEach starts
		// clean), so the reconcile records at least one create rollout.
		Expect(testutil.ToFloat64(
			metrics.OperandRollouts.WithLabelValues(apicomponent.ComponentName, metrics.TriggerCreate))).
			To(BeNumerically(">=", 1))
	})

	It("returns without error when the CR is absent (deletion path)", func() {
		By("deleting the singleton before it is reconciled")
		deleteSingletonAndWait(ctx)

		By("reconciling a now-absent CR")
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: typeNamespacedName})
		Expect(err).NotTo(HaveOccurred())
	})

	// Status-condition transition matrix (HYPERFLEET-1409). envtest is apiserver +
	// etcd only — there is no Deployment controller, so nothing ever auto-populates
	// a Deployment's .status. Each scenario below patches the Deployment's status
	// subresource directly to simulate what the real Deployment controller would
	// have written, then reconciles again and asserts the CR's rolled-up status.

	// conditionByType is defined package-level in hyperfleetconfig_status_test.go.

	// getCR re-fetches the singleton's current state.
	getCR := func() *hyperfleetv1alpha1.HyperFleetConfig {
		GinkgoHelper()
		cr := &hyperfleetv1alpha1.HyperFleetConfig{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, cr)).To(Succeed())
		return cr
	}

	// patchDeploymentStatus fetches a named Deployment and overwrites its status
	// subresource, simulating what the built-in Deployment controller would write.
	patchDeploymentStatus := func(name string, mutate func(*appsv1.Deployment)) {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, operandKey(name), dep)).To(Succeed())
		mutate(dep)
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	}

	// markAllDeploymentsReady patches every component Deployment as ready, so the
	// rolled-up Available condition becomes True.
	markAllDeploymentsReady := func() {
		GinkgoHelper()
		ready := func(dep *appsv1.Deployment) {
			dep.Status.Replicas = 1
			dep.Status.AvailableReplicas = 1
			dep.Status.ReadyReplicas = 1
			dep.Status.UpdatedReplicas = 1
			dep.Status.ObservedGeneration = dep.Generation
		}
		patchDeploymentStatus(apicomponent.ResourceName, ready)
		for _, rt := range sentinelResourceTypes {
			patchDeploymentStatus(sentinelcomponent.ResourceName(rt), ready)
		}
	}

	// createReferencedSecrets creates every Secret the fixture CR (validHyperFleetConfig)
	// references for active components — the API database Secret and broker
	// credential Secret — so scenarios about Deployment/rollout health are not
	// incidentally also Degraded on a missing Secret.
	createReferencedSecrets := func() {
		GinkgoHelper()
		dbSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: testDBSecretName, Namespace: operatorNamespace},
			Data: map[string][]byte{
				apicomponent.SecretKeyDBHost:     []byte("db.example.com"),
				apicomponent.SecretKeyDBPort:     []byte("5432"),
				apicomponent.SecretKeyDBName:     []byte("hyperfleet"),
				apicomponent.SecretKeyDBUser:     []byte("hyperfleet"),
				apicomponent.SecretKeyDBPassword: []byte("password"),
			},
		}
		brokerSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: sentinelcomponent.BrokerSecretName, Namespace: operatorNamespace},
			Data:       map[string][]byte{sentinelcomponent.BrokerSecretKey: []byte("amqp://guest:guest@rabbitmq:5672/")},
		}
		for _, s := range []*corev1.Secret{dbSecret, brokerSecret} {
			Expect(k8sClient.Create(ctx, s)).To(Succeed())
			DeferCleanup(func(ctx context.Context, obj client.Object) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			}, ctx, s)
		}
	}

	It("reads referenced Secret metadata without fetching Secret payloads", func() {
		createReferencedSecrets()
		guard := &metadataGuardClient{Client: k8sClient}
		reconciler.Client = guard
		doReconcile()
		Expect(guard.secretMetadataReads).To(BeNumerically(">", 0))
	})

	It("reports Available=False and Progressing=True on install, before the Deployment is ready", func() {
		By("creating the referenced secrets so Degraded is not also triggered")
		createReferencedSecrets()

		By("reconciling the freshly-created singleton")
		doReconcile()

		cr := getCR()
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionFalse))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonDeploymentUnavailable))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionDegraded).Reason).To(Equal(hyperfleetv1alpha1.ReasonAsExpected))
		Expect(cr.Status.ObservedGeneration).To(Equal(cr.Generation))
	})

	It("reports Available=True and Progressing=False once all Deployments are fully ready", func() {
		createReferencedSecrets()
		cr := getCR()
		cr.Status.Components = []hyperfleetv1alpha1.ComponentConditions{{Name: desirestorecomponent.ResourceName}}
		Expect(k8sClient.Status().Update(ctx, cr)).To(Succeed())
		By("reconciling to create the operands")
		doReconcile()

		By("marking all Deployments fully ready, as the real Deployment controller would")
		markAllDeploymentsReady()

		By("reconciling again and reading the rolled-up status")
		doReconcile()

		cr = getCR()
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionTrue))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonDeploymentAvailable))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionProgressing).Reason).To(Equal(hyperfleetv1alpha1.ReasonRolloutComplete))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
		for _, component := range cr.Status.Components {
			Expect(component.Name).NotTo(Equal(desirestorecomponent.ResourceName))
		}
	})

	It("does not roll when only identityProviders changes (not yet consumed)", func() {
		// identityProviders are validated but not yet consumed by any component,
		// while audience is consumed by Sentinel (projected token audience).
		// Changing identityProviders must not roll anything.
		podHashes := func() (apiHash string, sentinelHashes map[string]string) {
			GinkgoHelper()
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), dep)).To(Succeed())
			apiHash = dep.Spec.Template.Annotations[configHashAnnotation]
			Expect(apiHash).NotTo(BeEmpty())

			sentinelHashes = map[string]string{}
			for _, rt := range sentinelResourceTypes {
				sDep := &appsv1.Deployment{}
				Expect(k8sClient.Get(ctx, operandKey(sentinelcomponent.ResourceName(rt)), sDep)).To(Succeed())
				sentinelHashes[rt] = sDep.Spec.Template.Annotations[configHashAnnotation]
				Expect(sentinelHashes[rt]).NotTo(BeEmpty())
			}
			return apiHash, sentinelHashes
		}
		configMapRVs := func() map[string]string {
			GinkgoHelper()
			rvs := map[string]string{}
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, operandKey(apicomponent.ConfigMapName), cm)).To(Succeed())
			rvs[apicomponent.ConfigMapName] = cm.ResourceVersion
			for _, rt := range sentinelResourceTypes {
				for _, name := range []string{sentinelcomponent.ConfigMapName(rt), sentinelcomponent.BrokerConfigMapName(rt)} {
					Expect(k8sClient.Get(ctx, operandKey(name), cm)).To(Succeed())
					rvs[name] = cm.ResourceVersion
				}
			}
			return rvs
		}
		sentinelTokenAudience := func(rt string) string {
			GinkgoHelper()
			sDep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, operandKey(sentinelcomponent.ResourceName(rt)), sDep)).To(Succeed())
			for _, v := range sDep.Spec.Template.Spec.Volumes {
				if v.Projected != nil {
					for _, src := range v.Projected.Sources {
						if src.ServiceAccountToken != nil {
							return src.ServiceAccountToken.Audience
						}
					}
				}
			}
			return ""
		}

		By("reconciling to stamp the initial hashes")
		doReconcile()
		apiBefore, sentinelsBefore := podHashes()
		rvsBefore := configMapRVs()

		By("changing identityProviders and reconciling")
		cr := getCR()
		cr.Spec.Authentication.IdentityProviders = append(cr.Spec.Authentication.IdentityProviders, hyperfleetv1alpha1.IdentityProvider{
			Issuer: testIssuerURL + "-extra",
			TenantDimensions: map[string]hyperfleetv1alpha1.TenantDimensionSource{
				testTenancyOCID: {Claim: testTenancyOCID},
			},
		})
		Expect(k8sClient.Update(ctx, cr)).To(Succeed())
		doReconcile()

		By("verifying nothing rolled because identityProviders are not yet rendered")
		apiAfter, sentinelsAfter := podHashes()
		rvsAfter := configMapRVs()
		Expect(apiAfter).To(Equal(apiBefore), "identityProviders are not yet consumed so API must not roll")
		Expect(sentinelsAfter).To(Equal(sentinelsBefore), "no sentinel config changed, so none may roll")
		for name, rv := range rvsBefore {
			Expect(rvsAfter[name]).To(Equal(rv), "ConfigMap %q is unaffected and must not be rewritten", name)
		}

		By("changing audience and reconciling: sentinel token audience updates")
		cr = getCR()
		cr.Spec.Authentication.Audience = testAudience + "-changed"
		Expect(k8sClient.Update(ctx, cr)).To(Succeed())
		doReconcile()
		for _, rt := range sentinelResourceTypes {
			Expect(sentinelTokenAudience(rt)).To(Equal(testAudience+"-changed"), "audience change must update Sentinel token volume for %q", rt)
		}

		By("reconciling with nothing changed: nothing rolls")
		doReconcile()
		apiFinal, sentinelsFinal := podHashes()
		Expect(apiFinal).To(Equal(apiAfter))
		Expect(sentinelsFinal).To(Equal(sentinelsAfter))
	})

	It("rolls only the components that reference a rotated secret", func() {
		By("creating the API database secret and the sentinel broker secret")
		dbSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: testDBSecretName, Namespace: operatorNamespace},
			Data: map[string][]byte{
				apicomponent.SecretKeyDBHost:     []byte("db.example.com"),
				apicomponent.SecretKeyDBPort:     []byte("5432"),
				apicomponent.SecretKeyDBName:     []byte("hyperfleet"),
				apicomponent.SecretKeyDBUser:     []byte("hyperfleet"),
				apicomponent.SecretKeyDBPassword: []byte("original"),
			},
		}
		brokerSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: sentinelcomponent.BrokerSecretName, Namespace: operatorNamespace},
			Data:       map[string][]byte{"password": []byte("original")},
		}
		for _, s := range []*corev1.Secret{dbSecret, brokerSecret} {
			Expect(k8sClient.Create(ctx, s)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, s))).To(Succeed())
			}, ctx)
		}

		// podHashes returns the config-hash pod-template annotation of the API
		// Deployment and of every sentinel Deployment, keyed by component.
		podHashes := func() (apiHash string, sentinelHashes map[string]string) {
			GinkgoHelper()
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, operandKey(apicomponent.ResourceName), dep)).To(Succeed())
			apiHash = dep.Spec.Template.Annotations[configHashAnnotation]
			Expect(apiHash).NotTo(BeEmpty())

			sentinelHashes = map[string]string{}
			for _, rt := range sentinelResourceTypes {
				sDep := &appsv1.Deployment{}
				Expect(k8sClient.Get(ctx, operandKey(sentinelcomponent.ResourceName(rt)), sDep)).To(Succeed())
				sentinelHashes[rt] = sDep.Spec.Template.Annotations[configHashAnnotation]
				Expect(sentinelHashes[rt]).NotTo(BeEmpty())
			}
			return apiHash, sentinelHashes
		}

		By("reconciling to stamp the initial hashes")
		doReconcile()
		apiBefore, sentinelsBefore := podHashes()

		By("rotating only the broker secret: every sentinel rolls, the API does not")
		Expect(k8sClient.Get(ctx, operandKey(sentinelcomponent.BrokerSecretName), brokerSecret)).To(Succeed())
		brokerSecret.Data["password"] = []byte("rotated")
		Expect(k8sClient.Update(ctx, brokerSecret)).To(Succeed())

		doReconcile()
		apiAfterBroker, sentinelsAfterBroker := podHashes()
		Expect(apiAfterBroker).To(Equal(apiBefore), "the API does not consume the broker secret")
		for _, rt := range sentinelResourceTypes {
			Expect(sentinelsAfterBroker[rt]).NotTo(Equal(sentinelsBefore[rt]),
				"sentinel %q consumes the broker secret and must roll", rt)
		}

		By("rotating only the database secret: the API rolls, no sentinel does")
		Expect(k8sClient.Get(ctx, operandKey(testDBSecretName), dbSecret)).To(Succeed())
		dbSecret.Data[apicomponent.SecretKeyDBPassword] = []byte("rotated")
		Expect(k8sClient.Update(ctx, dbSecret)).To(Succeed())

		doReconcile()
		apiAfterDB, sentinelsAfterDB := podHashes()
		Expect(apiAfterDB).NotTo(Equal(apiAfterBroker), "the API consumes the database secret and must roll")
		Expect(sentinelsAfterDB).To(Equal(sentinelsAfterBroker), "sentinels do not consume the database secret")

		By("reconciling with nothing rotated: nothing rolls")
		doReconcile()
		apiFinal, sentinelsFinal := podHashes()
		Expect(apiFinal).To(Equal(apiAfterDB))
		Expect(sentinelsFinal).To(Equal(sentinelsAfterDB))
	})

	It("reports Progressing=True while a rollout to a new generation has not completed", func() {
		doReconcile()

		By("marking all Deployments healthy at their current generation")
		markAllDeploymentsReady()
		doReconcile()
		Expect(conditionByType(getCR(), hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))

		By("simulating a lagging rollout: the API Deployment has not caught up to its latest generation")
		patchDeploymentStatus(apicomponent.ResourceName, func(dep *appsv1.Deployment) {
			dep.Status.ObservedGeneration = dep.Generation - 1
		})

		doReconcile()
		cr := getCR()
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionTrue))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionProgressing).Reason).To(Equal(hyperfleetv1alpha1.ReasonRolloutInProgress))
	})

	It("reports Degraded=True and Progressing=False when an operand Deployment exceeds its progress deadline", func() {
		By("creating the referenced secrets so Degraded can only come from the stalled rollout")
		createReferencedSecrets()
		doReconcile()
		markAllDeploymentsReady()
		doReconcile()
		Expect(conditionByType(getCR(), hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))

		By("simulating the Deployment controller giving up on the API and clusters Sentinel rollouts")
		stall := func(dep *appsv1.Deployment) {
			dep.Status.AvailableReplicas = 0
			dep.Status.ReadyReplicas = 0
			dep.Status.Conditions = []appsv1.DeploymentCondition{{
				Type:   appsv1.DeploymentProgressing,
				Status: corev1.ConditionFalse,
				Reason: "ProgressDeadlineExceeded",
			}}
		}
		patchDeploymentStatus(apicomponent.ResourceName, stall)
		patchDeploymentStatus(sentinelcomponent.ResourceName("clusters"), stall)

		doReconcile()
		cr := getCR()
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionTrue))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionDegraded).Reason).To(Equal(hyperfleetv1alpha1.ReasonProgressDeadlineExceeded))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionProgressing).Reason).To(Equal(hyperfleetv1alpha1.ReasonProgressDeadlineExceeded))

		apiProgressing := componentConditionByType(cr, apicomponent.ComponentName, hyperfleetv1alpha1.ConditionProgressing)
		Expect(apiProgressing.Status).To(Equal(metav1.ConditionFalse))
		Expect(apiProgressing.Reason).To(Equal(hyperfleetv1alpha1.ReasonProgressDeadlineExceeded))

		apiDegraded := componentConditionByType(cr, apicomponent.ComponentName, hyperfleetv1alpha1.ConditionDegraded)
		Expect(apiDegraded.Status).To(Equal(metav1.ConditionTrue))
		Expect(apiDegraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonProgressDeadlineExceeded))

		By("verifying only the stalled Sentinel reports Degraded")
		for _, rt := range sentinelResourceTypes {
			sentinelDegraded := componentConditionByType(cr, sentinelcomponent.ComponentName+"-"+rt, hyperfleetv1alpha1.ConditionDegraded)
			if rt == "clusters" {
				Expect(sentinelDegraded.Status).To(Equal(metav1.ConditionTrue), "sentinel %s", rt)
				Expect(sentinelDegraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonProgressDeadlineExceeded), "sentinel %s", rt)
				continue
			}
			Expect(sentinelDegraded.Status).To(Equal(metav1.ConditionFalse), "sentinel %s", rt)
			Expect(sentinelDegraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonAsExpected), "sentinel %s", rt)
		}

		By("simulating both rollouts completing")
		rolledOut := func(dep *appsv1.Deployment) {
			dep.Status.AvailableReplicas = 1
			dep.Status.ReadyReplicas = 1
			dep.Status.Conditions = []appsv1.DeploymentCondition{{
				Type:   appsv1.DeploymentProgressing,
				Status: corev1.ConditionTrue,
				Reason: "NewReplicaSetAvailable",
			}}
		}
		patchDeploymentStatus(apicomponent.ResourceName, rolledOut)
		patchDeploymentStatus(sentinelcomponent.ResourceName("clusters"), rolledOut)

		doReconcile()
		cr = getCR()
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionDegraded).Reason).To(Equal(hyperfleetv1alpha1.ReasonAsExpected))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionProgressing).Reason).To(Equal(hyperfleetv1alpha1.ReasonRolloutComplete))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionTrue))
		for _, name := range []string{apicomponent.ComponentName, sentinelcomponent.ComponentName + "-clusters"} {
			Expect(componentConditionByType(cr, name, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionFalse), "component %s", name)
		}
	})

	It("reports Available=False when the operand Deployment goes down after having been healthy", func() {
		doReconcile()
		markAllDeploymentsReady()
		doReconcile()
		Expect(conditionByType(getCR(), hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionTrue))

		By("simulating the API operand going down")
		patchDeploymentStatus(apicomponent.ResourceName, func(dep *appsv1.Deployment) {
			dep.Status.AvailableReplicas = 0
			dep.Status.ReadyReplicas = 0
		})

		doReconcile()
		cr := getCR()
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionFalse))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionAvailable).Reason).To(Equal(hyperfleetv1alpha1.ReasonDeploymentUnavailable))
	})

	It("reports Available=False naming the Sentinel when only one Sentinel Deployment goes down, and recovers", func() {
		// nodepools is deliberately neither the first nor the API component, so the
		// surfaced message can only come from that Sentinel's own condition.
		const downType = "nodepools"

		doReconcile()
		markAllDeploymentsReady()
		doReconcile()
		Expect(conditionByType(getCR(), hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionTrue))

		By("taking down one Sentinel while the API and the other Sentinels stay healthy")
		patchDeploymentStatus(sentinelcomponent.ResourceName(downType), func(dep *appsv1.Deployment) {
			dep.Status.AvailableReplicas = 0
			dep.Status.ReadyReplicas = 0
		})

		doReconcile()
		available := conditionByType(getCR(), hyperfleetv1alpha1.ConditionAvailable)
		Expect(available.Status).To(Equal(metav1.ConditionFalse))
		Expect(available.Reason).To(Equal(hyperfleetv1alpha1.ReasonDeploymentUnavailable))
		Expect(available.Message).To(ContainSubstring("(" + downType + ")"))

		By("restoring the Sentinel: Available recovers")
		patchDeploymentStatus(sentinelcomponent.ResourceName(downType), func(dep *appsv1.Deployment) {
			dep.Status.AvailableReplicas = 1
			dep.Status.ReadyReplicas = 1
		})

		doReconcile()
		Expect(conditionByType(getCR(), hyperfleetv1alpha1.ConditionAvailable).Status).To(Equal(metav1.ConditionTrue))
	})

	It("updates only the affected Sentinel's status.components entry, leaving other entries and their transition times untouched", func() {
		// status.components is a nested listType=map (keyed by component name)
		// inside a listType=map field on the CR. This spec proves the per-component
		// split end-to-end through the real API server: a change to one operand
		// rewrites only that component's entry, and an unaffected entry — including
		// its LastTransitionTime — round-trips byte-for-byte. A fake client cannot
		// prove this; only the real CRD schema validates the nested map structure.
		const downType = "nodepools"
		const otherType = "clusters"

		By("reconciling until every component reports a stable healthy entry")
		doReconcile()
		markAllDeploymentsReady()
		doReconcile()

		// status.components entries are keyed by the component's Name()
		// ("sentinel-<type>"), not the operand ResourceName.
		entryName := func(resourceType string) string {
			return sentinelcomponent.ComponentName + "-" + resourceType
		}

		// Baseline captured from the API server after the status round-trip.
		apiBefore := componentConditionByType(getCR(), apicomponent.ComponentName, hyperfleetv1alpha1.ConditionAvailable)
		otherBefore := componentConditionByType(getCR(), entryName(otherType), hyperfleetv1alpha1.ConditionAvailable)
		Expect(apiBefore.Status).To(Equal(metav1.ConditionTrue))
		Expect(otherBefore.Status).To(Equal(metav1.ConditionTrue))

		By("taking down one Sentinel Deployment")
		patchDeploymentStatus(sentinelcomponent.ResourceName(downType), func(dep *appsv1.Deployment) {
			dep.Status.AvailableReplicas = 0
			dep.Status.ReadyReplicas = 0
		})

		doReconcile()

		By("asserting the taken-down Sentinel's entry flipped")
		down := componentConditionByType(getCR(), entryName(downType), hyperfleetv1alpha1.ConditionAvailable)
		Expect(down.Status).To(Equal(metav1.ConditionFalse))
		Expect(down.Reason).To(Equal(hyperfleetv1alpha1.ReasonDeploymentUnavailable))

		By("asserting the API entry and its lastTransitionTime are untouched")
		apiAfter := componentConditionByType(getCR(), apicomponent.ComponentName, hyperfleetv1alpha1.ConditionAvailable)
		Expect(apiAfter).To(Equal(apiBefore),
			"the API operand did not change, so its entry — lastTransitionTime included — must round-trip unchanged")

		By("asserting an untouched sibling Sentinel entry is also untouched")
		otherAfter := componentConditionByType(getCR(), entryName(otherType), hyperfleetv1alpha1.ConditionAvailable)
		Expect(otherAfter).To(Equal(otherBefore))
	})

	It("reports Progressing=True naming the Sentinel while only one Sentinel rollout has not completed", func() {
		const laggingType = "nodepools"

		doReconcile()
		markAllDeploymentsReady()
		doReconcile()
		Expect(conditionByType(getCR(), hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))

		By("simulating a lagging rollout on one Sentinel while the API and the other Sentinels are caught up")
		patchDeploymentStatus(sentinelcomponent.ResourceName(laggingType), func(dep *appsv1.Deployment) {
			dep.Status.ObservedGeneration = dep.Generation - 1
		})

		doReconcile()
		progressing := conditionByType(getCR(), hyperfleetv1alpha1.ConditionProgressing)
		Expect(progressing.Status).To(Equal(metav1.ConditionTrue))
		Expect(progressing.Reason).To(Equal(hyperfleetv1alpha1.ReasonRolloutInProgress))
		Expect(progressing.Message).To(ContainSubstring("(" + laggingType + ")"))

		By("catching the Sentinel up: Progressing clears")
		patchDeploymentStatus(sentinelcomponent.ResourceName(laggingType), func(dep *appsv1.Deployment) {
			dep.Status.ObservedGeneration = dep.Generation
		})

		doReconcile()
		Expect(conditionByType(getCR(), hyperfleetv1alpha1.ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))
	})

	It("reports Degraded=True when a referenced Secret is missing", func() {
		By("reconciling without creating the fixture's referenced secrets")
		doReconcile()

		cr := getCR()
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionDegraded).Status).To(Equal(metav1.ConditionTrue))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionDegraded).Reason).To(Equal(hyperfleetv1alpha1.ReasonReferencedSecretMissing))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionDegraded).Message).To(ContainSubstring("database"))
		Expect(conditionByType(cr, hyperfleetv1alpha1.ConditionDegraded).Message).To(ContainSubstring("broker"))
	})

	It("lists missing secrets in sorted, deduplicated order in the Degraded message", func() {
		const prefix = "referenced secret(s) missing in the operator's namespace: "

		// The expected result verifies sorting across components and deduplication
		// of the broker Secret referenced by multiple Sentinels.

		By("reconciling with none of the referenced secrets present")
		doReconcile()
		degraded := conditionByType(getCR(), hyperfleetv1alpha1.ConditionDegraded)
		Expect(degraded.Reason).To(Equal(hyperfleetv1alpha1.ReasonReferencedSecretMissing))
		Expect(degraded.Message).To(Equal(prefix + "broker, database"))

		By("reconciling again: the message is identical, not reshuffled")
		doReconcile()
		Expect(conditionByType(getCR(), hyperfleetv1alpha1.ConditionDegraded).Message).To(Equal(degraded.Message))

		By("creating the broker secret: it drops out and the remaining names stay sorted")
		brokerSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: sentinelcomponent.BrokerSecretName, Namespace: operatorNamespace},
			Data:       map[string][]byte{"password": []byte("x")},
		}
		Expect(k8sClient.Create(ctx, brokerSecret)).To(Succeed())
		DeferCleanup(func(ctx context.Context) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, brokerSecret))).To(Succeed())
		}, ctx)

		doReconcile()
		Expect(conditionByType(getCR(), hyperfleetv1alpha1.ConditionDegraded).Message).
			To(Equal(prefix + "database"))
	})

	It("does not bump lastTransitionTime on a no-op reconcile", func() {
		By("reconciling once to establish a baseline status")
		doReconcile()
		firstTransition := conditionByType(getCR(), hyperfleetv1alpha1.ConditionAvailable).LastTransitionTime

		By("reconciling again with no state change")
		doReconcile()

		Expect(conditionByType(getCR(), hyperfleetv1alpha1.ConditionAvailable).LastTransitionTime).To(Equal(firstTransition))
	})

	It("returns a wrapped error when the operand namespace is absent", func() {
		// The reconciler wraps apply failures as "apply component %q: %w". Point it
		// at a namespace that does not exist so the first apply (the ServiceAccount)
		// is rejected by the NamespaceLifecycle admission plugin, and assert the
		// wrapping contract holds. The singleton from BeforeEach is required so
		// Reconcile reaches the apply step; no operands are created in the bogus
		// namespace, so no extra cleanup is needed.
		By("reconciling with an operator namespace that does not exist")
		badReconciler := &HyperFleetConfigReconciler{
			Client:            k8sClient,
			Scheme:            k8sClient.Scheme(),
			OperatorNamespace: "does-not-exist",
			APIReader:         k8sClient,
			APIImage:          apiImage,
			SentinelImage:     sentinelImage,
			BrokerInfo:        &sentinelcomponent.BrokerInfo{Type: sentinelcomponent.BrokerTypeRabbitMQ},
		}

		// The Deployment among the rendered objects would detect as a create-triggered
		// rollout, but the apply above fails before anything is persisted. The rollout
		// counter must not advance for a rollout that never happened — otherwise a
		// reconcile retried on every failed apply would keep double-counting it.
		before := testutil.ToFloat64(
			metrics.OperandRollouts.WithLabelValues(apicomponent.ComponentName, metrics.TriggerCreate))

		_, err := badReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: typeNamespacedName})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("apply component"))

		By("not counting a rollout for the failed apply")
		Expect(testutil.ToFloat64(
			metrics.OperandRollouts.WithLabelValues(apicomponent.ComponentName, metrics.TriggerCreate))).
			To(Equal(before))
	})
})

// appliedConfigHash returns the hash label of the single series the
// applied-config gauge currently holds.
func appliedConfigHash() string {
	ch := make(chan prometheus.Metric, 1)
	metrics.AppliedConfig.Collect(ch)
	m := <-ch
	dtoMetric := &dto.Metric{}
	if err := m.Write(dtoMetric); err != nil {
		panic(err)
	}
	labels := dtoMetric.GetLabel()
	for _, l := range labels {
		if l.GetName() == "hash" {
			return l.GetValue()
		}
	}
	Fail(fmt.Sprintf("applied-config gauge has no hash label: %v", labels))
	return ""
}
