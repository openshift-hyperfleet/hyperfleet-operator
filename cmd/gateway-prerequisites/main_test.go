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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestPinnedManifests(t *testing.T) {
	sets, err := loadManifests("../../" + manifestDir)
	if err != nil {
		t.Fatalf("load pinned manifests: %v", err)
	}
	last := sets[len(sets)-1].objects
	if class := last[len(last)-1]; class.GetKind() != classKind || class.GetName() != "hyperfleet" {
		t.Fatalf("expected GatewayClass/hyperfleet after Envoy Gateway bundle, got %s", class)
	}
	for _, set := range sets {
		t.Run(set.name, func(t *testing.T) {
			seen := map[string]bool{}
			for _, obj := range set.objects {
				if seen[obj.String()] {
					t.Fatalf("duplicate object %s", obj)
				}
				seen[obj.String()] = true
			}
		})
	}
}

func TestManifestChecksumMismatch(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cert-manager.yaml"), []byte("tampered"), 0o600); err != nil {
		t.Fatalf("write tampered manifest: %v", err)
	}
	_, err := loadManifests(dir + string(os.PathSeparator))
	if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("want checksum rejection, got %v", err)
	}
}

func TestEndpointReady(t *testing.T) {
	const ready = "ready"
	for _, tt := range []struct {
		name       string
		conditions any
		want       bool
	}{
		{name: "no conditions", want: true},
		{name: "ready omitted", conditions: map[string]any{"serving": true}, want: true},
		{name: "explicit ready", conditions: map[string]any{ready: true}, want: true},
		{name: "explicit unready", conditions: map[string]any{ready: false}},
		{name: "malformed condition", conditions: map[string]any{ready: "true"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := map[string]any{"addresses": []any{"192.0.2.1"}}
			if tt.conditions != nil {
				endpoint["conditions"] = tt.conditions
			}
			if got := endpointReady(endpoint); got != tt.want {
				t.Errorf("endpointReady = %t, want %t", got, tt.want)
			}
		})
	}
	if endpointReady(map[string]any{"conditions": map[string]any{ready: true}}) {
		t.Error("endpoint without addresses must not be ready")
	}
}

// example names the provider used by the preflight specs.
const example = "example"

const (
	schemaTypeKey    = "type"
	schemaTypeString = "string"
	nameKey          = "name"
	descriptionKey   = "description"
)

func assertNoMutations(t *testing.T, actions []k8stesting.Action) {
	t.Helper()
	for _, action := range actions {
		if action.GetVerb() != "get" {
			t.Errorf("unexpected mutation: %s", action.GetVerb())
		}
	}
}

func configMap(name string) object {
	return object{
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]any{"name": name, "namespace": "provider"},
			"data":       map[string]any{"enabled": "true"},
		}},
		schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
	}
}

func TestPreflightPreservesForeignObjects(t *testing.T) {
	want := configMap("first")
	second := configMap("second")
	for _, tt := range []struct {
		name     string
		set      provider
		owned    bool
		drift    bool
		wantErr  string
		wantMade int
	}{
		{name: "complete foreign installation", set: provider{example, []object{want}}},
		{
			name:    "partial foreign installation",
			set:     provider{example, []object{want, second}},
			wantErr: "partial existing installation",
		},
		{name: "incompatible installation", set: provider{example, []object{want}}, drift: true, wantErr: "data.enabled"},
		{name: "resume interrupted bootstrap", set: provider{example, []object{want, second}}, owned: true, wantMade: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			live := want.DeepCopy()
			if tt.owned {
				live.SetAnnotations(map[string]string{installerKey: fieldManager})
			}
			if tt.drift {
				live.Object["data"] = map[string]any{"enabled": "false"}
			}
			client := fake.NewSimpleDynamicClient(runtime.NewScheme(), live)
			// An earlier provider may be ready to install, but preflight must check
			// every provider before making the first write.
			sets := []provider{tt.set}
			if tt.wantErr != "" {
				sets = append([]provider{{"uninstalled", []object{configMap("third")}}}, sets...)
			}
			err := install(t.Context(), client, sets)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("install prerequisites: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("install error = %v, want %q", err, tt.wantErr)
			}
			created := 0
			for _, action := range client.Actions() {
				switch action.GetVerb() {
				case "get":
				case "create":
					created++
				default:
					t.Errorf("unexpected mutation: %s", action.GetVerb())
				}
			}
			if created != tt.wantMade {
				t.Fatalf("created %d objects, want %d", created, tt.wantMade)
			}
			if created != 0 {
				obj, err := second.api(client).Get(t.Context(), second.GetName(), metav1.GetOptions{})
				if err != nil || obj.GetAnnotations()[installerKey] != fieldManager {
					t.Fatalf("created object missing installer marker: %v", err)
				}
			}
		})
	}
}

func TestCompareResourceQuantities(t *testing.T) {
	path := "spec.template.spec.containers[0].resources.limits.memory"
	if got := mismatch(path, "1024Mi", "1Gi"); got != "" {
		t.Fatalf("equivalent quantities differ at %s", got)
	}
	if got := mismatch(path, "1024Mi", "2Gi"); got != path {
		t.Fatalf("unequal quantities did not differ at %s", path)
	}
}

func TestCreateCollisionNeverFallsBackToApply(t *testing.T) {
	want := configMap("first")
	client := fake.NewSimpleDynamicClient(runtime.NewScheme())
	collision := apierrors.NewAlreadyExists(want.resource.GroupResource(), want.GetName())
	client.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, collision
	})
	if err := install(t.Context(), client, []provider{{example, []object{want}}}); !errors.Is(err, collision) {
		t.Fatalf("want collision, got %v", err)
	}
	if len(client.Actions()) != 2 {
		t.Fatalf("expected only GET and create, got %v", client.Actions())
	}
}

func TestReadStdinCancellation(t *testing.T) {
	orig := os.Stdin
	defer func() { os.Stdin = orig }()

	// Cancellation returns promptly while the producer keeps stdin open.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = r
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if _, err := readStdin(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancellation returned after %v", elapsed)
	}
	_ = w.Close()
	_ = r.Close()

	// A complete write followed by EOF still reads successfully.
	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = r2
	go func() {
		_, _ = w2.Write([]byte("kubeconfig"))
		_ = w2.Close()
	}()
	data, err := readStdin(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != "kubeconfig" {
		t.Fatalf("read %q", data)
	}
	_ = r2.Close()
}

func exampleCRD(itemSchema map[string]any) object {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("apiextensions.k8s.io/v1")
	u.SetKind(crdKind)
	u.SetName("examples.hyperfleet.io")
	u.Object["spec"] = map[string]any{
		"group": "hyperfleet.io",
		"names": map[string]any{
			"kind": "Example", "listKind": "ExampleList",
			"plural": "examples", "singular": "example",
		},
		"scope": "Namespaced",
		"versions": []any{map[string]any{
			nameKey: "v1", "served": true, "storage": true,
			"schema": map[string]any{
				"openAPIV3Schema": map[string]any{
					schemaTypeKey: "object",
					"properties": map[string]any{
						"spec": map[string]any{
							schemaTypeKey: "object",
							"properties": map[string]any{
								"hosts": map[string]any{schemaTypeKey: "array", "items": itemSchema},
							},
						},
					},
				},
			},
		}},
	}
	gvr := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: crdResourcePlural}
	return object{u, gvr}
}

func TestJobReady(t *testing.T) {
	newJob := func(status map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("batch/v1")
		u.SetKind(jobKind)
		u.SetName("envoy-cert")
		u.Object["status"] = status
		return u
	}
	jobs := schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	for _, tt := range []struct {
		name    string
		job     *unstructured.Unstructured
		want    bool
		wantErr string
	}{
		{name: "absent job does not block a reuse rerun", job: nil, want: true},
		{name: "running job waits", job: newJob(nil), want: false},
		{name: "succeeded job is ready", job: newJob(map[string]any{"succeeded": int64(1)}), want: true},
		{name: "failed job is an actionable error", job: newJob(map[string]any{"failed": int64(1)}), wantErr: "failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var client dynamic.Interface
			if tt.job != nil {
				client = fake.NewSimpleDynamicClient(runtime.NewScheme(), tt.job)
			} else {
				client = fake.NewSimpleDynamicClient(runtime.NewScheme())
			}
			got, err := jobReady(t.Context(), client.Resource(jobs), "envoy-cert")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("jobReady() error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("jobReady() = %v, %v; want %v, nil", got, err, tt.want)
			}
		})
	}
}

func TestPreflightCRDSchemaCompatibility(t *testing.T) {
	for _, tt := range []struct {
		name           string
		wantItems      map[string]any
		liveItems      map[string]any
		printerColumns bool
		wantErr        string
	}{
		{
			name: "foreign schema with an added validation constraint is rejected without writes",
			liveItems: map[string]any{
				schemaTypeKey: schemaTypeString, "maxLength": int64(8), "pattern": "^[a-z]+$",
			},
			wantErr: "maxLength",
		},
		{
			name: "verbatim CRD with cosmetic drift is accepted",
			liveItems: map[string]any{
				schemaTypeKey: schemaTypeString, descriptionKey: "foreign description",
			},
			printerColumns: true,
		},
		{
			name:      "pinned cosmetic fields with drifted values are accepted",
			wantItems: map[string]any{schemaTypeKey: schemaTypeString, descriptionKey: "pinned description"},
			liveItems: map[string]any{schemaTypeKey: schemaTypeString, descriptionKey: "rewritten description"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wantItems := tt.wantItems
			if wantItems == nil {
				wantItems = map[string]any{schemaTypeKey: schemaTypeString}
			}
			want := exampleCRD(wantItems)
			live := exampleCRD(tt.liveItems)
			if tt.printerColumns {
				live.Object["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)["additionalPrinterColumns"] = []any{
					map[string]any{"jsonPath": ".metadata.creationTimestamp", schemaTypeKey: "date", nameKey: "Age"},
				}
			}
			client := fake.NewSimpleDynamicClient(runtime.NewScheme(), live.Unstructured)
			err := install(t.Context(), client, []provider{{example, []object{want}}})
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("install prerequisites: %v", err)
				}
				assertNoMutations(t, client.Actions())
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("install error = %v, want a foreign-schema rejection naming %q", err, tt.wantErr)
			}
			assertNoMutations(t, client.Actions())
		})
	}
}
func TestPreflightAcceptsVerbatimCRDWithCosmeticDrift(t *testing.T) {
	want := exampleCRD(map[string]any{schemaTypeKey: schemaTypeString})
	live := exampleCRD(map[string]any{schemaTypeKey: schemaTypeString, descriptionKey: "foreign description"})
	live.Object["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)["additionalPrinterColumns"] = []any{
		map[string]any{"jsonPath": ".metadata.creationTimestamp", schemaTypeKey: "date", nameKey: "Age"},
	}
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), live.Unstructured)
	if err := install(t.Context(), client, []provider{{example, []object{want}}}); err != nil {
		t.Fatalf("install prerequisites: %v", err)
	}
	assertNoMutations(t, client.Actions())
}
