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

package main

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
)

var (
	crdResource = schema.GroupVersionResource{
		Group: "apiextensions.k8s.io", Version: "v1", Resource: crdResourcePlural,
	}
	endpoints = schema.GroupVersionResource{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}
)

type resourceDiscovery interface {
	ServerResourcesForGroupVersionWithContext(context.Context, string) (*metav1.APIResourceList, error)
}

func waitReady(ctx context.Context, client dynamic.Interface, disc resourceDiscovery, sets []provider) error {
	var pending string
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		for _, set := range sets {
			for _, obj := range set.objects {
				if ready, err := prerequisiteReady(ctx, obj, client, disc); !ready || err != nil {
					pending = obj.String()
					return false, err
				}
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("waiting for %s: %w", pending, err)
	}
	return nil
}

func prerequisiteReady(
	ctx context.Context, obj object, client dynamic.Interface, disc resourceDiscovery,
) (bool, error) {
	switch obj.GetKind() {
	case crdKind:
		return crdReady(ctx, obj, client, disc)
	case deployKind:
		return condition(ctx, obj.api(client), obj.GetName(), "Available")
	case jobKind:
		return jobReady(ctx, obj.api(client), obj.GetName())
	case mutatingKind, validateKind:
		return webhookReady(ctx, obj, client)
	case classKind:
		return condition(ctx, obj.api(client), obj.GetName(), "Accepted")
	default:
		return true, nil
	}
}

// jobReady reports the Envoy certificate Job's outcome. The completed Job is
// deleted by Envoy Gateway shortly after success, so its absence does not
// block a reuse rerun; a failed Job never delivers the webhook CA bundle, so
// waiting would only time out on the webhook that needs the bundle.
func jobReady(ctx context.Context, resource dynamic.ResourceInterface, name string) (bool, error) {
	obj, err := resource.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if failed, _, _ := unstructured.NestedInt64(obj.Object, "status", "failed"); failed != 0 {
		return false, fmt.Errorf("envoy certificate Job %s failed; delete it and rerun the setup to retry", name)
	}
	succeeded, _, _ := unstructured.NestedInt64(obj.Object, "status", "succeeded")
	return succeeded != 0, nil
}

func waitFor(ctx context.Context, description string, check func(context.Context) (bool, error)) error {
	if err := wait.PollUntilContextCancel(ctx, time.Second, true, check); err != nil {
		return fmt.Errorf("waiting for %s: %w", description, err)
	}
	return nil
}

func condition(ctx context.Context, resource dynamic.ResourceInterface, name, kind string) (bool, error) {
	obj, err := resource.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Missing or unreadable status does not establish readiness.
	observed, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, raw := range conditions {
		c, _ := raw.(map[string]any)
		generation, found, err := unstructured.NestedInt64(c, "observedGeneration")
		if err != nil {
			continue
		}
		if !found {
			generation = observed
		}
		if c["type"] == kind && c["status"] == "True" && (kind == "Established" || generation >= obj.GetGeneration()) {
			return true, nil
		}
	}
	return false, nil
}

func crdReady(
	ctx context.Context, obj object, client dynamic.Interface, disc resourceDiscovery,
) (bool, error) {
	if ready, err := condition(ctx, obj.api(client), obj.GetName(), "Established"); !ready || err != nil {
		return false, err
	}
	// obj is from the checksum-verified payload, not an arbitrary live CRD.
	group, _, _ := unstructured.NestedString(obj.Object, "spec", "group")
	resource, _, _ := unstructured.NestedString(obj.Object, "spec", "names", "plural")
	scope, _, _ := unstructured.NestedString(obj.Object, "spec", "scope")
	versions, _, _ := unstructured.NestedSlice(obj.Object, "spec", "versions")
	for _, raw := range versions {
		ver, _ := raw.(map[string]any)
		if ver["served"] != true {
			continue
		}
		apis, err := disc.ServerResourcesForGroupVersionWithContext(ctx, fmt.Sprintf("%s/%s", group, ver["name"]))
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !serves(apis, resource, scope == "Namespaced") {
			return false, nil
		}
	}
	return true, nil
}

func webhooks(obj *unstructured.Unstructured) []map[string]any {
	// An unreadable webhook list is not ready.
	raw, _, _ := unstructured.NestedSlice(obj.Object, "webhooks")
	var result []map[string]any
	for _, entry := range raw {
		webhook, ok := entry.(map[string]any)
		if !ok {
			return nil
		}
		result = append(result, webhook)
	}
	return result
}

func webhookHasCA(obj *unstructured.Unstructured) bool {
	entries := webhooks(obj)
	for _, entry := range entries {
		if ca, _, err := unstructured.NestedString(entry, "clientConfig", "caBundle"); err != nil || ca == "" {
			return false
		}
	}
	return len(entries) > 0
}

func webhookReady(ctx context.Context, obj object, client dynamic.Interface) (bool, error) {
	live, err := obj.api(client).Get(ctx, obj.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil || !webhookHasCA(live) {
		return false, err
	}
	for _, entry := range webhooks(live) {
		// Unreadable references are handled the same as missing references.
		namespace, _, _ := unstructured.NestedString(entry, "clientConfig", "service", "namespace")
		service, _, _ := unstructured.NestedString(entry, "clientConfig", "service", "name")
		if namespace == "" || service == "" {
			return false, fmt.Errorf("missing service reference in %s", obj)
		}
		opts := metav1.ListOptions{LabelSelector: "kubernetes.io/service-name=" + service}
		list, err := client.Resource(endpoints).Namespace(namespace).List(ctx, opts)
		if err != nil {
			return false, err
		}
		ready := false
		for _, slice := range list.Items {
			// An unreadable endpoint list cannot make the webhook ready.
			items, _, _ := unstructured.NestedSlice(slice.Object, "endpoints")
			for _, raw := range items {
				ready = ready || endpointReady(raw)
			}
		}
		if !ready {
			return false, nil
		}
	}
	return true, nil
}

func endpointReady(raw any) bool {
	endpoint, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	addresses, _, err := unstructured.NestedStringSlice(endpoint, "addresses")
	if err != nil || len(addresses) == 0 {
		return false
	}
	ready, found, err := unstructured.NestedBool(endpoint, "conditions", "ready")
	// EndpointSlice consumers interpret an unspecified ready condition as true.
	return err == nil && (!found || ready)
}
