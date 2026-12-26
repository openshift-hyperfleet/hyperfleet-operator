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
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func difference(want object, got *unstructured.Unstructured) string {
	// crdVersionsDifference owns spec.versions with cosmetic normalization;
	// the raw walk below must not re-compare that subtree.
	normalizedVersions := false
	switch want.GetKind() {
	case classKind:
		if _, present, err := unstructured.NestedFieldNoCopy(got.Object, "spec", "parametersRef"); present || err != nil {
			return "spec.parametersRef"
		}
	case crdKind:
		strategy, _, err := unstructured.NestedString(got.Object, "spec", "conversion", "strategy")
		if err != nil || (strategy != "" && strategy != "None") {
			return "spec.conversion.strategy"
		}
		if path := crdVersionsDifference(want, got); path != "" {
			return path
		}
		normalizedVersions = true
	case mutatingKind, validateKind:
		for _, webhook := range webhooks(got) {
			// The Envoy pin removes its namespace selector so it covers proxy pods
			// outside the controller namespace. Do not accept a restricted copy.
			if want.GetName() == envoyWebhook {
				for _, field := range []string{"namespaceSelector", "objectSelector", "matchConditions"} {
					if selector, ok := webhook[field]; ok && !isEmpty(selector) {
						return "webhooks." + field
					}
				}
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(want.Object)) {
		if key == "metadata" || key == "status" {
			continue
		}
		wantValue, gotValue := want.Object[key], got.Object[key]
		if normalizedVersions && key == "spec" {
			wantValue, gotValue = withoutVersions(wantValue), withoutVersions(gotValue)
		}
		if path := mismatch(key, wantValue, gotValue); path != "" {
			return path
		}
	}
	for k, v := range want.GetAnnotations() {
		if !strings.HasPrefix(k, "helm.sh/") && got.GetAnnotations()[k] != v {
			return "metadata.annotations." + k
		}
	}
	return ""
}

// Accept API defaulting and controller-populated map fields (such as
// clientConfig.caBundle). Require the pinned arguments, images, rules, and
// schemas; never write a foreign installation to make it match.
func mismatch(path string, want, got any) string {
	if got == nil && isEmpty(want) {
		return ""
	}
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return path
		}
		for _, key := range slices.Sorted(maps.Keys(w)) {
			if p := mismatch(path+"."+key, w[key], g[key]); p != "" {
				return p
			}
		}
		for _, key := range []string{"args", "command", "env", "envFrom", "initContainers", "matchConditions"} {
			if _, expected := w[key]; !expected && !isEmpty(g[key]) {
				return path + "." + key
			}
		}
	case []any:
		g, ok := got.([]any)
		if !ok || len(w) != len(g) {
			return path
		}
		for i := range w {
			if p := mismatch(fmt.Sprintf("%s[%d]", path, i), w[i], g[i]); p != "" {
				return p
			}
		}
	default:
		if !reflect.DeepEqual(want, got) && !equivalentQuantity(path, want, got) {
			return path
		}
	}
	return ""
}

// withoutVersions returns the spec map without its versions subtree, which
// crdVersionsDifference compares separately with cosmetic normalization.
func withoutVersions(spec any) any {
	m, ok := spec.(map[string]any)
	if !ok {
		return spec
	}
	out := maps.Clone(m)
	delete(out, "versions")
	return out
}

// crdVersionsDifference compares the pinned CRD's version entries in both
// directions. The generic walk only requires the pin's fields to be present in
// the live object; a foreign schema that keeps every pinned field but adds a
// validation keyword (a maxLength, pattern, or required entry) is stricter than
// the pin, passes the generic check, and then rejects the rendered operands at
// admission. Cosmetic and server-populated fields are normalized away first so
// a CRD created verbatim from the pin still matches.
func crdVersionsDifference(want object, got *unstructured.Unstructured) string {
	wantVersions, _, errWant := unstructured.NestedSlice(want.Object, "spec", "versions")
	gotVersions, _, errGot := unstructured.NestedSlice(got.Object, "spec", "versions")
	if errWant != nil || errGot != nil || len(wantVersions) != len(gotVersions) {
		return "spec.versions"
	}
	for i := range wantVersions {
		w, wantOK := wantVersions[i].(map[string]any)
		g, gotOK := gotVersions[i].(map[string]any)
		if !wantOK || !gotOK {
			return fmt.Sprintf("spec.versions[%d]", i)
		}
		if path := schemaMismatch(fmt.Sprintf("spec.versions[%d]", i), normalizeVersion(w), normalizeVersion(g)); path != "" {
			return path
		}
	}
	return ""
}

// normalizeVersion drops fields with no validation or pruning semantics:
// descriptions anywhere in the tree, printer columns, and deprecation markers.
func normalizeVersion(version map[string]any) map[string]any {
	out := maps.Clone(version)
	for _, key := range []string{"additionalPrinterColumns", "deprecated", "deprecationWarning"} {
		delete(out, key)
	}
	if schema, ok := out["schema"].(map[string]any); ok {
		out["schema"] = normalizeSchemaTree(schema)
	}
	return out
}

// normalizeSchemaTree strips descriptions at every level of a schema tree.
func normalizeSchemaTree(m map[string]any) map[string]any {
	out := maps.Clone(m)
	delete(out, "description")
	for k, v := range out {
		switch child := v.(type) {
		case map[string]any:
			out[k] = normalizeSchemaTree(child)
		case []any:
			items := make([]any, len(child))
			for i := range child {
				if obj, ok := child[i].(map[string]any); ok {
					items[i] = normalizeSchemaTree(obj)
				} else {
					items[i] = child[i]
				}
			}
			out[k] = items
		}
	}
	return out
}

// schemaMismatch is the bidirectional counterpart of mismatch: values under
// want must match got, and got may not carry a nonempty key want does not
// have, because an extra keyword can only tighten the schema.
func schemaMismatch(path string, want, got any) string {
	if got == nil && isEmpty(want) {
		return ""
	}
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return path
		}
		for _, key := range slices.Sorted(maps.Keys(g)) {
			if _, expected := w[key]; !expected && !isEmpty(g[key]) {
				return fmt.Sprintf("%s.%s: foreign schema field", path, key)
			}
		}
		for _, key := range slices.Sorted(maps.Keys(w)) {
			if p := schemaMismatch(path+"."+key, w[key], g[key]); p != "" {
				return p
			}
		}
	case []any:
		g, ok := got.([]any)
		if !ok || len(w) != len(g) {
			return path
		}
		for i := range w {
			if p := schemaMismatch(fmt.Sprintf("%s[%d]", path, i), w[i], g[i]); p != "" {
				return p
			}
		}
	default:
		if !reflect.DeepEqual(want, got) && !equivalentQuantity(path, want, got) {
			return path
		}
	}
	return ""
}

func equivalentQuantity(path string, want, got any) bool {
	if !strings.Contains(path, ".resources.limits.") && !strings.Contains(path, ".resources.requests.") {
		return false
	}
	// Kubernetes canonicalizes resource quantities when storing a Pod template.
	w, errWant := resource.ParseQuantity(fmt.Sprint(want))
	g, errGot := resource.ParseQuantity(fmt.Sprint(got))
	return errWant == nil && errGot == nil && w.Equal(g)
}

func isEmpty(v any) bool {
	switch obj := v.(type) {
	case []any:
		return len(obj) == 0
	case map[string]any:
		return len(obj) == 0
	default:
		return v == nil
	}
}
