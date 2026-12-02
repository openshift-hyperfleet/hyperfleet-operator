// Copyright 2026. Licensed under the Apache License, Version 2.0.

package upgrade

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	operatorsv1 "github.com/operator-framework/api/pkg/operators/v1"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	hfcCRD          = "hyperfleetconfigs.hyperfleet.redhat.com"
	registrationCRD = "managementclusterregistrations.hyperfleet.redhat.com"
	crdKind         = "CustomResourceDefinition"
)

var (
	hfcResource = schema.GroupVersionResource{Group: "hyperfleet.redhat.com", Version: "v1alpha1",
		Resource: "hyperfleetconfigs"}
	crdResource = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1",
		Resource: "customresourcedefinitions"}
	csvResource     = olmResource("clusterserviceversions")
	subResource     = olmResource("subscriptions")
	planResource    = olmResource("installplans")
	catalogResource = olmResource("catalogsources")
	secretResource  = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
)

func olmResource(name string) schema.GroupVersionResource {
	return operatorsv1alpha1.SchemeGroupVersion.WithResource(name)
}

type clients struct {
	kube     kubernetes.Interface
	dynamic  dynamic.Interface
	watches  dynamic.Interface
	metadata metadata.Interface
	rest     *rest.Config
}

func newClients(kubeconfig string) (clients, error) {
	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return clients{}, fmt.Errorf("load explicitly selected kubeconfig: %w", err)
	}
	config.UserAgent = "hyperfleet-upgrade-e2e"
	config.Timeout = 30 * time.Second
	// POST is not idempotent. In particular, a server timeout may commit a
	// Create even if a retry later receives a definitive rejection.
	config.Wrap(withoutCreateRetries)
	kube, err := kubernetes.NewForConfig(config)
	if err != nil {
		return clients{}, fmt.Errorf("create Kubernetes client: %w", err)
	}
	dyn, err := dynamic.NewForConfig(config)
	if err != nil {
		return clients{}, fmt.Errorf("create dynamic client: %w", err)
	}
	// The ordinary request timeout would truncate the 60-second history watches.
	// Watch lifetime is bounded by the suite context and server-side timeout;
	// openHistoryWatch separately bounds establishment by the stage timeout.
	watches, err := newWatchClient(config)
	if err != nil {
		return clients{}, fmt.Errorf("create watch client: %w", err)
	}
	metadataClient, err := newSecretMetadataClient(config)
	if err != nil {
		return clients{}, fmt.Errorf("create Secret metadata client: %w", err)
	}
	return clients{kube: kube, dynamic: dyn, watches: watches, metadata: metadataClient, rest: config}, nil
}

func newSecretMetadataClient(config *rest.Config) (metadata.Interface, error) {
	metadataConfig := rest.CopyConfig(config)
	metadataConfig.Wrap(onlyPartialObjectMetadata)
	return metadata.NewForConfig(metadataConfig)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// client-go's metadata GET advertises application/json as a fallback, which
// permits the API server to return a full Secret. This dedicated client's GETs
// accept only PartialObjectMetadata, so a conforming server returns metadata.
func onlyPartialObjectMetadata(next http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(request *http.Request) (*http.Response, error) {
		copy := request.Clone(request.Context())
		copy.Header.Set("Accept", "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1")
		return next.RoundTrip(copy)
	})
}

// withoutCreateRetries keeps client-go from retrying POST on Retry-After
// responses. Ambiguous outcomes must remain visible to receipt-based recovery.
func withoutCreateRetries(next http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(request *http.Request) (*http.Response, error) {
		response, err := next.RoundTrip(request)
		if response != nil && request.Method == http.MethodPost {
			response.Header.Del("Retry-After")
		}
		return response, err
	})
}

func newWatchClient(config *rest.Config) (dynamic.Interface, error) {
	watchConfig := rest.CopyConfig(config)
	watchConfig.Timeout = 0
	return dynamic.NewForConfig(watchConfig)
}

func object(apiVersion, kind, name, namespace string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, fieldKind: kind,
		fieldMetadata: map[string]any{fieldName: name, fieldNamespace: namespace}, fieldSpec: spec}}
}

func stringField(obj *unstructured.Unstructured, fields ...string) string {
	value, _, _ := unstructured.NestedString(obj.Object, fields...)
	return value
}

func (h *harness) poll(ctx context.Context, description string, check func(context.Context) (bool, error)) error {
	err := wait.PollUntilContextTimeout(ctx, h.config.PollInterval, h.config.Timeout, true, check)
	if err != nil {
		return fmt.Errorf("%s: %w", description, err)
	}
	return nil
}

func (h *harness) createOLM(ctx context.Context) error {
	ns := h.config.Namespace
	items := []struct {
		resource schema.GroupVersionResource
		object   runtime.Object
	}{
		{catalogResource, &operatorsv1alpha1.CatalogSource{
			TypeMeta: metav1.TypeMeta{APIVersion: operatorsv1alpha1.CatalogSourceCRDAPIVersion,
				Kind: operatorsv1alpha1.CatalogSourceKind},
			ObjectMeta: metav1.ObjectMeta{Name: catalogName, Namespace: ns},
			Spec: operatorsv1alpha1.CatalogSourceSpec{SourceType: operatorsv1alpha1.SourceTypeGrpc,
				Image: h.config.Catalog, DisplayName: "HyperFleet upgrade test"},
		}},
		{operatorsv1.SchemeGroupVersion.WithResource("operatorgroups"), &operatorsv1.OperatorGroup{
			TypeMeta: metav1.TypeMeta{APIVersion: operatorsv1.SchemeGroupVersion.String(),
				Kind: operatorsv1.OperatorGroupKind},
			ObjectMeta: metav1.ObjectMeta{Name: "upgrade", Namespace: ns},
		}},
	}
	for _, item := range items {
		created, err := h.createOLMResource(ctx, item.resource, item.object)
		if err != nil {
			return err
		}
		if item.resource == catalogResource {
			h.state.CatalogUID = created.GetUID()
			if err = h.saveState(); err != nil {
				return err
			}
		}
	}
	if err := h.poll(ctx, "catalog readiness", func(ctx context.Context) (bool, error) {
		catalog, err := h.clients.dynamic.Resource(catalogResource).Namespace(ns).Get(ctx, catalogName,
			metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return stringField(catalog, "status", "connectionState", "lastObservedState") == "READY", nil
	}); err != nil {
		return err
	}
	sub := &operatorsv1alpha1.Subscription{
		TypeMeta: metav1.TypeMeta{APIVersion: operatorsv1alpha1.SubscriptionCRDAPIVersion,
			Kind: operatorsv1alpha1.SubscriptionKind},
		ObjectMeta: metav1.ObjectMeta{Name: subscriptionName, Namespace: ns},
		Spec: &operatorsv1alpha1.SubscriptionSpec{
			Package: packageName, Channel: h.config.Channel, CatalogSource: catalogName, CatalogSourceNamespace: ns,
			StartingCSV: h.pair.From.CSV.Name, InstallPlanApproval: operatorsv1alpha1.ApprovalManual,
		},
	}
	created, err := h.createOLMResource(ctx, subResource, sub)
	if err != nil {
		return err
	}
	h.subscriptionUID = created.GetUID()
	h.state.SubscriptionUID = created.GetUID()
	return h.saveState()
}

// Use the official OLM schema for construction while keeping the shared dynamic
// transport and its no-retry behavior for ambiguous creation responses.
func (h *harness) createOLMResource(ctx context.Context, gvr schema.GroupVersionResource,
	obj runtime.Object) (*unstructured.Unstructured, error) {
	data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	resource := &unstructured.Unstructured{Object: data}
	resource.SetLabels(map[string]string{runLabel: h.state.RunID})
	return h.resource(gvr).Create(ctx, resource, metav1.CreateOptions{})
}

// planForApproval validates the exact plan referred to by our Subscription. A
// broad list-and-approve can accidentally approve the pending N plan at baseline.
func planForApproval(plan *unstructured.Unstructured, subUID types.UID, r release, namespace string) error {
	typed, err := fromUnstructured[operatorsv1alpha1.InstallPlan](plan)
	if err != nil {
		return fmt.Errorf("malformed InstallPlan")
	}
	if err = planSelectsCSV(&typed, subUID, r.CSV.Name, namespace); err != nil {
		return err
	}
	var crdSteps []string
	for _, step := range typed.Status.Plan {
		resource := step.Resource
		if resource.Kind != crdKind {
			continue
		}
		if resource.Group != crdResource.Group || resource.CatalogSource != catalogName ||
			resource.CatalogSourceNamespace != namespace {
			return fmt.Errorf("unexpected CRD step %s in InstallPlan for %s", resource.Name, r.CSV.Name)
		}
		crdSteps = append(crdSteps, resource.Name)
	}
	slices.Sort(crdSteps)
	if owned := r.ownedCRDs(); !slices.Equal(crdSteps, owned) {
		return fmt.Errorf("InstallPlan CRD steps %v differ from owned CRDs %v for %s", crdSteps, owned, r.CSV.Name)
	}
	if typed.Spec.Approved || typed.Spec.Approval != operatorsv1alpha1.ApprovalManual ||
		typed.Status.Phase != operatorsv1alpha1.InstallPlanPhaseRequiresApproval {
		return fmt.Errorf("InstallPlan must be unapproved and RequiresApproval with Manual approval")
	}
	return nil
}

func planSelectsCSV(typed *operatorsv1alpha1.InstallPlan, subUID types.UID, csv, namespace string) error {
	if typed.Namespace != namespace {
		return fmt.Errorf("InstallPlan namespace differs from Subscription")
	}
	if !slices.Equal(typed.Spec.ClusterServiceVersionNames, []string{csv}) {
		return fmt.Errorf("InstallPlan does not select exactly %s", csv)
	}
	owned := false
	for _, owner := range typed.OwnerReferences {
		owned = owned || owner.Kind == subscriptionKind && owner.UID == subUID
	}
	if !owned {
		return fmt.Errorf("InstallPlan is not owned by this Subscription")
	}
	found := false
	for _, step := range typed.Status.Plan {
		if step == nil {
			return fmt.Errorf("malformed InstallPlan step")
		}
		resource := step.Resource
		if resource.Kind != csvKind {
			continue
		}
		if resource.Name != csv || resource.CatalogSource != catalogName || resource.CatalogSourceNamespace != namespace {
			return fmt.Errorf("InstallPlan CSV or catalog source differs from selected release")
		}
		found = true
	}
	if !found {
		return fmt.Errorf("InstallPlan has no resolved CSV step")
	}
	return nil
}

func (h *harness) approve(ctx context.Context, r release, previousPlan string) (string, error) {
	var approvedName string
	err := h.poll(ctx, "resolve InstallPlan for "+r.CSV.Name, func(ctx context.Context) (bool, error) {
		sub, err := h.resource(subResource).Get(ctx, subscriptionName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if sub.GetUID() != h.subscriptionUID {
			return false, fmt.Errorf("subscription was replaced")
		}
		if err = h.validateSubscription(ctx, sub); err != nil {
			return false, err
		}
		name := stringField(sub, "status", "installPlanRef", fieldName)
		if name == "" || name == previousPlan {
			return false, nil
		}
		plan, err := h.resource(planResource).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if err = validatePlanReference(sub, plan); err != nil {
			return false, err
		}
		phase := stringField(plan, "status", fieldPhase)
		if phase == "" || phase == "Planning" {
			return false, nil
		}
		if err = planForApproval(plan, h.subscriptionUID, r, h.config.Namespace); err != nil {
			return false, err
		}
		// JSON Patch tests protect against both replacement and concurrent edits.
		patch, _ := json.Marshal([]map[string]any{
			{"op": "test", fieldPath: "/metadata/uid", fieldValue: plan.GetUID()},
			{"op": "test", fieldPath: "/metadata/resourceVersion", fieldValue: plan.GetResourceVersion()},
			{"op": "replace", fieldPath: "/spec/approved", fieldValue: true},
		})
		// Record absence checkpoints before approving creation of the CSV and any new CRDs.
		if err = h.recordApproval(ctx, plan, r); err != nil {
			return false, err
		}
		_, err = h.resource(planResource).Patch(ctx, name, types.JSONPatchType, patch, metav1.PatchOptions{})
		if err != nil {
			return false, err
		}
		approvedName = name
		return true, h.saveState()
	})
	return approvedName, err
}

func validatePlanReference(sub, plan *unstructured.Unstructured) error {
	if stringField(sub, "status", "installPlanRef", fieldName) != plan.GetName() ||
		stringField(sub, "status", "installPlanRef", fieldNamespace) != plan.GetNamespace() ||
		stringField(sub, "status", "installPlanRef", fieldUID) != string(plan.GetUID()) || plan.GetUID() == "" {
		return fmt.Errorf("InstallPlan identity differs from Subscription installPlanRef")
	}
	return nil
}

func (h *harness) validateSubscription(ctx context.Context, sub *unstructured.Unstructured) error {
	for key, want := range map[string]string{fieldName: packageName, fieldChannel: h.config.Channel,
		fieldSource: catalogName, fieldSourceNamespace: h.config.Namespace, fieldInstallPlanApproval: approvalManual,
		fieldStartingCSV: h.pair.From.CSV.Name} {
		if stringField(sub, fieldSpec, key) != want {
			return fmt.Errorf("subscription %s changed during the test", key)
		}
	}
	catalog, err := h.resource(catalogResource).Get(ctx, catalogName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if catalog.GetUID() != h.state.CatalogUID || stringField(catalog, fieldSpec, fieldImage) != h.config.Catalog {
		return fmt.Errorf("CatalogSource was replaced or its image changed")
	}
	return nil
}

func (h *harness) waitInstalled(ctx context.Context, r release, planName string) error {
	return h.poll(ctx, "install "+r.CSV.Name, func(ctx context.Context) (bool, error) {
		plan, err := h.resource(planResource).Get(ctx, planName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		phase := operatorsv1alpha1.InstallPlanPhase(stringField(plan, "status", fieldPhase))
		csv, err := h.resource(csvResource).Get(ctx, r.CSV.Name, metav1.GetOptions{})
		missingCSV := apierrors.IsNotFound(err)
		if err != nil && !missingCSV {
			return false, err
		}
		if !missingCSV {
			if err = h.recordCSVUID(csv); err != nil {
				return false, err
			}
		}
		if phase == operatorsv1alpha1.InstallPlanPhaseFailed {
			return false, fmt.Errorf("InstallPlan %s failed", planName)
		}
		// Capture creation history while it is fresh, even if OLM is still installing the CSV.
		planComplete := phase == operatorsv1alpha1.InstallPlanPhaseComplete
		for _, name := range r.ownedCRDs() {
			if err = h.identifyCRD(ctx, name, !planComplete); err != nil {
				return false, fmt.Errorf("track CRDs for InstallPlan %s: %w", planName, err)
			}
		}
		if missingCSV || !planComplete {
			return false, nil
		}
		if stringField(csv, "status", fieldPhase) == phaseFailed {
			return false, fmt.Errorf("CSV failed")
		}
		if stringField(csv, "status", fieldPhase) != "Succeeded" {
			return false, nil
		}
		sub, err := h.resource(subResource).Get(ctx, subscriptionName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if sub.GetUID() != h.subscriptionUID {
			return false, fmt.Errorf("subscription was replaced during installation")
		}
		if stringField(sub, "status", "installedCSV") != r.CSV.Name {
			return false, nil
		}
		if err = h.validateSubscription(ctx, sub); err != nil {
			return false, err
		}
		if err = validateInstalledCSV(csv, r); err != nil {
			return false, err
		}
		for _, expected := range r.CSV.Spec.InstallStrategy.StrategySpec.DeploymentSpecs {
			dep, err := h.clients.kube.AppsV1().Deployments(h.config.Namespace).Get(ctx, expected.Name,
				metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			if !deploymentReady(dep) {
				return false, nil
			}
			if err = matchContainerImages(dep.Spec.Template.Spec, expected.Spec.Template.Spec); err != nil {
				return false, err
			}
			if err = matchRelatedEnvironment(dep.Spec.Template.Spec, expected.Spec.Template.Spec); err != nil {
				return false, err
			}
			if err = h.readyPods(ctx, dep, expected.Spec.Template.Spec); err != nil {
				return false, nil
			}
		}
		return true, nil
	})
}

func (h *harness) recordCSVUID(csv *unstructured.Unstructured) error {
	name, uid := csv.GetName(), csv.GetUID()
	if uid == "" {
		return fmt.Errorf("CSV %s has no UID", name)
	}
	if previous := h.state.CSVUIDs[name]; previous != "" {
		if previous != uid {
			return fmt.Errorf("CSV %s was replaced during installation", name)
		}
		return nil
	}
	if h.state.CSVUIDs == nil {
		h.state.CSVUIDs = make(map[string]types.UID)
	}
	h.state.CSVUIDs[name] = uid
	return h.saveState()
}

func validateInstalledCSV(csv *unstructured.Unstructured, r release) error {
	data, err := json.Marshal(csv.Object)
	if err != nil {
		return err
	}
	installed, err := decodeCSV(data)
	if err != nil {
		return err
	}
	if installed.Spec.Version.String() != r.CSV.Spec.Version.String() {
		return fmt.Errorf("installed CSV version differs from bundle")
	}
	actual := release{CSV: installed, Images: map[string]string{}}
	if err = actual.validate(); err != nil {
		return err
	}
	if !slices.Equal(actual.ownedCRDs(), r.ownedCRDs()) {
		return fmt.Errorf("installed owned CRDs differ from immutable bundle")
	}
	if !maps.Equal(actual.Images, r.Images) {
		return fmt.Errorf("installed relatedImages differ from immutable bundle")
	}
	return nil
}

func deploymentReady(dep *appsv1.Deployment) bool {
	want := int32(1)
	if dep.Spec.Replicas != nil {
		want = *dep.Spec.Replicas
	}
	return want > 0 && dep.Status.ObservedGeneration >= dep.Generation && dep.Status.Replicas == want &&
		dep.Status.UpdatedReplicas == want && dep.Status.ReadyReplicas == want && dep.Status.AvailableReplicas == want &&
		dep.Status.UnavailableReplicas == 0
}

func matchContainerImages(actual, expected corev1.PodSpec) error {
	if err := matchImages(actual.Containers, expected.Containers); err != nil {
		return err
	}
	return matchImages(actual.InitContainers, expected.InitContainers)
}

func matchImages(actual, expected []corev1.Container) error {
	for _, want := range expected {
		found := false
		for _, got := range actual {
			found = found || got.Name == want.Name && got.Image == want.Image
		}
		if !found {
			return fmt.Errorf("container %s has not converged to the expected image", want.Name)
		}
	}
	return nil
}

func matchRelatedEnvironment(actual, expected corev1.PodSpec) error {
	for _, want := range podImages(expected) {
		for _, got := range podImages(actual) {
			if got.Name != want.Name {
				continue
			}
			wantEnv, gotEnv := map[string]string{}, map[string]string{}
			for _, env := range want.Env {
				if strings.HasPrefix(env.Name, "RELATED_IMAGE_") {
					wantEnv[env.Name] = env.Value
				}
			}
			for _, env := range got.Env {
				if strings.HasPrefix(env.Name, "RELATED_IMAGE_") {
					if env.ValueFrom != nil {
						return fmt.Errorf("operator related image must be the bundle's literal value")
					}
					gotEnv[env.Name] = env.Value
				}
			}
			if !maps.Equal(wantEnv, gotEnv) {
				return fmt.Errorf("operator related image environment differs from the bundle")
			}
		}
	}
	return nil
}

func (h *harness) readyPods(ctx context.Context, dep *appsv1.Deployment, expected corev1.PodSpec) error {
	selector, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return err
	}
	pods, err := h.clients.kube.CoreV1().Pods(dep.Namespace).List(ctx,
		metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return err
	}
	if len(pods.Items) == 0 {
		return fmt.Errorf("deployment has no pods")
	}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
			return fmt.Errorf("old or unfinished pod remains")
		}
		if err = matchContainerImages(pod.Spec, expected); err != nil {
			return err
		}
		ready := false
		for _, condition := range pod.Status.Conditions {
			ready = ready || condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue
		}
		if !ready {
			return fmt.Errorf("pod is not ready")
		}
		for _, container := range expected.Containers {
			if !runningContainer(pod.Status.ContainerStatuses, container.Name) {
				return fmt.Errorf("container has no ready runtime image")
			}
		}
		for _, container := range expected.InitContainers {
			if !successfulInit(pod.Status.InitContainerStatuses, container.Name) {
				return fmt.Errorf("migration/init container has not succeeded")
			}
		}
	}
	return nil
}

func runningContainer(statuses []corev1.ContainerStatus, name string) bool {
	for _, status := range statuses {
		if status.Name == name {
			return status.Ready && status.ImageID != "" && status.State.Running != nil
		}
	}
	return false
}

func successfulInit(statuses []corev1.ContainerStatus, name string) bool {
	for _, status := range statuses {
		if status.Name == name {
			return status.ImageID != "" && status.State.Terminated != nil && status.State.Terminated.ExitCode == 0
		}
	}
	return false
}

func fromUnstructured[T any](obj *unstructured.Unstructured) (T, error) {
	var result T
	err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &result)
	return result, err
}

func (h *harness) resource(gvr schema.GroupVersionResource) dynamic.ResourceInterface {
	return h.clients.dynamic.Resource(gvr).Namespace(h.config.Namespace)
}
