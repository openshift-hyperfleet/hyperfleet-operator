// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"

	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/gateway"
)

const wantNotSHA256Digest = "not a sha256 digest"

var (
	operatorImage = "registry.example.com/hyperfleet-operator@sha256:" + strings.Repeat("1", 64)
	apiImage      = "registry.example.com/hyperfleet-api@sha256:" + strings.Repeat("2", 64)
	sentinelImage = "registry.example.com/hyperfleet-sentinel@sha256:" + strings.Repeat("3", 64)
	extraImage    = "registry.example.com/extra@sha256:" + strings.Repeat("4", 64)
)

func validCSV() string {
	return `apiVersion: operators.coreos.com/v1alpha1
kind: ClusterServiceVersion
spec:
  install:
    spec:
      deployments:
      - name: hyperfleet-operator-controller-manager
        spec:
          template:
            spec:
              containers:
              - name: manager
                image: ` + operatorImage + `
                env:
                - name: RELATED_IMAGE_HYPERFLEET_API
                  value: ` + apiImage + `
                - name: RELATED_IMAGE_HYPERFLEET_SENTINEL
                  value: ` + sentinelImage + `
  relatedImages:
  - name: hyperfleet-operator
    image: ` + operatorImage + `
  - name: hyperfleet-api
    image: ` + apiImage + `
  - name: hyperfleet-sentinel
    image: ` + sentinelImage + `
`
}

func TestSupplementImages(t *testing.T) {
	const sourcePrefix = "spec:\n  relatedImages:\n  - name: "
	source := func(name, image string) []byte { return []byte(sourcePrefix + name + "\n    image: " + image + "\n") }
	generated := []byte(validCSV() + "  version: 1.2.3\nmetadata:\n  name: hyperfleet-operator.v1.2.3\n")
	merged, err := supplementImages(generated, source("bootstrap", extraImage))
	if err != nil {
		t.Fatalf("supplement related images: %v", err)
	}
	var csv csvDocument
	if err := yaml.Unmarshal(merged, &csv); err != nil {
		t.Fatalf("decode supplemented CSV: %v", err)
	}
	images := csv.Spec.RelatedImages
	want := imageEntry{Name: "bootstrap", Image: extraImage}
	if len(images) != 4 || images[3] != want {
		t.Fatalf("unexpected relatedImages: %+v", images)
	}
	if result := validateCSVData(merged); len(result.Errors) != 0 {
		t.Fatalf("merged CSV failed validation: %+v", result.Errors)
	}
	text := string(merged)
	if !strings.Contains(text, "version: 1.2.3") || !strings.Contains(text, "name: hyperfleet-operator.v1.2.3") {
		t.Fatal("merge removed unrelated CSV fields")
	}
	again, err := supplementImages(merged, source("bootstrap", extraImage))
	if err != nil || string(again) != string(merged) {
		t.Fatalf("merge is not idempotent: %v", err)
	}
	for _, entry := range []imageEntry{
		{Name: "hyperfleet-api", Image: extraImage},
		{Name: "alias", Image: apiImage},
		{Name: "bootstrap", Image: "registry.example.com/bootstrap:latest"},
	} {
		if _, err := supplementImages(generated, source(entry.Name, entry.Image)); err == nil {
			t.Errorf("accepted invalid or conflicting entry: %+v", entry)
		}
	}
}

func TestPrerequisiteImageInventory(t *testing.T) {
	data, err := os.ReadFile("../../config/manifests/bases/hyperfleet-operator.clusterserviceversion.yaml")
	if err != nil {
		t.Fatalf("read source CSV: %v", err)
	}
	var csv csvDocument
	if err := yaml.Unmarshal(data, &csv); err != nil {
		t.Fatalf("decode source CSV: %v", err)
	}
	images := make(map[string]bool)
	for _, image := range csv.Spec.RelatedImages {
		images[image.Image] = false
	}
	// The Authorino fallback is also the production manager's runtime pin.
	// The generated CSV gets it from the manager environment, not the supplement.
	images[gateway.DefaultAuthorinoImage] = false
	// Include the embedded Envoy rate-limit config and the cert-manager
	// solver argument as well as workload Pod templates.
	pullspec := regexp.MustCompile(`[a-z0-9.-]+(?::[0-9]+)?/[a-z0-9_./-]+@sha256:[a-f0-9]{64}`)
	files, err := filepath.Glob("../../config/gateway-prerequisites/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("find pinned manifests: %v", err)
	}
	for _, file := range files {
		manifest, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read prerequisite manifest %s: %v", file, err)
		}
		for _, image := range pullspec.FindAllString(string(manifest), -1) {
			if _, ok := images[image]; !ok {
				t.Errorf("pinned prerequisite image missing from base CSV: %s", image)
				continue
			}
			images[image] = true
		}
	}
	for image, used := range images {
		if !used {
			t.Errorf("expected image absent from pinned prerequisite manifests: %s", image)
		}
	}
}

func TestGatewayRuntimePinsAgree(t *testing.T) {
	const root = "../../"
	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(root + path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return data
	}
	var overlay struct {
		Patches []struct{ Patch string }
	}
	if err := yaml.Unmarshal(read("config/manifests/prod/kustomization.yaml"), &overlay); err != nil {
		t.Fatalf("decode production overlay: %v", err)
	}
	pins := map[string]string{}
	for _, entry := range overlay.Patches {
		if !strings.HasPrefix(entry.Patch, "apiVersion:") {
			continue // Existing JSON patch for base images.
		}
		var dep appsv1.Deployment
		if err := yaml.Unmarshal([]byte(entry.Patch), &dep); err != nil {
			t.Fatalf("decode Deployment patch: %v", err)
		}
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name == "manager" {
				for _, env := range container.Env {
					pins[env.Name] = env.Value
				}
			}
		}
	}
	makefile := read("Makefile")
	for name, want := range map[string]string{
		"RELATED_IMAGE_HYPERFLEET_GATEWAY_AUTHORINO": gateway.DefaultAuthorinoImage,
		"RELATED_IMAGE_HYPERFLEET_GATEWAY_ENVOY":     gateway.DefaultEnvoyImage,
	} {
		if !isSHA256DigestPullspec(want) || pins[name] != want {
			t.Errorf("production %s = %q, Go default = %q; expected matching digest pins", name, pins[name], want)
		}
		assignment := regexp.MustCompile(`(?m)^export ` + name + `\s+\?=\s+([^\s]+)$`).FindSubmatch(makefile)
		if len(assignment) != 2 || string(assignment[1]) != want {
			t.Errorf("Makefile default for %s differs from %q", name, want)
		}
	}
}

func TestVerifyBuiltBundleCSV(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(string) string
		want   string
	}{
		{"valid bundle", func(s string) string { return s }, ""},
		{"different bundle", func(s string) string { return strings.ReplaceAll(s, apiImage, extraImage) }, ""},
		{"stale related image", func(s string) string {
			return strings.Replace(s, "    image: "+apiImage, "    image: "+extraImage, 1)
		}, "not found in spec.relatedImages"},
		{"tagged bundle image", func(s string) string {
			return strings.ReplaceAll(s, apiImage, "registry.example.com/api:latest")
		}, wantNotSHA256Digest},
		{"URL-style bundle image", func(s string) string {
			return strings.ReplaceAll(s, apiImage, "https://registry.example.com/api@sha256:"+strings.Repeat("4", 64))
		}, wantNotSHA256Digest},
		{"duplicate relatedImage", func(s string) string {
			return s + "  - name: extra\n    image: " + apiImage + "\n"
		}, "duplicate value of image"},
		{"same env in two containers is valid", func(s string) string {
			sidecar := "\n              - name: sidecar\n" +
				"                image: " + operatorImage + "\n" +
				"                env:\n" +
				"                - name: RELATED_IMAGE_HYPERFLEET_API\n" +
				"                  value: " + apiImage
			return strings.Replace(s, "  relatedImages:", sidecar+"\n  relatedImages:", 1)
		}, ""},
		{"duplicate env with unknown value", func(s string) string {
			dup := "\n                - name: RELATED_IMAGE_HYPERFLEET_API\n" +
				"                  value: " + extraImage
			return strings.Replace(s, "  relatedImages:", dup+"\n  relatedImages:", 1)
		}, "duplicate env var"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := validateCSVData([]byte(tt.mutate(validCSV())))
			if tt.want == "" {
				if len(result.Errors) > 0 {
					t.Fatalf("expected no errors, got: %v", result.Errors)
				}
			} else {
				found := false
				for _, e := range result.Errors {
					if strings.Contains(e.Detail, tt.want) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("expected error containing %q, got: %v", tt.want, result.Errors)
				}
			}
		})
	}
}

func TestValidateCSVDataMalformedInput(t *testing.T) {
	const wantParseError = "failed to parse CSV"
	tests := []struct {
		name string
		data string
		want string
	}{
		{
			name: "invalid YAML syntax",
			data: "spec:\n  relatedImages: [\n",
			want: wantParseError,
		},
		{
			name: "deployments is not a list",
			data: "spec:\n  install:\n    spec:\n      deployments: \"not-a-list\"\n",
			want: wantParseError,
		},
		{
			name: "relatedImages is not a list",
			data: "spec:\n  relatedImages: \"not-a-list\"\n",
			want: wantParseError,
		},
		{
			name: "empty document",
			data: "",
			want: "",
		},
		{
			name: "relatedImages entry missing required image field",
			data: "spec:\n  relatedImages:\n  - name: hyperfleet-api\n",
			want: wantNotSHA256Digest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := validateCSVData([]byte(tt.data))
			if tt.want == "" {
				if len(result.Errors) > 0 {
					t.Fatalf("expected no errors, got: %v", result.Errors)
				}
				return
			}
			if len(result.Errors) == 0 {
				t.Fatalf("expected an error containing %q, got none", tt.want)
			}
			if !strings.Contains(result.Errors[0].Detail, tt.want) {
				t.Fatalf("expected error containing %q, got: %v", tt.want, result.Errors)
			}
		})
	}
}

// TestValidateCSVDataIgnoresUnrelatedFields documents and locks in that CSV
// fields outside this validator's input contract (see csvDocument) are
// accepted, not rejected, even when present alongside a fully valid
// related-images section.
func TestValidateCSVDataIgnoresUnrelatedFields(t *testing.T) {
	csv := `apiVersion: operators.coreos.com/v1alpha1
kind: ClusterServiceVersion
metadata:
  name: hyperfleet-operator.v0.0.1
  annotations:
    capabilities: Basic Install
spec:
  displayName: HyperFleet Operator
  version: 0.0.1
  maturity: alpha
  provider:
    name: Red Hat
  install:
    strategy: deployment
    spec:
      permissions:
      - serviceAccountName: controller-manager
        rules: []
      deployments:
      - name: hyperfleet-operator-controller-manager
        spec:
          replicas: 1
          strategy:
            type: Recreate
          template:
            spec:
              serviceAccountName: controller-manager
              containers:
              - name: manager
                image: ` + operatorImage + `
                resources:
                  limits:
                    cpu: 500m
                livenessProbe:
                  httpGet:
                    path: /healthz
                env:
                - name: RELATED_IMAGE_HYPERFLEET_API
                  value: ` + apiImage + `
  relatedImages:
  - name: hyperfleet-operator
    image: ` + operatorImage + `
  - name: hyperfleet-api
    image: ` + apiImage + `
`
	result := validateCSVData([]byte(csv))
	if len(result.Errors) > 0 {
		t.Fatalf("expected unrelated fields to be ignored with no errors, got: %v", result.Errors)
	}
}

func TestValidate(t *testing.T) {
	t.Run("missing directory", func(t *testing.T) {
		result := validate("/nonexistent/path")
		if len(result.Errors) != 1 {
			t.Fatalf("expected 1 error, got %d", len(result.Errors))
		}
		if !strings.Contains(result.Errors[0].Detail, "failed to find CSV") {
			t.Fatalf("unexpected error: %s", result.Errors[0].Detail)
		}
	})

	t.Run("no CSV in manifests", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "manifests"), 0o755); err != nil {
			t.Fatal(err)
		}
		result := validate(dir)
		if len(result.Errors) != 1 {
			t.Fatalf("expected 1 error, got %d", len(result.Errors))
		}
		if !strings.Contains(result.Errors[0].Detail, "no CSV found") {
			t.Fatalf("unexpected error: %s", result.Errors[0].Detail)
		}
	})

	t.Run("valid bundle directory", func(t *testing.T) {
		dir := t.TempDir()
		manifests := filepath.Join(dir, "manifests")
		if err := os.MkdirAll(manifests, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(
			filepath.Join(manifests, "test.clusterserviceversion.yaml"),
			[]byte(validCSV()), 0o644,
		); err != nil {
			t.Fatal(err)
		}
		result := validate(dir)
		if len(result.Errors) > 0 {
			t.Fatalf("expected no errors, got: %v", result.Errors)
		}
	})
}

func TestFindCSV(t *testing.T) {
	t.Run("returns error for missing dir", func(t *testing.T) {
		got, err := findCSV("/nonexistent")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if got != "" {
			t.Fatalf("expected empty path, got %q", got)
		}
	})

	t.Run("returns error when no CSV exists", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "manifests"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(
			filepath.Join(dir, "manifests", "crd.yaml"), []byte("x"), 0o644,
		); err != nil {
			t.Fatal(err)
		}
		got, err := findCSV(dir)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "no CSV found") {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "" {
			t.Fatalf("expected empty path, got %q", got)
		}
	})

	t.Run("finds CSV file", func(t *testing.T) {
		dir := t.TempDir()
		manifests := filepath.Join(dir, "manifests")
		if err := os.MkdirAll(manifests, 0o755); err != nil {
			t.Fatal(err)
		}
		csvFile := filepath.Join(manifests, "my-operator.clusterserviceversion.yaml")
		if err := os.WriteFile(csvFile, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := findCSV(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != csvFile {
			t.Fatalf("expected %q, got %q", csvFile, got)
		}
	})
}
