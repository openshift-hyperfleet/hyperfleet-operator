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
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/apply"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/bundle"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/api"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/gateway"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/sentinel"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/metrics"
)

// HyperFleetConfigReconciler reconciles a HyperFleetConfig object. It is the
// single bundle controller: it resolves spec.bundle to a component set and
// reconciles each component's operands via server-side apply.
type HyperFleetConfigReconciler struct {
	client.Client
	// APIReader bypasses the manager cache for the handful of reads that need
	// read-after-write coherence, such as refreshing freshly applied operands
	// before deriving rollup conditions from their live status.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	// OperatorNamespace is the namespace the operator runs in and where all
	// operands are created. Sourced from OPERATOR_NAMESPACE (downward API) in main.go.
	OperatorNamespace string
	// APIImage is the container image for the API operand. Sourced from
	// RELATED_IMAGE_HYPERFLEET_API in main.go; empty falls back to the API
	// component's compiled-in default.
	APIImage string
	// SentinelImage is the container image for the Sentinel operand. Sourced from
	// RELATED_IMAGE_HYPERFLEET_SENTINEL in main.go.
	SentinelImage string
	// BrokerInfo contains the explicit fields required
	// Contains Type which maps to BROKER_TYPE env variable
	// Contains ProjectId which maps to BROKER_GOOGLEPUBSUB_PROJECT_ID
	// which is only required when broker type is googlepubsub
	BrokerInfo *sentinel.BrokerInfo
	// GatewayWatchTypes are also used to configure the manager cache. An empty
	// slice means the prerequisite APIs were unavailable at manager startup.
	GatewayWatchTypes                        []client.Object
	GatewayAuthorinoImage, GatewayEnvoyImage string
}

// +kubebuilder:rbac:groups=hyperfleet.redhat.com,resources=hyperfleetconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=hyperfleet.redhat.com,resources=hyperfleetconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=hyperfleet.redhat.com,resources=hyperfleetconfigs/finalizers,verbs=update
// The operator reconciles operands with server-side apply (create/update/patch)
// and relies on owner-reference garbage collection for base operand cleanup.
// get;list;watch back the Owns() informer caches. All operands are rendered in
// the operator namespace, so these grants must remain namespaced.
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch,namespace=hyperfleet-system
// +kubebuilder:rbac:groups="",resources=services;serviceaccounts;configmaps,verbs=get;list;watch;create;update;patch,namespace=hyperfleet-system
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch,namespace=hyperfleet-system
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete,namespace=hyperfleet-system
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways;httproutes;backendtlspolicies,verbs=get;list;watch;create;patch;delete,namespace=hyperfleet-system
// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=envoyproxies;clienttrafficpolicies;securitypolicies;envoyextensionpolicies,verbs=get;list;watch;create;patch;delete,namespace=hyperfleet-system
// +kubebuilder:rbac:groups=cert-manager.io,resources=issuers;certificates,verbs=get;list;watch;create;patch;delete,namespace=hyperfleet-system
// +kubebuilder:rbac:groups=operator.authorino.kuadrant.io,resources=authorinos,verbs=get;list;watch;create;patch;delete,namespace=hyperfleet-system
// +kubebuilder:rbac:groups=authorino.kuadrant.io,resources=authconfigs,verbs=get;list;watch;create;patch;delete,namespace=hyperfleet-system
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gatewayclasses,resourceNames=hyperfleet,verbs=get
// +kubebuilder:rbac:groups=apps,resources=deployments,resourceNames=envoy-gateway;authorino-operator;cert-manager;cert-manager-webhook;cert-manager-cainjector,verbs=get
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations,resourceNames=cert-manager-webhook;envoy-gateway-topology-injector.envoy-gateway-system,verbs=get
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingwebhookconfigurations,resourceNames=cert-manager-webhook,verbs=get
// +kubebuilder:rbac:groups="",resources=configmaps,resourceNames=hyperfleet-gateway-ca,verbs=delete,namespace=hyperfleet-system
// API discovery alone cannot distinguish an established custom resource from
// a definition in the process of being removed. Limit the startup GET to the
// definitions required for gateway watches; the manager cannot install them.
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,resourceNames=gatewayclasses.gateway.networking.k8s.io;gateways.gateway.networking.k8s.io;httproutes.gateway.networking.k8s.io;backendtlspolicies.gateway.networking.k8s.io;envoyproxies.gateway.envoyproxy.io;clienttrafficpolicies.gateway.envoyproxy.io;securitypolicies.gateway.envoyproxy.io;envoyextensionpolicies.gateway.envoyproxy.io;issuers.cert-manager.io;certificates.cert-manager.io;authorinos.operator.authorino.kuadrant.io;authconfigs.authorino.kuadrant.io,verbs=get
// Secrets are referenced (not owned): the operator reads partner-provided
// database/TLS Secrets to compute the config-rollout hash and watches them
// so a rotation re-triggers reconcile. The gateway creates its signer and may
// delete only the named, owned signer; partner Secrets are read-only. Every referenced Secret
// lives in the operator's own namespace (see SecretReference), matching the
// cache scoping in cmd/main.go. The namespace literal here must match that
// default and config/default/kustomization.yaml's namespace transformer, which
// also rewrites this Role's own metadata.namespace at build time.
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch,namespace=hyperfleet-system
// +kubebuilder:rbac:groups="",resources=secrets,verbs=create,namespace=hyperfleet-system
// +kubebuilder:rbac:groups="",resources=secrets,resourceNames=hyperfleet-wristband-signing-key,verbs=delete,namespace=hyperfleet-system

// Reconcile drives the cluster toward the desired state for the HyperFleetConfig
// singleton. It is level-based and idempotent: it renders each component's
// desired operands from the CR and server-side-applies them, so running it twice
// with no spec change writes nothing, and out-of-band drift self-heals (the
// Owns() watches re-invoke this loop).
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/reconcile
func (r *HyperFleetConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, reterr error) {
	log := logf.FromContext(ctx)

	// Record reconcile latency regardless of outcome, and error rate by the stage
	// that failed, so both are observable via hyperfleet_operator_reconcile_*.
	start := time.Now()
	defer func() { metrics.ObserveReconcile(time.Since(start)) }()

	cr := &hyperfleetv1alpha1.HyperFleetConfig{}
	if err := r.Get(ctx, req.NamespacedName, cr); err != nil {
		// The CR is gone: its operands carry controller owner references, so the
		// built-in garbage collector removes them. No finalizer is required.
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		metrics.IncReconcileError("get")
		return ctrl.Result{}, fmt.Errorf("get HyperFleetConfig %q: %w", req.NamespacedName, err)
	}

	// componentConditions, componentsCollected and missingSecrets feed
	// aggregateStatus in the deferred status update below. They are populated as
	// reconciliation proceeds so that a mid-loop failure (reterr set, named
	// return) still writes status with whatever was learned before the failure
	// — e.g. a missing Secret discovered before a later component's apply fails
	// still surfaces as Degraded. componentsCollected is set true only once the
	// per-component loop below completes without error; aggregateStatus uses it
	// to avoid publishing a fabricated Available/Progressing value when the
	// real state was never actually checked this reconcile.
	var componentConditions []hyperfleetv1alpha1.ComponentConditions
	var componentsCollected bool
	var missingSecrets []string
	defer func() {
		if aggregateStatus(cr, componentConditions, componentsCollected, missingSecrets, reterr) {
			if err := r.Status().Update(ctx, cr); err != nil {
				reterr = errors.Join(reterr, fmt.Errorf("update status: %w", err))
			}
		}
	}()

	// Resolve the bundle first so components can declare their referenced
	// Secrets via ReferencedSecrets.
	components, err := bundle.Resolve(cr.Spec.Bundle, bundle.Config{
		APIImage:      r.APIImage,
		SentinelImage: r.SentinelImage,
		Namespace:     r.OperatorNamespace,
		BrokerInfo:    r.BrokerInfo,
	})
	if err != nil {
		metrics.IncReconcileError("bundle")
		return ctrl.Result{}, fmt.Errorf("resolve components: %w", err)
	}

	operandCR := cr.DeepCopy()
	waitForGateway := false
	bundle.SetAPIBaseURL(components, api.APIBaseURL(cr, r.OperatorNamespace))
	// Cloud CAPI always runs the gateway reconciliation, not only when the
	// gateway is enabled or watches are registered: the disable path must
	// prune owned operands through the APIs that are still served, even when
	// a missing prerequisite API left the watch set empty at startup.
	if cr.Spec.Bundle == hyperfleetv1alpha1.BundleCloudCAPI {
		var stop bool
		stop, waitForGateway, err = r.prepareGateway(ctx, cr, operandCR, components, &result)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("reconcile gateway: %w", err)
		}
		if stop {
			return result, nil
		}
	}

	// Read each component's referenced Secrets for the rollout hash and the
	// Degraded condition. A rotation bumps resourceVersion, so without hashing
	// it the pods would keep running with stale credentials/certs. A missing
	// Secret is not fatal — it is hashed as absent so the pods roll once the
	// Secret appears — but it does drive the Degraded condition.
	componentEntries := make(map[string][]hashEntry, len(components))
	for _, comp := range components {
		refs := comp.ReferencedSecrets(operandCR)
		entries, err := r.resolveSecretEntries(ctx, refs)
		if err != nil {
			metrics.IncReconcileError("secrets")
			return ctrl.Result{}, fmt.Errorf("read referenced secrets for component %q: %w", comp.Name(), err)
		}
		componentEntries[comp.Name()] = entries
		for _, e := range entries {
			if !e.present {
				missingSecrets = append(missingSecrets, e.id)
			}
		}
	}
	// Sort and deduplicate the missing Secret names so the Degraded condition
	// message is deterministic and does not flip-flop on repeated reconciles.
	slices.Sort(missingSecrets)
	missingSecrets = slices.Compact(missingSecrets)

	componentConfigHashes := make([]string, 0, len(components))
	appliedAllComponents := true
	for _, component := range components {
		if _, isSentinel := component.(*sentinel.Component); isSentinel && waitForGateway {
			// Sentinel requires the verified route during startup. Keep existing
			// Sentinel pods on their current configuration until it is ready.
			appliedAllComponents = false
			continue
		}
		objs, err := component.Render(ctx, operandCR)
		if err != nil {
			metrics.IncReconcileError("render")
			return ctrl.Result{}, fmt.Errorf("render component %q: %w", component.Name(), err)
		}
		componentConfigHashes = append(componentConfigHashes, stampConfigHash(objs, component.Rollout(), componentEntries[component.Name()]))
		// Detect an imminent operand rollout before applying, while the live object
		// still reflects the previous desired state. Runs after stampConfigHash so
		// the desired template it hashes is the final one. The rollout counter
		// itself is only incremented once the apply below succeeds, so a failed
		// apply — retried on the next reconcile — is not counted as a rollout that
		// never happened.
		rollouts := r.detectRollouts(ctx, component.Name(), objs)
		refreshReader := r.APIReader
		if refreshReader == nil {
			refreshReader = r.Client
		}
		if err := apply.Objects(ctx, r.Client, refreshReader, cr, r.Scheme, objs); err != nil {
			metrics.IncReconcileError("apply")
			return ctrl.Result{}, fmt.Errorf("apply component %q: %w", component.Name(), err)
		}
		commitRollouts(rollouts)
		// Publish operand readiness from the freshly applied state.
		r.recordReadiness(ctx, component.Name(), objs)
		// apply.Objects patches each object via server-side apply, then refreshes
		// it in place through an uncached reader when available, so objs now
		// carries whatever status the API server currently has for it (e.g. the
		// Deployment controller's last-written replica counts) — Conditions reads
		// that back rather than performing its own Get.
		conds, err := component.Conditions(ctx, cr, objs)
		if err != nil {
			metrics.IncReconcileError("conditions")
			return ctrl.Result{}, fmt.Errorf("get conditions for component %q: %w", component.Name(), err)
		}
		if len(conds) == 0 {
			// A component reporting no conditions without an error violates the
			// Conditions contract (docs/component-pattern.md requires at least
			// an Available condition, and the bundle-wide test enforces it at
			// implementation time). The rollup treats the component as absent
			// and can optimistically report Available=True, so this log line is
			// the only runtime signal that the component's health was never
			// evaluated. Logged at info, not error, per the logging
			// specification: this is a warning condition, not a failure, and
			// error severity would trip error-level alerting.
			log.Info("component reported no conditions; excluding it",
				"component", component.Name())
		}
		componentConditions = append(componentConditions, hyperfleetv1alpha1.ComponentConditions{
			Name:       component.Name(),
			Conditions: conds,
		})
	}
	// Preserve the last observed component health until Sentinel is reconciled.
	componentsCollected = !waitForGateway

	// Publish the digest of the config we just applied: the spec plus every
	// component's config-rollout hash, so a Secret rotation or resolved-value
	// drift shows up here even when the spec itself did not
	// change. With Sentinel deferred, the digest would describe a
	// configuration no Sentinel has received, so the last complete value
	// stays until every component reconciles.
	if appliedAllComponents {
		metrics.SetAppliedConfigHash(hashConfig(cr.Spec, componentConfigHashes))
	}
	// Complete the gateway removal now that the base render has replaced the
	// API and Sentinel templates: the TLS material below stays mounted by any
	// pod still running on the gateway configuration, and no replacement
	// workload references it anymore. Like routing cleanup, this runs through
	// the APIs that are still served, not only with registered watches.
	if !cr.Spec.GatewayEnabled() && cr.Spec.Bundle == hyperfleetv1alpha1.BundleCloudCAPI {
		if state, err := r.pruneGatewayMaterial(ctx, cr); err != nil {
			return ctrl.Result{}, fmt.Errorf("prune gateway material: %w", err)
		} else if state.pending {
			result.RequeueAfter = gatewayRetry
		}
	}
	// TODO(HYPERFLEET-1512): enforce that referenced Secrets exist in
	// r.OperatorNamespace beyond driving the Degraded condition above — e.g.
	// rejecting or fast-failing before Render/Apply run at all.

	log.Info("reconciled HyperFleetConfig",
		"bundle", cr.Spec.Bundle, "components", len(components), "namespace", r.OperatorNamespace)
	return result, nil
}

// SetupWithManager sets up the controller with the Manager. It watches the
// HyperFleetConfig and every operand type it owns, so an out-of-band change to
// any operand re-invokes Reconcile and the desired state is re-applied. It also
// watches Secrets (which it references but does not own) so a rotation of a
// referenced database/TLS Secret re-triggers reconcile and rolls the pods.
// prepareGateway runs the gateway reconciliation before the component render,
// so disable and unsafe trust withdraw routing before the API can move back
// to its base listener, and the base render waits for the owned route's
// removal. It returns whether the reconcile must stop before the
// component render, and whether the Sentinel render must wait for the verified
// route; it also adjusts the effective CR the components render with.
func (r *HyperFleetConfigReconciler) prepareGateway(ctx context.Context, cr, operandCR *hyperfleetv1alpha1.HyperFleetConfig, components []bundle.Component, result *ctrl.Result) (stop, waitForGateway bool, err error) {
	log := logf.FromContext(ctx)
	state, err := r.reconcileGateway(ctx, cr)
	if err != nil {
		return false, false, err
	}
	if state.pending {
		log.V(1).Info("gateway reconciliation pending", "reason", state.message)
		result.RequeueAfter = gatewayRetry
		if cr.Spec.GatewayEnabled() && len(r.GatewayWatchTypes) == 0 {
			// Watches cannot be registered until the manager restarts.
			result.RequeueAfter = gatewayRefresh
		}
		// Cleanup pending after the route is gone does not stop the
		// reconcile: the component render below restores direct API and
		// Sentinel access without waiting for the rest of the gateway
		// objects to disappear.
	}
	if state.ready {
		result.RequeueAfter = gatewayRefresh
	}
	if !cr.Spec.GatewayEnabled() {
		// While the owned route still exists, keep the API and Sentinel on
		// the gateway transport: the base render must not replace the
		// listener the route still forwards to. A foreign finalizer can hold
		// the route, delaying the disable rather than breaking it.
		if state.routePresent {
			return true, false, nil
		}
		return false, false, nil
	}
	// Leave both workloads untouched until TLS and authorization are ready.
	// An existing API keeps its current transport, even after a manager
	// restart or readiness loss, and a fresh install never starts on HTTP.
	if !state.readyForAPITLS {
		return true, false, nil
	}
	if operandCR.Spec.API.TLS == nil {
		operandCR.Spec.API.TLS = &hyperfleetv1alpha1.TLSSpec{SecretRef: hyperfleetv1alpha1.SecretReference{Name: gateway.APITLSName}}
	}
	bundle.SetGatewayTransport(components, r.OperatorNamespace)
	return false, !state.ready, nil
}

func (r *HyperFleetConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&hyperfleetv1alpha1.HyperFleetConfig{})
	for _, operandType := range NamespacedOperandTypes(r.GatewayWatchTypes...) {
		controllerBuilder = controllerBuilder.Owns(operandType)
	}

	err := controllerBuilder.
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.mapSecretToConfig),
			// Only wake on actual content changes: ResourceVersionChangedPredicate
			// filters out resyncs and no-op updates, so a periodic relist does not
			// spuriously re-reconcile.
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}),
		).
		Named("hyperfleetconfig").
		Complete(r)
	return wrapHyperFleetConfigControllerSetupError(err)
}

// wrapHyperFleetConfigControllerSetupError identifies the controller whose
// registration failed while retaining the controller-runtime error for callers
// that need to inspect it with errors.Is or errors.As.
func wrapHyperFleetConfigControllerSetupError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("complete hyperfleetconfig controller: %w", err)
}

// mapSecretToConfig enqueues the singleton HyperFleetConfig when a Secret in the
// operator namespace changes. It does not filter to the specific referenced
// Secret names: the reference set lives in the CR spec, and re-reconciling on any
// Secret in the operator's own namespace is cheap (there is a single CR) and
// keeps this mapping free of spec-reading. Reconcile then reads only the Secrets
// the current spec references. Secrets outside the operator namespace are ignored
// (referenced Secrets must live there — see SecretReference).
func (r *HyperFleetConfigReconciler) mapSecretToConfig(_ context.Context, obj client.Object) []reconcile.Request {
	if obj.GetNamespace() != r.OperatorNamespace {
		return nil
	}
	return []reconcile.Request{
		{NamespacedName: types.NamespacedName{Name: hyperfleetv1alpha1.SingletonName}},
	}
}
