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
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/apply"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/bundle"
	apicomponent "github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/api"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/gateway"
)

const (
	gatewayRetry     = 5 * time.Second
	gatewayRefresh   = time.Minute
	certManager      = "cert-manager"
	certWebhook      = "cert-manager-webhook"
	gatewayClassKind = "GatewayClass"
)

type gatewayState struct {
	readyForAPITLS bool
	ready, pending bool
	// routePresent marks a disable-path state where the owned HTTPRoute still
	// exists after its deletion was issued: the component render must not
	// restore the base API transport while the route still forwards to it.
	routePresent bool
	message      string
}

// Gateway image override environment names, shared by validation and startup.
const (
	gatewayAuthorinoImageEnv = "RELATED_IMAGE_HYPERFLEET_GATEWAY_AUTHORINO"
	gatewayEnvoyImageEnv     = "RELATED_IMAGE_HYPERFLEET_GATEWAY_ENVOY"
)

// ValidateGatewayImageOverrides enforces the gateway image contract for
// runtime overrides: every nonempty override must be a registry-qualified
// SHA-256 digest reference. Plain-manifest installs have no bundle validator,
// so a tag-only or unqualified reference forwarded to make deploy or the
// manager would silently weaken the digest-pin criterion. Mirrored digest
// references remain valid.
func ValidateGatewayImageOverrides(authorinoImage, envoyImage string) error {
	for _, override := range []struct{ name, image string }{
		{gatewayAuthorinoImageEnv, authorinoImage},
		{gatewayEnvoyImageEnv, envoyImage},
	} {
		if override.image == "" {
			continue
		}
		if !digestImageReference.MatchString(override.image) {
			return fmt.Errorf("%s must be a registry-qualified image@sha256:<digest> reference, got %q; set HYPERFLEET_GATEWAY_ALLOW_UNPINNED_IMAGES=true only for local development", override.name, override.image)
		}
	}
	return nil
}

// digestImageReference accepts a fully qualified repository in a registry
// (multi-label DNS host or localhost, each optionally with a port, or a
// single-label host only with a port, as a mirror may use) pinned by a
// lowercase SHA-256 digest. Host labels and path segments start and end
// alphanumeric, with '.', at most doubled '_', or '-' separators only between
// them, matching the distribution reference grammar.
var digestImageReference = regexp.MustCompile(`^((localhost|[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+)(:[0-9]+)?|[a-z0-9]([a-z0-9-]*[a-z0-9])?:[0-9]+)(/[a-z0-9]+((\.|_{1,2}|-+)[a-z0-9]+)*)+@sha256:[a-f0-9]{64}$`)

func gatewayPending(message string) gatewayState {
	return gatewayState{pending: true, message: message}
}

func gatewayAPIPending(message string) gatewayState {
	return gatewayState{readyForAPITLS: true, pending: true, message: message}
}

func gatewayRoutePending(message string) gatewayState {
	return gatewayState{pending: true, routePresent: true, message: message}
}

func (r *HyperFleetConfigReconciler) reconcileGateway(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig) (gatewayState, error) {
	if !cr.Spec.GatewayEnabled() && cr.Spec.Bundle != hyperfleetv1alpha1.BundleCloudCAPI {
		return gatewayState{}, nil
	}
	c, err := bundle.GeneralGateway(cr.Spec.Bundle, r.OperatorNamespace)
	if err != nil {
		return gatewayState{}, err
	}
	c.AuthorinoImage, c.EnvoyImage = r.GatewayAuthorinoImage, r.GatewayEnvoyImage
	if !cr.Spec.GatewayEnabled() {
		// Cleanup must not depend on the complete watch set: pruning goes
		// through the APIs that are still served, so a prerequisite API
		// removed after startup cannot keep the removable operands behind.
		return r.pruneGatewayRouting(ctx, cr, c.Identities(cr.Name))
	}
	if len(r.GatewayWatchTypes) == 0 {
		return gatewayPending("Run the gateway-capable setup and restart the manager if necessary"), nil
	}
	return r.reconcileEnabledGateway(ctx, cr, c)
}

// withdrawRoute reports whether an incomplete or failed reconciliation must
// withdraw a previously published route. A resource-version conflict means the
// live object changed after the verified read, not that trust or readiness was
// lost; the requeue re-verifies and re-applies while the last verified route
// keeps serving.
func withdrawRoute(keep bool, err error) bool {
	if keep && err == nil {
		return false
	}
	var status *apierrors.StatusError
	if err != nil && errors.As(err, &status) && apierrors.IsConflict(status) {
		return false
	}
	return true
}

func (r *HyperFleetConfigReconciler) reconcileEnabledGateway(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig, c gateway.Component) (_ gatewayState, err error) {
	var route client.Object
	// Once route publication starts, let route status converge. Before that,
	// any failure or lost trust must withdraw a previously published route.
	// A rollout is neither: the proxy and the old API pods keep serving.
	var keepRoute bool
	defer func() {
		if !withdrawRoute(keepRoute, err) {
			return
		}
		if route == nil {
			route = c.Identities(cr.Name).Route
		}
		_, deleteErr := apply.DeleteOwnedObject(ctx, r.Client, r.APIReader, cr, route)
		err = errors.Join(err, deleteErr)
	}()
	if ready, err := r.gatewayPrerequisitesReady(ctx); err != nil || !ready {
		// An unapplied spec change may revoke access, so it still withdraws the route.
		keepRoute = cr.Status.ObservedGeneration == cr.Generation
		return gatewayPending("Gateway prerequisites are not ready; check the gateway setup"), err
	}
	o, err := c.Render(cr)
	if err != nil {
		return gatewayState{}, err
	}
	route = o.Route
	if state, err := r.prepareGatewayTLS(ctx, cr, o); state.pending || err != nil {
		return state, err
	}
	if err := r.ensureGatewaySigner(ctx, cr); err != nil {
		return gatewayState{}, err
	}
	// Configure backend trust before an access policy can select Authorino,
	// and configure all access policies before publishing the API route.
	for _, group := range [][]client.Object{{o.Authorino, o.AuthConfig, o.AuthorizationBackend, o.APIBackend}, o.AccessPolicies, o.Proxy} {
		for _, obj := range group {
			if err := r.applyGatewayObject(ctx, cr, obj); err != nil {
				return gatewayState{}, err
			}
		}
	}
	if state := gatewayAuthorizationState(o); state.pending {
		return state, nil
	}
	// Preparation is complete. The controller can now switch the API to TLS,
	// but must not switch Sentinel until the route and backend trust attach.
	if https, current, err := r.gatewayAPIRollout(ctx, cr); !https || !current || err != nil {
		keepRoute = https
		return gatewayAPIPending("Waiting for the API HTTPS rollout"), err
	}
	keepRoute = true
	if err := r.applyGatewayObject(ctx, cr, o.Route); err != nil {
		return gatewayState{}, err
	}
	// Envoy Gateway reports Backend status only after a route references it.
	// Prior to attachment, verify the actual serving certificate and CA
	// locally, and require the API to be HTTPS-only.
	if !attachedTo(o.Proxy[1], "https", o.Route, "parents", "parentRef", "Accepted", "ResolvedRefs") ||
		!currentCondition(o.APIBackend.(*unstructured.Unstructured), "Accepted") {
		return gatewayAPIPending("Waiting for the HTTPS API route"), nil
	}
	return gatewayState{readyForAPITLS: true, ready: true}, nil
}

func gatewayAuthorizationState(o gateway.Operands) gatewayState {
	if !authConfigReady(o.AuthConfig) {
		return gatewayPending("Waiting for Authorino to reconcile all gateway hosts")
	}
	if !currentCondition(o.Proxy[1].(*unstructured.Unstructured), "Programmed") {
		return gatewayPending("Waiting for the HTTPS Gateway to be programmed")
	}
	for _, p := range o.AccessPolicies {
		if !attachedTo(o.Proxy[1], "https", p, "ancestors", "ancestorRef", "Accepted") {
			return gatewayPending(fmt.Sprintf("Waiting for %s attachment", p.GetObjectKind().GroupVersionKind().Kind))
		}
	}
	if !currentCondition(o.AuthorizationBackend.(*unstructured.Unstructured), "Accepted") {
		return gatewayPending("Waiting for verified TLS to Authorino")
	}
	return gatewayState{}
}

func (r *HyperFleetConfigReconciler) applyGatewayObject(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig, obj client.Object) error {
	return apply.OwnedObject(ctx, r.Client, r.APIReader, cr, r.Scheme, obj)
}

// pruneGatewayRouting withdraws the route and removes the gateway's control
// objects. The route is removed first and reported distinctly: the component
// render must not restore the base API transport while the route still
// forwards to it. The generated TLS material is deliberately left in place:
// the API and Sentinel pod templates still reference it until the base render
// replaces them, and pruneGatewayMaterial completes the removal afterwards.
func (r *HyperFleetConfigReconciler) pruneGatewayRouting(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig, o gateway.Operands) (gatewayState, error) {
	pending, errs := r.deleteGatewayGroup(ctx, cr, []client.Object{o.Route})
	if errs != nil {
		return gatewayPending("Removing gateway operands"), errs
	}
	if pending {
		return gatewayRoutePending("Removing the gateway API route"), nil
	}
	for _, group := range [][]client.Object{
		{o.AuthConfig}, {o.Authorino},
		append(append([]client.Object{o.AuthorizationBackend, o.APIBackend}, o.AccessPolicies...), o.Proxy...),
	} {
		pending, errs := r.deleteGatewayGroup(ctx, cr, group)
		if pending || errs != nil {
			return gatewayPending("Removing gateway operands"), errs
		}
	}
	return gatewayState{}, nil
}

// pruneGatewayMaterial removes the generated certificates, the public CA
// ConfigMap, and the signing Secret. It runs only after the base render has
// replaced the API and Sentinel templates, so no replacement workload still
// requires the material it deletes; running pods keep already-mounted volumes.
func (r *HyperFleetConfigReconciler) pruneGatewayMaterial(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig) (gatewayState, error) {
	c, err := bundle.GeneralGateway(cr.Spec.Bundle, r.OperatorNamespace)
	if err != nil {
		return gatewayState{}, err
	}
	c.AuthorinoImage, c.EnvoyImage = r.GatewayAuthorinoImage, r.GatewayEnvoyImage
	o := c.Identities(cr.Name)
	for _, group := range [][]client.Object{
		o.Certificates, {gatewayCAConfigMap(cr.Name, r.OperatorNamespace, ""), gatewaySigningSecret(r.OperatorNamespace)},
	} {
		pending, errs := r.deleteGatewayGroup(ctx, cr, group)
		if pending || errs != nil {
			return gatewayPending("Removing gateway key material"), errs
		}
	}
	return gatewayState{}, nil
}

func (r *HyperFleetConfigReconciler) deleteGatewayGroup(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig, group []client.Object) (pending bool, errs error) {
	for _, obj := range group {
		deleted, err := apply.DeleteOwnedObject(ctx, r.Client, r.APIReader, cr, obj)
		pending = pending || deleted
		if !errors.Is(err, apply.ErrForeignOwner) {
			errs = errors.Join(errs, err)
		}
	}
	return pending, errs
}

func authConfigReady(obj client.Object) bool {
	u := obj.(*unstructured.Unstructured)
	// Missing or unreadable conditions or hosts fail the checks below.
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	hosts, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "hosts")
	linked, _, _ := unstructured.NestedStringSlice(u.Object, "status", "summary", "hostsReady")
	// v0.28 does not report observedGeneration or reliably advance timestamps
	// for provider-only edits. Check both conditions and all current hosts;
	// do not claim generation freshness that Authorino doesn't expose.
	slices.Sort(hosts)
	slices.Sort(linked)
	return len(hosts) > 0 && slices.Equal(hosts, linked) &&
		conditionTrue(conditions, "Ready", 0) && conditionTrue(conditions, "Available", 0)
}

func currentCondition(obj *unstructured.Unstructured, name string) bool {
	// Missing or unreadable conditions cannot match.
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	return conditionTrue(conditions, name, obj.GetGeneration())
}

func conditionTrue(conditions []any, name string, generation int64) bool {
	for _, raw := range conditions {
		c, _ := raw.(map[string]any)
		observed, _, err := unstructured.NestedInt64(c, "observedGeneration")
		if c["type"] == name && c["status"] == string(metav1.ConditionTrue) &&
			(generation == 0 || (err == nil && generation == observed)) {
			return true
		}
	}
	return false
}

func attachedTo(target client.Object, section string, policy client.Object, field, refField string, names ...string) bool {
	obj := policy.(*unstructured.Unstructured)
	// Missing or unreadable attachment data cannot match the target and conditions.
	parents, _, _ := unstructured.NestedSlice(obj.Object, "status", field)
	gvk := target.GetObjectKind().GroupVersionKind()
	for _, raw := range parents {
		p, _ := raw.(map[string]any)
		controller, _, _ := unstructured.NestedString(p, "controllerName")
		ref, _, _ := unstructured.NestedMap(p, refField)
		if controller != gateway.ControllerName || ref["name"] != target.GetName() ||
			ref["kind"] != gvk.Kind || ref["group"] != gvk.Group ||
			(section != "" && ref["sectionName"] != section) ||
			(ref["namespace"] != nil && ref["namespace"] != target.GetNamespace()) {
			continue
		}
		conds, _, _ := unstructured.NestedSlice(p, "conditions")
		ready := true
		for _, name := range names {
			ready = ready && conditionTrue(conds, name, obj.GetGeneration())
		}
		if ready {
			return true
		}
	}
	return false
}

var gatewayPrerequisites = []client.ObjectKey{
	{Namespace: "envoy-gateway-system", Name: "envoy-gateway"}, {Namespace: "authorino-operator", Name: "authorino-operator"},
	{Namespace: certManager, Name: certManager}, {Namespace: certManager, Name: "cert-manager-cainjector"},
	{Namespace: certManager, Name: certWebhook},
}

func (r *HyperFleetConfigReconciler) gatewayPrerequisitesReady(ctx context.Context) (bool, error) {
	class := &unstructured.Unstructured{}
	class.SetGroupVersionKind(schema.FromAPIVersionAndKind(gatewayAPI, gatewayClassKind))
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: gateway.ClassName}, class); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	controller, _, err := unstructured.NestedString(class.Object, "spec", "controllerName")
	if err != nil || controller != gateway.ControllerName || !currentCondition(class, "Accepted") {
		return false, nil
	}
	for _, key := range gatewayPrerequisites {
		var deployment appsv1.Deployment
		if err := r.APIReader.Get(ctx, key, &deployment); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if !deploymentCurrent(&deployment) {
			return false, nil
		}
	}
	for _, name := range []string{certWebhook, "envoy-gateway-topology-injector.envoy-gateway-system"} {
		var obj admissionv1.MutatingWebhookConfiguration
		if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, &obj); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if len(obj.Webhooks) == 0 || slices.ContainsFunc(obj.Webhooks, func(w admissionv1.MutatingWebhook) bool { return len(w.ClientConfig.CABundle) == 0 }) {
			return false, nil
		}
	}
	var obj admissionv1.ValidatingWebhookConfiguration
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: certWebhook}, &obj); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return len(obj.Webhooks) != 0 && !slices.ContainsFunc(obj.Webhooks, func(w admissionv1.ValidatingWebhook) bool { return len(w.ClientConfig.CABundle) == 0 }), nil
}

func deploymentCurrent(d *appsv1.Deployment) bool {
	return d.Status.ObservedGeneration == d.Generation && d.Spec.Replicas != nil && *d.Spec.Replicas > 0 &&
		d.Status.Replicas == *d.Spec.Replicas && d.Status.UpdatedReplicas == *d.Spec.Replicas && d.Status.AvailableReplicas == *d.Spec.Replicas
}

// gatewayAPIRollout reports whether the API Deployment serves the verified
// TLS Secret and whether its rollout is complete.
func (r *HyperFleetConfigReconciler) gatewayAPIRollout(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig) (https, current bool, err error) {
	var api appsv1.Deployment
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.OperatorNamespace, Name: apicomponent.ResourceName}, &api); err != nil {
		return false, false, client.IgnoreNotFound(err)
	}
	secret := gatewayAPITLSSecret(cr)
	https = slices.ContainsFunc(api.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool {
		return v.Secret != nil && v.Secret.SecretName == secret
	})
	return https, deploymentCurrent(&api), nil
}

func gatewayAPITLSSecret(cr *hyperfleetv1alpha1.HyperFleetConfig) string {
	if cr.Spec.API.TLS != nil {
		return cr.Spec.API.TLS.SecretRef.Name
	}
	return gateway.APITLSName
}
