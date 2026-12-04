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
	"bytes"
	"errors"
	"io"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic/fake"
)

func TestPrerequisiteRevisionTracksDefinitionIdentity(t *testing.T) {
	makeDef := func(name string, uid types.UID) object {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(crdResource.GroupVersion().WithKind(crdKind))
		u.SetName(name)
		u.SetUID(uid)
		return object{u, crdResource}
	}
	first := makeDef("first.example.test", "first-uid")
	second := makeDef("second.example.test", "second-uid")
	ctx := t.Context()
	c := fake.NewSimpleDynamicClient(runtime.NewScheme(), first.Unstructured, second.Unstructured)
	sets := []provider{{objects: []object{first, second}}}
	before, err := prerequisiteRevision(ctx, c, sets)
	if err != nil || before == "" {
		t.Fatalf("compute revision: %q %v", before, err)
	}
	sets[0].objects = []object{second, first}
	if reordered, err := prerequisiteRevision(ctx, c, sets); err != nil || reordered != before {
		t.Fatalf("reordering definitions changed the revision: %q %v", reordered, err)
	}
	if err := first.api(c).Delete(ctx, first.GetName(), metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete original CRD: %v", err)
	}
	replacement := makeDef(first.GetName(), "replacement-uid")
	if _, err := first.api(c).Create(ctx, replacement.Unstructured, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create replacement CRD: %v", err)
	}
	if after, err := prerequisiteRevision(ctx, c, sets); err != nil || after == "" || after == before {
		t.Fatalf("replacement did not get a different revision: %q %v", after, err)
	}
}

// managerAnnotations decodes the rendered manifest and returns the manager
// Deployment's pod template annotations, so assertions do not depend on the
// serialized YAML bytes.
func managerAnnotations(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		var doc unstructured.Unstructured
		err := decoder.Decode(&doc)
		if errors.Is(err, io.EOF) {
			t.Fatal("no manager Deployment in the rendered manifest")
		}
		if err != nil {
			t.Fatalf("decode rendered manifest: %v", err)
		}
		if doc.GetKind() != "Deployment" || doc.GetName() != "hyperfleet-operator-controller-manager" {
			continue
		}
		annotations, _, err := unstructured.NestedStringMap(doc.Object, "spec", "template", "metadata", "annotations")
		if err != nil {
			t.Fatalf("read manager annotations: %v", err)
		}
		return annotations
	}
}

func TestMarkManagerManifest(t *testing.T) {
	const untouched = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: unrelated\n"
	const manager = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: hyperfleet-operator-controller-manager
spec:
  template:
    metadata:
      annotations:
        unrelated: preserved
`
	raw := []byte(untouched + "---\n" + manager)
	marked, err := markManagerManifest(raw, "first")
	if err != nil {
		t.Fatalf("mark manager manifest: %v", err)
	}
	if !bytes.Contains(marked, []byte(untouched)) {
		t.Fatalf("rendered manifest does not contain the untouched document %q", untouched)
	}
	annotations := managerAnnotations(t, marked)
	if annotations["unrelated"] != "preserved" {
		t.Fatalf("existing manager annotations not preserved: %v", annotations)
	}
	if got := annotations[prerequisiteRevisionAnnotation]; got != "first" {
		t.Fatalf("manager annotation %q = %q, want first", prerequisiteRevisionAnnotation, got)
	}
	// The same revision must render byte-identically, so an unchanged rerun
	// applies a no-op manifest and does not restart the manager.
	rerun, err := markManagerManifest(marked, "first")
	if err != nil || !bytes.Equal(marked, rerun) {
		t.Fatalf("rerender with the same revision changed the manifest: %v", err)
	}
	changed, err := markManagerManifest(marked, "second")
	if err != nil {
		t.Fatalf("rerender with a new revision: %v", err)
	}
	if got := managerAnnotations(t, changed)[prerequisiteRevisionAnnotation]; got != "second" {
		t.Fatalf("manager annotation %q = %q, want second", prerequisiteRevisionAnnotation, got)
	}
	if _, err := markManagerManifest([]byte(untouched), "first"); err == nil {
		t.Fatal("expected missing manager error")
	}
	if _, err := markManagerManifest([]byte(manager+"---\n"+manager), "first"); err == nil {
		t.Fatal("expected duplicate manager error")
	}
}
