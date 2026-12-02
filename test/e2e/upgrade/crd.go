// Copyright 2026. Licensed under the Apache License, Version 2.0.

package upgrade

import (
	"context"
	"fmt"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// The first release that introduces a CRD owns its creation checkpoint.
// Later approvals must preserve that identity even when OLM updates the schema.
type crdReceipt struct {
	CSV             string    `json:"csv,omitempty"`
	ResourceVersion string    `json:"resourceVersion,omitempty"`
	UID             types.UID `json:"uid,omitempty"`
}

var crdInstances = map[string]schema.GroupVersionResource{
	hfcCRD:          hfcResource,
	registrationCRD: hfcResource.GroupVersion().WithResource("managementclusterregistrations"),
}

func (h *harness) identifyCRD(ctx context.Context, name string, allowAbsent bool) error {
	record, tracked := h.state.CRDs[name]
	if _, supported := crdInstances[name]; !supported || !tracked {
		return fmt.Errorf("unexpected CRD %s in release or cleanup receipt", name)
	}
	crd, err := h.clients.dynamic.Resource(crdResource).Get(ctx, name, metav1.GetOptions{})
	if allowAbsent && apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get CRD %s: %w", name, err)
	}
	if record.UID != "" {
		if record.UID != crd.GetUID() {
			return fmt.Errorf("CRD %s was replaced", name)
		}
		return nil
	}
	if record.ResourceVersion == "" || record.ResourceVersion == "0" {
		return fmt.Errorf("CRD %s has no UID or pre-approval checkpoint; refusing to adopt it", name)
	}
	if err = h.waitForCreation(ctx, record.CSV, crdKind, name); err != nil {
		return fmt.Errorf("verify InstallPlan creation of CRD %s: %w", name, err)
	}
	client := h.clients.watches.Resource(crdResource)
	if err = h.verifyCreationHistory(ctx, client, crd, record.ResourceVersion); err != nil {
		return fmt.Errorf("verify creation history of CRD %s: %w", name, err)
	}
	record.UID = crd.GetUID()
	h.state.CRDs[name] = record
	if err = h.saveState(); err != nil {
		return fmt.Errorf("save cleanup receipt for CRD %s: %w", name, err)
	}
	return nil
}

func (h *harness) cleanupCRD(ctx context.Context, name string) error {
	instances, known := crdInstances[name]
	if !known {
		return fmt.Errorf("unsupported CRD %s in cleanup receipt", name)
	}
	crds := h.clients.dynamic.Resource(crdResource)
	crd, err := crds.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get CRD %s before deletion: %w", name, err)
	}
	uid := h.state.CRDs[name].UID
	if uid == "" || uid != crd.GetUID() {
		return fmt.Errorf("CRD %s does not match a recorded UID; refusing deletion", name)
	}
	if crd.GetDeletionTimestamp() == nil {
		definition, err := fromUnstructured[apiextensionsv1.CustomResourceDefinition](crd)
		if err != nil {
			return fmt.Errorf("read versions of CRD %s: %w", name, err)
		}
		instances.Version = ""
		for _, version := range definition.Spec.Versions {
			if version.Served && (instances.Version == "" || version.Storage) {
				instances.Version = version.Name
			}
		}
		if instances.Version == "" {
			return fmt.Errorf("cannot list instances of %s: CRD has no served version", name)
		}
		remaining, err := h.clients.dynamic.Resource(instances).List(ctx, metav1.ListOptions{Limit: 1})
		if err != nil {
			return fmt.Errorf("check remaining instances of %s: %w", name, err)
		}
		if len(remaining.Items) != 0 {
			return fmt.Errorf("refusing to delete CRD %s with remaining instances", name)
		}
		if err = crds.Delete(ctx, name, uidDelete(uid)); ignoreNotFound(err) != nil {
			return fmt.Errorf("delete CRD %s: %w", name, err)
		}
	}
	return h.waitGone(ctx, crdResource, "", name)
}
