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

//nolint:goconst // Specs repeat fixture names to keep the simulated controllers readable.
package controller

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/bundle"
	apicomponent "github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/api"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/gateway"
	sentinelcomponent "github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/sentinel"
)

// envtest runs no gateway controllers, so this spec writes the status and the
// Secrets that Envoy Gateway, Authorino, cert-manager and the Deployment
// controller would write.
var _ = Describe("Published gateway route", Ordered, func() {
	const ns = "hyperfleet-system"
	var (
		ctx        = context.Background()
		cr         *hyperfleetv1alpha1.HyperFleetConfig
		reconciler *HyperFleetConfigReconciler
		operands   gateway.Operands
		cleanup    []client.Object
	)

	create := func(obj client.Object) {
		GinkgoHelper()
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, obj))).To(Succeed())
		cleanup = append(cleanup, obj)
	}
	condition := func(obj client.Object, name string) string {
		return fmt.Sprintf(`{"type":%q,"status":"True","reason":"Test","message":"","lastTransitionTime":"2026-01-01T00:00:00Z","observedGeneration":%d}`,
			name, obj.GetGeneration())
	}
	live := func(obj client.Object) *unstructured.Unstructured {
		GinkgoHelper()
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), u)).To(Succeed())
		return u
	}
	setStatus := func(obj *unstructured.Unstructured, status string) {
		GinkgoHelper()
		var value map[string]any
		Expect(json.Unmarshal([]byte(status), &value)).To(Succeed())
		obj.Object[statusField] = value
		Expect(k8sClient.Status().Update(ctx, obj)).To(Succeed())
	}
	attach := func(policy, target client.Object, field, refField string) {
		GinkgoHelper()
		u, gvk := live(policy), target.GetObjectKind().GroupVersionKind()
		setStatus(u, fmt.Sprintf(`{%q:[{"controllerName":%q,%q:{"group":%q,"kind":%q,"namespace":%q,"name":%q,"sectionName":"https"},"conditions":[%s,%s]}]}`,
			field, gateway.ControllerName, refField, gvk.Group, gvk.Kind, ns, target.GetName(),
			condition(u, "Accepted"), condition(u, "ResolvedRefs")))
	}
	accept := func(obj client.Object) {
		GinkgoHelper()
		u := live(obj)
		setStatus(u, `{"conditions":[`+condition(u, "Accepted")+`]}`)
	}
	// setAvailable reports a finished rollout, or one that still runs an old replica.
	setAvailable := func(namespace, name string, rolledOut bool) {
		GinkgoHelper()
		d := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, d)).To(Succeed())
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: *d.Spec.Replicas,
			UpdatedReplicas: *d.Spec.Replicas, AvailableReplicas: *d.Spec.Replicas, ReadyReplicas: *d.Spec.Replicas}
		if !rolledOut {
			d.Status.Replicas++
		}
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
	}
	reconcile := func() {
		GinkgoHelper()
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cr.Name}})
		Expect(err).NotTo(HaveOccurred())
	}
	routeUID := func() types.UID {
		GinkgoHelper()
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(operands.Route.GetObjectKind().GroupVersionKind())
		Expect(client.IgnoreNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(operands.Route), u))).To(Succeed())
		return u.GetUID()
	}

	BeforeAll(func() {
		createNamespace := func(name string) {
			GinkgoHelper()
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))).To(Succeed())
		}
		createNamespace(ns)
		class := &unstructured.Unstructured{Object: map[string]any{}}
		Expect(unstructured.SetNestedField(class.Object, gateway.ControllerName, registrationSpecField, "controllerName")).To(Succeed())
		class.SetGroupVersionKind(schema.FromAPIVersionAndKind(gatewayAPI, gatewayClassKind))
		class.SetName(gateway.ClassName)
		create(class)
		class = live(class)
		setStatus(class, `{"conditions":[`+condition(class, "Accepted")+`]}`)
		for _, key := range gatewayPrerequisites {
			createNamespace(key.Namespace)
			labels := map[string]string{"app": key.Name}
			create(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "example.com/c:test"}}}}}})
			setAvailable(key.Namespace, key.Name, true)
		}

		ca, caKey, caPEM := certificate(GinkgoTB(), nil, nil, "")
		_, leafKey, leafPEM := certificate(GinkgoTB(), ca, caKey, gateway.APIHostname(apicomponent.ResourceName, ns))
		keyDER, err := x509.MarshalECPrivateKey(leafKey)
		Expect(err).NotTo(HaveOccurred())
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
		webhook := admissionv1.WebhookClientConfig{CABundle: caPEM, URL: new("https://127.0.0.1:1")}
		none, ignore := admissionv1.SideEffectClassNone, admissionv1.Ignore
		for _, name := range []string{certWebhook, "envoy-gateway-topology-injector.envoy-gateway-system"} {
			create(&admissionv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: name},
				Webhooks: []admissionv1.MutatingWebhook{{Name: "test.example.com", ClientConfig: webhook, SideEffects: &none,
					FailurePolicy: &ignore, AdmissionReviewVersions: []string{"v1"}}}})
		}
		create(&admissionv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: certWebhook},
			Webhooks: []admissionv1.ValidatingWebhook{{Name: "test.example.com", ClientConfig: webhook, SideEffects: &none,
				FailurePolicy: &ignore, AdmissionReviewVersions: []string{"v1"}}}})

		cr = validHyperFleetConfig()
		cr.Spec.Gateway = &hyperfleetv1alpha1.GatewaySpec{Enabled: true}
		Expect(k8sClient.Create(ctx, cr)).To(Succeed())
		reconciler = &HyperFleetConfigReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: k8sClient.Scheme(),
			OperatorNamespace: ns, APIImage: "example.com/api:test", SentinelImage: "example.com/sentinel:test",
			BrokerInfo:        &sentinelcomponent.BrokerInfo{Type: sentinelcomponent.BrokerTypeRabbitMQ},
			GatewayWatchTypes: []client.Object{&unstructured.Unstructured{}}}
		c, err := bundle.GeneralGateway(cr.Spec.Bundle, ns)
		Expect(err).NotTo(HaveOccurred())
		operands, err = c.Render(cr)
		Expect(err).NotTo(HaveOccurred())

		By("issuing the certificates")
		reconcile()
		for _, obj := range operands.Certificates {
			u := live(obj)
			setStatus(u, `{"conditions":[`+condition(u, "Ready")+`]}`)
			if u.GetKind() != certKind {
				continue
			}
			data := map[string][]byte{corev1.TLSCertKey: leafPEM, corev1.TLSPrivateKeyKey: keyPEM}
			if u.GetName() == gateway.CAName {
				data[corev1.TLSCertKey] = caPEM
			}
			create(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: u.GetName(), OwnerReferences: []metav1.OwnerReference{
				{APIVersion: u.GetAPIVersion(), Kind: certKind, Name: u.GetName(), UID: u.GetUID()}}},
				Type: corev1.SecretTypeTLS, Data: data})
		}

		By("attaching authorization")
		reconcile()
		auth := live(operands.AuthConfig)
		hosts, _, err := unstructured.NestedStringSlice(auth.Object, registrationSpecField, "hosts")
		Expect(err).NotTo(HaveOccurred())
		setStatus(auth, fmt.Sprintf(`{"conditions":[%s,%s],"summary":{"ready":true,"hostsReady":["%s"],"numHostsReady":"2/2","numIdentitySources":1,`+
			`"numMetadataSources":0,"numAuthorizationPolicies":1,"numResponseItems":1,"festivalWristbandEnabled":true}}`,
			condition(auth, "Ready"), condition(auth, "Available"), strings.Join(hosts, `","`)))
		proxy := live(operands.Proxy[1])
		setStatus(proxy, `{"conditions":[`+condition(proxy, "Programmed")+`]}`)
		for _, policy := range operands.AccessPolicies {
			attach(policy, operands.Proxy[1], "ancestors", "ancestorRef")
		}
		accept(operands.AuthorizationBackend)

		By("rolling out the API on HTTPS and publishing the route")
		reconcile()
		Expect(routeUID()).To(BeEmpty(), "the route must wait for the first HTTPS rollout")
		setAvailable(ns, apicomponent.ResourceName, true)
		reconcile()
		Expect(routeUID()).NotTo(BeEmpty())
		attach(operands.Route, operands.Proxy[1], "parents", "parentRef")
		accept(operands.APIBackend)
		reconcile()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cr), cr)).To(Succeed())
		Expect(cr.Status.ObservedGeneration).To(Equal(cr.Generation))
	})

	AfterAll(func() {
		deleteSingletonAndWait(ctx)
		deleteOperands(ctx, ns)
		groups := append([]client.Object{gatewayCAConfigMap(cr.Name, ns, ""), gatewaySigningSecret(ns), operands.Route,
			operands.AuthConfig, operands.Authorino, operands.AuthorizationBackend, operands.APIBackend}, operands.Proxy...)
		groups = append(append(append(groups, operands.AccessPolicies...), operands.Certificates...), cleanup...)
		for _, obj := range groups {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		}
	})

	It("survives an API rollout", func() {
		published := routeUID()
		setAvailable(ns, apicomponent.ResourceName, false)
		reconcile()
		Expect(routeUID()).To(Equal(published))
		setAvailable(ns, apicomponent.ResourceName, true)
		reconcile()
		Expect(routeUID()).To(Equal(published))
	})

	It("survives a restart of a shared controller", func() {
		published := routeUID()
		setAvailable(certManager, "cert-manager-cainjector", false)
		reconcile()
		Expect(routeUID()).To(Equal(published))
		setAvailable(certManager, "cert-manager-cainjector", true)
		reconcile()
		Expect(routeUID()).To(Equal(published))
	})

	It("is withdrawn when a spec change cannot reach the gateway", func() {
		Expect(routeUID()).NotTo(BeEmpty())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cr), cr)).To(Succeed())
		cr.Spec.Gateway.PublicHostname = "api.example.com"
		Expect(k8sClient.Update(ctx, cr)).To(Succeed())
		setAvailable(certManager, "cert-manager-cainjector", false)
		reconcile()
		Expect(routeUID()).To(BeEmpty())
	})
})
