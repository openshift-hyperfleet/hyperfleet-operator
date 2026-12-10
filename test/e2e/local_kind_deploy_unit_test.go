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

package e2e

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/openshift-hyperfleet/hyperfleet-operator/test/utils"
)

func TestLocalKindDeployUsesLoadedImage(t *testing.T) {
	if _, err := exec.LookPath("envsubst"); err != nil {
		t.Skip("envsubst is required by local Kind deployment")
	}
	root, err := utils.GetProjectDir()
	if err != nil {
		t.Fatalf("locate project directory: %v", err)
	}
	dir := t.TempDir()
	writeExecutable := func(name, contents string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(contents), 0755); err != nil {
			t.Fatalf("write executable %s: %v", name, err)
		}
		return path
	}
	kind := writeExecutable("kind", `#!/bin/sh
case "$1 $2" in
  "get clusters") printf 'test-kind\n' ;;
  "get kubeconfig") printf 'test kubeconfig\n' ;;
  *) exit 1 ;;
esac
`)
	kubectl := writeExecutable("kubectl", `#!/bin/sh
case "$*" in
  "config current-context") printf 'kind-test-kind\n' ;;
  *"config view"*"certificate-authority-data"*) printf 'test-ca' ;;
  *"config view"*"server"*) printf 'https://test-kind' ;;
  "--context kind-test-kind apply -f -") cat > "$CAPTURE" ;;
  *) printf 'unexpected kubectl arguments: %s\n' "$*" >&2; exit 1 ;;
esac
`)
	container := writeExecutable("container", `#!/bin/sh
if [ "$1 $2" = "image inspect" ]; then printf '%s\n' "$IMAGE_ID"; else exit 1; fi
`)
	capture := filepath.Join(dir, "applied.yaml")
	const image = "localhost/operator:latest"
	const imageID = "image-id"
	cmd := exec.Command("bash", filepath.Join(root, "hack/local-kind/deploy.sh"))
	cmd.Env = append(os.Environ(),
		"KIND="+kind, "KUBECTL="+kubectl, "CONTAINER_TOOL="+container,
		"LOCAL_KIND_CLUSTER=test-kind", "OPERATOR_NAMESPACE=test-namespace", "LOCAL_IMG="+image,
		"IMAGE_ID="+imageID, "CAPTURE="+capture,
		"RELATED_IMAGE_HYPERFLEET_API=example.com/api:test",
		"RELATED_IMAGE_HYPERFLEET_SENTINEL=example.com/sentinel:test",
		"RELATED_IMAGE_HYPERFLEET_DESIRE_STORE=example.com/desire-store:test")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("deploy %s: %v\n%s", image, err, output)
	}
	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("read captured manifests: %v", err)
	}
	decoder := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(string(data)), 4096)
	found := false
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode captured manifest: %v", err)
		}
		var meta metav1.TypeMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			t.Fatalf("decode manifest kind: %v", err)
		}
		if meta.Kind != "Deployment" {
			continue
		}
		var deployment appsv1.Deployment
		if err := json.Unmarshal(raw, &deployment); err != nil {
			t.Fatalf("decode Deployment: %v", err)
		}
		if deployment.Name != "hyperfleet-operator-controller-manager" {
			continue
		}
		found = true
		if deployment.Namespace != "test-namespace" ||
			deployment.Spec.Template.Annotations["hyperfleet.redhat.com/local-image-id"] != imageID {
			t.Fatalf("unexpected namespace or image ID for %s: %v", image, deployment.ObjectMeta)
		}
		if len(deployment.Spec.Template.Spec.Containers) != 1 {
			t.Fatalf("unexpected containers for %s", image)
		}
		manager := deployment.Spec.Template.Spec.Containers[0]
		if manager.Image != image || manager.ImagePullPolicy != corev1.PullIfNotPresent || manager.Name != "manager" {
			t.Fatalf("unexpected manager for %s: %#v", image, manager)
		}
	}
	if !found {
		t.Fatalf("manager Deployment missing for %s", image)
	}
}
