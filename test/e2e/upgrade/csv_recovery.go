// Copyright 2026. Licensed under the Apache License, Version 2.0.

package upgrade

import (
	"context"
	"fmt"
	"maps"
	"slices"

	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/utils/ptr"
)

// OLM's CSV has no InstallPlan owner reference, and the plan's Created step has
// no CSV UID. Retain a pre-approval watch checkpoint so cleanup can recover the
// original creation UID instead of adopting an unseen same-name replacement.
type csvApproval struct {
	PlanName           string    `json:"planName"`
	PlanUID            types.UID `json:"planUID"`
	CSVResourceVersion string    `json:"csvResourceVersion"`
}

func (h *harness) recordApproval(ctx context.Context, plan *unstructured.Unstructured, r release) error {
	name := r.CSV.Name
	if h.state.SubscriptionUID == "" || h.state.SubscriptionUID != h.subscriptionUID || plan.GetUID() == "" {
		return fmt.Errorf("CSV approval requires recorded Subscription and InstallPlan identities")
	}
	if _, exists := h.state.CSVApprovals[name]; exists {
		return fmt.Errorf("CSV %s already has an approval intent; refusing to replace its provenance", name)
	}
	checkpoint, err := absentCheckpoint(ctx, h.resource(csvResource), name)
	if err != nil {
		return fmt.Errorf("record approval for CSV %s: %w", name, err)
	}
	records := maps.Clone(h.state.CRDs)
	if records == nil {
		records = make(map[string]crdReceipt)
	}
	for _, crd := range r.ownedCRDs() {
		if _, known := records[crd]; known {
			if err = h.identifyCRD(ctx, crd, false); err != nil {
				return fmt.Errorf("verify existing CRD %s before approval of CSV %s: %w", crd, name, err)
			}
			records[crd] = h.state.CRDs[crd]
			continue
		}
		rv, listErr := absentCheckpoint(ctx, h.clients.dynamic.Resource(crdResource), crd)
		if listErr != nil {
			return fmt.Errorf("record new CRD %s before approval of CSV %s: %w", crd, name, listErr)
		}
		records[crd] = crdReceipt{CSV: name, ResourceVersion: rv}
	}
	if h.state.CSVApprovals == nil {
		h.state.CSVApprovals = make(map[string]csvApproval)
	}
	h.state.CSVApprovals[name] = csvApproval{PlanName: plan.GetName(), PlanUID: plan.GetUID(),
		CSVResourceVersion: checkpoint}
	h.state.CRDs = records
	h.state.Approved = true
	return h.saveState()
}

func absentCheckpoint(ctx context.Context, client dynamic.ResourceInterface, name string) (string, error) {
	current, err := client.List(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + name})
	if err != nil {
		return "", fmt.Errorf("read pre-approval checkpoint for %s: %w", name, err)
	}
	if len(current.Items) != 0 || current.GetResourceVersion() == "" || current.GetResourceVersion() == "0" {
		return "", fmt.Errorf("%s must be absent at a known resourceVersion before approval", name)
	}
	return current.GetResourceVersion(), nil
}

func (h *harness) recoverCSVUIDs(ctx context.Context) error {
	for _, name := range h.state.CSVs {
		if h.state.CSVUIDs[name] != "" {
			continue
		}
		csv, err := h.resource(csvResource).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		intent := h.state.CSVApprovals[name]
		if intent.CSVResourceVersion == "" || intent.CSVResourceVersion == "0" {
			return fmt.Errorf("cleanup CSV %s has no recorded UID or recoverable approval intent; refusing deletion", name)
		}
		if err = h.waitForCreation(ctx, name, csvKind, name); err != nil {
			return err
		}
		if err = h.recoverCSVCreationUID(ctx, csv, intent); err != nil {
			return err
		}
	}
	return nil
}

func (h *harness) recordedPlan(ctx context.Context, csv string) (*operatorsv1alpha1.InstallPlan, error) {
	intent := h.state.CSVApprovals[csv]
	if !h.state.Approved || h.state.SubscriptionUID == "" || intent.PlanUID == "" || intent.PlanName == "" ||
		!slices.Contains(h.state.CSVs, csv) {
		return nil, fmt.Errorf("CSV %s has no valid approval intent", csv)
	}
	obj, err := h.resource(planResource).Get(ctx, intent.PlanName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get InstallPlan %s for CSV %s: %w", intent.PlanName, csv, err)
	}
	if obj.GetUID() != intent.PlanUID {
		return nil, fmt.Errorf("InstallPlan %s was replaced", intent.PlanName)
	}
	plan, err := fromUnstructured[operatorsv1alpha1.InstallPlan](obj)
	if err != nil {
		return nil, fmt.Errorf("malformed InstallPlan %s", intent.PlanName)
	}
	if err = planSelectsCSV(&plan, h.state.SubscriptionUID, csv, h.state.Namespace); err != nil {
		return nil, err
	}
	if plan.Spec.Approval != operatorsv1alpha1.ApprovalManual {
		return nil, fmt.Errorf("InstallPlan %s must use manual approval", intent.PlanName)
	}
	return &plan, nil
}

func (h *harness) waitForCreation(ctx context.Context, csv, kind, name string) error {
	return h.poll(ctx, "creation provenance for "+name, func(ctx context.Context) (bool, error) {
		plan, err := h.recordedPlan(ctx, csv)
		if err != nil {
			return false, err
		}
		if !plan.Spec.Approved {
			return false, fmt.Errorf("InstallPlan approval does not establish provenance for %s", name)
		}
		for _, step := range plan.Status.Plan {
			resource := step.Resource
			if resource.Kind != kind || resource.Name != name {
				continue
			}
			if resource.CatalogSource != catalogName || resource.CatalogSourceNamespace != h.state.Namespace ||
				(kind == crdKind && resource.Group != crdResource.Group) {
				return false, fmt.Errorf("unexpected InstallPlan step source or API group for %s", name)
			}
			switch step.Status {
			case operatorsv1alpha1.StepStatusCreated:
				return true, nil
			case operatorsv1alpha1.StepStatusWaitingForAPI:
				// OLM sets this CRD step after Create succeeds, before establishment.
				if kind == crdKind {
					return true, nil
				}
			case operatorsv1alpha1.StepStatusPresent:
				return false, fmt.Errorf("InstallPlan found an existing %s; refusing to adopt it", name)
			}
		}
		if plan.Status.Phase == operatorsv1alpha1.InstallPlanPhaseComplete ||
			plan.Status.Phase == operatorsv1alpha1.InstallPlanPhaseFailed {
			return false, fmt.Errorf("finished InstallPlan does not prove creation of %s", name)
		}
		// Object creation and its step-status update are separate API requests.
		return false, nil
	})
}

func (h *harness) recoverCSVCreationUID(ctx context.Context,
	current *unstructured.Unstructured, intent csvApproval) error {
	client := h.clients.watches.Resource(csvResource).Namespace(h.state.Namespace)
	if err := h.verifyCreationHistory(ctx, client, current, intent.CSVResourceVersion); err != nil {
		return err
	}
	return h.recordCSVUID(current)
}

func (h *harness) verifyCreationHistory(ctx context.Context, client dynamic.ResourceInterface,
	current *unstructured.Unstructured, checkpoint string) error {
	ctx, cancel := context.WithTimeout(ctx, h.config.Timeout)
	defer cancel()
	options := metav1.ListOptions{FieldSelector: "metadata.name=" + current.GetName(),
		ResourceVersion: checkpoint, AllowWatchBookmarks: true, TimeoutSeconds: ptr.To[int64](60)}
	for {
		stream, err := client.Watch(ctx, options)
		if err != nil {
			return fmt.Errorf("creation history unavailable for %s: %w", current.GetName(), err)
		}
		created, err := readCreation(ctx, stream, &options, current)
		stream.Stop()
		if err != nil {
			return err
		}
		if created {
			return nil
		}
		if !waitForWatchReconnect(ctx) {
			return ctx.Err()
		}
	}
}

func readCreation(ctx context.Context, stream watch.Interface, options *metav1.ListOptions,
	current *unstructured.Unstructured) (bool, error) {
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case event, open := <-stream.ResultChan():
			if !open {
				return false, nil
			}
			if event.Type == watch.Error {
				return false, fmt.Errorf("creation history lost for %s; refusing recovery", current.GetName())
			}
			obj, ok := event.Object.(*unstructured.Unstructured)
			if !ok || obj.GetResourceVersion() == "" {
				return false, fmt.Errorf("invalid creation history for %s", current.GetName())
			}
			options.ResourceVersion = obj.GetResourceVersion()
			if event.Type == watch.Bookmark {
				continue
			}
			if event.Type != watch.Added || obj.GetUID() == "" || obj.GetUID() != current.GetUID() ||
				obj.GetName() != current.GetName() || obj.GetNamespace() != current.GetNamespace() {
				return false, fmt.Errorf("%s is not the original creation after approval; refusing deletion", current.GetName())
			}
			return true, nil
		}
	}
}
